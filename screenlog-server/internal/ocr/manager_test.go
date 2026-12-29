package ocr

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"screenlog-server/internal/contracts"
	"screenlog-server/internal/store"
)

func TestExternalOCRManagerAndTempCleanup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Mock external PP-OCRv5 microservice.
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ext-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"engine":    "ppocrv5-mock",
			"full_text": "云端 OCR 测试通过\nHello ScreenLog",
			"blocks": []contracts.OCRBlock{
				{Text: "云端 OCR 测试通过", Confidence: 0.99, Box: [4]float32{0.1, 0.1, 0.8, 0.2}},
			},
			"latency_ms": 42,
		})
	}))
	defer mock.Close()

	mgr, err := NewManager(ManagerOptions{
		DB:                    db,
		Worker:                &ExternalHTTPWorker{Endpoint: mock.URL, AuthToken: "ext-secret"},
		StagingDir:            filepath.Join(dir, "ocr"),
		DefaultRetentionHours: 0,
		Workers:               1,
		QueueSize:             4,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	resp, err := mgr.Submit(ctx, contracts.OCRJobRequest{
		FrameID:        "f-cloud-1",
		DeviceID:       "mac-1",
		CapturedAt:     time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC),
		AppName:        "Safari",
		WindowTitle:    "Docs",
		Languages:      []string{"zh-Hans", "en-US"},
		ImageMIME:      "image/png",
		ImageBase64:    base64.StdEncoding.EncodeToString([]byte("fake-png-bytes")),
		RetentionHours: 0,
	})
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}

	var got *contracts.OCRJobResponse
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got, err = mgr.Get(ctx, resp.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "queued" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got == nil || got.Status != "done" || got.Engine != "ppocrv5-mock" {
		t.Fatalf("unexpected ocr result: %+v", got)
	}

	// Verify temporary image was deleted immediately (retention_hours=0).
	row, _ := store.GetOCRJob(ctx, db, resp.JobID)
	if row.ImagePath != "" {
		t.Fatalf("expected temp image purged, got %s", row.ImagePath)
	}

	// Verify recognized frame text was indexed for full-text search.
	hits, err := store.SearchFrames(ctx, db, store.SearchOptions{Query: "云端"})
	if err != nil || len(hits) != 1 || hits[0].FrameID != "f-cloud-1" {
		t.Fatalf("expected indexed OCR frame, got %+v (err=%v)", hits, err)
	}

	// Submit with SkipIndex=true (simulating client server_sync_index=false):
	// must return OCR text and delete temp image WITHOUT persisting into frames/frames_fts.
	skipResp, err := mgr.Submit(ctx, contracts.OCRJobRequest{
		FrameID:        "f-skip-idx",
		DeviceID:       "mac-1",
		CapturedAt:     time.Date(2026, 12, 29, 11, 5, 0, 0, time.UTC),
		AppName:        "Safari",
		WindowTitle:    "Private",
		ImageMIME:      "image/png",
		ImageBase64:    base64.StdEncoding.EncodeToString([]byte("fake-png-bytes")),
		RetentionHours: 0,
		SkipIndex:      true,
	})
	if err != nil {
		t.Fatalf("submit skip_index failed: %v", err)
	}
	var skipGot *contracts.OCRJobResponse
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		skipGot, err = mgr.Get(ctx, skipResp.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if skipGot.Status != "queued" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if skipGot == nil || skipGot.Status != "done" || skipGot.FullText == "" {
		t.Fatalf("unexpected skip_index ocr result: %+v", skipGot)
	}
	fr, _ := store.GetFrame(ctx, db, "f-skip-idx")
	if fr != nil {
		t.Fatalf("expected f-skip-idx NOT persisted in frames when skip_index=true, got %+v", fr)
	}
}
