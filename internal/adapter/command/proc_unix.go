//go:build unix

package command

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/imalimin/mass/internal/resource"
)

func runCommandProcess(ctx context.Context, cmd *exec.Cmd, maxOutput int) (resource.CommandOutput, error) {
	var out resource.CommandOutput
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killGroup(cmd.Process.Pid) }
	// A child that keeps an output descriptor open must not hold up Wait.
	cmd.WaitDelay = time.Second
	stdout, stderr := &outputBuffer{limit: maxOutput}, &outputBuffer{limit: maxOutput}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Start(); err != nil {
		return out, err
	}
	out.Started = true
	err := cmd.Wait()
	_ = killGroup(cmd.Process.Pid)
	out.Stdout, out.Stderr = stdout.buffer.String(), stderr.buffer.String()
	out.Truncated = stdout.truncated || stderr.truncated || errors.Is(err, exec.ErrWaitDelay)
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	if code := cmd.ProcessState.ExitCode(); code >= 0 {
		out.ExitCode = &code
	}
	return out, err
}

func killGroup(pid int) error {
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != syscall.ESRCH {
		return err
	}
	return os.ErrProcessDone
}
