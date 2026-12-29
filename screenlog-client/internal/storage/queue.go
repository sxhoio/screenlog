package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"screenlog-client/internal/contracts"
	"screenlog-client/internal/crypto"
	"screenlog-client/internal/index"
)

const (
	StatusPending    = "pending"
	StatusUploading  = "uploading"
	StatusUploaded   = "uploaded"
	StatusFailed     = "failed"
	StatusAuthPaused = "auth_paused"

	defaultBaseRetryDelay = 2 * time.Second
	defaultMaxRetryDelay  = 5 * time.Minute
	defaultMaxAttempts    = 0 // 0 means keep retrying with capped backoff (never silently drop offline segments)
	defaultProbeInterval  = 30 * time.Second
)

// QueueStats summarizes persistent upload queue counts.
type QueueStats struct {
	Backend    string `json:"backend,omitempty"`
	Pending    int    `json:"pending"`
	Uploading  int    `json:"uploading"`
	Uploaded   int    `json:"uploaded"`
	Failed     int    `json:"failed"`
	AuthPaused int    `json:"auth_paused"`
	LastError  string `json:"last_error,omitempty"`
}

// QueueItem describes a single row in upload_queue.
type QueueItem struct {
	SegmentID    string `json:"segment_id"`
	Backend      string `json:"backend"`
	Status       string `json:"status"`
	Attempts     int    `json:"attempts"`
	NextRetryMs  int64  `json:"next_retry_ms"`
	SessionURI   string `json:"session_uri,omitempty"`
	LastError    string `json:"last_error,omitempty"`
	LastHTTPCode int    `json:"last_http_code,omitempty"`
	CipherPath   string `json:"cipher_path,omitempty"`
	CipherBytes  int64  `json:"cipher_bytes,omitempty"`
	SHA256Plain  string `json:"sha256_plain,omitempty"`
	SHA256Cipher string `json:"sha256_cipher,omitempty"`
	RemoteKey    string `json:"remote_key,omitempty"`
	UpdatedAtMs  int64  `json:"updated_at_ms"`
}

// UploaderOptions configures the persistent background upload worker.
type UploaderOptions struct {
	DB             *sql.DB
	Backend        Backend
	MasterKey      []byte // required to encrypt any non-SLG1 segment before remote upload
	KeyID          string
	EncryptionMode string // defaults to "e2ee"
	StagingDir     string // directory for temporary .mp4.slg upload artifacts
	BaseDelay      time.Duration
	MaxDelay       time.Duration
	MaxAttempts    int // 0 = unlimited with capped exponential backoff
	ProbeInterval  time.Duration
	PollInterval   time.Duration
	Now            func() time.Time
	Jitter         func(d time.Duration) time.Duration // optional deterministic jitter for tests
	OnUploaded     func(segmentID, remoteKey string)
	OnAuthPaused   func(err error)
}

// Uploader manages durable queuing, client-side SLG1 encryption, retries with
// jittered exponential backoff, resumable session recovery, network-recovery
// wakeup, and pre/post-upload integrity checks.
type Uploader struct {
	db             *sql.DB
	backend        Backend
	masterKey      []byte
	keyID          string
	encryptionMode string
	stagingDir     string
	baseDelay      time.Duration
	maxDelay       time.Duration
	maxAttempts    int
	probeInterval  time.Duration
	pollInterval   time.Duration
	now            func() time.Time
	jitter         func(time.Duration) time.Duration
	onUploaded     func(string, string)
	onAuthPaused   func(error)

	wakeCh chan struct{}
	mu     sync.Mutex
	online bool
	rng    *rand.Rand
}

// NewUploader constructs an Uploader from opts.
func NewUploader(opts UploaderOptions) (*Uploader, error) {
	if opts.DB == nil {
		return nil, errors.New("uploader requires a SQLite DB")
	}
	if opts.Backend == nil {
		return nil, errors.New("uploader requires a storage backend")
	}
	baseDelay := opts.BaseDelay
	if baseDelay <= 0 {
		baseDelay = defaultBaseRetryDelay
	}
	maxDelay := opts.MaxDelay
	if maxDelay <= 0 {
		maxDelay = defaultMaxRetryDelay
	}
	if maxDelay < baseDelay {
		maxDelay = baseDelay
	}
	probeInterval := opts.ProbeInterval
	if probeInterval <= 0 {
		probeInterval = defaultProbeInterval
	}
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	encMode := strings.TrimSpace(opts.EncryptionMode)
	if encMode == "" {
		encMode = "e2ee"
	}
	stagingDir := strings.TrimSpace(opts.StagingDir)
	if stagingDir == "" {
		stagingDir = filepath.Join(os.TempDir(), "screenlog-upload-staging")
	}
	u := &Uploader{
		db:             opts.DB,
		backend:        opts.Backend,
		masterKey:      opts.MasterKey,
		keyID:          strings.TrimSpace(opts.KeyID),
		encryptionMode: encMode,
		stagingDir:     stagingDir,
		baseDelay:      baseDelay,
		maxDelay:       maxDelay,
		maxAttempts:    opts.MaxAttempts,
		probeInterval:  probeInterval,
		pollInterval:   pollInterval,
		now:            nowFn,
		jitter:         opts.Jitter,
		onUploaded:     opts.OnUploaded,
		onAuthPaused:   opts.OnAuthPaused,
		wakeCh:         make(chan struct{}, 1),
		online:         true,
		rng:            rand.New(rand.NewSource(nowFn().UnixNano())),
	}
	return u, nil
}

// Wake notifies the background upload loop immediately (e.g., on new segment
// seal or network-restored event).
func (u *Uploader) Wake() {
	select {
	case u.wakeCh <- struct{}{}:
	default:
	}
}

// EnqueueSegment adds segmentID to upload_queue (idempotent if already queued
// or uploaded) and marks segments.upload_state = 'pending'.
func EnqueueSegment(ctx context.Context, db *sql.DB, backendName, segmentID string) error {
	nowMs := time.Now().UnixMilli()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		INSERT INTO upload_queue(segment_id, backend, status, attempts, next_retry_ms, updated_at_ms)
		VALUES (?, ?, ?, 0, ?, ?)
		ON CONFLICT(segment_id) DO NOTHING
	`, segmentID, backendName, StatusPending, nowMs, nowMs)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		if _, err := tx.ExecContext(ctx, `
			UPDATE segments SET upload_state = 'pending' WHERE segment_id = ? AND upload_state != 'uploaded'
		`, segmentID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// EnqueueLocalSegments queues any non-deleted local segments not yet queued
// for the configured backend (useful when enabling cloud sync on an existing DB).
func (u *Uploader) EnqueueLocalSegments(ctx context.Context) (int, error) {
	rows, err := u.db.QueryContext(ctx, `
		SELECT s.segment_id
		FROM segments s
		LEFT JOIN upload_queue q ON q.segment_id = s.segment_id
		WHERE s.deleted_local = 0
		  AND s.upload_state != 'uploaded'
		  AND q.segment_id IS NULL
		ORDER BY s.start_ts_ms ASC
	`)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := EnqueueSegment(ctx, u.db, u.backend.Name(), id); err != nil {
			return 0, err
		}
	}
	if len(ids) > 0 {
		u.Wake()
	}
	return len(ids), nil
}

// RecoverInFlight resets rows stuck in 'uploading' (from a previous crash) back
// to 'pending' while preserving session_uri so resumable/multipart uploads continue.
func (u *Uploader) RecoverInFlight(ctx context.Context) (int64, error) {
	nowMs := u.now().UnixMilli()
	res, err := u.db.ExecContext(ctx, `
		UPDATE upload_queue
		SET status = ?, next_retry_ms = ?, updated_at_ms = ?
		WHERE backend = ? AND status = ?
	`, StatusPending, nowMs, nowMs, u.backend.Name(), StatusUploading)
	if err != nil {
		return 0, err
	}
	affected, _ := res.RowsAffected()
	if affected > 0 {
		_, _ = u.db.ExecContext(ctx, `
			UPDATE segments SET upload_state = 'pending'
			WHERE upload_state = 'uploading'
			  AND segment_id IN (SELECT segment_id FROM upload_queue WHERE backend = ? AND status = ?)
		`, u.backend.Name(), StatusPending)
	}
	u.cleanOrphanTempFiles(ctx)
	return affected, nil
}

// ResetForRetry moves failed (and optionally auth_paused) items back to pending
// with attempts = 0 and next_retry_ms = now so the next flush picks them up immediately.
func (u *Uploader) ResetForRetry(ctx context.Context, includeAuthPaused bool) (int64, error) {
	nowMs := u.now().UnixMilli()
	var res sql.Result
	var err error
	if includeAuthPaused {
		res, err = u.db.ExecContext(ctx, `
			UPDATE upload_queue
			SET status = ?, attempts = 0, next_retry_ms = ?, updated_at_ms = ?
			WHERE backend = ? AND status IN (?, ?)
		`, StatusPending, nowMs, nowMs, u.backend.Name(), StatusFailed, StatusAuthPaused)
	} else {
		res, err = u.db.ExecContext(ctx, `
			UPDATE upload_queue
			SET status = ?, attempts = 0, next_retry_ms = ?, updated_at_ms = ?
			WHERE backend = ? AND status = ?
		`, StatusPending, nowMs, nowMs, u.backend.Name(), StatusFailed)
	}
	if err != nil {
		return 0, err
	}
	u.Wake()
	return res.RowsAffected()
}

// NotifyNetworkRecovered resets retry timers for transient pending items (not
// auth_paused or permanent failures) and immediately wakes the worker.
func (u *Uploader) NotifyNetworkRecovered(ctx context.Context) error {
	nowMs := u.now().UnixMilli()
	_, err := u.db.ExecContext(ctx, `
		UPDATE upload_queue
		SET next_retry_ms = ?, updated_at_ms = ?
		WHERE backend = ? AND status = ? AND next_retry_ms > ?
	`, nowMs, nowMs, u.backend.Name(), StatusPending, nowMs)
	if err != nil {
		return err
	}
	u.mu.Lock()
	u.online = true
	u.mu.Unlock()
	u.Wake()
	return nil
}

// Run executes the durable background upload worker until ctx is canceled.
func (u *Uploader) Run(ctx context.Context) error {
	_, _ = u.RecoverInFlight(ctx)
	_, _ = u.EnqueueLocalSegments(ctx)

	pollTicker := time.NewTicker(u.pollInterval)
	defer pollTicker.Stop()
	probeTicker := time.NewTicker(u.probeInterval)
	defer probeTicker.Stop()

	// Process anything already ready on startup.
	_ = u.ProcessReady(ctx)

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-u.wakeCh:
			_ = u.ProcessReady(ctx)
		case <-pollTicker.C:
			_ = u.ProcessReady(ctx)
		case <-probeTicker.C:
			u.probeAndRecover(ctx)
		}
	}
}

func (u *Uploader) probeAndRecover(ctx context.Context) {
	stats, err := GetQueueStats(ctx, u.db, u.backend.Name())
	if err != nil || stats.Pending == 0 {
		return
	}
	u.mu.Lock()
	wasOffline := !u.online
	u.mu.Unlock()
	if !wasOffline {
		// After a restart while offline, u.online starts true; still probe if
		// pending rows are sitting in exponential backoff.
		var backedOff int
		_ = u.db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM upload_queue
			WHERE backend = ? AND status = ? AND next_retry_ms > ?
		`, u.backend.Name(), StatusPending, u.now().UnixMilli()).Scan(&backedOff)
		if backedOff == 0 {
			return
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := u.backend.HealthCheck(probeCtx); err != nil {
		if IsAuthError(err) {
			u.pauseAllForAuth(ctx, err)
		}
		return
	}
	_ = u.NotifyNetworkRecovered(ctx)
}

// ProcessReady uploads all currently due 'pending' items sequentially.
// Returns the number of segments successfully uploaded and verified.
func (u *Uploader) ProcessReady(ctx context.Context) int {
	uploaded := 0
	for {
		if ctx.Err() != nil {
			return uploaded
		}
		item, err := u.claimNext(ctx)
		if err != nil {
			log.Printf("upload queue claim error: %v", err)
			return uploaded
		}
		if item == nil {
			return uploaded
		}
		ok, stopBatch := u.uploadOne(ctx, item)
		if ok {
			uploaded++
		}
		if stopBatch {
			return uploaded
		}
	}
}

func (u *Uploader) claimNext(ctx context.Context) (*QueueItem, error) {
	nowMs := u.now().UnixMilli()
	tx, err := u.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, `
		SELECT segment_id, backend, status, attempts, next_retry_ms, session_uri,
		       last_error, last_http_code, cipher_path, cipher_bytes,
		       sha256_plain, sha256_cipher, remote_key, updated_at_ms
		FROM upload_queue
		WHERE backend = ? AND status = ? AND next_retry_ms <= ?
		ORDER BY next_retry_ms ASC, updated_at_ms ASC
		LIMIT 1
	`, u.backend.Name(), StatusPending, nowMs)
	item, err := scanQueueItem(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE upload_queue SET status = ?, updated_at_ms = ? WHERE segment_id = ?
	`, StatusUploading, nowMs, item.SegmentID); err != nil {
		return nil, err
	}
	_, _ = tx.ExecContext(ctx, `UPDATE segments SET upload_state = 'uploading' WHERE segment_id = ?`, item.SegmentID)
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	item.Status = StatusUploading
	return &item, nil
}

func (u *Uploader) uploadOne(ctx context.Context, item *QueueItem) (uploaded bool, stopBatch bool) {
	seg, err := index.GetSegment(ctx, u.db, item.SegmentID)
	if err != nil {
		u.markRetry(ctx, item, err, 0, false)
		return false, false
	}
	if seg == nil || seg.DeletedLocal {
		// Segment was pruned to protect disk; remove orphan temp artifact and queue row.
		u.cleanupTempCipher(item.CipherPath, "")
		_, _ = u.db.ExecContext(ctx, `DELETE FROM upload_queue WHERE segment_id = ?`, item.SegmentID)
		return false, false
	}

	manifest := contracts.SegmentManifest{
		SchemaVersion:  1,
		SegmentID:      seg.SegmentID,
		DeviceID:       seg.DeviceID,
		DisplayID:      seg.DisplayID,
		StartTime:      time.UnixMilli(seg.StartTSMs).UTC(),
		EndTime:        time.UnixMilli(seg.EndTSMs).UTC(),
		Codec:          seg.Codec,
		FrameCount:     seg.FrameCount,
		Width:          seg.Width,
		Height:         seg.Height,
		PlaintextBytes: seg.PlaintextBytes,
		CipherBytes:    seg.CipherBytes,
		SHA256Plain:    seg.SHA256Plain,
		SHA256Cipher:   seg.SHA256Cipher,
		EncryptionMode: u.encryptionMode,
		KeyID:          u.keyID,
	}

	// Reuse previously generated temp SLG1 file so resumable/multipart uploads
	// keep identical ciphertext bytes and nonce across retries.
	cipherPath := ""
	isTemp := false
	if item.CipherPath != "" {
		if _, statErr := os.Stat(item.CipherPath); statErr == nil {
			if size, sum, vErr := VerifyCipherFile(item.CipherPath, item.CipherBytes, item.SHA256Cipher); vErr == nil {
				cipherPath = item.CipherPath
				isTemp = cipherPath != seg.LocalPath
				manifest.CipherBytes = size
				manifest.SHA256Cipher = sum
				if item.SHA256Plain != "" {
					manifest.SHA256Plain = item.SHA256Plain
				}
			} else {
				// Temp ciphertext corrupted on disk; discard and regenerate from source.
				u.cleanupTempCipher(item.CipherPath, seg.LocalPath)
				item.SessionURI = ""
				u.saveSessionURI(ctx, item.SegmentID, "")
			}
		}
	}

	if cipherPath == "" {
		if _, statErr := os.Stat(seg.LocalPath); statErr != nil {
			u.markRetry(ctx, item, fmt.Errorf("%w: segment file missing: %v", ErrPermanent, statErr), 0, true)
			return false, false
		}
		preparedPath, tempFlag, outManifest, prepErr := PrepareEncryptedSegment(u.masterKey, u.keyID, seg.LocalPath, manifest, u.stagingDir)
		if prepErr != nil {
			u.markRetry(ctx, item, prepErr, 0, IsPermanentError(prepErr) || errors.Is(prepErr, ErrIntegrityFailed))
			return false, false
		}
		cipherPath = preparedPath
		isTemp = tempFlag
		manifest = outManifest

		// Persist ciphertext metadata before upload so restarts reuse the exact same file.
		_, _ = u.db.ExecContext(ctx, `
			UPDATE upload_queue
			SET cipher_path = ?, cipher_bytes = ?, sha256_plain = ?, sha256_cipher = ?, updated_at_ms = ?
			WHERE segment_id = ?
		`, cipherPath, manifest.CipherBytes, manifest.SHA256Plain, manifest.SHA256Cipher, u.now().UnixMilli(), item.SegmentID)
		item.CipherPath = cipherPath
		item.CipherBytes = manifest.CipherBytes
		item.SHA256Plain = manifest.SHA256Plain
		item.SHA256Cipher = manifest.SHA256Cipher
	}

	// Ensure key_id is always populated when we have a master key.
	if manifest.KeyID == "" && len(u.masterKey) == crypto.KeySize {
		manifest.KeyID = crypto.KeyFingerprint(u.masterKey)
	}

	var remoteKey string
	if rb, ok := u.backend.(ResumableBackend); ok {
		remoteKey, err = rb.PutSegmentResumable(ctx, manifest, cipherPath, ResumeHooks{
			SessionURI: item.SessionURI,
			SaveSessionURI: func(uri string) error {
				item.SessionURI = uri
				u.saveSessionURI(ctx, item.SegmentID, uri)
				return nil
			},
		})
	} else {
		remoteKey, err = u.backend.PutSegment(ctx, manifest, cipherPath)
	}
	if err != nil {
		if IsAuthError(err) {
			u.markAuthPaused(ctx, item, err)
			return false, true
		}
		if ctx.Err() != nil {
			// Context canceled (clean shutdown); reset back to pending without counting failure.
			u.requeueWithoutPenalty(ctx, item.SegmentID)
			return false, true
		}
		u.mu.Lock()
		u.online = false
		u.mu.Unlock()
		u.markRetry(ctx, item, err, HTTPStatus(err), IsPermanentError(err))
		return false, false
	}

	// Post-upload integrity check (when backend supports Verifier).
	if vf, ok := u.backend.(Verifier); ok {
		if vErr := vf.VerifySegment(ctx, remoteKey, manifest); vErr != nil {
			if IsAuthError(vErr) {
				u.markAuthPaused(ctx, item, vErr)
				return false, true
			}
			// Reset session URI so next retry re-uploads fresh verified bytes.
			u.saveSessionURI(ctx, item.SegmentID, "")
			u.markRetry(ctx, item, vErr, HTTPStatus(vErr), false)
			return false, false
		}
	}

	nowMs := u.now().UnixMilli()
	tx, err := u.db.BeginTx(ctx, nil)
	if err == nil {
		_, _ = tx.ExecContext(ctx, `
			UPDATE upload_queue
			SET status = ?, remote_key = ?, session_uri = '', cipher_path = '',
			    last_error = '', last_http_code = 0, updated_at_ms = ?
			WHERE segment_id = ?
		`, StatusUploaded, remoteKey, nowMs, item.SegmentID)
		_, _ = tx.ExecContext(ctx, `
			UPDATE segments
			SET upload_state = 'uploaded', remote_key = ?,
			    cipher_bytes = CASE WHEN cipher_bytes = 0 THEN ? ELSE cipher_bytes END,
			    sha256_cipher = CASE WHEN sha256_cipher = '' THEN ? ELSE sha256_cipher END
			WHERE segment_id = ?
		`, remoteKey, manifest.CipherBytes, manifest.SHA256Cipher, item.SegmentID)
		_ = tx.Commit()
	}

	if isTemp {
		u.cleanupTempCipher(cipherPath, seg.LocalPath)
	}
	u.mu.Lock()
	u.online = true
	u.mu.Unlock()
	if u.onUploaded != nil {
		u.onUploaded(item.SegmentID, remoteKey)
	}
	return true, false
}

func (u *Uploader) saveSessionURI(ctx context.Context, segmentID, uri string) {
	_, _ = u.db.ExecContext(ctx, `
		UPDATE upload_queue SET session_uri = ?, updated_at_ms = ? WHERE segment_id = ?
	`, uri, u.now().UnixMilli(), segmentID)
}

func (u *Uploader) requeueWithoutPenalty(ctx context.Context, segmentID string) {
	nowMs := u.now().UnixMilli()
	_, _ = u.db.ExecContext(ctx, `
		UPDATE upload_queue SET status = ?, next_retry_ms = ?, updated_at_ms = ? WHERE segment_id = ?
	`, StatusPending, nowMs, nowMs, segmentID)
	_, _ = u.db.ExecContext(ctx, `UPDATE segments SET upload_state = 'pending' WHERE segment_id = ?`, segmentID)
}

func (u *Uploader) markAuthPaused(ctx context.Context, item *QueueItem, err error) {
	nowMs := u.now().UnixMilli()
	code := HTTPStatus(err)
	_, _ = u.db.ExecContext(ctx, `
		UPDATE upload_queue
		SET status = ?, last_error = ?, last_http_code = ?, updated_at_ms = ?
		WHERE segment_id = ?
	`, StatusAuthPaused, err.Error(), code, nowMs, item.SegmentID)
	_, _ = u.db.ExecContext(ctx, `UPDATE segments SET upload_state = 'failed' WHERE segment_id = ?`, item.SegmentID)
	log.Printf("upload paused due to authorization error on %s: %v", item.SegmentID, err)
	if u.onAuthPaused != nil {
		u.onAuthPaused(err)
	}
}

func (u *Uploader) pauseAllForAuth(ctx context.Context, err error) {
	nowMs := u.now().UnixMilli()
	code := HTTPStatus(err)
	_, _ = u.db.ExecContext(ctx, `
		UPDATE upload_queue
		SET status = ?, last_error = ?, last_http_code = ?, updated_at_ms = ?
		WHERE backend = ? AND status = ?
	`, StatusAuthPaused, err.Error(), code, nowMs, u.backend.Name(), StatusPending)
	if u.onAuthPaused != nil {
		u.onAuthPaused(err)
	}
}

func (u *Uploader) markRetry(ctx context.Context, item *QueueItem, err error, httpCode int, permanent bool) {
	attempts := item.Attempts + 1
	nowMs := u.now().UnixMilli()

	exhausted := u.maxAttempts > 0 && attempts >= u.maxAttempts
	if permanent || exhausted {
		_, _ = u.db.ExecContext(ctx, `
			UPDATE upload_queue
			SET status = ?, attempts = ?, last_error = ?, last_http_code = ?, updated_at_ms = ?
			WHERE segment_id = ?
		`, StatusFailed, attempts, err.Error(), httpCode, nowMs, item.SegmentID)
		_, _ = u.db.ExecContext(ctx, `UPDATE segments SET upload_state = 'failed' WHERE segment_id = ?`, item.SegmentID)
		log.Printf("upload failed permanently for %s (attempts=%d): %v", item.SegmentID, attempts, err)
		return
	}

	delay := u.computeBackoff(attempts)
	nextMs := nowMs + delay.Milliseconds()
	_, _ = u.db.ExecContext(ctx, `
		UPDATE upload_queue
		SET status = ?, attempts = ?, next_retry_ms = ?, last_error = ?, last_http_code = ?, updated_at_ms = ?
		WHERE segment_id = ?
	`, StatusPending, attempts, nextMs, err.Error(), httpCode, nowMs, item.SegmentID)
	_, _ = u.db.ExecContext(ctx, `UPDATE segments SET upload_state = 'pending' WHERE segment_id = ?`, item.SegmentID)
	log.Printf("upload retry scheduled for %s in %s (attempt=%d): %v", item.SegmentID, delay.Round(time.Millisecond), attempts, err)
}

func (u *Uploader) computeBackoff(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	delay := u.baseDelay
	for i := 1; i < attempts; i++ {
		if delay >= u.maxDelay/2 {
			delay = u.maxDelay
			break
		}
		delay *= 2
	}
	if delay > u.maxDelay {
		delay = u.maxDelay
	}
	if u.jitter != nil {
		return u.jitter(delay)
	}
	// Apply ±20% random jitter to avoid synchronized retry bursts.
	u.mu.Lock()
	factor := 0.8 + u.rng.Float64()*0.4
	u.mu.Unlock()
	return time.Duration(float64(delay) * factor)
}

func (u *Uploader) cleanupTempCipher(cipherPath, sourcePath string) {
	if cipherPath == "" || cipherPath == sourcePath {
		return
	}
	cleanStage := filepath.Clean(u.stagingDir) + string(filepath.Separator)
	cleanPath := filepath.Clean(cipherPath)
	if strings.HasPrefix(cleanPath, cleanStage) {
		_ = os.Remove(cleanPath)
	}
}

func (u *Uploader) cleanOrphanTempFiles(ctx context.Context) {
	entries, err := os.ReadDir(u.stagingDir)
	if err != nil {
		return
	}
	active := make(map[string]bool)
	rows, err := u.db.QueryContext(ctx, `SELECT cipher_path FROM upload_queue WHERE cipher_path != '' AND status != 'uploaded'`)
	if err == nil {
		for rows.Next() {
			var p string
			if rows.Scan(&p) == nil {
				active[filepath.Clean(p)] = true
			}
		}
		rows.Close()
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		p := filepath.Clean(filepath.Join(u.stagingDir, e.Name()))
		if !active[p] && (strings.HasSuffix(e.Name(), ".slg") || strings.HasSuffix(e.Name(), ".tmp")) {
			_ = os.Remove(p)
		}
	}
}

// GetQueueStats returns aggregate counts for upload_queue (optionally filtered by backend).
func GetQueueStats(ctx context.Context, db *sql.DB, backend string) (QueueStats, error) {
	st := QueueStats{Backend: backend}
	if db == nil {
		return st, nil
	}
	var rows *sql.Rows
	var err error
	if backend != "" {
		rows, err = db.QueryContext(ctx, `SELECT status, COUNT(*) FROM upload_queue WHERE backend = ? GROUP BY status`, backend)
	} else {
		rows, err = db.QueryContext(ctx, `SELECT status, COUNT(*) FROM upload_queue GROUP BY status`)
	}
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var cnt int
		if err := rows.Scan(&status, &cnt); err != nil {
			return st, err
		}
		switch status {
		case StatusPending:
			st.Pending = cnt
		case StatusUploading:
			st.Uploading = cnt
		case StatusUploaded:
			st.Uploaded = cnt
		case StatusFailed:
			st.Failed = cnt
		case StatusAuthPaused:
			st.AuthPaused = cnt
		}
	}
	if backend != "" {
		_ = db.QueryRowContext(ctx, `
			SELECT last_error FROM upload_queue
			WHERE backend = ? AND last_error != ''
			ORDER BY updated_at_ms DESC LIMIT 1
		`, backend).Scan(&st.LastError)
	} else {
		_ = db.QueryRowContext(ctx, `
			SELECT last_error FROM upload_queue
			WHERE last_error != ''
			ORDER BY updated_at_ms DESC LIMIT 1
		`).Scan(&st.LastError)
	}
	return st, rows.Err()
}

// ListQueueItems returns recent upload queue rows ordered by most recently updated.
func ListQueueItems(ctx context.Context, db *sql.DB, limit int) ([]QueueItem, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := db.QueryContext(ctx, `
		SELECT segment_id, backend, status, attempts, next_retry_ms, session_uri,
		       last_error, last_http_code, cipher_path, cipher_bytes,
		       sha256_plain, sha256_cipher, remote_key, updated_at_ms
		FROM upload_queue
		ORDER BY updated_at_ms DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QueueItem
	for rows.Next() {
		item, err := scanQueueItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func scanQueueItem(r interface{ Scan(...any) error }) (QueueItem, error) {
	var it QueueItem
	err := r.Scan(
		&it.SegmentID, &it.Backend, &it.Status, &it.Attempts, &it.NextRetryMs, &it.SessionURI,
		&it.LastError, &it.LastHTTPCode, &it.CipherPath, &it.CipherBytes,
		&it.SHA256Plain, &it.SHA256Cipher, &it.RemoteKey, &it.UpdatedAtMs,
	)
	return it, err
}
