package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"screenlog-server/internal/contracts"
)

func TestStoreFTSAndTimeline(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := Open(ctx, filepath.Join(dir, "server.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	frames := []contracts.FrameRecord{
		{
			FrameID:     "f1",
			SegmentID:   "s1",
			DeviceID:    "mac-1",
			FrameIndex:  0,
			CapturedAt:  base,
			AppName:     "VS Code",
			WindowTitle: "server.go",
			OCREngine:   "vision",
			OCRText:     "实现断点续传接收与全文索引\nfunc HandleUpload() error",
		},
		{
			FrameID:     "f2",
			SegmentID:   "s1",
			DeviceID:    "mac-1",
			FrameIndex:  1,
			CapturedAt:  base.Add(45 * time.Second),
			AppName:     "VS Code",
			WindowTitle: "server.go",
			OCREngine:   "vision",
			OCRText:     "实现断点续传接收与全文索引\nfunc HandleCommit() error",
		},
		{
			FrameID:     "f3",
			SegmentID:   "s2",
			DeviceID:    "win-1",
			FrameIndex:  0,
			CapturedAt:  base.Add(5 * time.Minute),
			AppName:     "Chrome",
			WindowTitle: "Google Drive API",
			OCREngine:   "ppocrv5",
			OCRText:     "OAuth 2.0 PKCE resumable upload",
		},
	}

	n, err := UpsertFrames(ctx, db, "", frames, base)
	if err != nil || n != 3 {
		t.Fatalf("UpsertFrames: n=%d err=%v", n, err)
	}

	// Mixed CJK search.
	hits, err := SearchFrames(ctx, db, SearchOptions{Query: "断点续传"})
	if err != nil || len(hits) != 2 {
		t.Fatalf("expected 2 CJK hits, got %d (err=%v)", len(hits), err)
	}
	// Device filter + English prefix search.
	hits, err = SearchFrames(ctx, db, SearchOptions{DeviceID: "win-1", Query: "resumable"})
	if err != nil || len(hits) != 1 || hits[0].FrameID != "f3" {
		t.Fatalf("expected f3, got %+v (err=%v)", hits, err)
	}
	// Single-char CJK fallback.
	hits, err = SearchFrames(ctx, db, SearchOptions{Query: "续"})
	if err != nil || len(hits) != 2 {
		t.Fatalf("expected 2 single-char CJK hits, got %d (err=%v)", len(hits), err)
	}
	// Special FTS punctuation must not error.
	if _, err := SearchFrames(ctx, db, SearchOptions{Query: `foo:bar "unclosed (paren*`}); err != nil {
		t.Fatalf("special query failed: %v", err)
	}

	// Timeline merges f1 and f2.
	blocks, err := GetDailyTimeline(ctx, db, "mac-1", "2026-12-29", "UTC", 30)
	if err != nil || len(blocks) != 1 {
		t.Fatalf("expected 1 merged block, got %+v (err=%v)", blocks, err)
	}
	if blocks[0].FrameCount != 2 || blocks[0].DurationSec != 45 {
		t.Fatalf("unexpected block: %+v", blocks[0])
	}

	// Moment query returns closest frame.
	m, err := GetMoment(ctx, db, "mac-1", base.Add(40*time.Second), 60)
	if err != nil || m == nil || m.FrameID != "f2" {
		t.Fatalf("expected f2, got %+v (err=%v)", m, err)
	}
}

func TestStoreRetentionPrune(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	segDir := filepath.Join(dir, "segments")
	upDir := filepath.Join(dir, "staging", "uploads")
	ocrDir := filepath.Join(dir, "staging", "ocr")
	for _, d := range []string{segDir, upDir, ocrDir} {
		_ = os.MkdirAll(d, 0o700)
	}
	db, err := Open(ctx, filepath.Join(dir, "server.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	_ = EnsureDevice(ctx, db, "d1", now)

	// Old segment (40 days old) + recent segment.
	oldPath := filepath.Join(segDir, "old.mp4.slg")
	newPath := filepath.Join(segDir, "new.mp4.slg")
	_ = os.WriteFile(oldPath, make([]byte, 2048), 0o600)
	_ = os.WriteFile(newPath, make([]byte, 2048), 0o600)

	if err := CreateUploadSession(ctx, db, UploadSessionRow{
		UploadID: "up-exp", SegmentID: "sx", DeviceID: "d1",
		ChunkSize: 1024, TotalParts: 1, Status: "open",
		ExpiresAtMs: now.Add(-time.Hour).UnixMilli(), CreatedAtMs: now.UnixMilli(), UpdatedAtMs: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	expPartDir := filepath.Join(upDir, "up-exp")
	_ = os.MkdirAll(expPartDir, 0o700)
	_ = os.WriteFile(filepath.Join(expPartDir, "part-0"), make([]byte, 512), 0o600)

	ocrImg := filepath.Join(ocrDir, "job1.png")
	_ = os.WriteFile(ocrImg, make([]byte, 256), 0o600)
	if err := InsertOCRJob(ctx, db, OCRJobRow{
		JobID: "job1", FrameID: "f-ocr", DeviceID: "d1", Status: "done",
		ImagePath: ocrImg, ExpiresAtMs: now.Add(-time.Minute).UnixMilli(),
		CreatedAtMs: now.UnixMilli(), UpdatedAtMs: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	_ = MarkUploadCommitted(ctx, db, "up-old", SegmentRow{
		SegmentID: "seg-old", DeviceID: "d1", StartTSMs: now.Add(-40 * 24 * time.Hour).UnixMilli(),
		EndTSMs: now.Add(-40*24*time.Hour + time.Minute).UnixMilli(), SHA256Cipher: "aaa",
		StorageState: "staged", LocalPath: oldPath, CipherBytes: 2048,
		CreatedAtMs: now.UnixMilli(), UpdatedAtMs: now.UnixMilli(),
	})
	_ = MarkUploadCommitted(ctx, db, "up-new", SegmentRow{
		SegmentID: "seg-new", DeviceID: "d1", StartTSMs: now.Add(-time.Hour).UnixMilli(),
		EndTSMs: now.Add(-55 * time.Minute).UnixMilli(), SHA256Cipher: "bbb",
		StorageState: "staged", LocalPath: newPath, CipherBytes: 2048,
		CreatedAtMs: now.UnixMilli(), UpdatedAtMs: now.UnixMilli(),
	})
	_, _ = UpsertFrames(ctx, db, "d1", []contracts.FrameRecord{
		{FrameID: "f-old", SegmentID: "seg-old", CapturedAt: now.Add(-40 * 24 * time.Hour), AppName: "OldApp", OCRText: "过期测试内容"},
		{FrameID: "f-old-standalone", SegmentID: "", CapturedAt: now.Add(-40 * 24 * time.Hour), AppName: "OldApp", OCRText: "孤立过期索引"},
		{FrameID: "f-new", SegmentID: "seg-new", CapturedAt: now.Add(-time.Hour), AppName: "NewApp", OCRText: "最新保留内容"},
	}, now)

	rep, err := Prune(ctx, db, RetentionPolicy{
		DataDir:    dir,
		UploadsDir: upDir,
		MaxAge:     30 * 24 * time.Hour,
		Now:        now,
	})
	if err != nil {
		t.Fatalf("prune failed: %v", err)
	}
	if rep.ExpiredUploads != 1 || rep.PurgedOCRImages != 1 || rep.DeletedByAge != 1 {
		t.Fatalf("unexpected prune report: %+v", rep)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatal("expected old segment file removed")
	}
	if _, err := os.Stat(newPath); err != nil {
		t.Fatal("expected new segment file preserved")
	}
	if _, err := os.Stat(ocrImg); !os.IsNotExist(err) {
		t.Fatal("expected expired OCR image removed")
	}
	hits, _ := SearchFrames(ctx, db, SearchOptions{Query: "过期测试"})
	if len(hits) != 0 {
		t.Fatalf("expected old frame deleted from FTS, got %d", len(hits))
	}
	hits, _ = SearchFrames(ctx, db, SearchOptions{Query: "孤立过期"})
	if len(hits) != 0 {
		t.Fatalf("expected standalone expired frame deleted from FTS, got %d", len(hits))
	}
	hits, _ = SearchFrames(ctx, db, SearchOptions{Query: "最新保留"})
	if len(hits) != 1 {
		t.Fatalf("expected new frame retained in FTS, got %d", len(hits))
	}
}

func TestStoreListUploadsOCRJobsAndDeleteSegment(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := Open(ctx, filepath.Join(dir, "server.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	now := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)
	_ = EnsureDevice(ctx, db, "dev-a", now)

	// Upload session with 1 received part.
	if err := CreateUploadSession(ctx, db, UploadSessionRow{
		UploadID: "up-1", SegmentID: "seg-del", DeviceID: "dev-a",
		ChunkSize: 1024, TotalParts: 2, Status: "open",
		ExpiresAtMs: now.Add(time.Hour).UnixMilli(), CreatedAtMs: now.UnixMilli(), UpdatedAtMs: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := RecordUploadPart(ctx, db, UploadPartRow{
		UploadID: "up-1", PartIndex: 0, SizeBytes: 1024, SHA256Hex: "abc", ETag: "e0", ReceivedAtMs: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	uploads, err := ListUploadSessions(ctx, db, "dev-a", "open", 10)
	if err != nil || len(uploads) != 1 || uploads[0].ReceivedParts != 1 || uploads[0].TotalParts != 2 {
		t.Fatalf("unexpected uploads: %+v err=%v", uploads, err)
	}

	// OCR jobs listing & filtering.
	_ = InsertOCRJob(ctx, db, OCRJobRow{
		JobID: "ocr-1", FrameID: "f-1", DeviceID: "dev-a", Status: "done", Engine: "external",
		FullText: "hello world", LatencyMS: 120, CreatedAtMs: now.UnixMilli(), UpdatedAtMs: now.UnixMilli(),
	})
	_ = InsertOCRJob(ctx, db, OCRJobRow{
		JobID: "ocr-2", FrameID: "f-2", DeviceID: "dev-a", Status: "failed", Engine: "external",
		Error: "timeout", CreatedAtMs: now.Add(time.Second).UnixMilli(), UpdatedAtMs: now.Add(time.Second).UnixMilli(),
	})
	allJobs, err := ListOCRJobs(ctx, db, "dev-a", "", 10)
	if err != nil || len(allJobs) != 2 || allJobs[0].JobID != "ocr-2" {
		t.Fatalf("unexpected all ocr jobs: %+v err=%v", allJobs, err)
	}
	doneJobs, err := ListOCRJobs(ctx, db, "dev-a", "done", 10)
	if err != nil || len(doneJobs) != 1 || doneJobs[0].JobID != "ocr-1" {
		t.Fatalf("unexpected done ocr jobs: %+v err=%v", doneJobs, err)
	}

	// Commit segment + frame, then DeleteSegment.
	segPath := filepath.Join(dir, "seg-del.mp4.slg")
	_ = os.WriteFile(segPath, make([]byte, 4096), 0o600)
	if err := MarkUploadCommitted(ctx, db, "up-1", SegmentRow{
		SegmentID: "seg-del", DeviceID: "dev-a", StartTSMs: now.UnixMilli(), EndTSMs: now.Add(time.Minute).UnixMilli(),
		SHA256Cipher: "deadbeef", StorageState: "staged", LocalPath: segPath, CipherBytes: 4096,
		CreatedAtMs: now.UnixMilli(), UpdatedAtMs: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	_, _ = UpsertFrames(ctx, db, "dev-a", []contracts.FrameRecord{
		{FrameID: "f-seg-del", SegmentID: "seg-del", CapturedAt: now, AppName: "Notes", OCRText: "待删除分段文本"},
	}, now)

	freed, found, err := DeleteSegment(ctx, db, "seg-del", now)
	if err != nil || !found || freed != 4096 {
		t.Fatalf("DeleteSegment: freed=%d found=%v err=%v", freed, found, err)
	}
	if _, err := os.Stat(segPath); !os.IsNotExist(err) {
		t.Fatal("expected segment file removed on DeleteSegment")
	}
	hits, _ := SearchFrames(ctx, db, SearchOptions{Query: "待删除分段文本"})
	if len(hits) != 0 {
		t.Fatalf("expected cascaded frame deletion, got %d", len(hits))
	}
	// Second delete is idempotent (not found).
	_, foundAgain, err := DeleteSegment(ctx, db, "seg-del", now)
	if err != nil || foundAgain {
		t.Fatalf("expected second delete found=false, got found=%v err=%v", foundAgain, err)
	}
}
