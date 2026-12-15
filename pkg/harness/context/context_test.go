package context

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/imalimin/mass/pkg/harness/core"
	"github.com/imalimin/mass/pkg/harness/memstore"
)

type spillOnlyEnv struct {
	saved []core.SpillReq
}

func (e *spillOnlyEnv) ReadFile(context.Context, core.ReadFileReq) (core.ReadFileResp, error) {
	return core.ReadFileResp{}, nil
}
func (e *spillOnlyEnv) WriteFile(context.Context, core.WriteFileReq) (core.WriteFileResp, error) {
	return core.WriteFileResp{}, nil
}
func (e *spillOnlyEnv) EditFile(context.Context, core.EditFileReq) (core.EditFileResp, error) {
	return core.EditFileResp{}, nil
}
func (e *spillOnlyEnv) Glob(context.Context, core.GlobReq) (core.GlobResp, error) {
	return core.GlobResp{}, nil
}
func (e *spillOnlyEnv) Grep(context.Context, core.GrepReq) (core.GrepResp, error) {
	return core.GrepResp{}, nil
}
func (e *spillOnlyEnv) Exec(context.Context, core.ExecReq) (core.ExecResp, error) {
	return core.ExecResp{}, nil
}
func (e *spillOnlyEnv) SaveSpill(_ context.Context, req core.SpillReq) (core.SpilledOutput, error) {
	e.saved = append(e.saved, req)
	return core.SpilledOutput{Path: "tool-outputs/" + req.CallID + ".txt", Bytes: int64(len(req.Data))}, nil
}

func TestProjectionSystemNoticeCompactionAndEmergencyOverflow(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	env := &spillOnlyEnv{}

	_ = store.Append(ctx, "s1",
		core.Record{Kind: core.RecordSystemNotice, SystemNotice: &core.SystemNoticeRecord{Kind: "workspace_restore", Text: "[MASS workspace restored]"}},
		core.Record{Kind: core.RecordUserTurn, UserTurn: &core.UserTurnRecord{Text: strings.Repeat("alpha ", 200)}},
		core.Record{Kind: core.RecordUserTurn, UserTurn: &core.UserTurnRecord{Text: strings.Repeat("beta ", 200)}},
		core.Record{Kind: core.RecordUserTurn, UserTurn: &core.UserTurnRecord{Text: "latest question"}},
	)

	req := core.RunRequest{
		SessionID:    "s1",
		RunID:        "r1",
		SystemPrompt: "Be concise.",
		Model:        core.ModelConfig{ModelID: "m1", ContextWindow: 4000, MaxOutputTokens: 200},
		Budget:       core.BudgetConfig{MaxInputTokens: 2500, Compression: core.CompressionSummary, EmergencyTargetPercent: 70},
	}
	pl := &Planner{Store: store, Env: env, Request: req}

	failed, err := pl.Prepare(ctx)
	if !errors.Is(err, core.ErrOverflow) {
		t.Fatalf("expected ErrOverflow on oversized history, got err=%v tokens=%d", err, failed.Meta.InputTokens)
	}

	recovered, err := pl.EmergencyCompact(ctx, failed)
	if err != nil {
		t.Fatalf("emergency compact failed: %v", err)
	}
	if len(env.saved) != 1 {
		t.Fatalf("expected archived spill saved once, got %d", len(env.saved))
	}
	if recovered.Meta.InputTokens > BudgetTokens(req) {
		t.Fatalf("expected recovered tokens <= budget, got %d > %d", recovered.Meta.InputTokens, BudgetTokens(req))
	}
	foundSummary, foundNotice := false, false
	for _, m := range recovered.Messages {
		if strings.Contains(m.Content, "[MASS saved history summary]") {
			foundSummary = true
		}
		if strings.Contains(m.Content, "$MASS_SESSION_DIR/tool-outputs/") {
			foundNotice = true
		}
	}
	if !foundSummary || !foundNotice {
		t.Fatalf("expected saved summary and overflow notice in recovered context: %+v", recovered.Messages)
	}
}
