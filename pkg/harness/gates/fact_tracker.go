package gates

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/imalimin/mass/pkg/harness/core"
)

const (
	maxRecentErrorHashes    = 10
	maxRecentVerifierHashes = 6
	maxReadFiles            = 30
	maxChangeRecordBytes    = 2 << 10
	maxCommandChangeBytes   = 1 << 10
	maxChangeLogBytes       = 16 << 10
	maxChangeLogRecords     = 40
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
	mu             sync.Mutex
	snap           RunSnapshot
	readSet        map[string]bool
	sourceSet      map[string]bool
	testSet        map[string]bool
	changeLogBytes int
	mainInputAcc   int64
}

// NewFactTracker initializes a FactTracker for a root Run.
func NewFactTracker(maxSteps int, maxContextWindow, maxRunOutputTokens int64, originalInstruction string) *FactTracker {
	return &FactTracker{
		snap: RunSnapshot{
			MaxSteps:            maxSteps,
			MaxContextWindow:    maxContextWindow,
			MaxRunOutputTokens:  maxRunOutputTokens,
			OriginalInstruction: originalInstruction,
			StopBlocksByGate:    map[string]int{},
		},
		readSet:   map[string]bool{},
		sourceSet: map[string]bool{},
		testSet:   map[string]bool{},
	}
}

// OnModelReply records main-agent token accounting after a succeeded model call.
// step is 0-based from loop.Executor and normalized to 1-based internally.
func (f *FactTracker) OnModelReply(step int, reply core.ModelReply, totalUsage core.Usage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snap.Step = step + 1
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
// tools in a step finish executing. step is 0-based from loop.Executor and
// stored as 1-based (step+1) in all factual step fields.
func (f *FactTracker) OnStepToolsCompleted(step int, facts []ToolExecFact, totalUsage core.Usage) {
	f.mu.Lock()
	defer f.mu.Unlock()

	stepNum := step + 1
	f.snap.Step = stepNum
	f.syncUsageLocked(totalUsage)

	f.snap.StepTools = append([]ToolExecFact(nil), facts...)
	f.snap.LastCallID = ""
	f.snap.StepHadError = false
	f.snap.StepHadSourceEdit = false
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

		case core.ReadFileTool:
			sawReadOnly = true
			if fact.Status == "completed" && fact.TargetPath != "" {
				f.addReadFileLocked(fact.TargetPath)
			}

		case core.GlobTool, core.GrepTool, ReadOnlyCommandToolName, "web_search", "web_fetch":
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
					normPath := f.addSourceFileLocked(fact.TargetPath)
					f.snap.LastSourceEditStep = stepNum
					f.snap.StepHadSourceEdit = true
					f.appendToolChangeLocked(stepNum, fact.ToolName, normPath, fact.Args)
				}
			}

		case core.CommandTool:
			cmd := extractCommandString(fact.Args)
			switch classifyCommand(cmd) {
			case cmdKindTest:
				sawNonReadOnly = true
				f.snap.LastTestStep = stepNum
				f.snap.LastVerifyStep = stepNum
				if fact.ExitCode != nil {
					code1 := *fact.ExitCode
					code2 := *fact.ExitCode
					f.snap.LastTestExitCode = &code1
					f.snap.LastVerifyExitCode = &code2
				} else {
					f.snap.LastTestExitCode = nil
					f.snap.LastVerifyExitCode = nil
				}
			case cmdKindSourceWrite:
				sawNonReadOnly = true
				if fact.Status == "completed" {
					f.snap.LastSourceEditStep = stepNum
					f.snap.StepHadSourceEdit = true
					f.appendChangeRecordLocked(ChangeRecord{
						Step:    stepNum,
						Tool:    core.CommandTool,
						Summary: truncateSummary(strings.TrimSpace(cmd), maxCommandChangeBytes),
					})
				}
			case cmdKindOtherExec:
				sawNonReadOnly = true
				f.snap.LastVerifyStep = stepNum
				if fact.ExitCode != nil {
					code := *fact.ExitCode
					f.snap.LastVerifyExitCode = &code
				} else {
					f.snap.LastVerifyExitCode = nil
				}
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

// RecordStopBlock increments both global and per-gate BeforeStop block telemetry
// and records the verifier hash.
func (f *FactTracker) RecordStopBlock(gateName, verifierHash, evidence string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snap.StopBlockCount++
	if f.snap.StopBlocksByGate == nil {
		f.snap.StopBlocksByGate = map[string]int{}
	}
	if gateName != "" {
		f.snap.StopBlocksByGate[gateName]++
	}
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
	cp.ReadFiles = append([]string(nil), f.snap.ReadFiles...)
	cp.EditedSourceFiles = append([]string(nil), f.snap.EditedSourceFiles...)
	cp.EditedTestFiles = append([]string(nil), f.snap.EditedTestFiles...)
	cp.ChangeLog = append([]ChangeRecord(nil), f.snap.ChangeLog...)
	cp.RecentErrorHashes = append([]string(nil), f.snap.RecentErrorHashes...)
	cp.RecentVerifierHashes = append([]string(nil), f.snap.RecentVerifierHashes...)
	if f.snap.LastTestExitCode != nil {
		v := *f.snap.LastTestExitCode
		cp.LastTestExitCode = &v
	}
	if f.snap.LastVerifyExitCode != nil {
		v := *f.snap.LastVerifyExitCode
		cp.LastVerifyExitCode = &v
	}
	cp.StopBlocksByGate = make(map[string]int, len(f.snap.StopBlocksByGate))
	for k, v := range f.snap.StopBlocksByGate {
		cp.StopBlocksByGate[k] = v
	}
	return cp
}

func (f *FactTracker) addReadFileLocked(path string) {
	norm := filepath.ToSlash(strings.TrimSpace(path))
	if norm == "" || f.readSet[norm] {
		return
	}
	f.readSet[norm] = true
	f.snap.ReadFiles = append(f.snap.ReadFiles, norm)
	for len(f.snap.ReadFiles) > maxReadFiles {
		evicted := f.snap.ReadFiles[0]
		f.snap.ReadFiles = f.snap.ReadFiles[1:]
		delete(f.readSet, evicted)
	}
}

func (f *FactTracker) addSourceFileLocked(path string) string {
	norm := filepath.ToSlash(strings.TrimSpace(path))
	if norm == "" {
		return ""
	}
	if !f.sourceSet[norm] {
		f.sourceSet[norm] = true
		f.snap.EditedSourceFiles = append(f.snap.EditedSourceFiles, norm)
	}
	return norm
}

func (f *FactTracker) addTestFileLocked(path string) {
	norm := filepath.ToSlash(strings.TrimSpace(path))
	if norm == "" || f.testSet[norm] {
		return
	}
	f.testSet[norm] = true
	f.snap.EditedTestFiles = append(f.snap.EditedTestFiles, norm)
}

func (f *FactTracker) appendToolChangeLocked(stepNum int, toolName, normPath string, args map[string]any) {
	switch toolName {
	case core.EditFileTool:
		summary := formatEditFileSummary(args)
		f.appendChangeRecordLocked(ChangeRecord{
			Step:    stepNum,
			Tool:    core.EditFileTool,
			Path:    normPath,
			Summary: summary,
		})
	case core.WriteFileTool:
		summary := formatWriteFileSummary(args)
		f.appendChangeRecordLocked(ChangeRecord{
			Step:    stepNum,
			Tool:    core.WriteFileTool,
			Path:    normPath,
			Summary: summary,
		})
	}
}

func (f *FactTracker) appendChangeRecordLocked(rec ChangeRecord) {
	rec.Summary = truncateSummary(rec.Summary, maxChangeRecordBytes)
	cost := len(rec.Path) + len(rec.Summary) + 32
	f.snap.ChangeLog = append(f.snap.ChangeLog, rec)
	f.changeLogBytes += cost
	for len(f.snap.ChangeLog) > 1 && (len(f.snap.ChangeLog) > maxChangeLogRecords || f.changeLogBytes > maxChangeLogBytes) {
		oldest := f.snap.ChangeLog[0]
		f.snap.ChangeLog = f.snap.ChangeLog[1:]
		f.changeLogBytes -= len(oldest.Path) + len(oldest.Summary) + 32
		if f.changeLogBytes < 0 {
			f.changeLogBytes = 0
		}
	}
}

func formatEditFileSummary(args map[string]any) string {
	rawEdits, _ := args["edits"].([]any)
	if len(rawEdits) == 0 {
		return "(edit_file applied)"
	}
	var b strings.Builder
	for i, item := range rawEdits {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		oldText, _ := m["old_text"].(string)
		newText, _ := m["new_text"].(string)
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "--- old (hunk %d)\n%s\n+++ new (hunk %d)\n%s",
			i+1,
			truncateSummary(oldText, maxChangeRecordBytes/3),
			i+1,
			truncateSummary(newText, maxChangeRecordBytes/3),
		)
		if b.Len() >= maxChangeRecordBytes {
			break
		}
	}
	if b.Len() == 0 {
		return "(edit_file applied)"
	}
	return truncateSummary(b.String(), maxChangeRecordBytes)
}

func formatWriteFileSummary(args map[string]any) string {
	content, _ := args["content"].(string)
	lines := 0
	if content != "" {
		lines = strings.Count(content, "\n") + 1
	}
	header := fmt.Sprintf("wrote %d bytes (%d lines)", len(content), lines)
	if content == "" {
		return header
	}
	previewBudget := maxChangeRecordBytes - len(header) - 2
	if previewBudget < 128 {
		return header
	}
	preview := content
	if len(preview) > previewBudget {
		preview = core.FormatHeadTailPreview(content, previewBudget, 50, "\n... [truncated; use read_file for full file] ...\n")
	}
	return header + "\n" + preview
}

func truncateSummary(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	return core.TruncateUTF8Prefix(s, maxBytes) + "…"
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
	cmdKindOtherExec
)

func classifyCommand(cmd string) commandKind {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return cmdKindReadOnly
	}
	if isStandardTestRunner(trimmed) {
		return cmdKindTest
	}
	if ValidateReadOnlyCommand(trimmed) == nil {
		return cmdKindReadOnly
	}
	if isWorkspaceSourceWriteCommand(trimmed) {
		return cmdKindSourceWrite
	}
	return cmdKindOtherExec
}

// isStandardTestRunner matches only explicit, unambiguous test runner invocations.
// Arbitrary python/node/ruby/perl/bash/sh/./ commands are NOT matched here.
func isStandardTestRunner(cmd string) bool {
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
			if len(rest) > 0 && (rest[0] == "test" || rest[0] == "vet") {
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
		case "mvn", "gradle", "gradlew":
			for _, a := range rest {
				if a == "test" || a == "check" || a == "verify" {
					return true
				}
			}
		case "python", "python3":
			for i := 0; i+1 < len(rest); i++ {
				if rest[i] == "-m" {
					mod := strings.ToLower(rest[i+1])
					if mod == "pytest" || mod == "unittest" || mod == "nose2" {
						return true
					}
					break
				}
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
