package update

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// verifyCodeIdentity requires the new bundle to be intact and, when the current
// app is certificate-signed, to satisfy the current designated requirement so
// that macOS keeps the screen-recording grant. Ad-hoc builds have a per-build
// identity and are only checked for integrity.
func verifyCodeIdentity(ctx context.Context, current, staged string) error {
	if out, err := exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "--deep", "--strict", staged).CombinedOutput(); err != nil {
		return fmt.Errorf("update: new app has a broken code signature: %s", strings.TrimSpace(string(out)))
	}
	req, err := designatedRequirement(ctx, current)
	if err != nil || !strings.Contains(req, "certificate") {
		return nil
	}
	out, err := exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "-R="+req, staged).CombinedOutput()
	if err != nil {
		return fmt.Errorf("update: new app is signed by a different identity: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

func designatedRequirement(ctx context.Context, app string) (string, error) {
	out, err := exec.CommandContext(ctx, "/usr/bin/codesign", "-d", "-r-", app).Output()
	if err != nil {
		return "", err
	}
	_, req, ok := strings.Cut(string(out), "designated => ")
	if !ok {
		return "", fmt.Errorf("no designated requirement")
	}
	return strings.TrimSpace(req), nil
}

func atomicSwap(a, b string) error { return unix.RenamexNp(a, b, unix.RENAME_SWAP) }

func detach(cmd *exec.Cmd)      { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
func hideWindow(_ *exec.Cmd)    {}
func processAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// launch starts the installed app. LaunchServices is preferred so the app is
// its own responsible process for privacy permissions; secrets provided through
// the environment force a direct exec instead of appearing on a command line.
func launch(in Install, args []string) error {
	var env []string
	direct := false
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "SCREENLOG_") {
			continue
		}
		if strings.HasPrefix(kv, "SCREENLOG_MASTER_KEY=") || strings.HasPrefix(kv, "SCREENLOG_SERVER_TOKEN=") {
			direct = true
		}
		env = append(env, "--env", kv)
	}
	if direct {
		return startDetached(in.Exe(in.Target), args)
	}
	openArgs := append([]string{"-n", "-g"}, env...)
	openArgs = append(openArgs, in.Target)
	if len(args) > 0 {
		openArgs = append(append(openArgs, "--args"), args...)
	}
	return exec.Command("/usr/bin/open", openArgs...).Run()
}
