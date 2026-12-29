package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"screenlog-server/internal/config"
	"screenlog-server/internal/contracts"
	"screenlog-server/internal/ocr"
	"screenlog-server/internal/relay"
	"screenlog-server/internal/store"
	"screenlog-server/internal/upload"
)

func setupTestServer(t *testing.T, token string) (http.Handler, func()) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.DataDir = dir
	cfg.AuthToken = token
	cfg.RelayMode = "local"
	cfg.LocalRelayDir = filepath.Join(dir, "relayed")
	cfg.OCREngine = "external"
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}

	mockOCR := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"engine":    "mock-ppocr",
			"full_text": "联调测试屏幕内容 ScreenLog",
		})
	}))

	fwd, err := relay.NewLocalForwarder(cfg.LocalRelayDir, relay.DefaultPrefix)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := relay.NewDispatcher(db, fwd)
	upMgr, err := upload.NewManager(upload.Options{
		DB:          db,
		UploadsDir:  cfg.UploadsDir(),
		SegmentsDir: cfg.SegmentsDir(),
		OnCommitted: func(c context.Context, seg store.SegmentRow) (string, string) {
			return dispatcher.ForwardOne(c, seg)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ocrMgr, err := ocr.NewManager(ocr.ManagerOptions{
		DB:         db,
		Worker:     &ocr.ExternalHTTPWorker{Endpoint: mockOCR.URL},
		StagingDir: cfg.OCRStagingDir(),
	})
	if err != nil {
		t.Fatal(err)
	}

	qs := store.NewQueryService(db, cfg.DataDir, cfg.RetentionDays, cfg.MaxDiskBytes, cfg.OCREngine, cfg.RelayMode)
	h := NewHandler(Options{
		Config:      cfg,
		AuthToken:   token,
		DB:          db,
		Query:       qs,
		Uploads:     upMgr,
		OCR:         ocrMgr,
		Relay:       dispatcher,
		EnableWebUI: true,
	})
	cleanup := func() {
		ocrMgr.Close()
		mockOCR.Close()
		_ = db.Close()
	}
	return h, cleanup
}

func TestBearerAuthRequired(t *testing.T) {
	h, cleanup := setupTestServer(t, "test-token-123")
	defer cleanup()

	// Public health endpoint.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected /healthz 200, got %d", rec.Code)
	}

	// Protected routes reject missing token.
	for _, path := range []string{"/v1/search", "/v1/status", "/v1/devices", "/v1/moment", "/v1/ocr/jobs", "/v1/uploads", "/mcp"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected %s without token -> 401, got %d", path, rec.Code)
		}
	}

	// Wrong token rejected.
	req := httptest.NewRequest(http.MethodGet, "/v1/search?q=test", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected wrong token -> 401, got %d", rec.Code)
	}

	// Valid token succeeds.
	req = httptest.NewRequest(http.MethodGet, "/v1/search?q=test", nil)
	req.Header.Set("Authorization", "Bearer test-token-123")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected valid token -> 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Empty server token returns 503.
	hEmpty := NewHandler(Options{AuthToken: ""})
	rec = httptest.NewRecorder()
	hEmpty.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected unset token -> 503, got %d", rec.Code)
	}
}

func TestEndToEndUploadSyncOCRAndMCP(t *testing.T) {
	const tok = "secret-e2e-token"
	h, cleanup := setupTestServer(t, tok)
	defer cleanup()
	srv := httptest.NewServer(h)
	defer srv.Close()

	doReq := func(method, path string, body []byte, hdr map[string]string) *http.Response {
		req, _ := http.NewRequest(method, srv.URL+path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		return resp
	}

	// 1. Upload 2-part segment & verify local relay.
	payload := append([]byte("SLG1-E2E-"), bytes.Repeat([]byte("abcd"), 256)...)
	fullSum := sha256.Sum256(payload)
	fullHex := hex.EncodeToString(fullSum[:])
	initBody, _ := json.Marshal(contracts.SegmentUploadInitRequest{
		Manifest: contracts.SegmentManifest{
			SegmentID:      "seg-api-1",
			DeviceID:       "dev-mac",
			StartTime:      time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC),
			EndTime:        time.Date(2026, 12, 29, 10, 5, 0, 0, time.UTC),
			Codec:          "hevc_hvc1",
			CipherBytes:    int64(len(payload)),
			SHA256Cipher:   fullHex,
			EncryptionMode: "e2ee",
		},
		ChunkSize:  600,
		TotalParts: 2,
	})
	resp := doReq(http.MethodPost, "/v1/segments/init", initBody, map[string]string{"Content-Type": "application/json"})
	var initRes contracts.SegmentUploadInitResponse
	_ = json.NewDecoder(resp.Body).Decode(&initRes)
	resp.Body.Close()
	if resp.StatusCode != 200 || initRes.UploadID == "" {
		t.Fatalf("init failed: %d %+v", resp.StatusCode, initRes)
	}
	parts := [][]byte{payload[:600], payload[600:]}
	for i, p := range parts {
		ps := sha256.Sum256(p)
		r := doReq(http.MethodPut, "/v1/segments/"+initRes.UploadID+"/parts/"+strconv.Itoa(i), p, map[string]string{
			"Content-Type":  "application/octet-stream",
			"X-Part-SHA256": hex.EncodeToString(ps[:]),
		})
		r.Body.Close()
		if r.StatusCode != 200 {
			t.Fatalf("part %d failed: %d", i, r.StatusCode)
		}
	}
	commitBody, _ := json.Marshal(contracts.SegmentCommitRequest{SHA256Cipher: fullHex, TotalParts: 2})
	resp = doReq(http.MethodPost, "/v1/segments/"+initRes.UploadID+"/commit", commitBody, map[string]string{"Content-Type": "application/json"})
	var commitRes contracts.SegmentCommitResponse
	_ = json.NewDecoder(resp.Body).Decode(&commitRes)
	resp.Body.Close()
	if resp.StatusCode != 200 || commitRes.StorageState != "relayed" {
		t.Fatalf("commit failed: %d %+v", resp.StatusCode, commitRes)
	}

	// 2. Submit cloud OCR job and wait for completion.
	ocrBody, _ := json.Marshal(contracts.OCRJobRequest{
		FrameID:     "f-ocr-e2e",
		DeviceID:    "dev-mac",
		CapturedAt:  time.Date(2026, 12, 29, 10, 1, 0, 0, time.UTC),
		AppName:     "Terminal",
		WindowTitle: "zsh",
		ImageMIME:   "image/png",
		ImageBase64: base64.StdEncoding.EncodeToString([]byte("png")),
	})
	resp = doReq(http.MethodPost, "/v1/ocr/jobs", ocrBody, map[string]string{"Content-Type": "application/json"})
	var job contracts.OCRJobResponse
	_ = json.NewDecoder(resp.Body).Decode(&job)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("ocr submit status: %d", resp.StatusCode)
	}
	for i := 0; i < 50 && job.Status == "queued"; i++ {
		time.Sleep(20 * time.Millisecond)
		r := doReq(http.MethodGet, "/v1/ocr/jobs/"+job.JobID, nil, nil)
		_ = json.NewDecoder(r.Body).Decode(&job)
		r.Body.Close()
	}
	if job.Status != "done" {
		t.Fatalf("expected ocr done, got %+v", job)
	}

	// 3. Call authenticated MCP endpoint using official Go MCP client SDK.
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	httpClient := &http.Client{Transport: bearerTransport{token: tok, base: http.DefaultTransport}}
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   srv.URL + "/mcp",
		HTTPClient: httpClient,
	}, nil)
	if err != nil {
		t.Fatalf("mcp connect failed: %v", err)
	}
	defer session.Close()

	tools, err := session.ListTools(context.Background(), nil)
	if err != nil || len(tools.Tools) < 4 {
		t.Fatalf("expected >=4 MCP tools, got %+v (err=%v)", tools, err)
	}
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "screenlog_search",
		Arguments: map[string]any{"query": "联调测试"},
	})
	if err != nil || res.IsError {
		t.Fatalf("mcp search failed: %+v err=%v", res, err)
	}

	// 4. Verify console management endpoints: /v1/status, /v1/moment, /v1/ocr/jobs, /v1/uploads, DELETE /v1/segments/{id}.
	resp = doReq(http.MethodGet, "/v1/status", nil, nil)
	var statusPayload map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&statusPayload)
	resp.Body.Close()
	if resp.StatusCode != 200 || statusPayload["started_at"] == nil || statusPayload["ocr_workers"] == nil {
		t.Fatalf("unexpected enriched status payload: %d %+v", resp.StatusCode, statusPayload)
	}

	resp = doReq(http.MethodGet, "/v1/moment?timestamp=2026-12-29T10:01:10Z&window_sec=60", nil, nil)
	var momentRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&momentRes)
	resp.Body.Close()
	if resp.StatusCode != 200 || momentRes["found"] != true {
		t.Fatalf("expected moment hit, got %d %+v", resp.StatusCode, momentRes)
	}

	resp = doReq(http.MethodGet, "/v1/ocr/jobs?limit=10", nil, nil)
	var ocrList struct {
		Items []contracts.OCRJobSummary `json:"items"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&ocrList)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(ocrList.Items) != 1 || ocrList.Items[0].Status != "done" {
		t.Fatalf("unexpected ocr jobs list: %d %+v", resp.StatusCode, ocrList)
	}

	resp = doReq(http.MethodGet, "/v1/uploads?limit=10", nil, nil)
	var upList struct {
		Items []contracts.UploadSessionSummary `json:"items"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&upList)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(upList.Items) != 1 || upList.Items[0].ReceivedParts != 2 {
		t.Fatalf("unexpected uploads list: %d %+v", resp.StatusCode, upList)
	}

	resp = doReq(http.MethodDelete, "/v1/segments/seg-api-1", nil, nil)
	var delRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&delRes)
	resp.Body.Close()
	if resp.StatusCode != 200 || delRes["deleted"] != true {
		t.Fatalf("expected segment delete 200, got %d %+v", resp.StatusCode, delRes)
	}

	// 5. Web UI shell serves no-store HTML referencing content-hashed immutable assets,
	// while legacy /app.css and /app.js paths remain reachable without caching.
	uiResp, err := http.Get(srv.URL + "/")
	if err != nil || uiResp.StatusCode != 200 {
		t.Fatalf("expected / 200, got %v err=%v", uiResp, err)
	}
	htmlBytes, _ := io.ReadAll(uiResp.Body)
	uiResp.Body.Close()
	if got := uiResp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("expected / Cache-Control no-store, got %q", got)
	}
	htmlBody := string(htmlBytes)
	if strings.Contains(htmlBody, `href="/app.css"`) || strings.Contains(htmlBody, `src="/app.js"`) {
		t.Fatalf("expected / HTML to rewrite static asset URLs with content hash")
	}
	for _, pat := range []*regexp.Regexp{
		regexp.MustCompile(`href="(/assets/app\.[0-9a-f]{12}\.css)"`),
		regexp.MustCompile(`src="(/assets/app\.[0-9a-f]{12}\.js)"`),
	} {
		m := pat.FindStringSubmatch(htmlBody)
		if len(m) != 2 {
			t.Fatalf("expected hashed asset match for %s", pat)
		}
		assetResp, err := http.Get(srv.URL + m[1])
		if err != nil || assetResp.StatusCode != 200 {
			t.Fatalf("expected %s 200, got %v err=%v", m[1], assetResp, err)
		}
		assetResp.Body.Close()
		if got := assetResp.Header.Get("Cache-Control"); !strings.Contains(got, "immutable") {
			t.Fatalf("expected %s immutable cache header, got %q", m[1], got)
		}
	}
	for _, asset := range []string{"/app.css", "/app.js"} {
		legacyResp, err := http.Get(srv.URL + asset)
		if err != nil || legacyResp.StatusCode != 200 {
			t.Fatalf("expected %s 200, got %v err=%v", asset, legacyResp, err)
		}
		legacyResp.Body.Close()
		if got := legacyResp.Header.Get("Cache-Control"); got != "no-store" {
			t.Fatalf("expected %s Cache-Control no-store, got %q", asset, got)
		}
	}
}

type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (b bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(clone)
}
