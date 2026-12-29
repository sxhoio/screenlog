package recorder

import (
	"context"
	"crypto/rand"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"testing"
	"time"

	"screenlog-client/internal/capture"
	"screenlog-client/internal/codec"
	"screenlog-client/internal/config"
	"screenlog-client/internal/contracts"
	"screenlog-client/internal/crypto"
	"screenlog-client/internal/index"
)

type fakeEngine struct {
	frames []capture.CapturedFrame
	events []struct {
		afterIdx int
		reason   contracts.PauseReason
		active   bool
	}
	onPause func(reason contracts.PauseReason, active bool, ts time.Time)
}

func (f *fakeEngine) Start(ctx context.Context) (<-chan capture.CapturedFrame, <-chan contracts.PauseReason, error) {
	framesCh := make(chan capture.CapturedFrame, 4)
	pauseCh := make(chan contracts.PauseReason, 4)
	go func() {
		defer close(framesCh)
		defer close(pauseCh)
		for i, fr := range f.frames {
			for _, ev := range f.events {
				if ev.afterIdx == i && f.onPause != nil {
					f.onPause(ev.reason, ev.active, fr.CapturedAt)
					time.Sleep(15 * time.Millisecond)
				}
			}
			select {
			case <-ctx.Done():
				return
			case framesCh <- fr:
				time.Sleep(15 * time.Millisecond)
			}
		}
		time.Sleep(40 * time.Millisecond)
	}()
	return framesCh, pauseCh, nil
}

func (f *fakeEngine) Stop() error { return nil }

func solidBandFrame(w, h, band int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var c color.RGBA
			if (x/32+band)%2 == 0 {
				c = color.RGBA{R: uint8((band * 60) % 255), G: uint8((y * 2) % 255), B: 180, A: 255}
			} else {
				c = color.RGBA{R: 20, G: 30, B: uint8((band * 45) % 255), A: 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func TestRecorderPipelineDedupExcludePauseAndEncrypt(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.DataDir = dir
	cfg.SegmentSeconds = 60
	cfg.MaxSegmentFrames = 10
	cfg.FragmentSeconds = 2
	cfg.MaxDiskBytes = 100 * 1024 * 1024
	cfg.MinFreeDiskBytes = 0
	cfg.EncryptLocal = true
	cfg.Codec = "auto"

	if _, err := codec.NewSegmentEncoder(codec.Options{Codec: "auto", Quality: 60, FPS: 1.0, FragmentSeconds: 2}); err != nil {
		t.Skipf("no video encoder available: %v", err)
	}

	masterKey := make([]byte, crypto.KeySize)
	if _, err := rand.Read(masterKey); err != nil {
		t.Fatal(err)
	}

	base := time.Now().Add(-10 * time.Second)
	fA := solidBandFrame(320, 240, 1)
	fB := solidBandFrame(320, 240, 2)
	fC := solidBandFrame(320, 240, 3)

	eng := &fakeEngine{
		frames: []capture.CapturedFrame{
			{CapturedAt: base, DisplayID: 1, Image: fA, AppName: "VS Code", AppBundleID: "com.microsoft.VSCode", WindowTitle: "main.go"},
			{CapturedAt: base.Add(1 * time.Second), DisplayID: 1, Image: fA, AppName: "VS Code", AppBundleID: "com.microsoft.VSCode", WindowTitle: "main.go"}, // duplicate -> skipped
			{CapturedAt: base.Add(2 * time.Second), DisplayID: 1, Image: fB, AppName: "1Password", AppBundleID: "com.1password.1password", WindowTitle: "Vault"}, // excluded -> dropped & paused
			{CapturedAt: base.Add(3 * time.Second), DisplayID: 1, Image: fC, AppName: "VS Code", AppBundleID: "com.microsoft.VSCode", WindowTitle: "main.go"}, // resumes -> new segment
		},
	}

	var hookCount int
	rec, err := New(Options{
		Config:    cfg,
		Engine:    eng,
		MasterKey: masterKey,
		OnFrame: func(_ context.Context, fr capture.CapturedFrame, _, _ string, _ int) {
			if fr.AppName == "1Password" {
				t.Errorf("excluded app leaked to FrameHook!")
			}
			hookCount++
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	eng.onPause = rec.NotifyPause

	if err := rec.Run(context.Background()); err != nil {
		t.Fatalf("recorder.Run failed: %v", err)
	}

	snap := rec.Snapshot()
	if snap.FramesReceived != 4 {
		t.Fatalf("expected 4 received, got %+v", snap)
	}
	if snap.FramesSkipped != 1 {
		t.Fatalf("expected 1 skipped duplicate, got %+v", snap)
	}
	if snap.FramesExcluded != 1 {
		t.Fatalf("expected 1 excluded frame, got %+v", snap)
	}
	if snap.FramesRetained != 2 || hookCount != 2 {
		t.Fatalf("expected 2 retained & hooked frames, got retained=%d hook=%d", snap.FramesRetained, hookCount)
	}
	if snap.SegmentsSealed != 2 {
		t.Fatalf("expected 2 sealed segments (split across excluded_app pause), got %d", snap.SegmentsSealed)
	}

	// Verify encrypted segment decrypts cleanly and is a valid MP4.
	db, err := index.Open(context.Background(), cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	segs, err := index.ListOldestLocalSegments(context.Background(), db, 10)
	if err != nil || len(segs) != 2 {
		t.Fatalf("expected 2 indexed segments, got %d err=%v", len(segs), err)
	}
	for _, s := range segs {
		sealed, err := os.ReadFile(s.LocalPath)
		if err != nil {
			t.Fatal(err)
		}
		dek, err := crypto.DeriveDEK(masterKey, s.SegmentID)
		if err != nil {
			t.Fatal(err)
		}
		plain, err := crypto.OpenBytes(dek, s.SegmentID, sealed)
		if err != nil {
			t.Fatalf("decrypt segment %s failed: %v", s.SegmentID, err)
		}
		tmp := filepath.Join(t.TempDir(), s.SegmentID+".mp4")
		_ = os.WriteFile(tmp, plain, 0o600)
		insp, err := codec.InspectMP4(tmp)
		if err != nil || !insp.Recoverable() {
			t.Fatalf("decrypted segment %s is not valid MP4: insp=%+v err=%v", s.SegmentID, insp, err)
		}
	}

	// Verify pause_events recorded excluded_app pause & resume.
	var pauseCnt int
	_ = db.QueryRow(`SELECT COUNT(*) FROM pause_events WHERE reason = 'excluded_app'`).Scan(&pauseCnt)
	if pauseCnt < 2 {
		t.Fatalf("expected pause and resume events for excluded_app, got %d", pauseCnt)
	}
}

func TestCrashRecoveryAndInstanceLock(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.DataDir = dir
	cfg.MinFreeDiskBytes = 0
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}

	// 1. Test single-instance lock.
	lock1, err := AcquireLock(dir)
	if err != nil {
		t.Fatalf("first AcquireLock failed: %v", err)
	}
	if locked, _ := IsLocked(dir); !locked {
		t.Fatal("expected IsLocked=true")
	}
	if _, err := AcquireLock(dir); err == nil {
		t.Fatal("expected second AcquireLock to fail while held")
	}
	lock1.Release()
	if locked, _ := IsLocked(dir); locked {
		t.Fatal("expected IsLocked=false after release")
	}

	// 2. Simulate a crashed segment with a real valid fragmented MP4 in staging/.
	segID := "00000000-0000-4000-8000-00000000c0de"
	partPath := filepath.Join(cfg.StagingDir(), segID+".mp4.part")
	framesPath := filepath.Join(cfg.StagingDir(), segID+".frames.ndjson")
	journalPath := filepath.Join(cfg.StagingDir(), segID+".journal.json")

	enc, err := codec.NewSegmentEncoder(codec.Options{Codec: "auto", Quality: 60, FPS: 1.0, FragmentSeconds: 1})
	if err != nil {
		t.Skipf("no video encoder available: %v", err)
	}
	if err := enc.Open(partPath, 320, 240); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Add(-30 * time.Second)
	for i := 0; i < 3; i++ {
		if err := enc.WriteFrame(context.Background(), ts.Add(time.Duration(i)*time.Second), solidBandFrame(320, 240, i+1)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := enc.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Append 5 trailing garbage bytes to simulate mid-box crash truncation.
	f, _ := os.OpenFile(partPath, os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = f.Write([]byte{0x00, 0x00, 0x10, 0x00, 'm'})
	_ = f.Close()

	_ = appendFrameLog(framesPath, index.FrameRow{
		FrameID: "f-rec-1", SegmentID: segID, FrameIndex: 0, TSMs: ts.UnixMilli(),
		AppName: "Terminal", WindowTitle: "zsh", OCRStatus: "pending",
	})
	_ = writeJournal(journalPath, SegmentJournal{
		SegmentID: segID, DeviceID: cfg.DeviceID, DisplayID: 1, Codec: "hevc_hvc1",
		StartTSMs: ts.UnixMilli(), LastTSMs: ts.Add(2 * time.Second).UnixMilli(),
		Width: 320, Height: 240, FrameCount: 3, PartPath: partPath, FramesPath: framesPath,
	})

	// 3. Simulate a corrupted stub segment + orphan temp PNG.
	badID := "00000000-0000-4000-8000-000000000bad"
	badPart := filepath.Join(cfg.StagingDir(), badID+".mp4.part")
	badFrames := filepath.Join(cfg.StagingDir(), badID+".frames.ndjson")
	badJournal := filepath.Join(cfg.StagingDir(), badID+".journal.json")
	_ = os.WriteFile(badPart, []byte("truncated"), 0o600)
	_ = writeJournal(badJournal, SegmentJournal{
		SegmentID: badID, DeviceID: cfg.DeviceID, StartTSMs: ts.UnixMilli(), PartPath: badPart, FramesPath: badFrames,
	})
	strayPNG := filepath.Join(cfg.StagingDir(), "cap-999.png")
	_ = os.WriteFile(strayPNG, []byte("png"), 0o600)

	// 4. Restart recorder -> recovers valid partial segment, discards corrupt stub,
	//    cleans stray temp file, and immediately records a brand-new segment.
	eng := &fakeEngine{
		frames: []capture.CapturedFrame{
			{CapturedAt: time.Now(), DisplayID: 1, Image: solidBandFrame(320, 240, 9), AppName: "Finder", WindowTitle: "Docs"},
		},
	}
	rec, err := New(Options{Config: cfg, Engine: eng})
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.Run(context.Background()); err != nil {
		t.Fatalf("restart Run failed: %v", err)
	}
	snap := rec.Snapshot()
	if snap.SegmentsRecovered != 1 {
		t.Fatalf("expected 1 recovered segment, got %+v", snap)
	}
	if snap.SegmentsSealed != 1 {
		t.Fatalf("expected 1 new resumed segment, got %+v", snap)
	}
	if _, err := os.Stat(badPart); !os.IsNotExist(err) {
		t.Fatal("corrupt part file should have been removed")
	}
	if _, err := os.Stat(strayPNG); !os.IsNotExist(err) {
		t.Fatal("stray cap PNG should have been removed")
	}

	db, err := index.Open(context.Background(), cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	recSeg, err := index.GetSegment(context.Background(), db, segID)
	if err != nil || recSeg == nil {
		t.Fatalf("recovered segment missing from SQLite: seg=%v err=%v", recSeg, err)
	}
	if _, err := os.Stat(recSeg.LocalPath); err != nil {
		t.Fatalf("recovered MP4 missing at %s: %v", recSeg.LocalPath, err)
	}
}
