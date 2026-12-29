package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Install describes what an update replaces on this machine.
type Install struct {
	// Target is the unit that gets swapped: ScreenLog.app on macOS, the
	// executable on Windows.
	Target string `json:"target"`
	// ExeRel is the executable path relative to Target ("" when Target is it).
	ExeRel   string `json:"exe_rel"`
	Platform string `json:"platform"`
}

// Exe returns the executable inside root, which is Target or a staged copy.
func (in Install) Exe(root string) string {
	return filepath.Join(root, in.ExeRel)
}

// Detect reports how the running executable is installed. It returns an error
// (with a user-facing Chinese message) when in-place updating is not possible.
func Detect(exe string) (Install, error) {
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	switch runtime.GOOS {
	case "darwin":
		macos := filepath.Dir(exe)
		contents := filepath.Dir(macos)
		app := filepath.Dir(contents)
		if filepath.Base(macos) != "MacOS" || filepath.Base(contents) != "Contents" || !strings.HasSuffix(app, ".app") {
			return Install{}, errors.New("当前不是从 ScreenLog.app 运行，无法自动更新")
		}
		if strings.HasPrefix(app, "/Volumes/") || strings.Contains(app, "/AppTranslocation/") {
			return Install{}, errors.New("请先把 ScreenLog 拖到“应用程序”文件夹再打开，才能自动更新")
		}
		return Install{Target: app, ExeRel: filepath.Join("Contents", "MacOS", filepath.Base(exe)), Platform: PlatformDarwin}, nil
	case "windows":
		return Install{Target: exe, Platform: PlatformWindows}, nil
	}
	return Install{}, errors.New("此系统暂不支持自动更新")
}

// workDir sits next to the target so that renames stay on one volume.
func (in Install) workDir() string {
	return filepath.Join(filepath.Dir(in.Target), ".screenlog-update")
}

// Stage downloads, verifies and unpacks a release next to the install and
// returns the staged replacement for Target. Nothing installed is modified.
func (c *Client) Stage(ctx context.Context, m Manifest, in Install) (staged string, err error) {
	asset, ok := m.Assets[in.Platform]
	if !ok {
		return "", fmt.Errorf("update: release %s has no package for %s", m.Version, in.Platform)
	}
	work := in.workDir()
	if err := os.RemoveAll(work); err != nil {
		return "", err
	}
	if err := os.MkdirAll(work, 0o700); err != nil {
		return "", fmt.Errorf("安装目录不可写，无法自动更新: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(work)
		}
	}()
	archive := filepath.Join(work, "package.zip")
	if err := c.Download(ctx, asset, archive); err != nil {
		return "", err
	}
	unpack := filepath.Join(work, "new")
	if err := extractZip(archive, unpack); err != nil {
		return "", err
	}
	_ = os.Remove(archive)
	staged = filepath.Join(unpack, filepath.Base(in.Target))
	if err := verifyStaged(ctx, in, staged, m.Version); err != nil {
		return "", err
	}
	return staged, nil
}

// verifyStaged checks the unpacked package actually runs, reports the promised
// version, and (on macOS) keeps the code-signing identity TCC grants rely on.
func verifyStaged(ctx context.Context, in Install, staged, version string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	exe := in.Exe(staged)
	if err := os.Chmod(exe, 0o755); err != nil {
		return fmt.Errorf("update: package has no executable: %w", err)
	}
	if err := verifyCodeIdentity(ctx, in.Target, staged); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, exe, "version")
	hideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("update: new version does not start: %w", err)
	}
	if got := strings.Fields(string(out)); len(got) == 0 || got[len(got)-1] != version {
		return fmt.Errorf("update: package reports %q, manifest says %s", strings.TrimSpace(string(out)), version)
	}
	return nil
}
