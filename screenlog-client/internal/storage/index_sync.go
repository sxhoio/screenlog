package storage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"screenlog-client/internal/contracts"
)

const (
	defaultSyncBatchFrames = 50
	defaultSyncBatchPauses = 100
	defaultSyncPollEvery   = 15 * time.Second
)

// IndexSyncStatus summarizes durable state for POST /v1/index/frames syncing.
type IndexSyncStatus struct {
	Enabled       bool   `json:"enabled"`
	Status        string `json:"status"` // disabled|idle|syncing|backoff|auth_paused
	PendingFrames int    `json:"pending_frames"`
	PendingPauses int    `json:"pending_pauses"`
	SyncedFrames  int64  `json:"synced_frames"`
	SyncedPauses  int64  `json:"synced_pauses"`
	Attempts      int    `json:"attempts"`
	NextRetryMs   int64  `json:"next_retry_ms,omitempty"`
	LastSyncAtMs  int64  `json:"last_sync_at_ms,omitempty"`
	LastError     string `json:"last_error,omitempty"`
	LastHTTPCode  int    `json:"last_http_code,omitempty"`
}

// IndexSyncerOptions configures the optional client-to-server plaintext OCR
// index syncer. Strictly opt-in (server_sync_index=false by default).
type IndexSyncerOptions struct {
	DB           *sql.DB
	ServerURL    string
	Token        string
	DeviceID     string
	BatchFrames  int
	BatchPauses  int
	BaseDelay    time.Duration
	MaxDelay     time.Duration
	PollInterval time.Duration
	HTTPClient   *http.Client
	Now          func() time.Time
	Jitter       func(time.Duration) time.Duration
	OnAuthPaused func(err error)
}

// IndexSyncer batches unsynced local frames (with finalized OCR text) and
// pause_events to POST /v1/index/frames with durable retry/resume and
// idempotent server upserts.
type IndexSyncer struct {
	db           *sql.DB
	baseURL      string
	token        string
	deviceID     string
	batchFrames  int
	batchPauses  int
	baseDelay    time.Duration
	maxDelay     time.Duration
	pollInterval time.Duration
	client       *http.Client
	now          func() time.Time
	jitter       func(time.Duration) time.Duration
	onAuthPaused func(error)

	wakeCh chan struct{}
	mu     sync.Mutex
	rng    *rand.Rand
}

// NewIndexSyncer validates opts and returns an IndexSyncer.
func NewIndexSyncer(opts IndexSyncerOptions) (*IndexSyncer, error) {
	if opts.DB == nil {
		return nil, errors.New("index syncer requires SQLite DB")
	}
	base := strings.TrimRight(strings.TrimSpace(opts.ServerURL), "/")
	if base == "" {
		return nil, fmt.Errorf("%w: server_sync_index requires server_url", ErrPermanent)
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%w: invalid server_url %q", ErrPermanent, opts.ServerURL)
	}
	batchF := opts.BatchFrames
	if batchF <= 0 {
		batchF = defaultSyncBatchFrames
	}
	batchP := opts.BatchPauses
	if batchP <= 0 {
		batchP = defaultSyncBatchPauses
	}
	baseDelay := opts.BaseDelay
	if baseDelay <= 0 {
		baseDelay = defaultBaseRetryDelay
	}
	maxDelay := opts.MaxDelay
	if maxDelay <= 0 {
		maxDelay = defaultMaxRetryDelay
	}
	pollEvery := opts.PollInterval
	if pollEvery <= 0 {
		pollEvery = defaultSyncPollEvery
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	s := &IndexSyncer{
		db:           opts.DB,
		baseURL:      base,
		token:        strings.TrimSpace(opts.Token),
		deviceID:     strings.TrimSpace(opts.DeviceID),
		batchFrames:  batchF,
		batchPauses:  batchP,
		baseDelay:    baseDelay,
		maxDelay:     maxDelay,
		pollInterval: pollEvery,
		client:       client,
		now:          nowFn,
		jitter:       opts.Jitter,
		onAuthPaused: opts.OnAuthPaused,
		wakeCh:       make(chan struct{}, 1),
		rng:          rand.New(rand.NewSource(nowFn().UnixNano())),
	}
	if s.jitter == nil {
		s.jitter = s.defaultJitter
	}
	return s, nil
}

// Wake nudges the background sync loop to flush unsynced rows immediately.
func (s *IndexSyncer) Wake() {
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

// NotifyNetworkRecovered clears backoff wait (leaving auth_paused untouched) and wakes the worker.
func (s *IndexSyncer) NotifyNetworkRecovered(ctx context.Context) error {
	nowMs := s.now().UnixMilli()
	_, err := s.db.ExecContext(ctx, `
		UPDATE server_sync_state
		SET status = CASE WHEN status = 'backoff' THEN 'idle' ELSE status END,
		    next_retry_ms = CASE WHEN status = 'backoff' THEN 0 ELSE next_retry_ms END,
		    updated_at_ms = ?
		WHERE id = 1
	`, nowMs)
	s.Wake()
	return err
}

// ResetAuthPaused clears auth_paused so the next pass retries with refreshed token.
func (s *IndexSyncer) ResetAuthPaused(ctx context.Context) error {
	nowMs := s.now().UnixMilli()
	_, err := s.db.ExecContext(ctx, `
		UPDATE server_sync_state
		SET status = 'idle', attempts = 0, next_retry_ms = 0, last_error = '', last_http_code = 0, updated_at_ms = ?
		WHERE id = 1
	`, nowMs)
	s.Wake()
	return err
}

// Run loops continuously until ctx is canceled.
func (s *IndexSyncer) Run(ctx context.Context) error {
	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()
	for {
		_, _, _ = s.SyncPending(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-s.wakeCh:
		case <-ticker.C:
		}
	}
}

type pendingFrame struct {
	rec       contracts.FrameRecord
	ocrStatus string
	textHash  string
}

type pendingPause struct {
	id  int64
	rec contracts.PauseEventRecord
}

// SyncPending pushes all eligible unsynced frames and pause_events in batches.
// Returns (syncedFrames, syncedPauses, error). Respects durable backoff & auth_paused.
func (s *IndexSyncer) SyncPending(ctx context.Context) (int, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ensureStateRow(ctx); err != nil {
		return 0, 0, err
	}
	st, err := GetIndexSyncStatus(ctx, s.db, true)
	if err != nil {
		return 0, 0, err
	}
	if st.Status == StatusAuthPaused {
		return 0, 0, ErrAuthRequired
	}
	nowMs := s.now().UnixMilli()
	if st.Status == "backoff" && st.NextRetryMs > nowMs {
		return 0, 0, nil
	}
	if s.token == "" {
		authErr := fmt.Errorf("%w: missing server bearer token (set SCREENLOG_SERVER_TOKEN or configured server_token_env)", ErrAuthRequired)
		s.recordFailure(ctx, st.Attempts+1, authErr)
		return 0, 0, authErr
	}

	totalF, totalP := 0, 0
	for {
		if ctx.Err() != nil {
			return totalF, totalP, ctx.Err()
		}
		frames, err := s.loadPendingFrames(ctx, s.batchFrames)
		if err != nil {
			return totalF, totalP, err
		}
		pauses, err := s.loadPendingPauses(ctx, s.batchPauses)
		if err != nil {
			return totalF, totalP, err
		}
		if len(frames) == 0 && len(pauses) == 0 {
			if totalF > 0 || totalP > 0 || st.Status != "idle" {
				s.recordSuccess(ctx, 0, 0)
			}
			return totalF, totalP, nil
		}

		req := contracts.FrameSyncRequest{
			DeviceID: s.deviceID,
		}
		for _, pf := range frames {
			req.Frames = append(req.Frames, pf.rec)
		}
		for _, pp := range pauses {
			req.PauseEvents = append(req.PauseEvents, pp.rec)
		}
		if err := s.postSync(ctx, req); err != nil {
			s.recordFailure(ctx, st.Attempts+1, err)
			return totalF, totalP, err
		}
		if err := s.markSynced(ctx, frames, pauses); err != nil {
			return totalF, totalP, err
		}
		totalF += len(frames)
		totalP += len(pauses)
		s.recordSuccess(ctx, int64(len(frames)), int64(len(pauses)))
		st.Attempts = 0
		st.Status = "idle"
	}
}

func (s *IndexSyncer) loadPendingFrames(ctx context.Context, limit int) ([]pendingFrame, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT f.frame_id, f.segment_id, f.frame_index, f.ts_ms,
		       f.app_name, f.app_bundle_id, f.window_title, f.dhash,
		       f.ocr_engine, f.ocr_lang,
		       COALESCE(NULLIF(f.ocr_text, ''), t.ocr_text, ''),
		       f.ocr_status, f.text_hash
		FROM frames f
		LEFT JOIN ocr_texts t ON t.text_hash = f.text_hash
		WHERE f.server_synced = 0
		  AND f.ocr_status IN ('done', 'failed', 'skipped')
		ORDER BY f.ts_ms ASC, f.frame_index ASC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pendingFrame
	for rows.Next() {
		var pf pendingFrame
		var tsMs, dhash int64
		if err := rows.Scan(
			&pf.rec.FrameID, &pf.rec.SegmentID, &pf.rec.FrameIndex, &tsMs,
			&pf.rec.AppName, &pf.rec.AppBundleID, &pf.rec.WindowTitle, &dhash,
			&pf.rec.OCREngine, &pf.rec.OCRLang, &pf.rec.OCRText,
			&pf.ocrStatus, &pf.textHash,
		); err != nil {
			return nil, err
		}
		pf.rec.DeviceID = s.deviceID
		pf.rec.CapturedAt = time.UnixMilli(tsMs).UTC()
		pf.rec.DHash = uint64(dhash)
		out = append(out, pf)
	}
	return out, rows.Err()
}

func (s *IndexSyncer) loadPendingPauses(ctx context.Context, limit int) ([]pendingPause, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, ts_ms, state, reason
		FROM pause_events
		WHERE server_synced = 0
		ORDER BY id ASC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pendingPause
	for rows.Next() {
		var pp pendingPause
		var tsMs int64
		if err := rows.Scan(&pp.id, &tsMs, &pp.rec.State, &pp.rec.Reason); err != nil {
			return nil, err
		}
		pp.rec.DeviceID = s.deviceID
		pp.rec.OccurredAt = time.UnixMilli(tsMs).UTC()
		out = append(out, pp)
	}
	return out, rows.Err()
}

func (s *IndexSyncer) postSync(ctx context.Context, reqBody contracts.FrameSyncRequest) error {
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/v1/index/frames", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Authorization", "Bearer "+s.token)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		return &HTTPError{Backend: "index_sync", Op: "SyncFrames", Status: resp.StatusCode, Body: string(rb)}
	}
	return nil
}

func (s *IndexSyncer) markSynced(ctx context.Context, frames []pendingFrame, pauses []pendingPause) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Compare ocr_status & text_hash so a concurrent async OCR completion is never skipped.
	for _, pf := range frames {
		if _, err := tx.ExecContext(ctx, `
			UPDATE frames SET server_synced = 1
			WHERE frame_id = ? AND ocr_status = ? AND text_hash = ?
		`, pf.rec.FrameID, pf.ocrStatus, pf.textHash); err != nil {
			return err
		}
	}
	for _, pp := range pauses {
		if _, err := tx.ExecContext(ctx, `UPDATE pause_events SET server_synced = 1 WHERE id = ?`, pp.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *IndexSyncer) ensureStateRow(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO server_sync_state (id, status, updated_at_ms)
		VALUES (1, 'idle', ?)
	`, s.now().UnixMilli())
	return err
}

func (s *IndexSyncer) recordSuccess(ctx context.Context, addFrames, addPauses int64) {
	nowMs := s.now().UnixMilli()
	_, _ = s.db.ExecContext(ctx, `
		INSERT INTO server_sync_state (
			id, status, attempts, next_retry_ms, last_sync_at_ms,
			last_error, last_http_code, synced_frames, synced_pauses, updated_at_ms
		) VALUES (1, 'idle', 0, 0, ?, '', 200, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			status          = 'idle',
			attempts        = 0,
			next_retry_ms   = 0,
			last_sync_at_ms = excluded.last_sync_at_ms,
			last_error      = '',
			last_http_code  = 200,
			synced_frames   = server_sync_state.synced_frames + excluded.synced_frames,
			synced_pauses   = server_sync_state.synced_pauses + excluded.synced_pauses,
			updated_at_ms   = excluded.updated_at_ms
	`, nowMs, addFrames, addPauses, nowMs)
}

func (s *IndexSyncer) recordFailure(ctx context.Context, attempts int, err error) {
	now := s.now()
	nowMs := now.UnixMilli()
	httpCode := HTTPStatus(err)
	if IsAuthError(err) {
		_, _ = s.db.ExecContext(ctx, `
			INSERT INTO server_sync_state (
				id, status, attempts, next_retry_ms, last_error, last_http_code, updated_at_ms
			) VALUES (1, 'auth_paused', ?, 0, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				status         = 'auth_paused',
				attempts       = excluded.attempts,
				next_retry_ms  = 0,
				last_error     = excluded.last_error,
				last_http_code = excluded.last_http_code,
				updated_at_ms  = excluded.updated_at_ms
		`, attempts, err.Error(), httpCode, nowMs)
		if s.onAuthPaused != nil {
			s.onAuthPaused(err)
		} else {
			log.Printf("WARNING: server index sync paused (auth required): %v", err)
		}
		return
	}
	delay := s.baseDelay
	for i := 1; i < attempts && delay < s.maxDelay; i++ {
		delay *= 2
	}
	if delay > s.maxDelay {
		delay = s.maxDelay
	}
	delay = s.jitter(delay)
	nextMs := now.Add(delay).UnixMilli()
	_, _ = s.db.ExecContext(ctx, `
		INSERT INTO server_sync_state (
			id, status, attempts, next_retry_ms, last_error, last_http_code, updated_at_ms
		) VALUES (1, 'backoff', ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			status         = 'backoff',
			attempts       = excluded.attempts,
			next_retry_ms  = excluded.next_retry_ms,
			last_error     = excluded.last_error,
			last_http_code = excluded.last_http_code,
			updated_at_ms  = excluded.updated_at_ms
	`, attempts, nextMs, err.Error(), httpCode, nowMs)
}

func (s *IndexSyncer) defaultJitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	// ±20% jitter.
	factor := 0.8 + s.rng.Float64()*0.4
	return time.Duration(float64(d) * factor)
}

// GetIndexSyncStatus reads current pending counts and durable sync state.
func GetIndexSyncStatus(ctx context.Context, db *sql.DB, enabled bool) (IndexSyncStatus, error) {
	st := IndexSyncStatus{Enabled: enabled, Status: "disabled"}
	if db == nil {
		return st, nil
	}
	if enabled {
		st.Status = "idle"
	}
	_ = db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM frames WHERE server_synced = 0 AND ocr_status IN ('done', 'failed', 'skipped')
	`).Scan(&st.PendingFrames)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pause_events WHERE server_synced = 0`).Scan(&st.PendingPauses)
	var rowStatus string
	err := db.QueryRowContext(ctx, `
		SELECT status, attempts, next_retry_ms, last_sync_at_ms, last_error, last_http_code, synced_frames, synced_pauses
		FROM server_sync_state WHERE id = 1
	`).Scan(&rowStatus, &st.Attempts, &st.NextRetryMs, &st.LastSyncAtMs, &st.LastError, &st.LastHTTPCode, &st.SyncedFrames, &st.SyncedPauses)
	if err == nil && enabled && rowStatus != "" {
		st.Status = rowStatus
	}
	return st, nil
}
