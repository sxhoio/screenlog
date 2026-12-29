package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"screenlog-client/internal/crypto"
)

type fakeGDriveServer struct {
	mu           sync.Mutex
	server       *httptest.Server
	sessions     map[string]*fakeGDSession
	files        map[string]fakeGDFile
	sessSeq      int
	fileSeq      int
	failAfterOne bool
	corruptSHA   bool
	refreshCount int
	authCalls    int
}

type fakeGDSession struct {
	meta      gdriveFileMeta
	totalSize int64
	buf       []byte
}

type fakeGDFile struct {
	meta gdriveFileMeta
	data []byte
}

func newFakeGDriveServer(t *testing.T) *fakeGDriveServer {
	t.Helper()
	fg := &fakeGDriveServer{
		sessions: make(map[string]*fakeGDSession),
		files:    make(map[string]fakeGDFile),
	}
	fg.server = httptest.NewServer(http.HandlerFunc(fg.handle))
	t.Cleanup(fg.server.Close)
	return fg
}

func (f *fakeGDriveServer) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if r.URL.Path == "/token" && r.Method == http.MethodPost {
		_ = r.ParseForm()
		if r.Form.Get("grant_type") == "refresh_token" && r.Form.Get("refresh_token") == "rt-valid" {
			f.refreshCount++
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "at-refreshed",
				"token_type":    "Bearer",
				"expires_in":    3600,
				"refresh_token": "rt-valid",
			})
			return
		}
		http.Error(w, "invalid_grant", http.StatusBadRequest)
		return
	}

	if r.Header.Get("Authorization") != "Bearer at-refreshed" && r.Header.Get("Authorization") != "Bearer at-valid" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	f.authCalls++

	switch {
	case r.URL.Path == "/drive/v3/about" && r.Method == http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"user":{"emailAddress":"mock@example.com"}}`)

	case r.URL.Path == "/upload/drive/v3/files" && r.Method == http.MethodPost && r.URL.Query().Get("uploadType") == "resumable":
		var meta gdriveFileMeta
		_ = json.NewDecoder(r.Body).Decode(&meta)
		total, _ := strconv.ParseInt(r.Header.Get("X-Upload-Content-Length"), 10, 64)
		f.sessSeq++
		sid := fmt.Sprintf("sess-%d", f.sessSeq)
		f.sessions[sid] = &fakeGDSession{meta: meta, totalSize: total}
		w.Header().Set("Location", f.server.URL+"/upload/session/"+sid)
		w.WriteHeader(http.StatusOK)

	case strings.HasPrefix(r.URL.Path, "/upload/session/") && r.Method == http.MethodPut:
		sid := strings.TrimPrefix(r.URL.Path, "/upload/session/")
		sess, ok := f.sessions[sid]
		if !ok {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		cr := r.Header.Get("Content-Range")
		if strings.HasPrefix(cr, "bytes */") {
			if len(sess.buf) > 0 {
				w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(sess.buf)-1))
			}
			w.WriteHeader(308)
			return
		}
		if f.failAfterOne && len(sess.buf) > 0 {
			f.failAfterOne = false
			http.Error(w, "transient error", http.StatusServiceUnavailable)
			return
		}
		chunk, _ := io.ReadAll(r.Body)
		sess.buf = append(sess.buf, chunk...)
		if int64(len(sess.buf)) < sess.totalSize {
			w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(sess.buf)-1))
			w.WriteHeader(308)
			return
		}
		f.fileSeq++
		fid := fmt.Sprintf("gd-file-%d", f.fileSeq)
		sum := sha256.Sum256(sess.buf)
		shaHex := hex.EncodeToString(sum[:])
		if f.corruptSHA {
			shaHex = "0000000000000000"
		}
		meta := sess.meta
		meta.ID = fid
		meta.Size = strconv.Itoa(len(sess.buf))
		meta.SHA256Checksum = shaHex
		f.files[fid] = fakeGDFile{meta: meta, data: append([]byte(nil), sess.buf...)}
		delete(f.sessions, sid)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(meta)

	case strings.HasPrefix(r.URL.Path, "/drive/v3/files/") && r.Method == http.MethodGet:
		fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
		gf, ok := f.files[fid]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(gf.meta)

	case strings.HasPrefix(r.URL.Path, "/drive/v3/files/") && r.Method == http.MethodDelete:
		fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
		delete(f.files, fid)
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "not found: "+r.URL.Path, http.StatusNotFound)
	}
}

func TestGDriveBackendPKCEAndResumableMock(t *testing.T) {
	ctx := context.Background()
	fg := newFakeGDriveServer(t)
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "gdrive-token.json")

	gd, err := NewGDriveBackend(GDriveConfig{
		ClientID:      "test-client-id.apps.googleusercontent.com",
		FolderID:      "folder-123",
		TokenFile:     tokenFile,
		ChunkSize:     256 * 1024, // Drive minimum 256 KiB chunk
		AuthURL:       fg.server.URL + "/auth",
		TokenURL:      fg.server.URL + "/token",
		APIBaseURL:    fg.server.URL + "/drive/v3",
		UploadBaseURL: fg.server.URL + "/upload/drive/v3",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify PKCE S256 auth URL generation.
	pkce, err := GeneratePKCE()
	if err != nil {
		t.Fatal(err)
	}
	authURL := gd.BuildAuthURL("http://127.0.0.1:12345/callback", pkce)
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Query().Get("code_challenge_method") != "S256" || parsed.Query().Get("code_challenge") != pkce.Challenge {
		t.Fatalf("unexpected PKCE auth URL: %s", authURL)
	}
	if parsed.Query().Get("client_id") != "test-client-id.apps.googleusercontent.com" {
		t.Fatalf("missing client_id in auth URL: %s", authURL)
	}

	// Without token, HealthCheck must return ErrAuthRequired.
	if err := gd.HealthCheck(ctx); !IsAuthError(err) {
		t.Fatalf("expected ErrAuthRequired without token, got %v", err)
	}

	// Seed an expired token with valid refresh_token to verify auto-refresh + 0600 save.
	expired := &oauth2.Token{
		AccessToken:  "at-expired",
		RefreshToken: "rt-valid",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(-1 * time.Hour),
	}
	if err := gd.SaveToken(expired); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("token file perm should be 0600, got %o", info.Mode().Perm())
	}
	if err := gd.HealthCheck(ctx); err != nil {
		t.Fatalf("HealthCheck after refresh: %v", err)
	}
	fg.mu.Lock()
	if fg.refreshCount != 1 {
		t.Fatalf("expected 1 token refresh, got %d", fg.refreshCount)
	}
	fg.mu.Unlock()

	// Create ~600 KiB payload (>2 chunks of 256 KiB) to test 308 + resume after failure.
	plain := bytes.Repeat([]byte("GDRIVE-SECRET-BYTES-0123456789AB"), 19200) // ~600 KiB
	masterKey, slgPath, manifest := makeTestSegment(t, dir, "seg-gd-1", plain)

	fg.mu.Lock()
	fg.failAfterOne = true
	fg.mu.Unlock()

	var savedSession string
	_, err = gd.PutSegmentResumable(ctx, manifest, slgPath, ResumeHooks{
		SaveSessionURI: func(uri string) error {
			savedSession = uri
			return nil
		},
	})
	if err == nil {
		t.Fatal("expected first resumable attempt to fail after chunk 1")
	}
	if savedSession == "" {
		t.Fatal("expected resumable session URI to be persisted")
	}

	// Resume from persisted session URI.
	fileID, err := gd.PutSegmentResumable(ctx, manifest, slgPath, ResumeHooks{
		SessionURI: savedSession,
		SaveSessionURI: func(uri string) error {
			savedSession = uri
			return nil
		},
	})
	if err != nil {
		t.Fatalf("resumed PutSegmentResumable: %v", err)
	}
	if savedSession != "" {
		t.Fatalf("expected session URI cleared after completion, got %q", savedSession)
	}

	if err := gd.VerifySegment(ctx, fileID, manifest); err != nil {
		t.Fatalf("VerifySegment: %v", err)
	}

	// Stored payload in mock Drive must decrypt back to original plaintext.
	fg.mu.Lock()
	gf := fg.files[fileID]
	fg.mu.Unlock()
	if bytes.Contains(gf.data, []byte("GDRIVE-SECRET-BYTES")) {
		t.Fatal("Drive payload leaked plaintext")
	}
	dek, _ := crypto.DeriveDEK(masterKey, manifest.SegmentID)
	gotPlain, err := crypto.OpenBytes(dek, manifest.SegmentID, gf.data)
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	if !bytes.Equal(gotPlain, plain) {
		t.Fatal("decrypted Drive payload mismatch")
	}

	// Verify checksum mismatch detection.
	fg.mu.Lock()
	gf.meta.SHA256Checksum = "badsha"
	fg.files[fileID] = gf
	fg.mu.Unlock()
	if err := gd.VerifySegment(ctx, fileID, manifest); !errors.Is(err, ErrIntegrityFailed) {
		t.Fatalf("expected ErrIntegrityFailed on bad sha256Checksum, got %v", err)
	}

	if err := gd.DeleteSegment(ctx, fileID); err != nil {
		t.Fatalf("DeleteSegment: %v", err)
	}
	fg.mu.Lock()
	_, exists := fg.files[fileID]
	fg.mu.Unlock()
	if exists {
		t.Fatal("expected Drive file deleted")
	}
}
