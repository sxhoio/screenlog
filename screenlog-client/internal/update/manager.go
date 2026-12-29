package update

import (
	"context"
	"errors"
	"log"
	"os"
	"sync"
	"time"
)

// Manager runs update checks for a running app.
type Manager struct {
	Client  *Client
	DataDir string
	Args    []string
	// Enabled reports the current auto-update setting.
	Enabled func() bool
	// UserPaused reports whether recording is manually paused right now.
	UserPaused func() bool
	// Restart asks the app to shut down cleanly so the watchdog can swap it.
	Restart func()

	busy   sync.Mutex
	mu     sync.Mutex
	status string
}

// Status is the latest user-facing state line, in Chinese.
func (m *Manager) Status() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *Manager) setStatus(s string) {
	m.mu.Lock()
	m.status = s
	m.mu.Unlock()
}

// Run checks shortly after startup and then periodically while enabled.
func (m *Manager) Run(ctx context.Context, initial, every time.Duration) {
	if r, ok := LastResult(m.DataDir); ok {
		switch {
		case r.OK && r.Version == Version:
			m.setStatus("已更新到 " + Version)
		case !r.OK:
			m.setStatus("上次更新到 " + r.Version + " 失败，已恢复旧版本")
		}
	}
	timer := time.NewTimer(initial)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if IsRelease() && m.Enabled() {
			if err := m.Check(ctx, false); err != nil {
				log.Printf("update: %v", err)
			}
		}
		timer.Reset(every)
	}
}

// Check looks for a newer release and installs it. A manual check also retries
// a version whose previous installation was rolled back.
func (m *Manager) Check(ctx context.Context, manual bool) error {
	if !m.busy.TryLock() {
		return nil
	}
	restarting := false
	defer func() {
		// Once a watchdog is waiting, stay locked until the process exits.
		if !restarting {
			m.busy.Unlock()
		}
	}()

	if !IsRelease() {
		m.setStatus("开发版本，不支持自动更新")
		return nil
	}
	m.setStatus("正在检查更新…")
	latest, err := m.Client.Latest(ctx)
	if err != nil {
		if errors.Is(err, ErrBadSignature) {
			m.setStatus("更新清单签名无效，已拒绝")
		} else {
			m.setStatus("检查更新失败")
		}
		return err
	}
	// Equal and older versions are both ignored: never downgrade.
	if !Newer(latest.Version, Version) {
		m.setStatus("已是最新版本")
		return nil
	}
	if r, ok := LastResult(m.DataDir); ok && !manual && !r.OK && r.Version == latest.Version {
		m.setStatus(latest.Version + " 曾安装失败，请手动检查更新重试")
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	in, err := Detect(exe)
	if err != nil {
		m.setStatus("发现新版本 " + latest.Version + "：" + err.Error())
		return nil
	}
	m.setStatus("正在下载 " + latest.Version + "…")
	staged, err := m.Client.Stage(ctx, latest, in)
	if err != nil {
		m.setStatus("更新到 " + latest.Version + " 失败")
		return err
	}
	err = SpawnWatchdog(m.DataDir, Plan{
		Install:    in,
		Staged:     staged,
		From:       Version,
		To:         latest.Version,
		Args:       m.Args,
		ParentPID:  os.Getpid(),
		UserPaused: m.UserPaused(),
	})
	if err != nil {
		_ = os.RemoveAll(in.workDir())
		m.setStatus("更新到 " + latest.Version + " 失败")
		return err
	}
	restarting = true
	m.setStatus("正在重启以完成更新…")
	m.Restart()
	return nil
}
