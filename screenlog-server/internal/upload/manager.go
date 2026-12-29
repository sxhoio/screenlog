package upload

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"screenlog-server/internal/contracts"
	"screenlog-server/internal/store"
)

var (
	// ErrNotFound indicates an unknown upload session ID.
	ErrNotFound = errors.New("upload session not found")
	// ErrExpired indicates an expired upload session.
	ErrExpired = errors.New("upload session expired")
	// ErrBadRequest indicates invalid manifest, part index, or missing parts.
	ErrBadRequest = errors.New("invalid upload request")
	// ErrChecksumMismatch indicates part or assembled segment SHA-256 mismatch.
	ErrChecksumMismatch = errors.New("checksum mismatch")
)

// Options configures the resumable segment upload manager.
type Options struct {
	DB           *sql.DB
	UploadsDir   string
	SegmentsDir  string
	MaxPartBytes int64
	SessionTTL   time.Duration
	Now          func() time.Time
	// OnCommitted is called after a segment is atomically persisted to SegmentsDir
	// and committed in SQLite. It can relay synchronously or enqueue asynchronously.
	OnCommitted func(ctx context.Context, seg store.SegmentRow) (storageState string, remoteKey string)
}

// Manager handles idempotent init, resumable part uploads, SHA-256 verification,
// atomic assembly into SegmentsDir, and companion manifest persistence.
type Manager struct {
	mu           sync.Mutex
	db           *sql.DB
	uploadsDir   string
	segmentsDir  string
	maxPartBytes int64
	sessionTTL   time.Duration
	now          func() time.Time
	onCommitted  func(context.Context, store.SegmentRow) (string, string)
}

// NewManager constructs a Manager and ensures staging directories exist.
func NewManager(opts Options) (*Manager, error) {
	if opts.DB == nil {
		return nil, errors.New("upload manager requires SQLite DB")
	}
	if opts.UploadsDir == "" || opts.SegmentsDir == "" {
		return nil, errors.New("upload manager requires uploadsDir and segmentsDir")
	}
	if err := os.MkdirAll(opts.UploadsDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(opts.SegmentsDir, 0o700); err != nil {
		return nil, err
	}
	maxPart := opts.MaxPartBytes
	if maxPart <= 0 {
		maxPart = 64 << 20
	}
	ttl := opts.SessionTTL
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Manager{
		db:           opts.DB,
		uploadsDir:   opts.UploadsDir,
		segmentsDir:  opts.SegmentsDir,
		maxPartBytes: maxPart,
		sessionTTL:   ttl,
		now:          nowFn,
		onCommitted:  opts.OnCommitted,
	}, nil
}

// Init creates or resumes a chunked upload session. If the segment was already
// committed with the same SHA-256, already_saved=true is returned idempotently.
func (m *Manager) Init(ctx context.Context, req contracts.SegmentUploadInitRequest) (contracts.SegmentUploadInitResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	segID := sanitizeID(req.Manifest.SegmentID)
	if segID == "" {
		return contracts.SegmentUploadInitResponse{}, fmt.Errorf("%w: manifest.segment_id is required", ErrBadRequest)
	}
	devID := strings.TrimSpace(req.Manifest.DeviceID)
	if devID == "" {
		return contracts.SegmentUploadInitResponse{}, fmt.Errorf("%w: manifest.device_id is required", ErrBadRequest)
	}
	if req.TotalParts <= 0 || req.TotalParts > 10000 {
		return contracts.SegmentUploadInitResponse{}, fmt.Errorf("%w: total_parts must be in [1, 10000]", ErrBadRequest)
	}
	if req.ChunkSize <= 0 || req.ChunkSize > m.maxPartBytes {
		return contracts.SegmentUploadInitResponse{}, fmt.Errorf("%w: chunk_size must be in [1, %d]", ErrBadRequest, m.maxPartBytes)
	}
	req.Manifest.SegmentID = segID
	req.Manifest.DeviceID = devID
	if req.Manifest.SchemaVersion == 0 {
		req.Manifest.SchemaVersion = 1
	}
	if req.Manifest.EncryptionMode == "" {
		req.Manifest.EncryptionMode = "e2ee"
	}

	now := m.now()
	nowMs := now.UnixMilli()

	// Idempotency check: if already committed (and not deleted) with matching cipher hash.
	existing, err := store.GetSegment(ctx, m.db, segID)
	if err != nil {
		return contracts.SegmentUploadInitResponse{}, err
	}
	if existing != nil && existing.StorageState != "deleted" {
		if req.Manifest.SHA256Cipher == "" || strings.EqualFold(existing.SHA256Cipher, req.Manifest.SHA256Cipher) {
			return contracts.SegmentUploadInitResponse{
				UploadID:     "",
				AlreadySaved: true,
				StorageState: existing.StorageState,
				RemoteKey:    existing.RemoteKey,
				ExpiresAt:    now.UTC().Format(time.RFC3339),
			}, nil
		}
	}

	// Ensure device record exists.
	if err := store.EnsureDevice(ctx, m.db, devID, now); err != nil {
		return contracts.SegmentUploadInitResponse{}, err
	}

	// Resume open session if parameters match.
	open, err := store.FindOpenUploadSession(ctx, m.db, segID, nowMs)
	if err != nil {
		return contracts.SegmentUploadInitResponse{}, err
	}
	if open != nil && open.TotalParts == req.TotalParts && open.ChunkSize == req.ChunkSize &&
		(req.Manifest.SHA256Cipher == "" || strings.EqualFold(open.Manifest.SHA256Cipher, req.Manifest.SHA256Cipher)) {
		parts, err := store.ListUploadParts(ctx, m.db, open.UploadID)
		if err != nil {
			return contracts.SegmentUploadInitResponse{}, err
		}
		received := make([]int, 0, len(parts))
		for _, p := range parts {
			partPath := m.partPath(open.UploadID, p.PartIndex)
			if _, statErr := os.Stat(partPath); statErr == nil {
				received = append(received, p.PartIndex)
			}
		}
		return contracts.SegmentUploadInitResponse{
			UploadID:  open.UploadID,
			Received:  received,
			ExpiresAt: time.UnixMilli(open.ExpiresAtMs).UTC().Format(time.RFC3339),
		}, nil
	}

	uploadID := newUploadID()
	exp := now.Add(m.sessionTTL)
	sess := store.UploadSessionRow{
		UploadID:    uploadID,
		SegmentID:   segID,
		DeviceID:    devID,
		Manifest:    req.Manifest,
		ChunkSize:   req.ChunkSize,
		TotalParts:  req.TotalParts,
		Status:      "open",
		ExpiresAtMs: exp.UnixMilli(),
		CreatedAtMs: nowMs,
		UpdatedAtMs: nowMs,
	}
	if err := os.MkdirAll(filepath.Join(m.uploadsDir, uploadID), 0o700); err != nil {
		return contracts.SegmentUploadInitResponse{}, err
	}
	if err := store.CreateUploadSession(ctx, m.db, sess); err != nil {
		_ = os.RemoveAll(filepath.Join(m.uploadsDir, uploadID))
		return contracts.SegmentUploadInitResponse{}, err
	}

	var warnings []string
	if req.Manifest.EncryptionMode == "e2ee" && req.Manifest.KeyID == "" {
		warnings = append(warnings, "manifest.key_id is empty for e2ee segment")
	}

	return contracts.SegmentUploadInitResponse{
		UploadID:  uploadID,
		Received:  []int{},
		ExpiresAt: exp.UTC().Format(time.RFC3339),
		Warnings:  warnings,
	}, nil
}

// PutPart receives one 0-indexed ciphertext part, streams it to disk while
// verifying optional X-Part-SHA256, and records it for resume.
func (m *Manager) PutPart(ctx context.Context, uploadID string, partIdx int, body io.Reader, expectedSHA256 string) (contracts.SegmentPartResponse, error) {
	sess, err := store.GetUploadSession(ctx, m.db, uploadID)
	if err != nil {
		return contracts.SegmentPartResponse{}, err
	}
	if sess == nil {
		return contracts.SegmentPartResponse{}, ErrNotFound
	}
	nowMs := m.now().UnixMilli()
	if sess.Status == "expired" || (sess.Status == "open" && sess.ExpiresAtMs <= nowMs) {
		return contracts.SegmentPartResponse{}, ErrExpired
	}
	if sess.Status != "open" {
		return contracts.SegmentPartResponse{}, fmt.Errorf("%w: session status is %s", ErrBadRequest, sess.Status)
	}
	if partIdx < 0 || partIdx >= sess.TotalParts {
		return contracts.SegmentPartResponse{}, fmt.Errorf("%w: part %d out of range [0, %d)", ErrBadRequest, partIdx, sess.TotalParts)
	}

	partDir := filepath.Join(m.uploadsDir, uploadID)
	if err := os.MkdirAll(partDir, 0o700); err != nil {
		return contracts.SegmentPartResponse{}, err
	}
	tmpPath := filepath.Join(partDir, fmt.Sprintf("part-%d.tmp", partIdx))
	finalPath := m.partPath(uploadID, partIdx)

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return contracts.SegmentPartResponse{}, err
	}
	hasher := sha256.New()
	limited := io.LimitReader(body, m.maxPartBytes+1)
	written, copyErr := io.Copy(io.MultiWriter(f, hasher), limited)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		return contracts.SegmentPartResponse{}, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return contracts.SegmentPartResponse{}, closeErr
	}
	if written > m.maxPartBytes {
		_ = os.Remove(tmpPath)
		return contracts.SegmentPartResponse{}, fmt.Errorf("%w: part exceeds max size %d", ErrBadRequest, m.maxPartBytes)
	}

	gotSHA := hex.EncodeToString(hasher.Sum(nil))
	wantSHA := strings.TrimSpace(expectedSHA256)
	if wantSHA != "" && !strings.EqualFold(gotSHA, wantSHA) {
		_ = os.Remove(tmpPath)
		return contracts.SegmentPartResponse{}, fmt.Errorf("%w: part %d sha256 got %s, want %s", ErrChecksumMismatch, partIdx, gotSHA, wantSHA)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return contracts.SegmentPartResponse{}, err
	}

	etag := `"` + gotSHA[:16] + `"`
	if err := store.RecordUploadPart(ctx, m.db, store.UploadPartRow{
		UploadID:     uploadID,
		PartIndex:    partIdx,
		SizeBytes:    written,
		SHA256Hex:    gotSHA,
		ETag:         etag,
		ReceivedAtMs: nowMs,
	}); err != nil {
		return contracts.SegmentPartResponse{}, err
	}

	return contracts.SegmentPartResponse{
		UploadID: uploadID,
		Part:     partIdx,
		Size:     written,
		SHA256:   gotSHA,
		ETag:     etag,
	}, nil
}

// Commit assembles all parts in order, verifies total byte length and SHA-256,
// atomically moves the ciphertext to SegmentsDir, writes a companion manifest
// (no OCR plaintext), marks the DB committed, and invokes OnCommitted if set.
func (m *Manager) Commit(ctx context.Context, uploadID string, req contracts.SegmentCommitRequest) (contracts.SegmentCommitResponse, error) {
	m.mu.Lock()
	sess, err := store.GetUploadSession(ctx, m.db, uploadID)
	if err != nil {
		m.mu.Unlock()
		return contracts.SegmentCommitResponse{}, err
	}
	if sess == nil {
		m.mu.Unlock()
		return contracts.SegmentCommitResponse{}, ErrNotFound
	}
	if sess.Status == "committed" {
		m.mu.Unlock()
		seg, _ := store.GetSegment(ctx, m.db, sess.SegmentID)
		if seg != nil {
			return contracts.SegmentCommitResponse{
				SegmentID:    seg.SegmentID,
				StorageState: seg.StorageState,
				RemoteKey:    seg.RemoteKey,
				CipherBytes:  seg.CipherBytes,
				SHA256Cipher: seg.SHA256Cipher,
			}, nil
		}
		return contracts.SegmentCommitResponse{SegmentID: sess.SegmentID, StorageState: "staged"}, nil
	}
	now := m.now()
	nowMs := now.UnixMilli()
	if sess.Status == "expired" || sess.ExpiresAtMs <= nowMs {
		m.mu.Unlock()
		return contracts.SegmentCommitResponse{}, ErrExpired
	}
	if req.TotalParts > 0 && req.TotalParts != sess.TotalParts {
		m.mu.Unlock()
		return contracts.SegmentCommitResponse{}, fmt.Errorf("%w: total_parts mismatch: got %d, want %d", ErrBadRequest, req.TotalParts, sess.TotalParts)
	}

	parts, err := store.ListUploadParts(ctx, m.db, uploadID)
	if err != nil {
		m.mu.Unlock()
		return contracts.SegmentCommitResponse{}, err
	}
	partMap := make(map[int]store.UploadPartRow, len(parts))
	for _, p := range parts {
		partMap[p.PartIndex] = p
	}
	var missing []int
	for i := 0; i < sess.TotalParts; i++ {
		if _, ok := partMap[i]; !ok {
			missing = append(missing, i)
		}
	}
	if len(missing) > 0 {
		m.mu.Unlock()
		return contracts.SegmentCommitResponse{}, fmt.Errorf("%w: missing parts %v", ErrBadRequest, missing)
	}

	dstPath := m.segmentPath(sess.Manifest)
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		m.mu.Unlock()
		return contracts.SegmentCommitResponse{}, err
	}
	tmpDst := dstPath + ".tmp." + uploadID
	outFile, err := os.OpenFile(tmpDst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		m.mu.Unlock()
		return contracts.SegmentCommitResponse{}, err
	}
	hasher := sha256.New()
	var totalBytes int64
	for i := 0; i < sess.TotalParts; i++ {
		pf, err := os.Open(m.partPath(uploadID, i))
		if err != nil {
			_ = outFile.Close()
			_ = os.Remove(tmpDst)
			m.mu.Unlock()
			return contracts.SegmentCommitResponse{}, fmt.Errorf("%w: part %d unreadable: %v", ErrBadRequest, i, err)
		}
		n, copyErr := io.Copy(io.MultiWriter(outFile, hasher), pf)
		_ = pf.Close()
		if copyErr != nil {
			_ = outFile.Close()
			_ = os.Remove(tmpDst)
			m.mu.Unlock()
			return contracts.SegmentCommitResponse{}, copyErr
		}
		totalBytes += n
	}
	if err := outFile.Sync(); err != nil {
		_ = outFile.Close()
		_ = os.Remove(tmpDst)
		m.mu.Unlock()
		return contracts.SegmentCommitResponse{}, err
	}
	if err := outFile.Close(); err != nil {
		_ = os.Remove(tmpDst)
		m.mu.Unlock()
		return contracts.SegmentCommitResponse{}, err
	}

	gotSHA := hex.EncodeToString(hasher.Sum(nil))
	wantSHA := strings.TrimSpace(req.SHA256Cipher)
	if wantSHA == "" {
		wantSHA = strings.TrimSpace(sess.Manifest.SHA256Cipher)
	}
	if wantSHA != "" && !strings.EqualFold(gotSHA, wantSHA) {
		_ = os.Remove(tmpDst)
		m.mu.Unlock()
		return contracts.SegmentCommitResponse{}, fmt.Errorf("%w: segment sha256 got %s, want %s", ErrChecksumMismatch, gotSHA, wantSHA)
	}
	if sess.Manifest.CipherBytes > 0 && totalBytes != sess.Manifest.CipherBytes {
		_ = os.Remove(tmpDst)
		m.mu.Unlock()
		return contracts.SegmentCommitResponse{}, fmt.Errorf("%w: segment size got %d, want %d", ErrChecksumMismatch, totalBytes, sess.Manifest.CipherBytes)
	}

	if err := os.Rename(tmpDst, dstPath); err != nil {
		_ = os.Remove(tmpDst)
		m.mu.Unlock()
		return contracts.SegmentCommitResponse{}, err
	}

	// Write companion manifest alongside ciphertext (no OCR plaintext).
	sess.Manifest.CipherBytes = totalBytes
	sess.Manifest.SHA256Cipher = gotSHA
	manifestBytes, _ := json.MarshalIndent(sess.Manifest, "", "  ")
	manifestBytes = append(manifestBytes, '\n')
	_ = os.WriteFile(manifestFilePath(dstPath), manifestBytes, 0o600)

	startMs := sess.Manifest.StartTime.UnixMilli()
	endMs := sess.Manifest.EndTime.UnixMilli()
	if sess.Manifest.StartTime.IsZero() {
		startMs = nowMs
	}
	if sess.Manifest.EndTime.IsZero() {
		endMs = startMs
	}

	seg := store.SegmentRow{
		SegmentID:      sess.Manifest.SegmentID,
		DeviceID:       sess.Manifest.DeviceID,
		DisplayID:      sess.Manifest.DisplayID,
		StartTSMs:      startMs,
		EndTSMs:        endMs,
		Codec:          sess.Manifest.Codec,
		FrameCount:     sess.Manifest.FrameCount,
		Width:          sess.Manifest.Width,
		Height:         sess.Manifest.Height,
		PlaintextBytes: sess.Manifest.PlaintextBytes,
		CipherBytes:    totalBytes,
		SHA256Plain:    sess.Manifest.SHA256Plain,
		SHA256Cipher:   gotSHA,
		EncryptionMode: sess.Manifest.EncryptionMode,
		KeyID:          sess.Manifest.KeyID,
		WrappedDEK:     sess.Manifest.WrappedDEK,
		StorageState:   "staged",
		LocalPath:      dstPath,
		CreatedAtMs:    nowMs,
		UpdatedAtMs:    nowMs,
	}
	if err := store.MarkUploadCommitted(ctx, m.db, uploadID, seg); err != nil {
		m.mu.Unlock()
		return contracts.SegmentCommitResponse{}, err
	}
	_ = os.RemoveAll(filepath.Join(m.uploadsDir, uploadID))
	m.mu.Unlock()

	state := "staged"
	remoteKey := ""
	if m.onCommitted != nil {
		if st, rk := m.onCommitted(ctx, seg); st != "" {
			state = st
			remoteKey = rk
		}
	}

	return contracts.SegmentCommitResponse{
		SegmentID:    seg.SegmentID,
		StorageState: state,
		RemoteKey:    remoteKey,
		CipherBytes:  totalBytes,
		SHA256Cipher: gotSHA,
	}, nil
}

func (m *Manager) partPath(uploadID string, partIdx int) string {
	return filepath.Join(m.uploadsDir, uploadID, fmt.Sprintf("part-%d", partIdx))
}

func (m *Manager) segmentPath(manifest contracts.SegmentManifest) string {
	utc := manifest.StartTime.UTC()
	if manifest.StartTime.IsZero() {
		utc = m.now().UTC()
	}
	dev := sanitizeID(manifest.DeviceID)
	if dev == "" {
		dev = "unknown-device"
	}
	seg := sanitizeID(manifest.SegmentID)
	return filepath.Join(
		m.segmentsDir,
		dev,
		fmt.Sprintf("%04d", utc.Year()),
		fmt.Sprintf("%02d", int(utc.Month())),
		fmt.Sprintf("%02d", utc.Day()),
		seg+".mp4.slg",
	)
}

func manifestFilePath(segPath string) string {
	if strings.HasSuffix(segPath, ".mp4.slg") {
		return strings.TrimSuffix(segPath, ".mp4.slg") + ".manifest.json"
	}
	return segPath + ".manifest.json"
}

func sanitizeID(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\\", "_")
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, "..", "_")
	return s
}

func newUploadID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "up_" + hex.EncodeToString(b[:])
}
