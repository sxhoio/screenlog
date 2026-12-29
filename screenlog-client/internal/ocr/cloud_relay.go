package ocr

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"strings"
	"time"

	"screenlog-client/internal/contracts"
)

// CloudRelayConfig configures the optional self-hosted server OCR backend.
// Video segments remain client-side encrypted; only single uncompressed frames
// are submitted to the user's own server when ocr_mode == "cloud_relay".
type CloudRelayConfig struct {
	ServerURL      string
	Token          string
	DeviceID       string
	HTTPClient     *http.Client
	PollInterval   time.Duration
	MaxPollTime    time.Duration
	RetentionHours int  // default 0 (server deletes temporary image after OCR)
	SyncIndex      bool // when false, server MUST NOT persist OCR text into frames/frames_fts
}

// CloudRelayEngine implements Engine against screenlog-server's /v1/ocr/jobs API.
type CloudRelayEngine struct {
	cfg        CloudRelayConfig
	baseURL    string
	httpClient *http.Client
}

// NewCloudRelayEngine validates configuration and returns a CloudRelayEngine.
func NewCloudRelayEngine(cfg CloudRelayConfig) (*CloudRelayEngine, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	if base == "" {
		return nil, errors.New("cloud_relay requires server_url")
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("cloud_relay requires bearer token (set SCREENLOG_SERVER_TOKEN or configured env var)")
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 250 * time.Millisecond
	}
	if cfg.MaxPollTime <= 0 {
		cfg.MaxPollTime = 30 * time.Second
	}
	return &CloudRelayEngine{
		cfg:        cfg,
		baseURL:    base,
		httpClient: client,
	}, nil
}

// Name returns the engine identifier.
func (c *CloudRelayEngine) Name() string {
	return "cloud_relay"
}

// Recognize encodes img as PNG, submits POST /v1/ocr/jobs, and polls GET
// /v1/ocr/jobs/{jobID} if the server returns status="queued".
func (c *CloudRelayEngine) Recognize(ctx context.Context, img image.Image, languages []string) (Result, error) {
	return c.RecognizeFrame(ctx, "", time.Now(), "", "", img, languages)
}

// RecognizeFrame submits a frame with full metadata to the self-hosted OCR server.
func (c *CloudRelayEngine) RecognizeFrame(ctx context.Context, frameID string, capturedAt time.Time, appName, windowTitle string, img image.Image, languages []string) (Result, error) {
	if img == nil {
		return Result{Engine: c.Name()}, errors.New("nil image")
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, img); err != nil {
		return Result{}, fmt.Errorf("encode frame png: %w", err)
	}
	reqBody := contracts.OCRJobRequest{
		FrameID:        frameID,
		DeviceID:       c.cfg.DeviceID,
		CapturedAt:     capturedAt,
		AppName:        appName,
		WindowTitle:    windowTitle,
		Languages:      languages,
		ImageMIME:      "image/png",
		ImageBase64:    base64.StdEncoding.EncodeToString(buf.Bytes()),
		RetentionHours: c.cfg.RetentionHours,
		SkipIndex:      !c.cfg.SyncIndex,
	}
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return Result{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/ocr/jobs", bytes.NewReader(raw))
	if err != nil {
		return Result{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.cfg.Token)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return Result{}, fmt.Errorf("submit cloud ocr job: %w", err)
	}
	jobResp, err := decodeOCRJobResponse(resp)
	if err != nil {
		return Result{}, err
	}

	if jobResp.Status == "queued" && jobResp.JobID != "" {
		deadline := time.Now().Add(c.cfg.MaxPollTime)
		for jobResp.Status == "queued" {
			if time.Now().After(deadline) {
				return Result{}, fmt.Errorf("cloud ocr job %s timed out while queued", jobResp.JobID)
			}
			select {
			case <-ctx.Done():
				return Result{}, ctx.Err()
			case <-time.After(c.cfg.PollInterval):
			}
			pollReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/ocr/jobs/"+jobResp.JobID, nil)
			if err != nil {
				return Result{}, err
			}
			pollReq.Header.Set("Authorization", "Bearer "+c.cfg.Token)
			pollResp, err := c.httpClient.Do(pollReq)
			if err != nil {
				return Result{}, fmt.Errorf("poll cloud ocr job %s: %w", jobResp.JobID, err)
			}
			jobResp, err = decodeOCRJobResponse(pollResp)
			if err != nil {
				return Result{}, err
			}
		}
	}

	if jobResp.Status == "failed" {
		return Result{Engine: jobResp.Engine, LatencyMS: jobResp.LatencyMS}, fmt.Errorf("cloud ocr job failed: %s", jobResp.Error)
	}
	eng := jobResp.Engine
	if eng == "" {
		eng = c.Name()
	}
	return Result{
		Engine:    eng,
		FullText:  jobResp.FullText,
		Blocks:    jobResp.Blocks,
		LatencyMS: jobResp.LatencyMS,
	}, nil
}

// Close is a no-op for the HTTP client engine.
func (c *CloudRelayEngine) Close() error {
	return nil
}

func decodeOCRJobResponse(resp *http.Response) (contracts.OCRJobResponse, error) {
	defer func() { _ = resp.Body.Close() }()
	var out contracts.OCRJobResponse
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		return out, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return out, fmt.Errorf("cloud ocr auth failed (http %d)", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return out, fmt.Errorf("cloud ocr http %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("parse cloud ocr response: %w", err)
	}
	return out, nil
}
