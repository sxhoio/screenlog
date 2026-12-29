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
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"screenlog-client/internal/contracts"
)

const defaultRelayPartSize int64 = 4 << 20 // 4 MiB chunks

// RelayConfig configures uploading encrypted SLG1 segments to a self-hosted
// screenlog-server instance. Tokens are always read from env, never stored in config.
type RelayConfig struct {
	ServerURL     string
	Token         string
	PartSizeBytes int64
	HTTPClient    *http.Client
}

// RelayBackend implements Backend, Verifier, and ResumableBackend against
// screenlog-server's /v1/segments/* API with Bearer authentication.
type RelayBackend struct {
	baseURL    string
	token      string
	partSize   int64
	httpClient *http.Client
}

// NewRelayBackend validates cfg and constructs a RelayBackend.
func NewRelayBackend(cfg RelayConfig) (*RelayBackend, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	if base == "" {
		return nil, fmt.Errorf("%w: relay storage_mode requires server_url", ErrPermanent)
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%w: invalid server_url %q", ErrPermanent, cfg.ServerURL)
	}
	partSize := cfg.PartSizeBytes
	if partSize <= 0 {
		partSize = defaultRelayPartSize
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	return &RelayBackend{
		baseURL:    base,
		token:      strings.TrimSpace(cfg.Token),
		partSize:   partSize,
		httpClient: client,
	}, nil
}

func (b *RelayBackend) Name() string { return "relay" }

func (b *RelayBackend) requireToken() error {
	if b.token == "" {
		return fmt.Errorf("%w: missing server bearer token (set SCREENLOG_SERVER_TOKEN or configured server_token_env)", ErrAuthRequired)
	}
	return nil
}

// PutSegment uploads cipherPath using resumable chunked upload.
func (b *RelayBackend) PutSegment(ctx context.Context, manifest contracts.SegmentManifest, cipherPath string) (string, error) {
	return b.PutSegmentResumable(ctx, manifest, cipherPath, ResumeHooks{})
}

// PutSegmentResumable calls POST /v1/segments/init (idempotent + resume),
// uploads only missing 0-indexed parts with X-Part-SHA256, and commits.
func (b *RelayBackend) PutSegmentResumable(ctx context.Context, manifest contracts.SegmentManifest, cipherPath string, _ ResumeHooks) (string, error) {
	if err := b.requireToken(); err != nil {
		return "", err
	}
	size, sumHex, err := VerifyCipherFile(cipherPath, manifest.CipherBytes, manifest.SHA256Cipher)
	if err != nil {
		return "", err
	}
	manifest.CipherBytes = size
	manifest.SHA256Cipher = sumHex
	if manifest.SchemaVersion == 0 {
		manifest.SchemaVersion = 1
	}
	if manifest.EncryptionMode == "" {
		manifest.EncryptionMode = "e2ee"
	}

	totalParts := int((size + b.partSize - 1) / b.partSize)
	if totalParts < 1 {
		totalParts = 1
	}

	initReq := contracts.SegmentUploadInitRequest{
		Manifest:   manifest,
		ChunkSize:  b.partSize,
		TotalParts: totalParts,
	}
	var initRes contracts.SegmentUploadInitResponse
	if err := b.doJSON(ctx, http.MethodPost, "/v1/segments/init", initReq, &initRes, "InitUpload"); err != nil {
		return "", err
	}
	if initRes.AlreadySaved {
		if initRes.RemoteKey != "" {
			return initRes.RemoteKey, nil
		}
		return manifest.SegmentID, nil
	}
	if initRes.UploadID == "" {
		return "", errors.New("relay init returned empty upload_id")
	}

	received := make(map[int]bool, len(initRes.Received))
	for _, p := range initRes.Received {
		received[p] = true
	}

	f, err := os.Open(cipherPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	buf := make([]byte, b.partSize)
	for i := 0; i < totalParts; i++ {
		if received[i] {
			continue
		}
		off := int64(i) * b.partSize
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return "", err
		}
		want := b.partSize
		if rem := size - off; rem < want {
			want = rem
		}
		if want < 0 {
			want = 0
		}
		n, rerr := io.ReadFull(f, buf[:want])
		if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
			return "", rerr
		}
		part := buf[:n]
		sum := sha256.Sum256(part)
		sumStr := hex.EncodeToString(sum[:])
		reqURL := b.baseURL + "/v1/segments/" + url.PathEscape(initRes.UploadID) + "/parts/" + strconv.Itoa(i)
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, reqURL, bytes.NewReader(part))
		if err != nil {
			return "", err
		}
		req.ContentLength = int64(len(part))
		req.Header.Set("Authorization", "Bearer "+b.token)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-Part-SHA256", sumStr)
		resp, err := b.httpClient.Do(req)
		if err != nil {
			return "", err
		}
		rb, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 {
			return "", &HTTPError{Backend: "relay", Op: fmt.Sprintf("PutPart(%d)", i), Status: resp.StatusCode, Body: string(rb)}
		}
	}

	var commitRes struct {
		SegmentID    string `json:"segment_id"`
		StorageState string `json:"storage_state"`
		RemoteKey    string `json:"remote_key"`
		CipherBytes  int64  `json:"cipher_bytes"`
		SHA256Cipher string `json:"sha256_cipher"`
	}
	commitBody := map[string]any{
		"sha256_cipher": sumHex,
		"total_parts":   totalParts,
	}
	if err := b.doJSON(ctx, http.MethodPost, "/v1/segments/"+url.PathEscape(initRes.UploadID)+"/commit", commitBody, &commitRes, "CommitUpload"); err != nil {
		return "", err
	}
	if commitRes.SHA256Cipher != "" && !strings.EqualFold(commitRes.SHA256Cipher, sumHex) {
		return "", fmt.Errorf("%w: relay commit sha256 mismatch: got %s, want %s", ErrIntegrityFailed, commitRes.SHA256Cipher, sumHex)
	}
	if commitRes.RemoteKey != "" {
		return commitRes.RemoteKey, nil
	}
	return manifest.SegmentID, nil
}

// VerifySegment queries GET /v1/segments/{segmentID} and verifies size & SHA-256.
func (b *RelayBackend) VerifySegment(ctx context.Context, _ string, manifest contracts.SegmentManifest) error {
	if err := b.requireToken(); err != nil {
		return err
	}
	var sum struct {
		SegmentID    string `json:"segment_id"`
		CipherBytes  int64  `json:"cipher_bytes"`
		SHA256Cipher string `json:"sha256_cipher"`
		StorageState string `json:"storage_state"`
	}
	if err := b.doJSON(ctx, http.MethodGet, "/v1/segments/"+url.PathEscape(manifest.SegmentID), nil, &sum, "GetSegment"); err != nil {
		return err
	}
	if sum.StorageState == "deleted" {
		return fmt.Errorf("%w: segment %s is marked deleted on server", ErrIntegrityFailed, manifest.SegmentID)
	}
	if manifest.CipherBytes > 0 && sum.CipherBytes > 0 && sum.CipherBytes != manifest.CipherBytes {
		return fmt.Errorf("%w: relay size mismatch: got %d, want %d", ErrIntegrityFailed, sum.CipherBytes, manifest.CipherBytes)
	}
	if manifest.SHA256Cipher != "" && sum.SHA256Cipher != "" && !strings.EqualFold(sum.SHA256Cipher, manifest.SHA256Cipher) {
		return fmt.Errorf("%w: relay sha256 mismatch: got %s, want %s", ErrIntegrityFailed, sum.SHA256Cipher, manifest.SHA256Cipher)
	}
	return nil
}

// DeleteSegment is intentionally a no-op because retention on screenlog-server
// is managed by the server's own retention policy.
func (b *RelayBackend) DeleteSegment(_ context.Context, _ string) error {
	return nil
}

// HealthCheck verifies Bearer auth and server status via GET /v1/status.
func (b *RelayBackend) HealthCheck(ctx context.Context) error {
	if err := b.requireToken(); err != nil {
		return err
	}
	return b.doJSON(ctx, http.MethodGet, "/v1/status", nil, nil, "HealthCheck")
}

func (b *RelayBackend) doJSON(ctx context.Context, method, path string, in any, out any, op string) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.baseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+b.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rb, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return &HTTPError{Backend: "relay", Op: op, Status: resp.StatusCode, Body: string(rb)}
	}
	if out != nil && len(rb) > 0 {
		if err := json.Unmarshal(rb, out); err != nil {
			return fmt.Errorf("parse relay %s response: %w", op, err)
		}
	}
	return nil
}
