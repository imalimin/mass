package gates

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/imalimin/mass/pkg/harness/core"
)

const (
	maxRecentErrorHashes    = 10
	maxRecentVerifierHashes = 6
)

var (
	reTimestamp = regexp.MustCompile(`(?i)\b\d{4}-\d{2}-\d{2}[t ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:z|[+-]\d{2}:?\d{2})?\b|\b\d{2}:\d{2}:\d{2}(?:\.\d+)?\b`)
	reHexAddr   = regexp.MustCompile(`\b0x[0-9a-fA-F]{4,}\b`)
	reTmpSuffix = regexp.MustCompile(`/tmp/[A-Za-z0-9._/-]+`)
	reLineCol   = regexp.MustCompile(`:\d+(?::\d+)?\b`)
	reSpaces    = regexp.MustCompile(`\s+`)
)

// FactTracker deterministically maintains factual run state for Gate evaluation.
// Driven strongly-typed by loop.Executor, guaranteeing zero sub-agent contamination.
type FactTracker struct {
	mu           sync.Mutex
	snap         RunSnapshot
	sourceSet    map[string]bool
	testSet      map[string]bool
	mainInputAcc int64
}

// NewFactTracker initializes a FactTracker for a root Run.
func NewFactTracker(maxSteps int, maxContextWindow, maxRunOutputTokens int64, originalInstruction string) *FactTracker {
	return &FactTracker{
		snap: RunSnapshot{
			MaxSteps:            maxSteps,
			MaxContextWindow:    maxContextWindow,
			MaxRunOutputTokens:  maxRunOutputTokens,
			OriginalInstruction: originalInstruction,
		},
		sourceSet: map[string]bool{},
		testSet:   map[string]bool{},
	}
}

// OnModelReply records main-agent token accounting after a succeeded model call.
func (f *FactTracker) OnModelReply(step int, reply core.ModelReply, totalUsage core.Usage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snap.Step = step
	if reply.Usage.Input != nil {
		f.snap.LastPromptTokens = *reply.Usage.Input
		f.mainInputAcc += *reply.Usage.Input
	}
	f.snap.MainOutputTokens += outputTokensOf(reply.Usage)
	f.syncUsageLocked(totalUsage)
}

// EnsureInstruction seeds OriginalInstruction from the latest projected user message
// if it was not already supplied via RunRequest.InitialInput (e.g. MASS host runs).
func (f *FactTracker) EnsureInstruction(msgs []core.Message) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.snap.OriginalInstruction != "" {
		return
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" && strings.TrimSpace(msgs[i].Content) != "" &&
			!strings.HasPrefix(strings.TrimSpace(msgs[i].Content), "<system-reminder") {
			f.snap.OriginalInstruction = msgs[i].Content
			return
		}
	}
}

// SyncUsage refreshes global aggregated token counters (e.g. after Gate Sub-agent spend).
func (f *FactTracker) SyncUsage(totalUsage core.Usage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncUsageLocked(totalUsage)
}

func (f *FactTracker) syncUsageLocked(totalUsage core.Usage) {
	if totalUsage.Input != nil {
		f.snap.TotalInputTokens = *totalUsage.Input
	} else if f.mainInputAcc > f.snap.TotalInputTokens {
		f.snap.TotalInputTokens = f.mainInputAcc
	}
	if out := outputTokensOf(totalUsage); out > 0 {
		f.snap.TotalOutputTokens = out
	} else if f.snap.MainOutputTokens > f.snap.TotalOutputTokens {
		f.snap.TotalOutputTokens = f.snap.MainOutputTokens
	}
}

func outputTokensOf(u core.Usage) int64 {
	if u.Output != nil {
		return *u.Output
	}
	if u.ReasoningTokens != nil {
		return *u.ReasoningTokens
	}
	return 0
}

// OnStepToolsCompleted updates step-level and cumulative factual state once all
// tools in a step finish executing.
func (f *FactTracker) OnStepToolsCompleted(step int, facts []ToolExecFact, totalUsage core.Usage) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.snap.Step = step
	f.syncUsageLocked(totalUsage)

	f.snap.StepTools = append([]ToolExecFact(nil), facts...)
	f.snap.LastCallID = ""
	f.snap.StepHadError = false
	f.snap.StepHadSourceEdit = false
	f.snap.StepHadTestPass = false
	f.snap.StepHadTestFail = false
	f.snap.LastStderrHash = ""

	if len(facts) == 0 {
		return
	}
	f.snap.LastCallID = facts[len(facts)-1].CallID

	sawReadOnly := false
	sawNonReadOnly := false

	for _, fact := range facts {
		// Record failure/non-zero exit hashes.
		failed := fact.Status == "failed" || (fact.ExitCode != nil && *fact.ExitCode != 0)
		if failed {
			f.snap.StepHadError = true
			sig := fact.Stderr
			if strings.TrimSpace(sig) == "" {
				sig = fact.ToolName + ":" + fact.ErrorCode
			}
			h := NormalizeErrorHash(sig)
			f.snap.LastStderrHash = h
			f.appendErrorHashLocked(h)
		}

		switch fact.ToolName {
		case core.CompactContextTool, "update_plan", "ask_user":
			// Neutral housekeeping tools: neither increment nor reset ReadOnlyStreak.
			continue

		case core.ReadFileTool, core.GlobTool, core.GrepTool, ReadOnlyCommandToolName, "web_search", "web_fetch":
			sawReadOnly = true

		case core.SubagentTool:
			mode, _ := fact.Args["mode"].(string)
			if mode == "" || mode == core.SubagentModeReadOnly {
				sawReadOnly = true
			} else {
				sawNonReadOnly = true
			}

		case core.WriteFileTool, core.EditFileTool:
			sawNonReadOnly = true
			if fact.Status == "completed" && fact.TargetPath != "" {
				if isTestOrTempPath(fact.TargetPath) {
					f.addTestFileLocked(fact.TargetPath)
				} else {
					f.addSourceFileLocked(fact.TargetPath)
					f.snap.LastSourceEditStep = step
					f.snap.StepHadSourceEdit = true
				}
			}

		case core.CommandTool:
			cmd := extractCommandString(fact.Args)
			switch classifyCommand(cmd) {
			case cmdKindTest:
				sawNonReadOnly = true
				f.snap.LastTestStep = step
				if fact.ExitCode != nil {
					code := *fact.ExitCode
					f.snap.LastTestExitCode = &code
					if code != 0 {
						f.snap.StepHadTestFail = true
						if len(f.snap.EditedSourceFiles) == 0 {
							f.snap.HasFailingRepro = true
						}
					} else {
						f.snap.StepHadTestPass = true
					}
				} else {
					f.snap.LastTestExitCode = nil
				}
			case cmdKindSourceWrite:
				sawNonReadOnly = true
				if fact.Status == "completed" {
					f.snap.LastSourceEditStep = step
					f.snap.StepHadSourceEdit = true
				}
			case cmdKindOtherWrite:
				sawNonReadOnly = true
			default:
				sawReadOnly = true
			}

		default:
			sawNonReadOnly = true
		}
	}

	if sawNonReadOnly {
		f.snap.ReadOnlyStreak = 0
	} else if sawReadOnly {
		f.snap.ReadOnlyStreak++
	}
}

// RecordStopBlock increments BeforeStop block telemetry and records the verifier hash.
func (f *FactTracker) RecordStopBlock(verifierHash, evidence string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snap.StopBlockCount++
	if evidence != "" {
		f.snap.LastVerifierEvidence = evidence
	}
	if verifierHash != "" {
		f.snap.RecentVerifierHashes = append(f.snap.RecentVerifierHashes, verifierHash)
		if len(f.snap.RecentVerifierHashes) > maxRecentVerifierHashes {
			f.snap.RecentVerifierHashes = f.snap.RecentVerifierHashes[len(f.snap.RecentVerifierHashes)-maxRecentVerifierHashes:]
		}
	}
}

// Snapshot returns a copy of the current RunSnapshot safe for read-only gate evaluation.
func (f *FactTracker) Snapshot() RunSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := f.snap
	cp.StepTools = append([]ToolExecFact(nil), f.snap.StepTools...)
	cp.EditedSourceFiles = append([]string(nil), f.snap.EditedSourceFiles...)
	cp.EditedTestFiles = append([]string(nil), f.snap.EditedTestFiles...)
	cp.RecentErrorHashes = append([]string(nil), f.snap.RecentErrorHashes...)
	cp.RecentVerifierHashes = append([]string(nil), f.snap.RecentVerifierHashes...)
	if f.snap.LastTestExitCode != nil {
		v := *f.snap.LastTestExitCode
		cp.LastTestExitCode = &v
	}
	return cp
}

func (f *FactTracker) addSourceFileLocked(path string) {
	norm := filepath.ToSlash(strings.TrimSpace(path))
	if norm == "" || f.sourceSet[norm] {
		return
	}
	f.sourceSet[norm] = true
	f.snap.EditedSourceFiles = append(f.snap.EditedSourceFiles, norm)
}

func (f *FactTracker) addTestFileLocked(path string) {
	norm := filepath.ToSlash(strings.TrimSpace(path))
	if norm == "" || f.testSet[norm] {
		return
	}
	f.testSet[norm] = true
	f.snap.EditedTestFiles = append(f.snap.EditedTestFiles, norm)
}

func (f *FactTracker) appendErrorHashLocked(h string) {
	f.snap.RecentErrorHashes = append(f.snap.RecentErrorHashes, h)
	if len(f.snap.RecentErrorHashes) > maxRecentErrorHashes {
		f.snap.RecentErrorHashes = f.snap.RecentErrorHashes[len(f.snap.RecentErrorHashes)-maxRecentErrorHashes:]
	}
}

// NormalizeErrorHash strips volatile timestamps, hex pointers, temp paths, and
// line numbers before returning a truncated SHA-256 hex digest.
func NormalizeErrorHash(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = reTimestamp.ReplaceAllString(s, "<ts>")
	s = reHexAddr.ReplaceAllString(s, "<hex>")
	s = reTmpSuffix.ReplaceAllString(s, "<tmp>")
	s = reLineCol.ReplaceAllString(s, ":<n>")
	s = reSpaces.ReplaceAllString(s, " ")
	if len(s) > 2048 {
		s = s[:2048]
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func isTestOrTempPath(p string) bool {
	norm := strings.ToLower(filepath.ToSlash(strings.TrimSpace(p)))
	if norm == "" {
		return false
	}
	if strings.HasPrefix(norm, "/tmp/") || strings.HasPrefix(norm, "/var/tmp/") ||
		strings.HasPrefix(norm, "$tmpdir/") || strings.HasPrefix(norm, "${tmpdir}/") {
		return true
	}
	base := filepath.Base(norm)
	if base == ".gitignore" || strings.HasSuffix(base, ".md") || strings.HasSuffix(base, ".txt") {
		return true
	}
	if strings.Contains(base, "repro") || strings.HasPrefix(base, "test_") || strings.Contains(base, "_test.") ||
		strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") {
		return true
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == "tests" || seg == "test" || seg == "__tests__" || seg == "testdata" {
			return true
		}
	}
	return false
}

func extractCommandString(args map[string]any) string {
	cmd, _ := args["command"].(string)
	if rawArgs, ok := args["args"].([]any); ok && len(rawArgs) > 0 {
		parts := make([]string, 0, len(rawArgs)+1)
		parts = append(parts, cmd)
		for _, a := range rawArgs {
			if s, ok := a.(string); ok {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, " ")
	}
	return cmd
}

type commandKind int

const (
	cmdKindReadOnly commandKind = iota
	cmdKindTest
	cmdKindSourceWrite
	cmdKindOtherWrite
)

func classifyCommand(cmd string) commandKind {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return cmdKindReadOnly
	}
	// Check test/repro first because commands like `pytest ...` or `python repro.py`
	// are classified as non-read-only by ValidateReadOnlyCommand.
	if isTestOrReproCommand(trimmed) {
		return cmdKindTest
	}
	if ValidateReadOnlyCommand(trimmed) == nil {
		return cmdKindReadOnly
	}
	if isWorkspaceSourceWriteCommand(trimmed) {
		return cmdKindSourceWrite
	}
	return cmdKindOtherWrite
}

func isTestOrReproCommand(cmd string) bool {
	for _, seg := range splitShellSegments(cmd) {
		tokens := splitFieldsQuoted(seg)
		idx := 0
		for idx < len(tokens) && isEnvAssignment(tokens[idx]) {
			idx++
		}
		if idx >= len(tokens) {
			continue
		}
		bin := strings.ToLower(baseCmdName(tokens[idx]))
		rest := tokens[idx+1:]
		switch bin {
		case "pytest", "py.test", "vitest", "jest", "mocha", "rspec", "phpunit", "ctest", "tox", "nox", "bats", "nose2":
			return true
		case "go":
			if len(rest) > 0 && (rest[0] == "test" || rest[0] == "run" || rest[0] == "vet") {
				return true
			}
		case "cargo":
			if len(rest) > 0 && (rest[0] == "test" || rest[0] == "check" || rest[0] == "clippy") {
				return true
			}
		case "npm", "pnpm", "yarn", "bun":
			if len(rest) > 0 && (rest[0] == "test" || (rest[0] == "run" && len(rest) > 1 && strings.Contains(strings.ToLower(rest[1]), "test"))) {
				return true
			}
		case "make":
			if len(rest) > 0 && (rest[0] == "test" || rest[0] == "check") {
				return true
			}
		case "mvn", "gradle", "./gradlew":
			for _, a := range rest {
				if a == "test" || a == "check" || a == "verify" {
					return true
				}
			}
		case "python", "python3", "node", "ruby", "perl", "bash", "sh":
			// Running an explicit script, unittest/pytest module, or inline -c reproduction check.
			if len(rest) > 0 {
				return true
			}
		default:
			if strings.HasPrefix(tokens[idx], "./") || strings.HasPrefix(tokens[idx], "/tmp/") {
				return true
			}
		}
	}
	return false
}

func isWorkspaceSourceWriteCommand(cmd string) bool {
	for _, seg := range splitShellSegments(cmd) {
		tokens := splitFieldsQuoted(seg)
		idx := 0
		for idx < len(tokens) && isEnvAssignment(tokens[idx]) {
			idx++
		}
		if idx >= len(tokens) {
			continue
		}
		bin := baseCmdName(tokens[idx])
		rest := tokens[idx+1:]
		switch bin {
		case "patch":
			return true
		case "git":
			if len(rest) > 0 && (rest[0] == "apply" || rest[0] == "checkout" || rest[0] == "restore" || rest[0] == "reset") {
				return true
			}
		case "sed":
			for _, a := range rest {
				if a == "-i" || strings.HasPrefix(a, "-i") || strings.HasPrefix(a, "--in-place") {
					return !targetsOnlyTempPath(rest)
				}
			}
		case "tee":
			return !targetsOnlyTempPath(rest)
		}
	}
	// Check explicit shell file redirection (excluding 2>&1 and /tmp/ targets).
	if hasNonTempRedirect(cmd) {
		return true
	}
	return false
}

func targetsOnlyTempPath(args []string) bool {
	sawPath := false
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		sawPath = true
		if !isTestOrTempPath(a) {
			return false
		}
	}
	return sawPath
}

func hasNonTempRedirect(cmd string) bool {
	inSingle, inDouble, escaped := false, false, false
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
			}
			continue
		}
		if ch == '\'' {
			inSingle = true
		} else if ch == '"' {
			inDouble = true
		} else if ch == '>' && !isAllowedFdDup(cmd, i) {
			j := i + 1
			if j < len(cmd) && (cmd[j] == '>' || cmd[j] == '|') {
				j++
			}
			for j < len(cmd) && (cmd[j] == ' ' || cmd[j] == '\t') {
				j++
			}
			end := j
			for end < len(cmd) && !strings.ContainsRune(" \t;|&;\n", rune(cmd[end])) {
				end++
			}
			target := strings.Trim(cmd[j:end], `"'`)
			if target != "" && target != "/dev/null" && !isTestOrTempPath(target) {
				return true
			}
		}
	}
	return false
}
