//go:build darwin

package ocr

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"screenlog-client/internal/capture"
	"screenlog-client/internal/contracts"
)

// VisionConfig configures the persistent macOS Vision OCR daemon.
type VisionConfig struct {
	HelperPath string
	Level      string // "accurate" (default) | "fast"
	AutoDetect bool   // true uses VNRecognizeTextRequest.automaticallyDetectsLanguage
	TempDir    string // directory for transient per-frame PNG files (deleted immediately)
}

// VisionEngine runs Apple Vision OCR inside a persistent screenlog-darwin-helper
// subprocess so the 24-50s first-call Vision cold start happens only once.
type VisionEngine struct {
	cfg        VisionConfig
	helperPath string

	mu        sync.Mutex
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    *bufio.Reader
	supported []string
	closed    bool
	seq       atomic.Uint64
}

// NewVisionEngine locates screenlog-darwin-helper and creates a lazy VisionEngine.
// The helper daemon is started on the first Recognize call (or WarmUp).
func NewVisionEngine(cfg VisionConfig) (Engine, error) {
	helper, err := capture.FindDarwinHelper(cfg.HelperPath)
	if err != nil {
		return nil, err
	}
	if cfg.Level == "" {
		cfg.Level = "accurate"
	}
	cfg.Level = strings.ToLower(cfg.Level)
	if cfg.Level != "fast" {
		cfg.Level = "accurate"
	}
	if cfg.TempDir == "" {
		cfg.TempDir = os.TempDir()
	}
	return &VisionEngine{
		cfg:        cfg,
		helperPath: helper,
	}, nil
}

// Name returns the engine identifier stored on indexed frames.
func (v *VisionEngine) Name() string {
	if v.cfg.Level == "fast" {
		return "apple_vision_fast"
	}
	return "apple_vision_accurate"
}

// SupportedLanguages returns languages reported by the Vision daemon on startup.
func (v *VisionEngine) SupportedLanguages() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]string, len(v.supported))
	copy(out, v.supported)
	return out
}

// WarmUp starts the persistent helper subprocess without waiting for a frame.
func (v *VisionEngine) WarmUp() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.ensureStartedLocked()
}

func (v *VisionEngine) ensureStartedLocked() error {
	if v.closed {
		return errors.New("vision engine closed")
	}
	if v.cmd != nil && v.stdin != nil && v.stdout != nil {
		return nil
	}
	cmd := exec.Command(v.helperPath, "--ocr", "--level", v.cfg.Level)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("vision helper stdin: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("vision helper stdout: %w", err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start vision helper: %w", err)
	}
	br := bufio.NewReaderSize(stdoutPipe, 256*1024)
	line, err := br.ReadString('\n')
	if err != nil {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fmt.Errorf("vision helper handshake failed: %w", err)
	}
	var ready struct {
		Event              string   `json:"event"`
		SupportedLanguages []string `json:"supported_languages"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &ready); err == nil {
		v.supported = ready.SupportedLanguages
	}
	v.cmd = cmd
	v.stdin = stdin
	v.stdout = br
	return nil
}

func (v *VisionEngine) resetProcessLocked() {
	if v.stdin != nil {
		_ = v.stdin.Close()
		v.stdin = nil
	}
	v.stdout = nil
	if v.cmd != nil {
		if v.cmd.Process != nil {
			_ = v.cmd.Process.Kill()
		}
		_ = v.cmd.Wait()
		v.cmd = nil
	}
}

type visionRequest struct {
	ID         string   `json:"id"`
	Path       string   `json:"path"`
	Languages  []string `json:"languages,omitempty"`
	AutoDetect bool     `json:"auto_detect"`
	Level      string   `json:"level"`
}

type visionResponse struct {
	ID           string               `json:"id"`
	OK           bool                 `json:"ok"`
	Engine       string               `json:"engine"`
	FullText     string               `json:"full_text"`
	Blocks       []contracts.OCRBlock `json:"blocks"`
	DetectedLang string               `json:"detected_lang"`
	LatencyMS    int64                `json:"latency_ms"`
	Error        string               `json:"error"`
}

// Recognize writes img to a short-lived temp PNG, sends it to the persistent
// Vision daemon, removes the temp PNG immediately, and returns structured OCR output.
func (v *VisionEngine) Recognize(ctx context.Context, img image.Image, languages []string) (Result, error) {
	if img == nil {
		return Result{Engine: v.Name()}, errors.New("nil image")
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := os.MkdirAll(v.cfg.TempDir, 0o700); err != nil {
		return Result{}, fmt.Errorf("create ocr temp dir: %w", err)
	}
	reqNum := v.seq.Add(1)
	tmpPath := filepath.Join(v.cfg.TempDir, fmt.Sprintf("ocr-%d-%d.png", os.Getpid(), reqNum))
	if err := writePNG(tmpPath, img); err != nil {
		return Result{}, err
	}
	defer func() { _ = os.Remove(tmpPath) }()

	return v.RecognizeFile(ctx, tmpPath, languages)
}

// RecognizeFile runs Vision OCR directly on an existing image file path without
// decoding/re-encoding the image in Go.
func (v *VisionEngine) RecognizeFile(ctx context.Context, path string, languages []string) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	reqID := strconv.FormatUint(v.seq.Add(1), 10)
	autoDetect := v.cfg.AutoDetect
	if !autoDetect && len(languages) == 0 {
		autoDetect = true
	}

	req := visionRequest{
		ID:         reqID,
		Path:       path,
		Languages:  languages,
		AutoDetect: autoDetect,
		Level:      v.cfg.Level,
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return Result{}, err
	}
	payload = append(payload, '\n')

	v.mu.Lock()
	defer v.mu.Unlock()

	if err := v.ensureStartedLocked(); err != nil {
		return Result{}, err
	}

	if _, err := v.stdin.Write(payload); err != nil {
		v.resetProcessLocked()
		return Result{}, fmt.Errorf("write vision request: %w", err)
	}

	type readOutcome struct {
		line string
		err  error
	}
	ch := make(chan readOutcome, 1)
	stdout := v.stdout
	go func() {
		line, err := stdout.ReadString('\n')
		ch <- readOutcome{line: line, err: err}
	}()

	var out readOutcome
	select {
	case <-ctx.Done():
		// Kill helper to unblock the read goroutine and avoid stale response mismatch.
		v.resetProcessLocked()
		<-ch
		return Result{}, ctx.Err()
	case out = <-ch:
	}

	if out.err != nil {
		v.resetProcessLocked()
		return Result{}, fmt.Errorf("read vision response: %w", out.err)
	}

	var resp visionResponse
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.line)), &resp); err != nil {
		return Result{}, fmt.Errorf("parse vision response: %w", err)
	}
	if !resp.OK {
		return Result{
			Engine:    resp.Engine,
			LatencyMS: resp.LatencyMS,
		}, fmt.Errorf("vision ocr failed: %s", resp.Error)
	}
	eng := resp.Engine
	if eng == "" {
		eng = v.Name()
	}
	return Result{
		Engine:       eng,
		FullText:     resp.FullText,
		Blocks:       resp.Blocks,
		DetectedLang: resp.DetectedLang,
		LatencyMS:    resp.LatencyMS,
	}, nil
}

// Close gracefully terminates the persistent helper daemon.
func (v *VisionEngine) Close() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return nil
	}
	v.closed = true
	if v.stdin != nil {
		_, _ = v.stdin.Write([]byte("{\"cmd\":\"stop\"}\n"))
		_ = v.stdin.Close()
		v.stdin = nil
	}
	v.stdout = nil
	if v.cmd != nil {
		done := make(chan error, 1)
		cmd := v.cmd
		v.cmd = nil
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			<-done
		}
	}
	return nil
}

func writePNG(path string, img image.Image) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(f, img); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	return f.Close()
}
