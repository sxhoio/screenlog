package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"screenlog-server/internal/contracts"
)

func TestLocalForwarder(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "seg.mp4.slg")
	data := []byte("SLG1-opaque-ciphertext-payload")
	_ = os.WriteFile(src, data, 0o600)
	sum := sha256.Sum256(data)
	m := contracts.SegmentManifest{
		SegmentID:    "seg-local-1",
		DeviceID:     "mac-1",
		StartTime:    time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC),
		CipherBytes:  int64(len(data)),
		SHA256Cipher: hex.EncodeToString(sum[:]),
	}
	fwd, err := NewLocalForwarder(filepath.Join(dir, "archive"), DefaultPrefix)
	if err != nil {
		t.Fatal(err)
	}
	key, err := fwd.Forward(context.Background(), m, src)
	if err != nil {
		t.Fatalf("forward failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "archive", filepath.FromSlash(key)))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("relayed file mismatch: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "archive", filepath.FromSlash(ManifestObjectKey(key)))); err != nil {
		t.Fatalf("expected companion manifest written: %v", err)
	}
}

func TestS3ForwarderMock(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}
	meta := map[string]http.Header{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
			http.Error(w, "missing sigv4", http.StatusForbidden)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			objects[r.URL.Path] = b
			meta[r.URL.Path] = r.Header.Clone()
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			b, ok := objects[r.URL.Path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if h := meta[r.URL.Path].Get("X-Amz-Meta-Sha256-Cipher"); h != "" {
				w.Header().Set("X-Amz-Meta-Sha256-Cipher", h)
			}
			w.Header().Set("Content-Length", itoa(len(b)))
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	src := filepath.Join(dir, "seg.mp4.slg")
	data := []byte("SLG1-s3-relay-ciphertext")
	_ = os.WriteFile(src, data, 0o600)
	sum := sha256.Sum256(data)
	sumHex := hex.EncodeToString(sum[:])

	fwd, err := NewS3Forwarder(S3Config{
		Endpoint:        srv.URL,
		Region:          "auto",
		Bucket:          "screenlog-test",
		PathStyle:       true,
		AccessKeyID:     "AKIA_TEST",
		SecretAccessKey: "SECRET_TEST",
	})
	if err != nil {
		t.Fatal(err)
	}
	m := contracts.SegmentManifest{
		SegmentID:    "seg-s3-1",
		DeviceID:     "dev-1",
		StartTime:    time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC),
		CipherBytes:  int64(len(data)),
		SHA256Cipher: sumHex,
	}
	key, err := fwd.Forward(context.Background(), m, src)
	if err != nil {
		t.Fatalf("s3 forward failed: %v", err)
	}
	gotPath := "/screenlog-test/" + key
	if !bytes.Equal(objects[gotPath], data) {
		t.Fatalf("expected s3 object stored at %s", gotPath)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
