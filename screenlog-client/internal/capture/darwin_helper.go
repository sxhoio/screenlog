//go:build darwin

package capture

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/png"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"screenlog-client/internal/contracts"
)

// PermissionStatus reports macOS TCC screen recording permission and session state.
type PermissionStatus struct {
	ScreenRecordingGranted bool   `json:"screen_recording_granted"`
	ScreenLocked           bool   `json:"screen_locked"`
	FrontmostApp           string `json:"frontmost_app"`
	BundleID               string `json:"bundle_id"`
	WindowTitle            string `json:"window_title"`
	MacOSVersion           string `json:"macos_version"`
}

// FindDarwinHelper locates the compiled screenlog-darwin-helper binary.
func FindDarwinHelper(override string) (string, error) {
	candidates := []string{}
	if override != "" {
		candidates = append(candidates, override)
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates, filepath.Join(dir, "screenlog-darwin-helper"))
		candidates = append(candidates, filepath.Join(dir, "..", "bin", "screenlog-darwin-helper"))
	}
	candidates = append(candidates,
		filepath.Join("bin", "screenlog-darwin-helper"),
		filepath.Join("..", "..", "bin", "screenlog-darwin-helper"),
		"./screenlog-darwin-helper",
	)
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			if abs, err := filepath.Abs(c); err == nil {
				return abs, nil
			}
			return c, nil
		}
	}
	if p, err := exec.LookPath("screenlog-darwin-helper"); err == nil {
		return p, nil
	}
	return "", errors.New("screenlog-darwin-helper binary not found; build platform/darwin/helper/main.swift first")
}

// CheckScreenPermission queries macOS TCC permission without prompting the user.
func CheckScreenPermission(ctx context.Context, helperOverride string) (PermissionStatus, error) {
	var st PermissionStatus
	helper, err := FindDarwinHelper(helperOverride)
	if err != nil {
		return st, err
	}
	cmd := exec.CommandContext(ctx, helper, "--check-permission")
	out, err := cmd.Output()
	if err != nil {
		return st, fmt.Errorf("check-permission failed: %w", err)
	}
	if err := json.Unmarshal(out, &st); err != nil {
		return st, fmt.Errorf("parse check-permission output: %w", err)
	}
	return st, nil
}

// DarwinHelperConfig configures the macOS ScreenCaptureKit helper daemon.
type DarwinHelperConfig struct {
	HelperPath        string
	FPS               float64
	DisplayID         int
	StagingDir        string
	ExcludedApps      []string
	ExcludedBundleIDs []string
	OnPauseChange     func(reason contracts.PauseReason, active bool, ts time.Time)
	OnPermissionLost  func(reason string)
}

// DarwinHelperEngine implements Engine by supervising screenlog-darwin-helper.
type DarwinHelperEngine struct {
	cfg DarwinHelperConfig

	mu      sync.Mutex
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stopped bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewDarwinHelperEngine creates a new macOS capture Engine.
func NewDarwinHelperEngine(cfg DarwinHelperConfig) *DarwinHelperEngine {
	if cfg.FPS <= 0 {
		cfg.FPS = 1.0
	}
	if cfg.DisplayID <= 0 {
		cfg.DisplayID = 1
	}
	return &DarwinHelperEngine{cfg: cfg}
}

type helperMessage struct {
	Type        string `json:"type"`
	Event       string `json:"event"`
	Reason      string `json:"reason"`
	Active      bool   `json:"active"`
	TSMs        int64  `json:"ts_ms"`
	DisplayID   int    `json:"display_id"`
	AppName     string `json:"app_name"`
	BundleID    string `json:"bundle_id"`
	WindowTitle string `json:"window_title"`
	Path        string `json:"path"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	Error       string `json:"error"`
	Granted     bool   `json:"screen_recording_granted"`
}

// SetPaused forwards pause/resume state to the helper so ScreenCaptureKit stops
// capturing immediately while paused.
func (e *DarwinHelperEngine) SetPaused(paused bool) error {
	return e.sendJSON(map[string]any{"cmd": "pause", "active": paused})
}

// SetExcluded updates excluded apps/bundle IDs in the helper daemon.
func (e *DarwinHelperEngine) SetExcluded(apps, bundleIDs []string) error {
	return e.sendJSON(map[string]any{
		"cmd":        "set_excluded",
		"apps":       apps,
		"bundle_ids": bundleIDs,
	})
}

func (e *DarwinHelperEngine) sendJSON(v map[string]any) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stdin == nil || e.stopped {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = e.stdin.Write(append(b, '\n'))
	return err
}

// Start launches the Swift helper daemon and streams frames + pause events.
func (e *DarwinHelperEngine) Start(ctx context.Context) (<-chan CapturedFrame, <-chan contracts.PauseReason, error) {
	helperPath, err := FindDarwinHelper(e.cfg.HelperPath)
	if err != nil {
		return nil, nil, err
	}
	if e.cfg.StagingDir == "" {
		e.cfg.StagingDir = os.TempDir()
	}
	if err := os.MkdirAll(e.cfg.StagingDir, 0o700); err != nil {
		return nil, nil, err
	}

	childCtx, cancel := context.WithCancel(ctx)
	e.mu.Lock()
	e.cancel = cancel
	e.stopped = false
	e.mu.Unlock()

	framesCh := make(chan CapturedFrame, 8)
	pauseCh := make(chan contracts.PauseReason, 16)

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer close(framesCh)
		defer close(pauseCh)
		e.supervise(childCtx, helperPath, framesCh, pauseCh)
	}()

	return framesCh, pauseCh, nil
}

func (e *DarwinHelperEngine) supervise(ctx context.Context, helperPath string, framesCh chan<- CapturedFrame, pauseCh chan<- contracts.PauseReason) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		err := e.runOnce(ctx, helperPath, framesCh, pauseCh)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("darwin helper exited (%v), restarting in %s", err, backoff)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (e *DarwinHelperEngine) runOnce(ctx context.Context, helperPath string, framesCh chan<- CapturedFrame, pauseCh chan<- contracts.PauseReason) error {
	cmd := exec.CommandContext(ctx, helperPath,
		"--capture",
		"--fps", strconv.FormatFloat(e.cfg.FPS, 'f', 2, 64),
		"--display-id", strconv.Itoa(e.cfg.DisplayID),
		"--staging-dir", e.cfg.StagingDir,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}

	e.mu.Lock()
	e.cmd = cmd
	e.stdin = stdin
	e.mu.Unlock()

	defer func() {
		e.mu.Lock()
		e.cmd = nil
		e.stdin = nil
		e.mu.Unlock()
		_ = stdin.Close()
		_ = cmd.Wait()
	}()

	_ = e.SetExcluded(e.cfg.ExcludedApps, e.cfg.ExcludedBundleIDs)

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg helperMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			log.Printf("darwin helper malformed json: %v", err)
			continue
		}
		ts := time.Now()
		if msg.TSMs > 0 {
			ts = time.UnixMilli(msg.TSMs)
		}
		switch msg.Type {
		case "event":
			switch msg.Event {
			case "pause":
				reason := contracts.PauseReason(msg.Reason)
				if e.cfg.OnPauseChange != nil {
					e.cfg.OnPauseChange(reason, msg.Active, ts)
				}
				if msg.Active {
					select {
					case pauseCh <- reason:
					default:
					}
				} else {
					select {
					case pauseCh <- contracts.PauseNone:
					default:
					}
				}
			case "excluded":
				if e.cfg.OnPauseChange != nil {
					e.cfg.OnPauseChange(contracts.PauseExcluded, true, ts)
				}
			case "permission_missing":
				if e.cfg.OnPermissionLost != nil {
					e.cfg.OnPermissionLost(msg.Reason)
				}
			case "capture_error":
				log.Printf("darwin capture error: %s", msg.Error)
			}
		case "frame":
			if msg.Path == "" {
				continue
			}
			img, err := readAndRemovePNG(msg.Path)
			if err != nil {
				log.Printf("read captured frame %s: %v", msg.Path, err)
				continue
			}
			frame := CapturedFrame{
				CapturedAt:  ts,
				DisplayID:   msg.DisplayID,
				Image:       img,
				AppName:     msg.AppName,
				AppBundleID: msg.BundleID,
				WindowTitle: msg.WindowTitle,
			}
			select {
			case framesCh <- frame:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return scanner.Err()
}

func readAndRemovePNG(path string) (image.Image, error) {
	defer func() { _ = os.Remove(path) }()
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		return nil, err
	}
	return img, nil
}

// Stop terminates the helper gracefully and waits for supervision goroutine exit.
func (e *DarwinHelperEngine) Stop() error {
	e.mu.Lock()
	e.stopped = true
	cancel := e.cancel
	stdin := e.stdin
	e.mu.Unlock()

	if stdin != nil {
		_, _ = stdin.Write([]byte("{\"cmd\":\"stop\"}\n"))
	}
	if cancel != nil {
		cancel()
	}
	e.wg.Wait()
	return nil
}
