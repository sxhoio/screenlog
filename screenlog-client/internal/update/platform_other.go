//go:build !darwin && !windows

package update

import (
	"context"
	"errors"
	"os/exec"
	"syscall"
)

func verifyCodeIdentity(context.Context, string, string) error { return nil }

func atomicSwap(string, string) error { return errors.ErrUnsupported }

func detach(cmd *exec.Cmd)      { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
func hideWindow(_ *exec.Cmd)    {}
func processAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func launch(in Install, args []string) error {
	return startDetached(in.Exe(in.Target), args)
}
