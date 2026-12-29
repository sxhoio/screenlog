package upload

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"screenlog-server/internal/contracts"
	"screenlog-server/internal/store"
)

func TestResumableUploadAndIdempotency(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mgr, err := NewManager(Options{
		DB:          db,
		UploadsDir:  filepath.Join(dir, "staging", "uploads"),
		SegmentsDir: filepath.Join(dir, "segments"),
		OnCommitted: func(_ context.Context, seg store.SegmentRow) (string, string) {
			return "relayed", "remote/" + seg.SegmentID
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	payload := append([]byte("SLG1-HEADER-"), bytes.Repeat([]byte("cipherdata"), 200)...)
	sum := sha256.Sum256(payload)
	sumHex := hex.EncodeToString(sum[:])
	part0 := payload[:1000]
	part1 := payload[1000:]
	p0Sum := sha256.Sum256(part0)
	p1Sum := sha256.Sum256(part1)

	manifest := contracts.SegmentManifest{
		SchemaVersion:  1,
		SegmentID:      "seg-resume-1",
		DeviceID:       "mac-test",
		StartTime:      time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC),
		EndTime:        time.Date(2026, 12, 29, 9, 5, 0, 0, time.UTC),
		Codec:          "hevc_hvc1",
		CipherBytes:    int64(len(payload)),
		SHA256Cipher:   sumHex,
		EncryptionMode: "e2ee",
		KeyID:          "k1",
	}

	// 1. Init session.
	init1, err := mgr.Init(ctx, contracts.SegmentUploadInitRequest{
		Manifest: manifest, ChunkSize: 1000, TotalParts: 2,
	})
	if err != nil {
		t.Fatalf("init1 failed: %v", err)
	}
	if init1.AlreadySaved || init1.UploadID == "" {
		t.Fatalf("unexpected init1: %+v", init1)
	}

	// 2. Reject bad part checksum.
	if _, err := mgr.PutPart(ctx, init1.UploadID, 0, bytes.NewReader(part0), "deadbeef"); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch, got %v", err)
	}

	// 3. Upload part 0 successfully.
	if _, err := mgr.PutPart(ctx, init1.UploadID, 0, bytes.NewReader(part0), hex.EncodeToString(p0Sum[:])); err != nil {
		t.Fatalf("put part 0 failed: %v", err)
	}

	// 4. Re-init simulates client reconnect: must return same UploadID with received=[0].
	init2, err := mgr.Init(ctx, contracts.SegmentUploadInitRequest{
		Manifest: manifest, ChunkSize: 1000, TotalParts: 2,
	})
	if err != nil {
		t.Fatalf("init2 failed: %v", err)
	}
	if init2.UploadID != init1.UploadID || len(init2.Received) != 1 || init2.Received[0] != 0 {
		t.Fatalf("expected resume with part 0, got %+v", init2)
	}

	// 5. Commit before part 1 fails cleanly.
	if _, err := mgr.Commit(ctx, init1.UploadID, contracts.SegmentCommitRequest{SHA256Cipher: sumHex, TotalParts: 2}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("expected missing-part error, got %v", err)
	}

	// 6. Upload part 1 and commit.
	if _, err := mgr.PutPart(ctx, init1.UploadID, 1, bytes.NewReader(part1), hex.EncodeToString(p1Sum[:])); err != nil {
		t.Fatalf("put part 1 failed: %v", err)
	}
	commitRes, err := mgr.Commit(ctx, init1.UploadID, contracts.SegmentCommitRequest{SHA256Cipher: sumHex, TotalParts: 2})
	if err != nil {
		t.Fatalf("commit failed: %v", err)
	}
	if commitRes.StorageState != "relayed" || commitRes.RemoteKey != "remote/seg-resume-1" {
		t.Fatalf("unexpected commit result: %+v", commitRes)
	}

	// Verify assembled file contents match byte-for-byte.
	seg, _ := store.GetSegment(ctx, db, "seg-resume-1")
	gotBytes, err := os.ReadFile(seg.LocalPath)
	if err != nil || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("assembled payload mismatch (err=%v)", err)
	}

	// 7. Re-init after commit returns already_saved=true.
	init3, err := mgr.Init(ctx, contracts.SegmentUploadInitRequest{
		Manifest: manifest, ChunkSize: 1000, TotalParts: 2,
	})
	if err != nil || !init3.AlreadySaved {
		t.Fatalf("expected already_saved=true, got %+v (err=%v)", init3, err)
	}
}
