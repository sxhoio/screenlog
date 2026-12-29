package storage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"screenlog-client/internal/contracts"
	"screenlog-client/internal/index"
)

func TestIndexSyncBatchRetryIdempotencyAndAsyncOCR(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := index.Open(ctx, filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	base := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	seg := index.SegmentRow{
		SegmentID: "seg-sync-1", DeviceID: "mac-1",
		StartTSMs: base.UnixMilli(), EndTSMs: base.Add(time.Minute).UnixMilli(),
		Codec: "hevc_hvc1", LocalPath: filepath.Join(dir, "s.mp4"),
	}
	frames := []index.FrameRow{
		{
			FrameID: "f1", SegmentID: "seg-sync-1", FrameIndex: 0, TSMs: base.UnixMilli(),
			AppName: "VS Code", WindowTitle: "main.go", OCRStatus: "done", OCREngine: "vision",
			OCRText: "第一帧文字同步测试",
		},
		{
			FrameID: "f2", SegmentID: "seg-sync-1", FrameIndex: 1, TSMs: base.Add(10 * time.Second).UnixMilli(),
			AppName: "VS Code", WindowTitle: "main.go", OCRStatus: "pending", // must NOT sync until OCR completes
		},
		{
			FrameID: "f3", SegmentID: "seg-sync-1", FrameIndex: 2, TSMs: base.Add(20 * time.Second).UnixMilli(),
			AppName: "Safari", WindowTitle: "Docs", OCRStatus: "done", OCREngine: "vision",
			OCRText: "第三帧独立窗口",
		},
	}
	if err := index.SaveSegmentWithFrames(ctx, db, seg, frames); err != nil {
		t.Fatal(err)
	}
	if err := index.RecordPauseEvent(ctx, db, base.Add(30*time.Second).UnixMilli(), "paused", "lock"); err != nil {
		t.Fatal(err)
	}

	const tok = "sync-tok"
	var mu sync.Mutex
	failNext := true
	seenFrames := map[string]contracts.FrameRecord{}
	seenPauses := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/index/frames" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if failNext {
			failNext = false
			http.Error(w, "temporary outage", http.StatusServiceUnavailable)
			return
		}
		var req contracts.FrameSyncRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for _, f := range req.Frames {
			seenFrames[f.FrameID] = f
		}
		seenPauses += len(req.PauseEvents)
		_ = json.NewEncoder(w).Encode(contracts.FrameSyncResponse{
			AcceptedFrames: len(req.Frames),
			AcceptedPauses: len(req.PauseEvents),
		})
	}))
	defer srv.Close()

	now := base.Add(time.Minute)
	sy, err := NewIndexSyncer(IndexSyncerOptions{
		DB:          db,
		ServerURL:   srv.URL,
		Token:       tok,
		DeviceID:    "mac-1",
		BatchFrames: 1, // test multi-batch
		BaseDelay:   10 * time.Second,
		Now:         func() time.Time { return now },
		Jitter:      func(d time.Duration) time.Duration { return d },
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. First attempt hits 503 -> enters durable backoff, nothing marked synced.
	if _, _, err := sy.SyncPending(ctx); err == nil {
		t.Fatal("expected transient 503 error")
	}
	st, _ := GetIndexSyncStatus(ctx, db, true)
	if st.Status != "backoff" || st.PendingFrames != 2 || st.PendingPauses != 1 {
		t.Fatalf("unexpected backoff status: %+v", st)
	}

	// 2. While in backoff, calling SyncPending does nothing.
	nf, np, err := sy.SyncPending(ctx)
	if err != nil || nf != 0 || np != 0 {
		t.Fatalf("expected skipped during backoff, got nf=%d np=%d err=%v", nf, np, err)
	}

	// 3. Advance clock past backoff -> syncs f1, f3 + pause (f2 still pending!).
	now = now.Add(15 * time.Second)
	nf, np, err = sy.SyncPending(ctx)
	if err != nil || nf != 2 || np != 1 {
		t.Fatalf("expected nf=2 np=1, got nf=%d np=%d err=%v", nf, np, err)
	}
	if _, ok := seenFrames["f2"]; ok {
		t.Fatal("pending frame f2 must not be synced before OCR completes")
	}

	// 4. Async OCR completes on f2 -> UpdateFrameOCR resets server_synced=0 -> synced on next pass!
	updated, err := index.UpdateFrameOCR(ctx, db, index.OCRUpdate{
		FrameID: "f2", Engine: "vision", Text: "异步 OCR 完成后补传", Status: "done",
	})
	if err != nil || !updated {
		t.Fatalf("UpdateFrameOCR failed: updated=%v err=%v", updated, err)
	}
	nf, np, err = sy.SyncPending(ctx)
	if err != nil || nf != 1 || np != 0 {
		t.Fatalf("expected async f2 synced, got nf=%d np=%d err=%v", nf, np, err)
	}
	if seenFrames["f2"].OCRText != "异步 OCR 完成后补传" {
		t.Fatalf("unexpected f2 OCRText: %+v", seenFrames["f2"])
	}

	// 5. Wrong token triggers auth_paused cleanly.
	badSy, _ := NewIndexSyncer(IndexSyncerOptions{DB: db, ServerURL: srv.URL, Token: "bad", DeviceID: "mac-1"})
	_ = index.RecordPauseEvent(ctx, db, base.Add(2*time.Minute).UnixMilli(), "resumed", "lock")
	if _, _, err := badSy.SyncPending(ctx); err == nil {
		t.Fatal("expected auth error")
	}
	st, _ = GetIndexSyncStatus(ctx, db, true)
	if st.Status != StatusAuthPaused {
		t.Fatalf("expected auth_paused, got %+v", st)
	}
}
