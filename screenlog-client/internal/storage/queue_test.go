package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"screenlog-client/internal/crypto"
	"screenlog-client/internal/index"
)

func seedPlainSegment(t *testing.T, ctx context.Context, dbPath, segDir, segID string, content []byte) (string, *index.SegmentRow) {
	t.Helper()
	db, err := index.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	p := filepath.Join(segDir, segID+".mp4")
	if err := os.WriteFile(p, content, 0o600); err != nil {
		t.Fatal(err)
	}
	sz, sum, err := crypto.FileSizeAndSHA256(p)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	seg := index.SegmentRow{
		SegmentID:      segID,
		DeviceID:       "dev-qtest",
		DisplayID:      1,
		StartTSMs:      now - 60000,
		EndTSMs:        now,
		Codec:          "hevc_hvc1",
		FrameCount:     10,
		Width:          1920,
		Height:         1080,
		LocalPath:      p,
		PlaintextBytes: sz,
		SHA256Plain:    sum,
		UploadState:    "local",
		CreatedAtMs:    now,
	}
	if err := index.SaveSegmentWithFrames(ctx, db, seg, nil); err != nil {
		t.Fatal(err)
	}
	return p, &seg
}

func TestUploaderEncryptsQueuesRetriesRecoversAndVerifies(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "index.db")
	segDir := filepath.Join(dir, "segments")
	stageDir := filepath.Join(dir, "staging", "upload")
	_ = os.MkdirAll(segDir, 0o700)

	master := make([]byte, crypto.KeySize)
	if _, err := rand.Read(master); err != nil {
		t.Fatal(err)
	}

	plain := bytes.Repeat([]byte("OFFLINE-QUEUE-SECRET-DATA-"), 200)
	_, seg := seedPlainSegment(t, ctx, dbPath, segDir, "seg-q-1", plain)

	db, err := index.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	fs := newFakeS3Server(t, "AKIAQ", "SECRETQ", "us-east-1", "q-bucket")
	backend, err := NewS3Backend(S3Config{
		Endpoint:        fs.server.URL,
		Region:          "us-east-1",
		Bucket:          "q-bucket",
		PathStyle:       true,
		AccessKeyID:     "AKIAQ",
		SecretAccessKey: "SECRETQ",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Fail-closed: missing master key MUST refuse to upload plaintext segment.
	noKeyUp, err := NewUploader(UploaderOptions{
		DB:         db,
		Backend:    backend,
		StagingDir: stageDir,
		BaseDelay:  10 * time.Millisecond,
		Jitter:     func(d time.Duration) time.Duration { return d },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := EnqueueSegment(ctx, db, "s3", seg.SegmentID); err != nil {
		t.Fatal(err)
	}
	if n := noKeyUp.ProcessReady(ctx); n != 0 {
		t.Fatalf("expected 0 uploaded without master key, got %d", n)
	}
	st, _ := GetQueueStats(ctx, db, "s3")
	if st.Failed != 1 {
		t.Fatalf("expected 1 failed (fail-closed), got %+v", st)
	}
	fs.mu.Lock()
	objCount := len(fs.objects)
	fs.mu.Unlock()
	if objCount != 0 {
		t.Fatalf("server must not receive plaintext when master key is missing")
	}

	// 2. Simulate auth failure (403) -> auth_paused without spin-looping.
	clock := time.Now()
	nowFn := func() time.Time { return clock }
	up, err := NewUploader(UploaderOptions{
		DB:         db,
		Backend:    backend,
		MasterKey:  master,
		StagingDir: stageDir,
		BaseDelay:  1 * time.Second,
		MaxDelay:   10 * time.Second,
		Now:        nowFn,
		Jitter:     func(d time.Duration) time.Duration { return d },
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = up.ResetForRetry(ctx, true)

	fs.mu.Lock()
	fs.failAuth = true
	fs.mu.Unlock()
	if n := up.ProcessReady(ctx); n != 0 {
		t.Fatalf("expected 0 uploaded on 403, got %d", n)
	}
	st, _ = GetQueueStats(ctx, db, "s3")
	if st.AuthPaused != 1 {
		t.Fatalf("expected auth_paused=1 on 403, got %+v", st)
	}
	fs.mu.Lock()
	fs.failAuth = false
	fs.mu.Unlock()

	// 3. Simulate transient offline outage (server closed/refused) via unreachable endpoint,
	// checking exponential backoff scheduling.
	deadBackend, _ := NewS3Backend(S3Config{
		Endpoint:        "http://127.0.0.1:1",
		Region:          "us-east-1",
		Bucket:          "q-bucket",
		PathStyle:       true,
		AccessKeyID:     "AKIAQ",
		SecretAccessKey: "SECRETQ",
		HTTPClient:      backend.client,
	})
	deadUp, _ := NewUploader(UploaderOptions{
		DB:         db,
		Backend:    deadBackend,
		MasterKey:  master,
		StagingDir: stageDir,
		BaseDelay:  2 * time.Second,
		MaxDelay:   30 * time.Second,
		Now:        nowFn,
		Jitter:     func(d time.Duration) time.Duration { return d },
	})
	_, _ = deadUp.ResetForRetry(ctx, true)
	deadUp.ProcessReady(ctx)
	items, _ := ListQueueItems(ctx, db, 5)
	if len(items) != 1 || items[0].Status != StatusPending || items[0].Attempts != 1 {
		t.Fatalf("expected pending attempt=1 after offline error, got %+v", items)
	}
	wantNext := clock.UnixMilli() + 2000
	if items[0].NextRetryMs != wantNext {
		t.Fatalf("expected exponential backoff next_retry_ms=%d, got %d", wantNext, items[0].NextRetryMs)
	}
	// Temp encrypted SLG1 file should have been saved for retry consistency.
	if items[0].CipherPath == "" {
		t.Fatal("expected temp cipher_path persisted while retrying")
	}

	// 4. Simulate crash leaving row stuck in 'uploading' state -> RecoverInFlight restores to 'pending'.
	_, _ = db.ExecContext(ctx, `UPDATE upload_queue SET status = 'uploading' WHERE segment_id = ?`, seg.SegmentID)
	recovered, err := up.RecoverInFlight(ctx)
	if err != nil || recovered != 1 {
		t.Fatalf("expected 1 recovered row, got %d (%v)", recovered, err)
	}

	// 5. Network comes back -> NotifyNetworkRecovered + ProcessReady uploads & verifies.
	if err := up.NotifyNetworkRecovered(ctx); err != nil {
		t.Fatal(err)
	}
	if n := up.ProcessReady(ctx); n != 1 {
		st, _ = GetQueueStats(ctx, db, "s3")
		t.Fatalf("expected 1 uploaded after recovery, got %d (stats=%+v)", n, st)
	}

	// Verify DB updated, temp SLG1 file cleaned up, and server payload decrypts cleanly.
	updatedSeg, _ := index.GetSegment(ctx, db, seg.SegmentID)
	if updatedSeg.UploadState != "uploaded" || updatedSeg.RemoteKey == "" {
		t.Fatalf("unexpected segment upload state: %+v", updatedSeg)
	}
	if _, err := os.Stat(items[0].CipherPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp encrypted file %s cleaned up after upload", items[0].CipherPath)
	}
	raw, err := backend.GetObject(ctx, updatedSeg.RemoteKey, updatedSeg.SHA256Cipher)
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	if bytes.Contains(raw, []byte("OFFLINE-QUEUE-SECRET-DATA")) {
		t.Fatal("uploaded payload leaked plaintext")
	}
	dek, _ := crypto.DeriveDEK(master, seg.SegmentID)
	gotPlain, err := crypto.OpenBytes(dek, seg.SegmentID, raw)
	if err != nil {
		t.Fatalf("decrypt uploaded segment: %v", err)
	}
	if !bytes.Equal(gotPlain, plain) {
		t.Fatal("decrypted uploaded payload mismatch")
	}
}

func TestUploaderDetectsSourceTamper(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "index.db")
	segDir := filepath.Join(dir, "segments")
	_ = os.MkdirAll(segDir, 0o700)

	master := make([]byte, crypto.KeySize)
	_, _ = rand.Read(master)

	p, seg := seedPlainSegment(t, ctx, dbPath, segDir, "seg-tamper-1", []byte("original-data"))
	// Corrupt source file on disk after indexing.
	_ = os.WriteFile(p, []byte("corrupted-data"), 0o600)

	db, _ := index.Open(ctx, dbPath)
	defer db.Close()
	localBackend, _ := NewLocalBackend(LocalConfig{RootDir: filepath.Join(dir, "backup")})
	up, _ := NewUploader(UploaderOptions{
		DB:         db,
		Backend:    localBackend,
		MasterKey:  master,
		StagingDir: filepath.Join(dir, "stage"),
	})
	_ = EnqueueSegment(ctx, db, "local", seg.SegmentID)
	if n := up.ProcessReady(ctx); n != 0 {
		t.Fatalf("expected corrupted segment rejected, got %d uploaded", n)
	}
	st, _ := GetQueueStats(ctx, db, "local")
	if st.Failed != 1 {
		t.Fatalf("expected failed=1 for tampered segment, got %+v", st)
	}
}

func TestBackoffProgression(t *testing.T) {
	dir := t.TempDir()
	db, err := index.Open(ctxBg(), filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	b, _ := NewLocalBackend(LocalConfig{RootDir: dir})
	u, _ := NewUploader(UploaderOptions{
		DB:        db,
		Backend:   b,
		BaseDelay: 2 * time.Second,
		MaxDelay:  5 * time.Minute,
		Jitter:    func(d time.Duration) time.Duration { return d },
	})
	want := []time.Duration{
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		32 * time.Second,
		64 * time.Second,
		128 * time.Second,
		256 * time.Second,
		300 * time.Second,
		300 * time.Second,
	}
	for i, w := range want {
		if got := u.computeBackoff(i + 1); got != w {
			t.Fatalf("attempt %d: got %s, want %s", i+1, got, w)
		}
	}
}

func ctxBg() context.Context { return context.Background() }
