package gates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/imalimin/mass/pkg/harness/core"
)

const ReadOnlyCommandToolName = "read_only_command"

// ErrUnsafeReadOnlyCommand is returned when a shell command fails read-only validation.
var ErrUnsafeReadOnlyCommand = errors.New("unsafe_read_only_command")

// ValidateReadOnlyCommand rejects shell commands containing write redirections,
// command substitution, or known mutating/arbitrary-execution commands.
func ValidateReadOnlyCommand(cmd string) error {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return fmt.Errorf("%w: empty command", ErrUnsafeReadOnlyCommand)
	}
	if strings.ContainsAny(trimmed, "\x00") {
		return fmt.Errorf("%w: null byte not allowed", ErrUnsafeReadOnlyCommand)
	}

	// Scan for unquoted dangerous shell syntax: write redirections and command substitutions.
	if err := checkShellSyntax(trimmed); err != nil {
		return err
	}

	segments := splitShellSegments(trimmed)
	if len(segments) == 0 {
		return fmt.Errorf("%w: empty command segment", ErrUnsafeReadOnlyCommand)
	}
	for _, seg := range segments {
		if err := validateSegment(seg); err != nil {
			return err
		}
	}
	return nil
}

func checkShellSyntax(cmd string) error {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if escaped {
			escaped = false
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if inDouble {
			if ch == '"' {
				inDouble = false
				continue
			}
			// Command substitution still executes inside double quotes.
			if ch == '`' {
				return fmt.Errorf("%w: backtick command substitution forbidden", ErrUnsafeReadOnlyCommand)
			}
			if ch == '$' && i+1 < len(cmd) && cmd[i+1] == '(' {
				return fmt.Errorf("%w: $() command substitution forbidden", ErrUnsafeReadOnlyCommand)
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '`':
			return fmt.Errorf("%w: backtick command substitution forbidden", ErrUnsafeReadOnlyCommand)
		case '$':
			if i+1 < len(cmd) && cmd[i+1] == '(' {
				return fmt.Errorf("%w: $() command substitution forbidden", ErrUnsafeReadOnlyCommand)
			}
		case '<':
			if i+1 < len(cmd) && (cmd[i+1] == '>' || cmd[i+1] == '(') {
				return fmt.Errorf("%w: read-write redirect or process substitution forbidden", ErrUnsafeReadOnlyCommand)
			}
		case '>':
			if i+1 < len(cmd) && cmd[i+1] == '(' {
				return fmt.Errorf("%w: process substitution forbidden", ErrUnsafeReadOnlyCommand)
			}
			// Allow harmless fd-to-fd dup like 2>&1 or >&2 or 1>&2.
			if isAllowedFdDup(cmd, i) {
				continue
			}
			return fmt.Errorf("%w: output redirection forbidden", ErrUnsafeReadOnlyCommand)
		}
	}
	if inSingle || inDouble {
		return fmt.Errorf("%w: unterminated quote", ErrUnsafeReadOnlyCommand)
	}
	return nil
}

func isAllowedFdDup(cmd string, gtIdx int) bool {
	if gtIdx+2 >= len(cmd) || cmd[gtIdx+1] != '&' {
		return false
	}
	target := cmd[gtIdx+2]
	if target != '1' && target != '2' {
		return false
	}
	if gtIdx+3 < len(cmd) {
		next := cmd[gtIdx+3]
		if next != ' ' && next != '\t' && next != ';' && next != '|' && next != '&' && next != '\n' {
			return false
		}
	}
	return true
}

func splitShellSegments(cmd string) []string {
	var segs []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	escaped := false

	flush := func() {
		s := strings.TrimSpace(cur.String())
		if s != "" {
			segs = append(segs, s)
		}
		cur.Reset()
	}

	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if inSingle {
			cur.WriteByte(ch)
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if ch == '\\' {
			cur.WriteByte(ch)
			escaped = true
			continue
		}
		if inDouble {
			cur.WriteByte(ch)
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
			cur.WriteByte(ch)
		case '"':
			inDouble = true
			cur.WriteByte(ch)
		case ';', '\n':
			flush()
		case '|':
			flush()
			if i+1 < len(cmd) && cmd[i+1] == '|' {
				i++
			}
		case '&':
			if i+1 < len(cmd) && cmd[i+1] == '&' {
				flush()
				i++
			} else if i > 0 && cmd[i-1] == '>' {
				cur.WriteByte(ch)
			} else {
				// Backgrounding or &> redirect.
				return nil
			}
		default:
			cur.WriteByte(ch)
		}
	}
	flush()
	return segs
}

func splitFieldsQuoted(seg string) []string {
	var fields []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	escaped := false
	hasToken := false

	for i := 0; i < len(seg); i++ {
		ch := seg[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			hasToken = true
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(ch)
			}
			hasToken = true
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if inDouble {
			if ch == '"' {
				inDouble = false
			} else {
				cur.WriteByte(ch)
			}
			hasToken = true
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
			hasToken = true
		case '"':
			inDouble = true
			hasToken = true
		case ' ', '\t':
			if hasToken {
				fields = append(fields, cur.String())
				cur.Reset()
				hasToken = false
			}
		default:
			cur.WriteByte(ch)
			hasToken = true
		}
	}
	if hasToken {
		fields = append(fields, cur.String())
	}
	return fields
}

func isEnvAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := tok[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func baseCmdName(tok string) string {
	if idx := strings.LastIndexByte(tok, '/'); idx >= 0 {
		return tok[idx+1:]
	}
	return tok
}

var forbiddenReadOnlyBinaries = map[string]bool{
	"rm": true, "rmdir": true, "mv": true, "cp": true, "chmod": true,
	"chown": true, "chgrp": true, "touch": true, "mkdir": true, "mkfifo": true,
	"mknod": true, "ln": true, "install": true, "truncate": true, "dd": true,
	"tee": true, "patch": true, "shred": true, "unlink": true, "sudo": true,
	"su": true, "eval": true, "exec": true, "source": true, ".": true,
	"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "fish": true, "csh": true,
	"python": true, "python3": true, "node": true, "ruby": true, "perl": true, "php": true, "lua": true,
	"npm": true, "pnpm": true, "yarn": true, "pip": true, "pip3": true, "uv": true,
	"apt": true, "apt-get": true, "apk": true, "yum": true, "dnf": true, "brew": true,
	"curl": true, "wget": true, "nc": true, "ncat": true, "ssh": true, "scp": true, "rsync": true,
	"docker": true, "kubectl": true, "kill": true, "pkill": true, "killall": true,
	"systemctl": true, "service": true, "mount": true, "umount": true, "crontab": true,
	"make": true, "cmake": true, "ninja": true, "gcc": true, "g++": true, "clang": true, "rustc": true,
	"pytest": true, "go": true, "cargo": true,
}

func validateSegment(seg string) error {
	tokens := splitFieldsQuoted(seg)
	if len(tokens) == 0 {
		return nil
	}
	// Strip leading VAR=val env assignments.
	idx := 0
	for idx < len(tokens) && isEnvAssignment(tokens[idx]) {
		idx++
	}
	if idx >= len(tokens) {
		return nil
	}
	// Strip benign wrapper commands (command, nice, timeout).
	for idx < len(tokens) {
		name := baseCmdName(tokens[idx])
		switch name {
		case "command":
			idx++
		case "env":
			idx++
			for idx < len(tokens) && (strings.HasPrefix(tokens[idx], "-") || isEnvAssignment(tokens[idx])) {
				idx++
			}
		case "timeout":
			idx++
			for idx < len(tokens) && strings.HasPrefix(tokens[idx], "-") {
				idx++
			}
			if idx < len(tokens) {
				idx++ // duration
			}
		default:
			goto donePrefix
		}
	}
donePrefix:
	if idx >= len(tokens) {
		return nil
	}
	rawCmd := tokens[idx]
	if strings.HasPrefix(rawCmd, "./") || strings.HasPrefix(rawCmd, "../") ||
		strings.HasPrefix(rawCmd, "/tmp/") || strings.HasPrefix(rawCmd, "/var/tmp/") {
		return fmt.Errorf("%w: local executable %q is not permitted in read-only mode", ErrUnsafeReadOnlyCommand, rawCmd)
	}
	cmd := baseCmdName(rawCmd)
	args := tokens[idx+1:]

	switch cmd {
	case "git":
		return validateReadOnlyGit(args)
	case "sed":
		for _, a := range args {
			if a == "-i" || strings.HasPrefix(a, "-i") || strings.HasPrefix(a, "--in-place") {
				return fmt.Errorf("%w: sed in-place edit forbidden", ErrUnsafeReadOnlyCommand)
			}
		}
		return nil
	case "find":
		for _, a := range args {
			switch a {
			case "-delete", "-exec", "-execdir", "-ok", "-okdir", "-fprint", "-fprint0", "-fprintf", "-fls":
				return fmt.Errorf("%w: find %s forbidden", ErrUnsafeReadOnlyCommand, a)
			}
		}
		return nil
	case "awk", "gawk", "mawk", "nawk":
		for _, a := range args {
			if strings.Contains(a, "system(") || strings.Contains(a, "getline") || strings.Contains(a, ">") {
				return fmt.Errorf("%w: awk side-effect construct forbidden", ErrUnsafeReadOnlyCommand)
			}
		}
		return nil
	case "xargs":
		return fmt.Errorf("%w: xargs forbidden in read-only mode", ErrUnsafeReadOnlyCommand)
	case "go":
		if len(args) > 0 {
			switch args[0] {
			case "version", "env", "doc", "list":
				return nil
			}
		}
		return fmt.Errorf("%w: go %v forbidden in read-only mode", ErrUnsafeReadOnlyCommand, args)
	case "cargo":
		if len(args) > 0 && (args[0] == "metadata" || args[0] == "--version") {
			return nil
		}
		return fmt.Errorf("%w: cargo %v forbidden in read-only mode", ErrUnsafeReadOnlyCommand, args)
	}

	if forbiddenReadOnlyBinaries[cmd] {
		return fmt.Errorf("%w: command %q is not permitted in read-only mode", ErrUnsafeReadOnlyCommand, cmd)
	}
	return nil
}

func validateReadOnlyGit(args []string) error {
	// Skip global git flags like -C <dir>, --no-pager, -c k=v.
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree" {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-") {
			i++
			continue
		}
		break
	}
	if i >= len(args) {
		return nil
	}
	sub := args[i]
	rest := args[i+1:]
	switch sub {
	case "status", "diff", "log", "show", "rev-parse", "ls-files", "ls-tree", "blame", "grep", "describe", "shortlog", "cat-file", "merge-base":
		return nil
	case "branch":
		for _, a := range rest {
			if a == "-d" || a == "-D" || a == "-m" || a == "-M" || a == "-c" || a == "-C" || a == "--delete" || a == "--move" || a == "--copy" {
				return fmt.Errorf("%w: mutating git branch flag %s forbidden", ErrUnsafeReadOnlyCommand, a)
			}
		}
		return nil
	default:
		return fmt.Errorf("%w: git subcommand %q is not read-only", ErrUnsafeReadOnlyCommand, sub)
	}
}

// DefaultEnvProbe wraps a core.Environment as a read-only EnvProbe.
type DefaultEnvProbe struct {
	Env     core.Environment
	Timeout time.Duration
}

// NewEnvProbe constructs a read-only EnvProbe backed by env.
func NewEnvProbe(env core.Environment) EnvProbe {
	if env == nil {
		return nil
	}
	return &DefaultEnvProbe{Env: env, Timeout: 30 * time.Second}
}

func (p *DefaultEnvProbe) ReadFile(ctx context.Context, path string) (string, error) {
	if p == nil || p.Env == nil {
		return "", core.ErrUnavailable
	}
	resp, err := p.Env.ReadFile(ctx, core.ReadFileReq{Path: path})
	if err != nil {
		return "", err
	}
	return resp.Content, nil
}

func (p *DefaultEnvProbe) ExecReadOnly(ctx context.Context, cmd string) (string, string, int, error) {
	if p == nil || p.Env == nil {
		return "", "", -1, core.ErrUnavailable
	}
	if err := ValidateReadOnlyCommand(cmd); err != nil {
		return "", "", -1, err
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	resp, err := p.Env.Exec(ctx, core.ExecReq{
		Command:  cmd,
		UseShell: true,
		Timeout:  timeout,
	})
	exitCode := -1
	if resp.ExitCode != nil {
		exitCode = *resp.ExitCode
	}
	return resp.Stdout, resp.Stderr, exitCode, err
}

// readOnlyCommandTool wraps core.Environment.Exec behind ValidateReadOnlyCommand so
// Gate sub-agents with EnableReadOnlyExec=true never receive raw stdtools.run_command.
type readOnlyCommandTool struct {
	env     core.Environment
	timeout time.Duration
}

// NewReadOnlyCommandTool constructs a restricted read-only shell tool for Gate sub-agents.
func NewReadOnlyCommandTool(env core.Environment, timeout time.Duration) core.ToolHandler {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &readOnlyCommandTool{env: env, timeout: timeout}
}

func (t *readOnlyCommandTool) Spec() core.ToolSpec {
	schema, _ := json.Marshal(map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"command": map[string]any{"type": "string", "minLength": 1, "maxLength": 8192},
		},
		"required": []string{"command"},
	})
	return core.ToolSpec{
		Name:        ReadOnlyCommandToolName,
		Version:     "1",
		Description: "Run a strictly read-only inspection command (e.g., git status, git diff, ls, head, wc). Redirections, command substitution, and mutating commands are blocked.",
		Schema:      schema,
		Capabilities: core.ToolCapabilities{
			ReadOnly:        true,
			SubagentAllowed: true,
			ParallelSafe:    true,
		},
	}
}

func (t *readOnlyCommandTool) Execute(ctx context.Context, call core.ToolCall, args map[string]any) (core.ToolResult, error) {
	if t.env == nil {
		return core.ToolResult{}, core.ErrUnavailable
	}
	cmd, _ := args["command"].(string)
	if err := ValidateReadOnlyCommand(cmd); err != nil {
		data, _ := json.Marshal(map[string]string{"error_detail": err.Error()})
		return core.ToolResult{
			CallID:     call.ID,
			Status:     "failed",
			Error:      "read_only_violation",
			SideEffect: "none",
			Complete:   true,
			Data:       data,
		}, nil
	}
	resp, err := t.env.Exec(ctx, core.ExecReq{
		CallID:   call.ID,
		Command:  cmd,
		UseShell: true,
		Timeout:  t.timeout,
	})
	if err != nil && ctx.Err() != nil {
		return core.ToolResult{}, err
	}
	payload := map[string]any{
		"exit_code":   resp.ExitCode,
		"stdout":      resp.Stdout,
		"stderr":      resp.Stderr,
		"duration_ms": resp.DurationMS,
	}
	if resp.Detail != "" {
		payload["error_detail"] = resp.Detail
	} else if err != nil {
		payload["error_detail"] = err.Error()
	}
	raw, _ := json.Marshal(payload)
	res := core.ToolResult{
		CallID:     call.ID,
		Status:     "completed",
		Data:       raw,
		SideEffect: "none",
		Complete:   !resp.Truncated,
		Truncated:  resp.Truncated,
	}
	if err != nil || (resp.ExitCode != nil && *resp.ExitCode != 0) {
		res.Status = "failed"
		res.Error = "command_exit"
	}
	return res, nil
}
