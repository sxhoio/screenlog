package relay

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
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"screenlog-server/internal/contracts"
)

const (
	defaultGDriveAuthURL       = "https://accounts.google.com/o/oauth2/v2/auth"
	defaultGDriveTokenURL      = "https://oauth2.googleapis.com/token"
	defaultGDriveUploadBaseURL = "https://www.googleapis.com/upload/drive/v3"
	defaultGDriveScope         = "https://www.googleapis.com/auth/drive.file"
	defaultGDriveChunkSize     = 1 << 20
)

// GDriveConfig configures optional server-side Google Drive v3 ciphertext relay.
// ClientID is always supplied by the user — no credentials are bundled here.
type GDriveConfig struct {
	ClientID      string
	ClientSecret  string
	FolderID      string
	TokenFile     string
	ChunkSize     int
	AuthURL       string
	TokenURL      string
	UploadBaseURL string
	HTTPClient    *http.Client
}

// GDriveForwarder relays opaque ciphertext segments to Google Drive v3 using
// OAuth 2.0 + PKCE (S256) and uploadType=resumable.
type GDriveForwarder struct {
	cfg           GDriveConfig
	oauthCfg      *oauth2.Config
	uploadBaseURL string
	chunkSize     int
	httpClient    *http.Client

	mu    sync.Mutex
	token *oauth2.Token
}

// NewGDriveForwarder validates cfg and returns a GDriveForwarder.
func NewGDriveForwarder(cfg GDriveConfig) (*GDriveForwarder, error) {
	if strings.TrimSpace(cfg.ClientID) == "" {
		return nil, fmt.Errorf("%w: Google Drive client_id is not configured", ErrAuthRequired)
	}
	chunkSize := cfg.ChunkSize
	if chunkSize <= 0 {
		chunkSize = defaultGDriveChunkSize
	}
	const unit = 256 * 1024
	if chunkSize%unit != 0 {
		chunkSize = ((chunkSize + unit - 1) / unit) * unit
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	return &GDriveForwarder{
		cfg: cfg,
		oauthCfg: &oauth2.Config{
			ClientID:     strings.TrimSpace(cfg.ClientID),
			ClientSecret: strings.TrimSpace(cfg.ClientSecret),
			Endpoint: oauth2.Endpoint{
				AuthURL:  defaultStr(cfg.AuthURL, defaultGDriveAuthURL),
				TokenURL: defaultStr(cfg.TokenURL, defaultGDriveTokenURL),
			},
			Scopes: []string{defaultGDriveScope},
		},
		uploadBaseURL: strings.TrimRight(defaultStr(cfg.UploadBaseURL, defaultGDriveUploadBaseURL), "/"),
		chunkSize:     chunkSize,
		httpClient:    client,
	}, nil
}

func (f *GDriveForwarder) Name() string { return "gdrive" }

// AuthorizeInteractive performs Desktop OAuth 2.0 + PKCE loopback authorization.
func (f *GDriveForwarder) AuthorizeInteractive(ctx context.Context, onURL func(string)) (*oauth2.Token, error) {
	var raw [32]byte
	_, _ = rand.Read(raw[:])
	verifier := base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	var sb [16]byte
	_, _ = rand.Read(sb[:])
	state := base64.RawURLEncoding.EncodeToString(sb[:])

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer ln.Close()
	redirectURL := fmt.Sprintf("http://%s/callback", ln.Addr().String())
	exCfg := *f.oauthCfg
	exCfg.RedirectURL = redirectURL
	authURL := exCfg.AuthCodeURL(state, oauth2.AccessTypeOffline,
		oauth2.SetAuthURLParam("prompt", "consent"),
		oauth2.SetAuthURLParam("code_challenge", challenge),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
	)

	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("state") != state {
			http.Error(w, "invalid state", http.StatusBadRequest)
			errCh <- errors.New("oauth state mismatch")
			return
		}
		code := r.URL.Query().Get("code")
		if code == "" {
			http.Error(w, "missing code", http.StatusBadRequest)
			errCh <- errors.New("missing oauth code")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<!doctype html><meta charset=utf-8><h3>Google Drive authorization complete.</h3>")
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
	tokCtx := context.WithValue(ctx, oauth2.HTTPClient, f.httpClient)
	tok, err := exCfg.Exchange(tokCtx, code, oauth2.SetAuthURLParam("code_verifier", verifier))
	if err != nil {
		return nil, fmt.Errorf("%w: token exchange failed: %v", ErrAuthRequired, err)
	}
	if err := f.saveToken(tok); err != nil {
		return nil, err
	}
	return tok, nil
}

func (f *GDriveForwarder) saveToken(tok *oauth2.Token) error {
	f.mu.Lock()
	f.token = tok
	f.mu.Unlock()
	if strings.TrimSpace(f.cfg.TokenFile) == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(f.cfg.TokenFile), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(tok, "", "  ")
	if err != nil {
		return err
	}
	tmp := f.cfg.TokenFile + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.cfg.TokenFile)
}

func (f *GDriveForwarder) accessToken(ctx context.Context) (string, error) {
	f.mu.Lock()
	tok := f.token
	f.mu.Unlock()
	if tok == nil {
		if f.cfg.TokenFile == "" {
			return "", fmt.Errorf("%w: gdrive token file unset", ErrAuthRequired)
		}
		raw, err := os.ReadFile(f.cfg.TokenFile)
		if err != nil {
			return "", fmt.Errorf("%w: gdrive token file missing (%s)", ErrAuthRequired, f.cfg.TokenFile)
		}
		var loaded oauth2.Token
		if err := json.Unmarshal(raw, &loaded); err != nil {
			return "", fmt.Errorf("%w: invalid gdrive token file", ErrAuthRequired)
		}
		tok = &loaded
		f.mu.Lock()
		f.token = tok
		f.mu.Unlock()
	}
	if tok.Valid() {
		return tok.AccessToken, nil
	}
	if tok.RefreshToken == "" {
		return "", fmt.Errorf("%w: gdrive token expired without refresh token", ErrAuthRequired)
	}
	tokCtx := context.WithValue(ctx, oauth2.HTTPClient, f.httpClient)
	refreshed, err := f.oauthCfg.TokenSource(tokCtx, tok).Token()
	if err != nil {
		return "", fmt.Errorf("%w: refresh token failed: %v", ErrAuthRequired, err)
	}
	if refreshed.RefreshToken == "" {
		refreshed.RefreshToken = tok.RefreshToken
	}
	_ = f.saveToken(refreshed)
	return refreshed.AccessToken, nil
}

type gdriveMeta struct {
	ID             string            `json:"id,omitempty"`
	Name           string            `json:"name,omitempty"`
	MimeType       string            `json:"mimeType,omitempty"`
	Size           string            `json:"size,omitempty"`
	SHA256Checksum string            `json:"sha256Checksum,omitempty"`
	Parents        []string          `json:"parents,omitempty"`
	AppProperties  map[string]string `json:"appProperties,omitempty"`
}

// Forward uploads cipherPath via Google Drive v3 resumable upload.
func (f *GDriveForwarder) Forward(ctx context.Context, manifest contracts.SegmentManifest, cipherPath string) (string, error) {
	tok, err := f.accessToken(ctx)
	if err != nil {
		return "", err
	}
	size, sumHex, err := fileSizeAndSHA256(cipherPath)
	if err != nil {
		return "", err
	}
	if manifest.SHA256Cipher != "" && !strings.EqualFold(sumHex, manifest.SHA256Cipher) {
		return "", fmt.Errorf("gdrive relay local sha256 mismatch: got %s, want %s", sumHex, manifest.SHA256Cipher)
	}

	meta := gdriveMeta{
		Name:     manifest.SegmentID + ".mp4.slg",
		MimeType: "application/octet-stream",
		AppProperties: map[string]string{
			"screenlog_segment_id":    manifest.SegmentID,
			"screenlog_device_id":     manifest.DeviceID,
			"screenlog_sha256_cipher": sumHex,
		},
	}
	if dir := strings.TrimSpace(f.cfg.FolderID); dir != "" {
		meta.Parents = []string{dir}
	}
	initBody, _ := json.Marshal(meta)
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		f.uploadBaseURL+"/files?uploadType=resumable&fields=id,name,size,sha256Checksum,appProperties",
		bytes.NewReader(initBody))
	if err != nil {
		return "", err
	}
	initReq.Header.Set("Authorization", "Bearer "+tok)
	initReq.Header.Set("Content-Type", "application/json; charset=UTF-8")
	initReq.Header.Set("X-Upload-Content-Type", "application/octet-stream")
	initReq.Header.Set("X-Upload-Content-Length", strconv.FormatInt(size, 10))
	initResp, err := f.httpClient.Do(initReq)
	if err != nil {
		return "", err
	}
	rb, _ := io.ReadAll(io.LimitReader(initResp.Body, 4096))
	_ = initResp.Body.Close()
	if initResp.StatusCode >= 300 {
		return "", &HTTPError{Backend: "gdrive", Op: "InitiateResumable", Status: initResp.StatusCode, Body: string(rb)}
	}
	sessionURI := strings.TrimSpace(initResp.Header.Get("Location"))
	if sessionURI == "" {
		return "", errors.New("gdrive resumable init missing Location header")
	}

	file, err := os.Open(cipherPath)
	if err != nil {
		return "", err
	}
	defer file.Close()
	buf := make([]byte, f.chunkSize)
	var offset int64
	for offset < size {
		want := int64(f.chunkSize)
		if rem := size - offset; rem < want {
			want = rem
		}
		n, rerr := io.ReadFull(file, buf[:want])
		if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
			return "", rerr
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, bytes.NewReader(buf[:n]))
		if err != nil {
			return "", err
		}
		req.ContentLength = int64(n)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+int64(n)-1, size))
		resp, err := f.httpClient.Do(req)
		if err != nil {
			return "", err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
			var out gdriveMeta
			if err := json.Unmarshal(body, &out); err != nil || out.ID == "" {
				return "", fmt.Errorf("invalid gdrive upload response: %w", err)
			}
			if out.SHA256Checksum != "" && !strings.EqualFold(out.SHA256Checksum, sumHex) {
				return "", fmt.Errorf("gdrive sha256 mismatch: got %s, want %s", out.SHA256Checksum, sumHex)
			}
			return out.ID, nil
		}
		if resp.StatusCode == 308 {
			offset += int64(n)
			continue
		}
		return "", &HTTPError{Backend: "gdrive", Op: "UploadChunk", Status: resp.StatusCode, Body: string(body)}
	}
	return "", errors.New("gdrive upload finished without completion metadata")
}
