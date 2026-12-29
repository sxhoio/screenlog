package ocr

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"screenlog-server/internal/contracts"
)

// Job represents one frame submitted for optional server-side OCR.
type Job struct {
	JobID     string
	FrameID   string
	ImageData []byte
	ImageMIME string
	ImagePath string
	Languages []string
}

// Result holds structured server OCR output.
type Result struct {
	Engine    string
	FullText  string
	Blocks    []contracts.OCRBlock
	LatencyMS int64
}

// Worker abstracts server-side OCR execution (e.g., PP-OCRv5 ONNX worker,
// external HTTP OCR microservice, or CLI command).
type Worker interface {
	Name() string
	Process(ctx context.Context, job Job) (Result, error)
}

// ErrDisabled indicates server-side OCR is not configured or unavailable.
var ErrDisabled = errors.New("server OCR worker is disabled")

// DisabledWorker returns ErrDisabled when ocr_engine == "disabled".
type DisabledWorker struct{}

func (DisabledWorker) Name() string { return "disabled" }
func (DisabledWorker) Process(context.Context, Job) (Result, error) {
	return Result{Engine: "disabled"}, ErrDisabled
}

// ONNXUnavailableWorker clearly reports that PP-OCRv5 ONNX runtime and model
// weights are not bundled in this build (unverified on this host due to disk limits).
type ONNXUnavailableWorker struct{}

func (ONNXUnavailableWorker) Name() string { return "onnx_ppocrv5" }
func (ONNXUnavailableWorker) Process(context.Context, Job) (Result, error) {
	return Result{Engine: "onnx_ppocrv5"}, errors.New("onnx_ppocrv5 runtime/model bundle not installed; configure ocr_engine=external or ocr_engine=command")
}

// ExternalHTTPWorker forwards single-frame OCR requests to a user-hosted OCR
// HTTP service (for example, a FastAPI/ONNX PP-OCRv5 microservice).
type ExternalHTTPWorker struct {
	Endpoint   string
	AuthToken  string
	HTTPClient *http.Client
}

func (w *ExternalHTTPWorker) Name() string { return "external" }

func (w *ExternalHTTPWorker) Process(ctx context.Context, job Job) (Result, error) {
	if strings.TrimSpace(w.Endpoint) == "" {
		return Result{Engine: w.Name()}, errors.New("external OCR endpoint not configured")
	}
	client := w.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	start := time.Now()
	payload, err := json.Marshal(map[string]any{
		"job_id":       job.JobID,
		"frame_id":     job.FrameID,
		"image_mime":   job.ImageMIME,
		"image_base64": base64.StdEncoding.EncodeToString(job.ImageData),
		"languages":    job.Languages,
	})
	if err != nil {
		return Result{Engine: w.Name()}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.Endpoint, bytes.NewReader(payload))
	if err != nil {
		return Result{Engine: w.Name()}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := strings.TrimSpace(w.AuthToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := client.Do(req)
	if err != nil {
		return Result{Engine: w.Name()}, fmt.Errorf("external ocr request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return Result{Engine: w.Name()}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Result{Engine: w.Name()}, fmt.Errorf("external ocr HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed struct {
		Engine    string               `json:"engine"`
		FullText  string               `json:"full_text"`
		Text      string               `json:"text"`
		Blocks    []contracts.OCRBlock `json:"blocks"`
		LatencyMS int64                `json:"latency_ms"`
		Error     string               `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Result{Engine: w.Name()}, fmt.Errorf("parse external ocr response: %w", err)
	}
	if parsed.Error != "" {
		return Result{Engine: parsed.Engine}, errors.New(parsed.Error)
	}
	text := parsed.FullText
	if text == "" {
		text = parsed.Text
	}
	eng := parsed.Engine
	if eng == "" {
		eng = w.Name()
	}
	lat := parsed.LatencyMS
	if lat <= 0 {
		lat = time.Since(start).Milliseconds()
	}
	return Result{
		Engine:    eng,
		FullText:  text,
		Blocks:    parsed.Blocks,
		LatencyMS: lat,
	}, nil
}

// CommandWorker executes a user-configured CLI binary (for example, a PP-OCRv5
// wrapper script or tesseract). The temporary image path is passed via argument
// (replacing "{image}" if present, otherwise appended). If stdout is valid JSON
// containing full_text/blocks, it is parsed structurally; otherwise raw stdout
// is treated as plain recognized text.
type CommandWorker struct {
	Command string
}

func (w *CommandWorker) Name() string { return "command" }

func (w *CommandWorker) Process(ctx context.Context, job Job) (Result, error) {
	parts := strings.Fields(strings.TrimSpace(w.Command))
	if len(parts) == 0 {
		return Result{Engine: w.Name()}, errors.New("ocr command is empty")
	}
	imgPath := job.ImagePath
	cleanup := false
	if imgPath == "" {
		ext := ".png"
		if job.ImageMIME == "image/jpeg" {
			ext = ".jpg"
		}
		tmp, err := os.CreateTemp("", "screenlog-ocr-*"+ext)
		if err != nil {
			return Result{Engine: w.Name()}, err
		}
		imgPath = tmp.Name()
		cleanup = true
		_, wErr := tmp.Write(job.ImageData)
		_ = tmp.Close()
		if wErr != nil {
			_ = os.Remove(imgPath)
			return Result{Engine: w.Name()}, wErr
		}
	}
	if cleanup {
		defer func() { _ = os.Remove(imgPath) }()
	}

	args := make([]string, 0, len(parts))
	replaced := false
	for _, a := range parts[1:] {
		if strings.Contains(a, "{image}") {
			args = append(args, strings.ReplaceAll(a, "{image}", imgPath))
			replaced = true
		} else if strings.Contains(a, "{langs}") {
			args = append(args, strings.ReplaceAll(a, "{langs}", strings.Join(job.Languages, ",")))
		} else {
			args = append(args, a)
		}
	}
	if !replaced {
		args = append(args, imgPath)
	}

	start := time.Now()
	cmd := exec.CommandContext(ctx, parts[0], args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return Result{Engine: w.Name(), LatencyMS: time.Since(start).Milliseconds()}, fmt.Errorf("ocr command failed: %s", msg)
	}
	raw := strings.TrimSpace(stdout.String())
	if strings.HasPrefix(raw, "{") {
		var parsed struct {
			Engine   string               `json:"engine"`
			FullText string               `json:"full_text"`
			Text     string               `json:"text"`
			Blocks   []contracts.OCRBlock `json:"blocks"`
		}
		if json.Unmarshal([]byte(raw), &parsed) == nil {
			txt := parsed.FullText
			if txt == "" {
				txt = parsed.Text
			}
			eng := parsed.Engine
			if eng == "" {
				eng = w.Name()
			}
			return Result{
				Engine:    eng,
				FullText:  txt,
				Blocks:    parsed.Blocks,
				LatencyMS: time.Since(start).Milliseconds(),
			}, nil
		}
	}
	return Result{
		Engine:    w.Name(),
		FullText:  raw,
		LatencyMS: time.Since(start).Milliseconds(),
	}, nil
}

// BuildWorker selects the configured OCR worker.
func BuildWorker(engine, externalURL, externalTokenEnv, cmd string) Worker {
	switch strings.TrimSpace(engine) {
	case "", "disabled":
		return DisabledWorker{}
	case "external":
		tok := ""
		if env := strings.TrimSpace(externalTokenEnv); env != "" {
			tok = os.Getenv(env)
		}
		return &ExternalHTTPWorker{
			Endpoint:  strings.TrimSpace(externalURL),
			AuthToken: tok,
		}
	case "command":
		return &CommandWorker{Command: cmd}
	case "onnx_ppocrv5":
		return ONNXUnavailableWorker{}
	default:
		return DisabledWorker{}
	}
}
