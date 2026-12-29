package retention

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"screenlog-client/internal/index"
)

func writeFakeSeg(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, size)
	for i := range buf {
		buf[i] = byte(i % 251)
	}
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPruneExpiredAndDiskCap(t *testing.T) {
	dir := t.TempDir()
	segDir := filepath.Join(dir, "segments")
	db, err := index.Open(context.Background(), filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	// seg-old: 40 days old (expired)
	pOld := filepath.Join(segDir, "2026/11/19/seg-old.mp4")
	writeFakeSeg(t, pOld, 200*1024)
	_ = index.SaveSegmentWithFrames(context.Background(), db, index.SegmentRow{
		SegmentID: "seg-old", DeviceID: "d1", StartTSMs: now.Add(-40 * 24 * time.Hour).UnixMilli(),
		EndTSMs: now.Add(-40*24*time.Hour + 5*time.Minute).UnixMilli(), Codec: "hevc_hvc1",
		FrameCount: 1, LocalPath: pOld, PlaintextBytes: 200 * 1024, UploadState: "uploaded",
	}, []index.FrameRow{{
		FrameID: "f-old", SegmentID: "seg-old", FrameIndex: 0, TSMs: now.Add(-40 * 24 * time.Hour).UnixMilli(),
		AppName: "Notes", WindowTitle: "Old Note", OCRText: "secret expired text",
	}})

	// seg-mid: 2 days old, pending upload (should be evicted for disk cap)
	pMid := filepath.Join(segDir, "2026/12/27/seg-mid.mp4")
	writeFakeSeg(t, pMid, 200*1024)
	_ = index.SaveSegmentWithFrames(context.Background(), db, index.SegmentRow{
		SegmentID: "seg-mid", DeviceID: "d1", StartTSMs: now.Add(-48 * time.Hour).UnixMilli(),
		EndTSMs: now.Add(-47 * time.Hour).UnixMilli(), Codec: "hevc_hvc1",
		FrameCount: 1, LocalPath: pMid, PlaintextBytes: 200 * 1024, UploadState: "pending",
	}, []index.FrameRow{{
		FrameID: "f-mid", SegmentID: "seg-mid", FrameIndex: 0, TSMs: now.Add(-48 * time.Hour).UnixMilli(),
		AppName: "Code", WindowTitle: "Mid", OCRText: "mid frame",
	}})

	// seg-new: 1 hour old (must be retained)
	pNew := filepath.Join(segDir, "2026/12/29/seg-new.mp4")
	writeFakeSeg(t, pNew, 100*1024)
	_ = index.SaveSegmentWithFrames(context.Background(), db, index.SegmentRow{
		SegmentID: "seg-new", DeviceID: "d1", StartTSMs: now.Add(-1 * time.Hour).UnixMilli(),
		EndTSMs: now.Add(-55 * time.Minute).UnixMilli(), Codec: "hevc_hvc1",
		FrameCount: 1, LocalPath: pNew, PlaintextBytes: 100 * 1024, UploadState: "local",
	}, []index.FrameRow{{
		FrameID: "f-new", SegmentID: "seg-new", FrameIndex: 0, TSMs: now.Add(-1 * time.Hour).UnixMilli(),
		AppName: "Terminal", WindowTitle: "New", OCRText: "keep me",
	}})

	// Orphan file older than grace period.
	pOrphan := filepath.Join(segDir, "2026/12/20/orphan.mp4")
	writeFakeSeg(t, pOrphan, 32*1024)
	oldTime := now.Add(-10 * time.Minute)
	_ = os.Chtimes(pOrphan, oldTime, oldTime)

	// Checkpoint WAL first so baseline measures actual data + active segments.
	_ = index.CheckpointWAL(context.Background(), db)
	totalBefore, err := DirSize(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Cap allows seg-new + SQLite overhead + headroom, but not seg-mid + seg-new
	// (after seg-old and orphan are removed).
	capBytes := totalBefore - 200*1024 - 200*1024 - 32*1024 + 64*1024
	rep, err := Prune(context.Background(), db, Policy{
		DataDir:      dir,
		SegmentsDir:  segDir,
		MaxAge:       30 * 24 * time.Hour,
		MaxDiskBytes: capBytes,
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Prune failed: %v", err)
	}
	if rep.ExpiredDeleted != 1 {
		t.Fatalf("expected 1 expired deleted, got %+v", rep)
	}
	if rep.CapDeleted != 1 || rep.UnuploadedEvicted != 1 {
		t.Fatalf("expected 1 cap-evicted unuploaded segment, got %+v", rep)
	}
	if rep.OrphansDeleted != 1 {
		t.Fatalf("expected 1 orphan deleted, got %+v", rep)
	}
	if _, err := os.Stat(pOld); !os.IsNotExist(err) {
		t.Fatal("expired file still exists")
	}
	if _, err := os.Stat(pMid); !os.IsNotExist(err) {
		t.Fatal("cap-evicted file still exists")
	}
	if _, err := os.Stat(pOrphan); !os.IsNotExist(err) {
		t.Fatal("orphan file still exists")
	}
	if _, err := os.Stat(pNew); err != nil {
		t.Fatalf("newest file should survive: %v", err)
	}

	// Verify cascade deleted FTS5 entries too.
	var ftsCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM frames_fts`).Scan(&ftsCount); err != nil {
		t.Fatal(err)
	}
	if ftsCount != 1 {
		t.Fatalf("expected 1 remaining frames_fts row, got %d", ftsCount)
	}
}

func TestPruneCheckpointsWALAndShortOrphanJSON(t *testing.T) {
	dir := t.TempDir()
	segDir := filepath.Join(dir, "segments")
	db, err := index.Open(context.Background(), filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	// Short orphan JSON file name (< len(".manifest.json")) must not panic or mis-slice.
	shortJSON := filepath.Join(segDir, "a.json")
	writeFakeSeg(t, shortJSON, 16)
	oldTime := now.Add(-10 * time.Minute)
	_ = os.Chtimes(shortJSON, oldTime, oldTime)

	// Insert 4 segments of 512 KiB each (2 MiB total); cap = 1.1 MiB.
	// Without WAL checkpointing prior to measuring DirSize, uncheckpointed WAL
	// overhead can falsely trigger eviction of all 4 segments.
	for i := 0; i < 4; i++ {
		id := filepath.Join("2026/12/29", "seg-"+string(rune('0'+i))+".mp4")
		p := filepath.Join(segDir, id)
		writeFakeSeg(t, p, 512*1024)
		segID := "seg-wal-" + string(rune('0'+i))
		_ = index.SaveSegmentWithFrames(context.Background(), db, index.SegmentRow{
			SegmentID: segID, DeviceID: "d1",
			StartTSMs: now.Add(time.Duration(i-10) * time.Minute).UnixMilli(),
			EndTSMs:   now.Add(time.Duration(i-9) * time.Minute).UnixMilli(),
			Codec:     "hevc_hvc1", FrameCount: 1, LocalPath: p,
			PlaintextBytes: 512 * 1024, UploadState: "pending",
		}, []index.FrameRow{{
			FrameID: "f-wal-" + string(rune('0'+i)), SegmentID: segID, FrameIndex: 0,
			TSMs: now.Add(time.Duration(i-10) * time.Minute).UnixMilli(),
			AppName: "App", OCRStatus: "done", OCRText: "wal-test",
		}})
	}

	rep, err := Prune(context.Background(), db, Policy{
		DataDir:      dir,
		SegmentsDir:  segDir,
		MaxAge:       30 * 24 * time.Hour,
		MaxDiskBytes: 1100 * 1024,
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Prune failed: %v", err)
	}
	if rep.OrphansDeleted != 1 {
		t.Fatalf("expected short orphan a.json removed, got %+v", rep)
	}
	if rep.CapDeleted == 4 {
		t.Fatalf("WAL overhead caused over-eviction of all 4 segments: %+v", rep)
	}
	if _, err := os.Stat(filepath.Join(segDir, "2026/12/29/seg-3.mp4")); err != nil {
		t.Fatalf("expected newest segment to survive disk cap prune: %v", err)
	}
}
