package resource

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
)

type CommandOutput struct {
	ExitCode        *int   `json:"exit_code"`
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	Duration        int64  `json:"duration_ms"`
	Detail          string `json:"error_detail,omitempty"`
	Started         bool   `json:"-"`
	Truncated       bool   `json:"-"`
	StdoutTruncated bool   `json:"-"`
	StderrTruncated bool   `json:"-"`
	StdoutSpillFile string `json:"-"`
	StderrSpillFile string `json:"-"`
	StdoutHead      string `json:"-"`
	StdoutTail      string `json:"-"`
	StderrHead      string `json:"-"`
	StderrTail      string `json:"-"`
	StdoutBytes     int64  `json:"-"`
	StderrBytes     int64  `json:"-"`
	StdoutLines     int    `json:"-"`
	StderrLines     int    `json:"-"`
	StdoutSHA256    string `json:"-"`
	StderrSHA256    string `json:"-"`
}

type CommandOptions struct {
	Env           []string
	SkillDirs     map[string]string
	ToolOutputDir string
	SpillTempDir  string
	InlineLimit   int
}

type CommandService struct {
	Workspaces         Workspaces
	Content            *ContentStore
	Skills             *SkillCache
	ToolOutputs        *ToolOutputStore
	InlineBytes        int
	StderrReserveBytes int
	MaxSpillBytes      int64
	SpilledRefs        func(spaceID, sessionID string) []run.SpilledOutput
	Execute            func(context.Context, string, string, []string, int) (CommandOutput, error)
	ExecuteWithEnv     func(context.Context, string, string, []string, []string, int) (CommandOutput, error)
	ExecuteWithOptions func(context.Context, string, string, []string, CommandOptions, int) (CommandOutput, error)
	Env                func(run.Snapshot) ([]string, func(), error)
}

func (c *CommandService) inlineLimit() int {
	if c.InlineBytes > 0 {
		return c.InlineBytes
	}
	return run.DefaultToolInlineBytes
}

func (c *CommandService) stderrReserve(inline int) int {
	reserve := c.StderrReserveBytes
	if reserve == 0 && c.InlineBytes == 0 {
		reserve = run.DefaultToolStderrReserveBytes
	}
	if reserve < 0 {
		reserve = 0
	}
	if reserve > inline {
		reserve = inline
	}
	return reserve
}

func (c *CommandService) maxCaptureBytes(s run.Snapshot) int {
	if c.ToolOutputs != nil {
		maxSpill := c.MaxSpillBytes
		if maxSpill <= 0 {
			maxSpill = c.ToolOutputs.maxSpillBytes()
		}
		if maxSpill > 0 {
			return int(maxSpill)
		}
	}
	maxLog := s.Definition.ToolPolicy.MaxLogBytes
	if maxLog <= 0 {
		maxLog = 64 << 10
	}
	return min(maxLog, 64<<10)
}

func (c *CommandService) Run(ctx context.Context, s run.Snapshot, name string, args []string) (run.ToolResult, error) {
	return c.RunCall(ctx, s, "", name, args)
}

func (c *CommandService) RunCall(ctx context.Context, s run.Snapshot, callID, name string, args []string) (run.ToolResult, error) {
	commandCtx, cancel := context.WithTimeout(ctx, time.Duration(s.Definition.ToolPolicy.TimeoutMS)*time.Millisecond)
	defer cancel()
	var extraEnv []string
	if c.Env != nil {
		var cleanup func()
		var envErr error
		extraEnv, cleanup, envErr = c.Env(s)
		if envErr != nil {
			result := dataResult(CommandOutput{Detail: envErr.Error()}, "none")
			result.Status, result.Error = "failed", "command_failed"
			return result, context.Cause(ctx)
		}
		if cleanup != nil {
			defer cleanup()
		}
	}
	var skillDirs map[string]string
	if c.Skills != nil && len(s.Definition.Skills) > 0 {
		var err error
		skillDirs, err = c.Skills.Mounts(commandCtx, c.Content, s)
		if err != nil {
			result := dataResult(CommandOutput{Detail: err.Error()}, "none")
			result.Status, result.Error = "failed", "command_failed"
			return result, context.Cause(ctx)
		}
	}
	var toolOutputDir string
	if c.ToolOutputs != nil {
		var refs []run.SpilledOutput
		if c.SpilledRefs != nil {
			refs = c.SpilledRefs(s.SpaceID, s.SessionID)
		}
		if dir, err := c.ToolOutputs.PrepareSessionDir(commandCtx, s.SpaceID, s.SessionID, refs); err == nil {
			toolOutputDir = dir
		}
	}

	var out CommandOutput
	started := time.Now()
	inline := c.inlineLimit()
	maxLog := c.maxCaptureBytes(s)
	cmdOpts := CommandOptions{
		Env:           extraEnv,
		SkillDirs:     skillDirs,
		ToolOutputDir: toolOutputDir,
	}
	if toolOutputDir != "" {
		cmdOpts.SpillTempDir = toolOutputDir
		cmdOpts.InlineLimit = inline
	}
	err := c.Workspaces.With(commandCtx, s.SpaceID, s.SessionID, func(dir WorkspaceDir) error {
		var err error
		switch {
		case c.ExecuteWithOptions != nil:
			out, err = c.ExecuteWithOptions(commandCtx, dir.Root().Name(), name, args, cmdOpts, maxLog)
		case c.ExecuteWithEnv != nil:
			out, err = c.ExecuteWithEnv(commandCtx, dir.Root().Name(), name, args, extraEnv, maxLog)
		default:
			out, err = c.Execute(commandCtx, dir.Root().Name(), name, args, maxLog)
		}
		return err
	})
	// Always clean up any uncommitted spill temp files on unexpected exit.
	cleanupTemp := func(p *string) {
		if *p != "" {
			_ = os.Remove(*p)
			*p = ""
		}
	}
	defer cleanupTemp(&out.StdoutSpillFile)
	defer cleanupTemp(&out.StderrSpillFile)

	out.Duration = time.Since(started).Milliseconds()
	effect := "none"
	if out.Started {
		// The process can have written files or sent requests before exiting.
		effect = "committed"
	}
	code := ""
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		code = "command_timeout"
	case errors.Is(err, context.Canceled):
		code = "command_cancelled"
	case out.ExitCode != nil && *out.ExitCode != 0:
		code = "command_exit"
	case err != nil:
		code = "command_failed"
	}
	if err != nil {
		out.Detail = err.Error()
	}

	var spilled []run.SpilledOutput
	if c.ToolOutputs != nil || len(out.Stdout)+len(out.Stderr) > inline || out.StdoutSpillFile != "" || out.StderrSpillFile != "" {
		spilled = c.applyOutputSpillAndPreview(ctx, s, callID, &out, inline)
	}

	result := dataResult(out, effect)
	result.Complete, result.Truncated = !out.Truncated, out.Truncated
	if len(spilled) > 0 {
		result.SpilledOutputs = spilled
	}
	if code != "" {
		result.Status, result.Error = "failed", code
	}
	// A command deadline is a tool result. Cancellation of the whole Run
	// still follows the supervisor's existing lifecycle.
	return result, context.Cause(ctx)
}

func (c *CommandService) applyOutputSpillAndPreview(ctx context.Context, s run.Snapshot, callID string, out *CommandOutput, inline int) []run.SpilledOutput {
	stdoutBudget, stderrBudget := splitStreamBudgets(
		streamSize(out.Stdout, out.StdoutSpillFile, out.StdoutBytes),
		streamSize(out.Stderr, out.StderrSpillFile, out.StderrBytes),
		inline,
		c.stderrReserve(inline),
	)

	var spilled []run.SpilledOutput
	if sp, hasSpill, trunc := c.finalizeStream(ctx, s, callID, "stdout", &out.Stdout, &out.StdoutSpillFile, out.StdoutHead, out.StdoutTail, out.StdoutBytes, out.StdoutLines, out.StdoutSHA256, out.StdoutTruncated, stdoutBudget); hasSpill || trunc {
		if hasSpill {
			spilled = append(spilled, sp)
		}
		out.Truncated = true
	} else if out.StdoutTruncated {
		out.Truncated = true
	}
	if sp, hasSpill, trunc := c.finalizeStream(ctx, s, callID, "stderr", &out.Stderr, &out.StderrSpillFile, out.StderrHead, out.StderrTail, out.StderrBytes, out.StderrLines, out.StderrSHA256, out.StderrTruncated, stderrBudget); hasSpill || trunc {
		if hasSpill {
			spilled = append(spilled, sp)
		}
		out.Truncated = true
	} else if out.StderrTruncated {
		out.Truncated = true
	}
	return spilled
}

func streamSize(text, spillFile string, spillBytes int64) int64 {
	if spillFile != "" {
		return spillBytes
	}
	return int64(len(text))
}

func splitStreamBudgets(stdoutLen, stderrLen int64, total, stderrReserve int) (int, int) {
	if total <= 0 {
		return 0, 0
	}
	if stderrLen == 0 {
		return total, 0
	}
	if stdoutLen == 0 {
		return 0, total
	}
	if stderrLen <= int64(stderrReserve) {
		return total - int(stderrLen), int(stderrLen)
	}
	stdoutTarget := total - stderrReserve
	if stdoutLen <= int64(stdoutTarget) {
		return int(stdoutLen), total - int(stdoutLen)
	}
	return stdoutTarget, stderrReserve
}

func (c *CommandService) finalizeStream(
	ctx context.Context,
	s run.Snapshot,
	callID, field string,
	text *string,
	spillFile *string,
	head, tail string,
	totalBytes int64,
	totalLines int,
	sha256Hex string,
	captureTruncated bool,
	budget int,
) (run.SpilledOutput, bool, bool) {
	// Case 1: Stream was already spilled to a temp file during execution.
	if *spillFile != "" {
		tmpPath := *spillFile
		*spillFile = ""
		var sp run.SpilledOutput
		var hasSpill bool
		if c.ToolOutputs != nil {
			committed, err := c.ToolOutputs.CommitTempFile(ctx, s.SpaceID, s.SessionID, callID, field, tmpPath, totalBytes, totalLines, sha256Hex, captureTruncated)
			if err == nil {
				sp = committed
				hasSpill = true
			}
		} else {
			_ = os.Remove(tmpPath)
		}
		*text = formatSpilledHeadTail(head, tail, totalBytes, totalLines, budget, field, sp.Path, captureTruncated)
		return sp, hasSpill, true
	}

	// Case 2: Stream fit in memory, check if it exceeds its assigned preview budget.
	if len(*text) <= budget {
		return run.SpilledOutput{}, false, false
	}

	raw := *text
	var sp run.SpilledOutput
	var hasSpill bool
	if c.ToolOutputs != nil {
		if saved, err := c.ToolOutputs.SaveBytes(ctx, s.SpaceID, s.SessionID, callID, field, []byte(raw), captureTruncated); err == nil {
			sp = saved
			hasSpill = true
		}
	}
	marker := buildOmissionMarker(field, int64(len(raw)-budget), 0, sp.Path, captureTruncated)
	*text = FormatHeadTailPreview(raw, budget, 30, marker)
	return sp, hasSpill, true
}

func formatSpilledHeadTail(head, tail string, totalBytes int64, totalLines, budget int, field, relPath string, captureTruncated bool) string {
	if budget <= 0 {
		return ""
	}
	marker := buildOmissionMarker(field, max(int64(0), totalBytes-int64(budget)), totalLines, relPath, captureTruncated)
	avail := budget - len(marker)
	if avail <= 64 {
		return TruncateUTF8Suffix(tail, budget)
	}
	headBudget := avail * 30 / 100
	tailBudget := avail - headBudget
	h := TruncateUTF8Prefix(head, headBudget)
	t := TruncateUTF8Suffix(tail, tailBudget)
	var b strings.Builder
	b.Grow(len(h) + len(marker) + len(t))
	b.WriteString(h)
	b.WriteString(marker)
	b.WriteString(t)
	return b.String()
}

func buildOmissionMarker(field string, omittedBytes int64, totalLines int, relPath string, captureTruncated bool) string {
	var parts []string
	if omittedBytes > 0 {
		parts = append(parts, fmt.Sprintf("%d bytes omitted", omittedBytes))
	}
	if totalLines > 0 {
		parts = append(parts, fmt.Sprintf("%d total lines", totalLines))
	}
	if captureTruncated {
		parts = append(parts, "capture limit reached")
	}
	summary := strings.Join(parts, ", ")
	if relPath != "" {
		if summary != "" {
			return fmt.Sprintf("\n... [truncated %s: %s; full output saved to $%s/%s] ...\n", field, summary, run.SessionDirEnv, relPath)
		}
		return fmt.Sprintf("\n... [truncated %s; full output saved to $%s/%s] ...\n", field, run.SessionDirEnv, relPath)
	}
	if summary != "" {
		return fmt.Sprintf("\n... [truncated %s: %s] ...\n", field, summary)
	}
	return fmt.Sprintf("\n... [truncated %s] ...\n", field)
}
