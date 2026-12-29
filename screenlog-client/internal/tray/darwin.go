//go:build darwin

package tray

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"

	"screenlog-client/internal/capture"
)

// DarwinController drives the native macOS NSStatusItem menu bar icon inside
// screenlog-darwin-helper via newline-delimited JSON IPC.
type DarwinController struct {
	helperPath string

	mu    sync.Mutex
	state State
	stdin io.WriteCloser
	enc   *json.Encoder
}

// NewController returns the macOS native menu bar controller.
func NewController(helperPath string) Controller {
	return NewDarwinController(helperPath)
}

// NewDarwinController constructs a DarwinController using the given helper path
// (or auto-discovering screenlog-darwin-helper when empty).
func NewDarwinController(helperPath string) *DarwinController {
	return &DarwinController{
		helperPath: helperPath,
	}
}

// Run launches screenlog-darwin-helper --tray and blocks until ctx is canceled
// or the helper exits (e.g. user clicked Quit).
func (c *DarwinController) Run(ctx context.Context, actions Actions) error {
	helper, err := capture.FindDarwinHelper(c.helperPath)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, helper, "--tray")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start darwin tray helper: %w", err)
	}

	c.mu.Lock()
	c.stdin = stdin
	c.enc = json.NewEncoder(stdin)
	initial := c.state
	c.mu.Unlock()

	// Send initial menu state immediately.
	c.sendState(initial)

	// Ensure context cancellation asks the AppKit loop to exit cleanly.
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			c.sendQuit()
		case <-done:
		}
	}()

	var quitRequested bool
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 16*1024), 64*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var ev ipcEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		switch ev.Event {
		case "ready":
			c.mu.Lock()
			st := c.state
			c.mu.Unlock()
			c.sendState(st)
		case "action":
			if dispatchAction(ev.Action, actions) {
				quitRequested = true
				c.sendQuit()
			}
		case "error":
			if ev.Error != "" {
				// Keep loop running unless helper exits.
			}
		}
	}

	close(done)
	c.mu.Lock()
	_ = stdin.Close()
	c.stdin = nil
	c.enc = nil
	c.mu.Unlock()

	waitErr := cmd.Wait()
	if quitRequested || errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil
	}
	return waitErr
}

// SetPaused updates only paused state and reason, preserving running/autostart.
func (c *DarwinController) SetPaused(paused bool, reason string) {
	c.mu.Lock()
	c.state.Paused = paused
	c.state.PauseReason = reason
	c.state.StatusText = ""
	st := c.state
	c.mu.Unlock()
	c.sendState(st)
}

// SetState replaces the displayed tray state and pushes it to the helper.
func (c *DarwinController) SetState(state State) {
	c.mu.Lock()
	c.state = state
	c.mu.Unlock()
	c.sendState(state)
}

func (c *DarwinController) sendState(st State) {
	msg := ipcCommand{
		Cmd:        "state",
		Running:    st.Running,
		Paused:     st.Paused,
		Reason:     st.PauseReason,
		Autostart:  st.Autostart,
		StatusText: FormatStatusText(st),
		Version:    st.Version,
		UpdateText: st.UpdateText,
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.enc != nil {
		_ = c.enc.Encode(msg)
	}
}

func (c *DarwinController) sendQuit() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.enc != nil {
		_ = c.enc.Encode(ipcCommand{Cmd: "quit"})
	}
}
