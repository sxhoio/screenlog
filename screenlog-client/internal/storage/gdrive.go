package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"screenlog-client/internal/contracts"
)

const (
	defaultGDriveAuthURL       = "https://accounts.google.com/o/oauth2/v2/auth"
	defaultGDriveTokenURL      = "https://oauth2.googleapis.com/token"
	defaultGDriveAPIBaseURL    = "https://www.googleapis.com/drive/v3"
	defaultGDriveUploadBaseURL = "https://www.googleapis.com/upload/drive/v3"
	defaultGDriveScope         = "https://www.googleapis.com/auth/drive.file"
	defaultGDriveChunkSize     = 1 << 20 // 1 MiB (must be multiple of 256 KiB for Drive resumable)
)

// GDriveConfig configures the Google Drive v3 backend.
// ClientID is supplied by the user — no OAuth credentials are bundled here.
type GDriveConfig struct {
	ClientID      string
	ClientSecret  string
	FolderID      string
	TokenFile     string
	ChunkSize     int
	AuthURL       string
	TokenURL      string
	APIBaseURL    string
	UploadBaseURL string
	HTTPClient    *http.Client
}

// GDriveBackend implements Google Drive v3 storage with OAuth 2.0 Desktop App
// + PKCE (S256) and uploadType=resumable uploads with integrity checks.
type GDriveBackend struct {
	cfg           GDriveConfig
	oauthCfg      *oauth2.Config
	apiBaseURL    string
	uploadBaseURL string
	chunkSize     int
	httpClient    *http.Client

	mu    sync.Mutex
	token *oauth2.Token
}

// NewGDriveBackend validates cfg and constructs a Google Drive v3 backend.
func NewGDriveBackend(cfg GDriveConfig) (*GDriveBackend, error) {
	if strings.TrimSpace(cfg.ClientID) == "" {
		return nil, fmt.Errorf("%w: Google Drive client_id is not configured (set gdrive.client_id in config.json)", ErrAuthRequired)
	}
	authURL := defaultStr(cfg.AuthURL, defaultGDriveAuthURL)
	tokenURL := defaultStr(cfg.TokenURL, defaultGDriveTokenURL)
	apiBase := strings.TrimRight(defaultStr(cfg.APIBaseURL, defaultGDriveAPIBaseURL), "/")
	uploadBase := strings.TrimRight(defaultStr(cfg.UploadBaseURL, defaultGDriveUploadBaseURL), "/")
	chunkSize := cfg.ChunkSize
	if chunkSize <= 0 {
		chunkSize = defaultGDriveChunkSize
	}
	// Google Drive resumable upload requires chunk sizes to be multiples of 256 KiB.
	const unit = 256 * 1024
	if chunkSize%unit != 0 {
		chunkSize = ((chunkSize + unit - 1) / unit) * unit
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 2 * time.Minute}
	}
	oauthCfg := &oauth2.Config{
		ClientID:     strings.TrimSpace(cfg.ClientID),
		ClientSecret: strings.TrimSpace(cfg.ClientSecret),
		Endpoint: oauth2.Endpoint{
			AuthURL:  authURL,
			TokenURL: tokenURL,
		},
		Scopes: []string{defaultGDriveScope},
	}
	return &GDriveBackend{
		cfg:           cfg,
		oauthCfg:      oauthCfg,
		apiBaseURL:    apiBase,
		uploadBaseURL: uploadBase,
		chunkSize:     chunkSize,
		httpClient:    httpClient,
	}, nil
}

func (b *GDriveBackend) Name() string { return "gdrive" }

// PKCEPair holds a generated OAuth 2.0 PKCE verifier, S256 challenge, and CSRF state.
type PKCEPair struct {
	Verifier  string
	Challenge string
	State     string
}

// GeneratePKCE generates a cryptographically random PKCE verifier/challenge and state.
func GeneratePKCE() (PKCEPair, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return PKCEPair{}, err
	}
	verifier := base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	var sb [16]byte
	if _, err := rand.Read(sb[:]); err != nil {
		return PKCEPair{}, err
	}
	state := base64.RawURLEncoding.EncodeToString(sb[:])
	return PKCEPair{Verifier: verifier, Challenge: challenge, State: state}, nil
}

// BuildAuthURL constructs the OAuth 2.0 Desktop App + PKCE authorization URL.
func (b *GDriveBackend) BuildAuthURL(redirectURL string, pkce PKCEPair) string {
	cfg := *b.oauthCfg
	cfg.RedirectURL = redirectURL
	return cfg.AuthCodeURL(
		pkce.State,
		oauth2.AccessTypeOffline,
		oauth2.SetAuthURLParam("prompt", "consent"),
		oauth2.SetAuthURLParam("code_challenge", pkce.Challenge),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
	)
}

// AuthorizeInteractive runs the OAuth 2.0 Desktop App + PKCE loopback flow,
// printing the authorization URL via onURL and persisting the received token
// to cfg.TokenFile with 0600 permissions.
func (b *GDriveBackend) AuthorizeInteractive(ctx context.Context, onURL func(authURL string)) (*oauth2.Token, error) {
	pkce, err := GeneratePKCE()
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen loopback callback: %w", err)
	}
	defer ln.Close()

	redirectURL := fmt.Sprintf("http://%s/callback", ln.Addr().String())
	authURL := b.BuildAuthURL(redirectURL, pkce)

	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		if qErr := r.URL.Query().Get("error"); qErr != "" {
			http.Error(w, "Authorization denied: "+qErr, http.StatusBadRequest)
			errCh <- fmt.Errorf("%w: oauth error: %s", ErrAuthRequired, qErr)
			return
		}
		if r.URL.Query().Get("state") != pkce.State {
			http.Error(w, "Invalid state parameter", http.StatusBadRequest)
			errCh <- fmt.Errorf("%w: oauth state mismatch", ErrAuthRequired)
			return
		}
		code := r.URL.Query().Get("code")
		if code == "" {
			http.Error(w, "Missing authorization code", http.StatusBadRequest)
			errCh <- fmt.Errorf("%w: missing oauth code", ErrAuthRequired)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<!doctype html><meta charset=utf-8><title>ScreenLog</title><h3>Google Drive 授权已完成，可关闭此页面。</h3>")
		codeCh <- code
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	if onURL != nil {
		onURL(authURL)
	}

	var code string
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case err := <-errCh:
		return nil, err
	case code = <-codeCh:
	}

	exCfg := *b.oauthCfg
	exCfg.RedirectURL = redirectURL
	tokCtx := context.WithValue(ctx, oauth2.HTTPClient, b.httpClient)
	tok, err := exCfg.Exchange(tokCtx, code, oauth2.SetAuthURLParam("code_verifier", pkce.Verifier))
	if err != nil {
		return nil, fmt.Errorf("%w: token exchange failed: %v", ErrAuthRequired, err)
	}
	if err := b.SaveToken(tok); err != nil {
		return nil, err
	}
	return tok, nil
}

// SaveToken stores tok in memory and writes it to cfg.TokenFile (0600).
func (b *GDriveBackend) SaveToken(tok *oauth2.Token) error {
	b.mu.Lock()
	b.token = tok
	b.mu.Unlock()
	if strings.TrimSpace(b.cfg.TokenFile) == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(b.cfg.TokenFile), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(tok, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := b.cfg.TokenFile + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, b.cfg.TokenFile)
}

func (b *GDriveBackend) accessToken(ctx context.Context) (string, error) {
	b.mu.Lock()
	tok := b.token
	b.mu.Unlock()

	if tok == nil {
		if strings.TrimSpace(b.cfg.TokenFile) == "" {
			return "", fmt.Errorf("%w: no Google Drive token available (run gdrive-auth)", ErrAuthRequired)
		}
		raw, err := os.ReadFile(b.cfg.TokenFile)
		if err != nil {
			return "", fmt.Errorf("%w: Google Drive token file missing (%s); run gdrive-auth", ErrAuthRequired, b.cfg.TokenFile)
		}
		var loaded oauth2.Token
		if err := json.Unmarshal(raw, &loaded); err != nil {
			return "", fmt.Errorf("%w: invalid Google Drive token file: %v", ErrAuthRequired, err)
		}
		tok = &loaded
		b.mu.Lock()
		b.token = tok
		b.mu.Unlock()
	}

	if tok.Valid() {
		return tok.AccessToken, nil
	}
	if tok.RefreshToken == "" {
		return "", fmt.Errorf("%w: Google Drive token expired without refresh_token; run gdrive-auth", ErrAuthRequired)
	}
	tokCtx := context.WithValue(ctx, oauth2.HTTPClient, b.httpClient)
	refreshed, err := b.oauthCfg.TokenSource(tokCtx, tok).Token()
	if err != nil {
		return "", fmt.Errorf("%w: refresh token failed: %v", ErrAuthRequired, err)
	}
	if refreshed.RefreshToken == "" {
		refreshed.RefreshToken = tok.RefreshToken
	}
	_ = b.SaveToken(refreshed)
	return refreshed.AccessToken, nil
}

type gdriveFileMeta struct {
	ID             string            `json:"id,omitempty"`
	Name           string            `json:"name,omitempty"`
	MimeType       string            `json:"mimeType,omitempty"`
	Size           string            `json:"size,omitempty"`
	SHA256Checksum string            `json:"sha256Checksum,omitempty"`
	MD5Checksum    string            `json:"md5Checksum,omitempty"`
	Parents        []string          `json:"parents,omitempty"`
	AppProperties  map[string]string `json:"appProperties,omitempty"`
}

// PutSegment uploads cipherPath using Google Drive v3 resumable upload.
func (b *GDriveBackend) PutSegment(ctx context.Context, manifest contracts.SegmentManifest, cipherPath string) (string, error) {
	return b.PutSegmentResumable(ctx, manifest, cipherPath, ResumeHooks{})
}

// PutSegmentResumable uploads cipherPath with resumable session URI persistence
// (308 Resume Incomplete + Range offset tracking), verifies size/SHA-256 on
// completion, and returns the Drive file ID as remoteKey.
func (b *GDriveBackend) PutSegmentResumable(ctx context.Context, manifest contracts.SegmentManifest, cipherPath string, hooks ResumeHooks) (string, error) {
	size, sumHex, err := VerifyCipherFile(cipherPath, manifest.CipherBytes, manifest.SHA256Cipher)
	if err != nil {
		return "", err
	}
	manifest.CipherBytes = size
	manifest.SHA256Cipher = sumHex

	tok, err := b.accessToken(ctx)
	if err != nil {
		return "", err
	}

	sessionURI := strings.TrimSpace(hooks.SessionURI)
	var offset int64
	if sessionURI != "" {
		queriedOff, doneMeta, qErr := b.queryResumableOffset(ctx, tok, sessionURI, size)
		if qErr == nil {
			if doneMeta != nil && doneMeta.ID != "" {
				if err := verifyGDriveMeta(*doneMeta, size, sumHex); err != nil {
					return "", err
				}
				if hooks.SaveSessionURI != nil {
					_ = hooks.SaveSessionURI("")
				}
				return doneMeta.ID, nil
			}
			offset = queriedOff
		} else if HTTPStatus(qErr) == http.StatusNotFound || HTTPStatus(qErr) == http.StatusGone {
			sessionURI = ""
			offset = 0
		} else if IsAuthError(qErr) {
			return "", qErr
		} else {
			return "", qErr
		}
	}

	if sessionURI == "" {
		fileName := manifest.SegmentID + ".mp4.slg"
		meta := gdriveFileMeta{
			Name:     fileName,
			MimeType: "application/octet-stream",
			AppProperties: map[string]string{
				"screenlog_segment_id":    manifest.SegmentID,
				"screenlog_device_id":     manifest.DeviceID,
				"screenlog_sha256_cipher": sumHex,
			},
		}
		if f := strings.TrimSpace(b.cfg.FolderID); f != "" {
			meta.Parents = []string{f}
		}
		sessionURI, err = b.initiateResumable(ctx, tok, meta, size)
		if err != nil {
			return "", err
		}
		if hooks.SaveSessionURI != nil {
			_ = hooks.SaveSessionURI(sessionURI)
		}
		offset = 0
	}

	uploadedMeta, err := b.uploadResumableChunks(ctx, tok, sessionURI, cipherPath, size, offset)
	if err != nil {
		return "", err
	}
	if err := verifyGDriveMeta(uploadedMeta, size, sumHex); err != nil {
		return "", err
	}
	if hooks.SaveSessionURI != nil {
		_ = hooks.SaveSessionURI("")
	}

	// Best-effort upload of companion metadata manifest (never contains OCR plaintext).
	manifest.StorageKey = uploadedMeta.ID
	if manifestBytes, mErr := MarshalManifest(manifest); mErr == nil {
		_ = b.uploadSmallManifest(ctx, tok, manifest.SegmentID+".manifest.json", manifestBytes, uploadedMeta.ID)
	}
	return uploadedMeta.ID, nil
}

// VerifySegment fetches Drive file metadata and checks byte size and SHA-256 checksum.
func (b *GDriveBackend) VerifySegment(ctx context.Context, remoteKey string, manifest contracts.SegmentManifest) error {
	tok, err := b.accessToken(ctx)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/files/%s?fields=id,name,size,sha256Checksum,md5Checksum,appProperties", b.apiBaseURL, url.PathEscape(remoteKey))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		return &HTTPError{Backend: "gdrive", Op: "GetFileMeta", Status: resp.StatusCode, Body: string(body)}
	}
	var meta gdriveFileMeta
	if err := json.Unmarshal(body, &meta); err != nil {
		return fmt.Errorf("parse gdrive metadata: %w", err)
	}
	return verifyGDriveMeta(meta, manifest.CipherBytes, manifest.SHA256Cipher)
}

// DeleteSegment deletes the Drive file identified by remoteKey (file ID).
func (b *GDriveBackend) DeleteSegment(ctx context.Context, remoteKey string) error {
	tok, err := b.accessToken(ctx)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/files/%s", b.apiBaseURL, url.PathEscape(remoteKey))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode >= 300 {
		return &HTTPError{Backend: "gdrive", Op: "DeleteFile", Status: resp.StatusCode, Body: string(body)}
	}
	return nil
}

// HealthCheck queries /about?fields=user,storageQuota to confirm auth and connectivity.
func (b *GDriveBackend) HealthCheck(ctx context.Context) error {
	tok, err := b.accessToken(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.apiBaseURL+"/about?fields=user,storageQuota", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		return &HTTPError{Backend: "gdrive", Op: "About", Status: resp.StatusCode, Body: string(body)}
	}
	return nil
}

func (b *GDriveBackend) initiateResumable(ctx context.Context, tok string, meta gdriveFileMeta, totalSize int64) (string, error) {
	payload, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}
	u := b.uploadBaseURL + "/files?uploadType=resumable&fields=id,name,size,sha256Checksum,md5Checksum,appProperties"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	req.Header.Set("X-Upload-Content-Type", "application/octet-stream")
	req.Header.Set("X-Upload-Content-Length", strconv.FormatInt(totalSize, 10))
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", &HTTPError{Backend: "gdrive", Op: "InitiateResumable", Status: resp.StatusCode, Body: string(body)}
	}
	loc := strings.TrimSpace(resp.Header.Get("Location"))
	if loc == "" {
		return "", errors.New("gdrive resumable init response missing Location header")
	}
	return loc, nil
}

func (b *GDriveBackend) queryResumableOffset(ctx context.Context, tok, sessionURI string, totalSize int64) (int64, *gdriveFileMeta, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Length", "0")
	req.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", totalSize))
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		var meta gdriveFileMeta
		if err := json.Unmarshal(body, &meta); err != nil {
			return 0, nil, err
		}
		return totalSize, &meta, nil
	}
	if resp.StatusCode == http.StatusPermanentRedirect || resp.StatusCode == 308 {
		return parseRangeNextOffset(resp.Header.Get("Range")), nil, nil
	}
	return 0, nil, &HTTPError{Backend: "gdrive", Op: "QueryResumable", Status: resp.StatusCode, Body: string(body)}
}

func (b *GDriveBackend) uploadResumableChunks(ctx context.Context, tok, sessionURI, filePath string, totalSize, startOffset int64) (gdriveFileMeta, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return gdriveFileMeta{}, err
	}
	defer f.Close()

	if startOffset < 0 || startOffset > totalSize {
		startOffset = 0
	}
	offset := startOffset
	buf := make([]byte, b.chunkSize)

	for offset < totalSize || (totalSize == 0 && offset == 0) {
		if err := ctx.Err(); err != nil {
			return gdriveFileMeta{}, err
		}
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return gdriveFileMeta{}, err
		}
		want := int64(b.chunkSize)
		if rem := totalSize - offset; rem < want {
			want = rem
		}
		n, rerr := io.ReadFull(f, buf[:want])
		if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
			return gdriveFileMeta{}, rerr
		}
		chunk := buf[:n]
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, bytes.NewReader(chunk))
		if err != nil {
			return gdriveFileMeta{}, err
		}
		req.ContentLength = int64(n)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/octet-stream")
		if totalSize == 0 {
			req.Header.Set("Content-Range", "bytes */0")
		} else {
			req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+int64(n)-1, totalSize))
		}
		resp, err := b.httpClient.Do(req)
		if err != nil {
			return gdriveFileMeta{}, err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
		_ = resp.Body.Close()

		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
			var meta gdriveFileMeta
			if err := json.Unmarshal(body, &meta); err != nil {
				return gdriveFileMeta{}, fmt.Errorf("parse gdrive upload response: %w", err)
			}
			return meta, nil
		}
		if resp.StatusCode == 308 {
			next := parseRangeNextOffset(resp.Header.Get("Range"))
			if next <= offset {
				offset += int64(n)
			} else {
				offset = next
			}
			continue
		}
		return gdriveFileMeta{}, &HTTPError{Backend: "gdrive", Op: "UploadChunk", Status: resp.StatusCode, Body: string(body)}
	}
	return gdriveFileMeta{}, errors.New("gdrive resumable upload ended without completion response")
}

func (b *GDriveBackend) uploadSmallManifest(ctx context.Context, tok, name string, data []byte, segmentFileID string) error {
	meta := gdriveFileMeta{
		Name:     name,
		MimeType: "application/json",
		AppProperties: map[string]string{
			"screenlog_segment_file_id": segmentFileID,
		},
	}
	if f := strings.TrimSpace(b.cfg.FolderID); f != "" {
		meta.Parents = []string{f}
	}
	sessionURI, err := b.initiateResumable(ctx, tok, meta, int64(len(data)))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(data)))
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		return &HTTPError{Backend: "gdrive", Op: "UploadManifest", Status: resp.StatusCode}
	}
	return nil
}

func verifyGDriveMeta(meta gdriveFileMeta, wantSize int64, wantSHA256 string) error {
	if meta.ID == "" {
		return fmt.Errorf("%w: gdrive response missing file id", ErrIntegrityFailed)
	}
	if meta.Size != "" && wantSize > 0 {
		gotSize, err := strconv.ParseInt(meta.Size, 10, 64)
		if err != nil || gotSize != wantSize {
			return fmt.Errorf("%w: gdrive size mismatch: got %q, want %d", ErrIntegrityFailed, meta.Size, wantSize)
		}
	}
	if meta.SHA256Checksum != "" && wantSHA256 != "" && !strings.EqualFold(meta.SHA256Checksum, wantSHA256) {
		return fmt.Errorf("%w: gdrive sha256 mismatch: got %s, want %s", ErrIntegrityFailed, meta.SHA256Checksum, wantSHA256)
	}
	if propSHA := meta.AppProperties["screenlog_sha256_cipher"]; propSHA != "" && wantSHA256 != "" && !strings.EqualFold(propSHA, wantSHA256) {
		return fmt.Errorf("%w: gdrive appProperties sha256 mismatch", ErrIntegrityFailed)
	}
	return nil
}

// parseRangeNextOffset parses "bytes=0-1048575" and returns 1048576.
func parseRangeNextOffset(rangeHeader string) int64 {
	s := strings.TrimSpace(rangeHeader)
	if s == "" {
		return 0
	}
	s = strings.TrimPrefix(s, "bytes=")
	dash := strings.LastIndexByte(s, '-')
	if dash < 0 || dash+1 >= len(s) {
		return 0
	}
	end, err := strconv.ParseInt(strings.TrimSpace(s[dash+1:]), 10, 64)
	if err != nil || end < 0 {
		return 0
	}
	return end + 1
}
