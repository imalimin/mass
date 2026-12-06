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
	return runCommandProcessWithOptions(ctx, cmd, maxOutput, resource.CommandOptions{})
}

func runCommandProcessWithOptions(ctx context.Context, cmd *exec.Cmd, maxOutput int, opts resource.CommandOptions) (resource.CommandOutput, error) {
	var out resource.CommandOutput
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killGroup(cmd.Process.Pid) }
	// A child that keeps an output descriptor open must not hold up Wait.
	cmd.WaitDelay = time.Second

	useSpill := opts.SpillTempDir != "" && opts.InlineLimit > 0
	var stdoutBuf, stderrBuf *outputBuffer
	var stdoutSpill, stderrSpill *spillStreamBuffer
	if useSpill {
		stdoutSpill = newSpillStreamBuffer(int64(maxOutput), opts.SpillTempDir, opts.InlineLimit)
		stderrSpill = newSpillStreamBuffer(int64(maxOutput), opts.SpillTempDir, opts.InlineLimit)
		cmd.Stdout, cmd.Stderr = stdoutSpill, stderrSpill
	} else {
		stdoutBuf, stderrBuf = &outputBuffer{limit: maxOutput}, &outputBuffer{limit: maxOutput}
		cmd.Stdout, cmd.Stderr = stdoutBuf, stderrBuf
	}

	if err := cmd.Start(); err != nil {
		return out, err
	}
	out.Started = true
	err := cmd.Wait()
	_ = killGroup(cmd.Process.Pid)

	if useSpill {
		so := stdoutSpill.finalize()
		se := stderrSpill.finalize()
		out.Stdout = so.text
		out.StdoutSpillFile = so.spillFile
		out.StdoutHead = so.head
		out.StdoutTail = so.tail
		out.StdoutBytes = so.totalBytes
		out.StdoutLines = so.totalLines
		out.StdoutSHA256 = so.sha256Hex
		out.StdoutTruncated = so.captureTruncated

		out.Stderr = se.text
		out.StderrSpillFile = se.spillFile
		out.StderrHead = se.head
		out.StderrTail = se.tail
		out.StderrBytes = se.totalBytes
		out.StderrLines = se.totalLines
		out.StderrSHA256 = se.sha256Hex
		out.StderrTruncated = se.captureTruncated

		out.Truncated = so.spillFile != "" || se.spillFile != "" || so.captureTruncated || se.captureTruncated || errors.Is(err, exec.ErrWaitDelay)
	} else {
		out.Stdout, out.Stderr = stdoutBuf.buffer.String(), stderrBuf.buffer.String()
		out.StdoutTruncated, out.StderrTruncated = stdoutBuf.truncated, stderrBuf.truncated
		out.Truncated = stdoutBuf.truncated || stderrBuf.truncated || errors.Is(err, exec.ErrWaitDelay)
	}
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
