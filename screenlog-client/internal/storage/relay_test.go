package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"screenlog-client/internal/contracts"
	"screenlog-client/internal/crypto"
)

func TestRelayBackendResumableAndAuth(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	key := bytes.Repeat([]byte{0x42}, crypto.KeySize)
	dek, err := crypto.DeriveDEK(key, "seg-relay-1")
	if err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(dir, "seg.mp4")
	cipher := filepath.Join(dir, "seg.mp4.slg")
	_ = os.WriteFile(plain, bytes.Repeat([]byte("videoframe"), 250), 0o600)
	sealed, err := crypto.SealFile(dek, "seg-relay-1", plain, cipher)
	if err != nil {
		t.Fatal(err)
	}

	const tok = "relay-secret-tok"
	var mu sync.Mutex
	parts := map[int][]byte{}
	committed := false
	uploadedParts := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/segments/init":
			if committed {
				_ = json.NewEncoder(w).Encode(contracts.SegmentUploadInitResponse{
					AlreadySaved: true,
				})
				return
			}
			var got []int
			for idx := range parts {
				got = append(got, idx)
			}
			_ = json.NewEncoder(w).Encode(contracts.SegmentUploadInitResponse{
				UploadID: "up-1",
				Received: got,
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v1/segments/up-1/parts/"):
			idxStr := strings.TrimPrefix(r.URL.Path, "/v1/segments/up-1/parts/")
			idx, _ := strconv.Atoi(idxStr)
			b, _ := io.ReadAll(r.Body)
			sum := sha256.Sum256(b)
			if !strings.EqualFold(hex.EncodeToString(sum[:]), r.Header.Get("X-Part-SHA256")) {
				http.Error(w, "checksum mismatch", http.StatusUnprocessableEntity)
				return
			}
			parts[idx] = b
			uploadedParts++
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/segments/up-1/commit":
			committed = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"segment_id":    "seg-relay-1",
				"storage_state": "relayed",
				"remote_key":    "s3/seg-relay-1",
				"cipher_bytes":  sealed.CipherBytes,
				"sha256_cipher": sealed.SHA256Cipher,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/segments/seg-relay-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"segment_id":    "seg-relay-1",
				"storage_state": "relayed",
				"cipher_bytes":  sealed.CipherBytes,
				"sha256_cipher": sealed.SHA256Cipher,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/status":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Pre-populate part 0 to test resume skipping.
	rawCipher, _ := os.ReadFile(cipher)
	parts[0] = rawCipher[:1024]

	b, err := NewRelayBackend(RelayConfig{
		ServerURL:     srv.URL,
		Token:         tok,
		PartSizeBytes: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	manifest := contracts.SegmentManifest{
		SegmentID:      "seg-relay-1",
		DeviceID:       "dev-1",
		StartTime:      time.Now().UTC(),
		CipherBytes:    sealed.CipherBytes,
		SHA256Cipher:   sealed.SHA256Cipher,
		EncryptionMode: "e2ee",
	}

	rk, err := b.PutSegment(ctx, manifest, cipher)
	if err != nil {
		t.Fatalf("PutSegment failed: %v", err)
	}
	if rk != "s3/seg-relay-1" {
		t.Fatalf("unexpected remoteKey: %s", rk)
	}
	// Part 0 was already present on server so it must have been skipped.
	expectedNewParts := int((sealed.CipherBytes+1023)/1024) - 1
	if uploadedParts != expectedNewParts {
		t.Fatalf("expected %d new parts uploaded (skipping part 0), got %d", expectedNewParts, uploadedParts)
	}
	if err := b.VerifySegment(ctx, rk, manifest); err != nil {
		t.Fatalf("VerifySegment failed: %v", err)
	}

	// Wrong token yields ErrAuthRequired.
	bad, _ := NewRelayBackend(RelayConfig{ServerURL: srv.URL, Token: "wrong"})
	if err := bad.HealthCheck(ctx); !errors.Is(err, ErrAuthRequired) {
		t.Fatalf("expected ErrAuthRequired, got %v", err)
	}
}
