package update

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

// WatchdogCommand is the hidden subcommand that performs the swap.
const WatchdogCommand = "update-watchdog"

// Plan is handed from the running app to the watchdog and then to the newly
// started app. It lives in <data>/update/pending.json.
type Plan struct {
	Install    Install   `json:"install"`
	Staged     string    `json:"staged"`
	From       string    `json:"from"`
	To         string    `json:"to"`
	Args       []string  `json:"args"`
	ParentPID  int       `json:"parent_pid"`
	UserPaused bool      `json:"user_paused"`
	Created    time.Time `json:"created"`
}

type health struct {
	PID     int    `json:"pid"`
	Version string `json:"version"`
	Ready   bool   `json:"ready"`
}

// Result records the outcome of the last update attempt.
type Result struct {
	OK      bool   `json:"ok"`
	Version string `json:"version"`
	Error   string `json:"error,omitempty"`
}

func stateDir(dataDir string) string   { return filepath.Join(dataDir, "update") }
func planPath(dataDir string) string   { return filepath.Join(stateDir(dataDir), "pending.json") }
func healthPath(dataDir string) string { return filepath.Join(stateDir(dataDir), "health.json") }
func resultPath(dataDir string) string { return filepath.Join(stateDir(dataDir), "result.json") }

func writeJSONFile(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readJSONFile(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

// LastResult returns the outcome of the last update attempt, if any.
func LastResult(dataDir string) (Result, bool) {
	var r Result
	return r, readJSONFile(resultPath(dataDir), &r) == nil
}

// SpawnWatchdog copies the running executable aside and starts it detached.
// The caller must then shut down; the watchdog waits for that before touching
// the install, so the old version stays complete until the very last moment.
func SpawnWatchdog(dataDir string, p Plan) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	name := "watchdog"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	runner := filepath.Join(stateDir(dataDir), name)
	_ = os.Remove(healthPath(dataDir))
	_ = os.Remove(resultPath(dataDir))
	p.Created = time.Now()
	if err := writeJSONFile(planPath(dataDir), p); err != nil {
		return err
	}
	if err := copyExecutable(exe, runner); err != nil {
		_ = os.Remove(planPath(dataDir))
		return err
	}
	if err := startDetached(runner, []string{WatchdogCommand, dataDir}); err != nil {
		_ = os.Remove(planPath(dataDir))
		return err
	}
	return nil
}

func copyExecutable(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	_ = os.Remove(dst)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func startDetached(path string, args []string) error {
	cmd := exec.Command(path, args...)
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	// Reap the child if we outlive it, so liveness checks stay accurate.
	go func() { _ = cmd.Wait() }()
	return nil
}

type watchdogTimeouts struct {
	parent, start, ready time.Duration
}

// RunWatchdog swaps in the staged version once the old app has exited, starts
// it, and restores the old version unless the new one reports ready.
func RunWatchdog(dataDir string) error {
	if f, err := os.OpenFile(filepath.Join(stateDir(dataDir), "watchdog.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		defer f.Close()
		log.SetOutput(f)
	}
	return runWatchdog(dataDir, launch, watchdogTimeouts{parent: time.Minute, start: time.Minute, ready: 2 * time.Minute})
}

func runWatchdog(dataDir string, start func(Install, []string) error, t watchdogTimeouts) error {
	var p Plan
	if err := readJSONFile(planPath(dataDir), &p); err != nil {
		return err
	}
	if !waitFor(t.parent, func() bool { return !processAlive(p.ParentPID) }) {
		// The old app never quit; leave it running and untouched.
		_ = os.Remove(planPath(dataDir))
		_ = os.RemoveAll(p.Install.workDir())
		return errors.New("update: old process did not exit; update abandoned")
	}

	backup := filepath.Join(p.Install.workDir(), "previous-"+filepath.Base(p.Install.Target))
	failure := swapIn(p.Install.Target, p.Staged, backup)
	if failure == nil {
		log.Printf("update: installed %s, starting it", p.To)
		if failure = start(p.Install, p.Args); failure == nil {
			failure = awaitReady(dataDir, p.To, t)
		}
		if failure == nil {
			_ = os.Remove(planPath(dataDir))
			_ = os.Remove(healthPath(dataDir))
			_ = writeJSONFile(resultPath(dataDir), Result{OK: true, Version: p.To})
			log.Printf("update: %s is running", p.To)
			return os.RemoveAll(p.Install.workDir())
		}
		log.Printf("update: %s failed (%v), restoring %s", p.To, failure, p.From)
		killUnready(dataDir, p.To)
		// Retry: Windows keeps a just-killed executable locked briefly.
		var restoreErr error
		if !waitFor(30*time.Second, func() bool {
			restoreErr = restore(p.Install.Target, backup)
			return restoreErr == nil
		}) {
			return fmt.Errorf("update: restore failed, previous version kept at %s: %w", backup, restoreErr)
		}
	}

	_ = writeJSONFile(resultPath(dataDir), Result{OK: false, Version: p.To, Error: failure.Error()})
	// The old version picks the plan up to restore the paused state.
	p.To, p.Staged = p.From, ""
	_ = writeJSONFile(planPath(dataDir), p)
	_ = os.Remove(healthPath(dataDir))
	if err := start(p.Install, p.Args); err != nil {
		return fmt.Errorf("update: restart previous version: %w", err)
	}
	return failure
}

func swapIn(target, staged, backup string) error {
	_ = os.RemoveAll(backup)
	// Windows may hold the exiting process image open for a moment.
	// Where the OS can exchange two paths atomically there is no instant at
	// which the install is missing.
	if atomicSwap(staged, target) == nil {
		if err := os.Rename(staged, backup); err != nil {
			_ = atomicSwap(staged, target)
			return fmt.Errorf("keep previous version: %w", err)
		}
		return nil
	}
	var err error
	if !waitFor(30*time.Second, func() bool {
		err = os.Rename(target, backup)
		return err == nil
	}) {
		return fmt.Errorf("move current version aside: %w", err)
	}
	if err := os.Rename(staged, target); err != nil {
		if rerr := os.Rename(backup, target); rerr != nil {
			return fmt.Errorf("install failed (%v) and restore failed: %w", err, rerr)
		}
		return fmt.Errorf("install new version: %w", err)
	}
	return nil
}

func restore(target, backup string) error {
	if atomicSwap(backup, target) == nil {
		_ = os.RemoveAll(backup)
		return nil
	}
	failed := backup + ".failed"
	_ = os.RemoveAll(failed)
	if err := os.Rename(target, failed); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(backup, target); err != nil {
		return err
	}
	_ = os.RemoveAll(failed)
	return nil
}

func awaitReady(dataDir, version string, t watchdogTimeouts) error {
	var h health
	read := func() bool {
		return readJSONFile(healthPath(dataDir), &h) == nil && h.Version == version
	}
	if !waitFor(t.start, read) {
		return errors.New("new version did not start")
	}
	var died bool
	waitFor(t.ready, func() bool {
		if read() && h.Ready {
			return true
		}
		if !processAlive(h.PID) {
			// It may have flagged ready just before quitting normally.
			died = !(read() && h.Ready)
			return true
		}
		return false
	})
	switch {
	case died:
		return errors.New("new version exited during startup")
	case !h.Ready:
		return errors.New("new version did not become ready")
	}
	return nil
}

func killUnready(dataDir, version string) {
	var h health
	if readJSONFile(healthPath(dataDir), &h) != nil || h.Version != version || !processAlive(h.PID) {
		return
	}
	if proc, err := os.FindProcess(h.PID); err == nil {
		_ = proc.Kill()
		waitFor(10*time.Second, func() bool { return !processAlive(h.PID) })
	}
}

func waitFor(timeout time.Duration, done func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if done() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Startup is what a launching app learns about an update in flight.
type Startup struct {
	dataDir string
	// Updating is true when this launch was made by the updater.
	Updating bool
	// UserPaused is true when recording was manually paused before the restart.
	UserPaused bool
}

// BeginStartup announces this process to a waiting watchdog, if any.
func BeginStartup(dataDir string) Startup {
	s := Startup{dataDir: dataDir}
	var p Plan
	if readJSONFile(planPath(dataDir), &p) != nil {
		// Leftover watchdog copy from a finished update.
		_ = os.Remove(filepath.Join(stateDir(dataDir), "watchdog"))
		_ = os.Remove(filepath.Join(stateDir(dataDir), "watchdog.exe"))
		return s
	}
	if time.Since(p.Created) > 15*time.Minute {
		_ = os.Remove(planPath(dataDir))
		// Keep a manual pause even if the watchdog was interrupted.
		s.UserPaused = p.UserPaused
		return s
	}
	if p.To != Version {
		return s
	}
	s.Updating, s.UserPaused = true, p.UserPaused
	_ = writeJSONFile(healthPath(dataDir), health{PID: os.Getpid(), Version: Version})
	return s
}

// Ready tells the watchdog this version works. After a rollback there is no
// watchdog waiting, so the consumed plan is removed here.
func (s Startup) Ready() {
	if !s.Updating {
		return
	}
	var p Plan
	rolledBack := readJSONFile(planPath(s.dataDir), &p) == nil && p.From == p.To
	if rolledBack {
		_ = os.Remove(planPath(s.dataDir))
		_ = os.RemoveAll(p.Install.workDir())
		return
	}
	_ = writeJSONFile(healthPath(s.dataDir), health{PID: os.Getpid(), Version: Version, Ready: true})
}
