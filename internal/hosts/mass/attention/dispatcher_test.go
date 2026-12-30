package attention

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/adapter/archive"
	"github.com/imalimin/mass/internal/app/identity"
	sessionapp "github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/resource/sessionlog"
)

type fakeStore struct {
	due            []run.CompanionSchedule
	settled        []archive.SettledSchedule
	activeRuns     map[string]bool
	budgetAllowed  bool
	budgetReason   string
	transcript     string
	transcriptNew  bool
	digestItems    []run.CompanionDigestItem
	policy         run.CompanionPolicy
	claimedIDs     []string
	skipped        map[string]string
	activeBound    map[string]string
	disabledSpaces []string
	deliveries     []sessionlog.Delivery
}

func (f *fakeStore) DueCompanionSchedules(_ context.Context, _ time.Time, _ int) ([]run.CompanionSchedule, error) {
	return f.due, nil
}
func (f *fakeStore) ClaimCompanionSchedule(_ context.Context, sched run.CompanionSchedule, _ *time.Time, _ time.Time) (bool, error) {
	f.claimedIDs = append(f.claimedIDs, sched.ID)
	return true, nil
}
func (f *fakeStore) MarkScheduleSkipped(_ context.Context, scheduleID, status string, _ time.Time) error {
	if f.skipped == nil {
		f.skipped = map[string]string{}
	}
	f.skipped[scheduleID] = status
	return nil
}
func (f *fakeStore) MarkScheduleActiveRun(_ context.Context, scheduleID, runID string, _ time.Time) error {
	if f.activeBound == nil {
		f.activeBound = map[string]string{}
	}
	f.activeBound[scheduleID] = runID
	return nil
}
func (f *fakeStore) IsRunActive(_ context.Context, runID string) (bool, error) {
	return f.activeRuns[runID], nil
}
func (f *fakeStore) CheckAndReserveAmbientBudget(_ context.Context, _, _, _ string, _ time.Time) (bool, string, run.CompanionPolicy, error) {
	return f.budgetAllowed, f.budgetReason, f.policy, nil
}
func (f *fakeStore) SettleActiveSchedules(_ context.Context, _ time.Time) ([]archive.SettledSchedule, error) {
	return f.settled, nil
}
func (f *fakeStore) DisableUserSpaceSchedules(_ context.Context, space, actor string) error {
	f.disabledSpaces = append(f.disabledSpaces, space+":"+actor)
	return nil
}
func (f *fakeStore) PendingDigestItems(_ context.Context, _, _, _ string, _ int) ([]run.CompanionDigestItem, error) {
	return f.digestItems, nil
}
func (f *fakeStore) RecentPrimaryTranscript(_ context.Context, _, _ string, _ time.Time, _ int) (string, bool, error) {
	return f.transcript, f.transcriptNew, nil
}
func (f *fakeStore) DeliverToParent(_ context.Context, _, _ string, d sessionlog.Delivery, _ string) (bool, error) {
	f.deliveries = append(f.deliveries, d)
	return true, nil
}
func (f *fakeStore) GetCompanionPolicy(_ context.Context, _, _, _ string) (run.CompanionPolicy, error) {
	return f.policy, nil
}

type fakeAccess struct{ err error }

func (a fakeAccess) CheckAccess(_ context.Context, _, _ string) error { return a.err }

type fakeSpawner struct {
	spawned []sessionapp.SpawnEpisodeInput
	err     error
}

func (s *fakeSpawner) SpawnBackgroundEpisode(_ context.Context, _, _, _ string, in sessionapp.SpawnEpisodeInput) (run.EpisodeView, error) {
	if s.err != nil {
		return run.EpisodeView{}, s.err
	}
	s.spawned = append(s.spawned, in)
	return run.EpisodeView{SessionID: "ep11111111111111", RunID: "rn11111111111111", Status: "queued"}, nil
}

func TestDispatcherSkipOnOverrunAndCircuitBreaker(t *testing.T) {
	now := time.Date(2026, 6, 1, 1, 0, 0, 0, time.UTC)
	st := &fakeStore{
		policy:        run.CompanionPolicy{Timezone: "Asia/Shanghai"},
		budgetAllowed: true,
		activeRuns:    map[string]bool{"active1111111111": true},
		due: []run.CompanionSchedule{{
			ID: "sc11111111111111", SpaceID: "sp11111111111111", ActorID: "u1", AgentID: "ag11111111111111",
			PrimarySessionID: "ps11111111111111", Name: "心跳", Kind: run.ScheduleKindCron,
			Spec: "0 */2 * * *", TaskPrompt: "check", Enabled: true, NextFireAt: &now, ActiveRunID: "active1111111111",
		}},
		settled: []archive.SettledSchedule{{
			Schedule:       run.CompanionSchedule{ID: "sc22222222222222", SpaceID: "sp11111111111111", PrimarySessionID: "ps11111111111111", Name: "故障计划", ConsecutiveFailures: 3},
			RunID:          "rn99999999999999",
			RunStatus:      "failed",
			RunError:       "interrupted",
			CircuitTripped: true,
		}},
	}
	sp := &fakeSpawner{}
	d := &ScheduleDispatcher{Store: st, Access: fakeAccess{}, Spawner: sp, Now: func() time.Time { return now }}
	d.Tick(context.Background())

	if len(sp.spawned) != 0 {
		t.Fatalf("expected overrun schedule to be skipped, got %d spawns", len(sp.spawned))
	}
	if st.skipped["sc11111111111111"] != "skipped_overlap" {
		t.Fatalf("expected skipped_overlap, got %q", st.skipped["sc11111111111111"])
	}
	if len(st.deliveries) != 1 || !strings.Contains(st.deliveries[0].Text, "故障计划") {
		t.Fatalf("expected 1 circuit breaker alert delivery, got %+v", st.deliveries)
	}
}

func TestDispatcherConsolidationIdleSkipAndDigestBriefing(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 30, 0, 0, time.UTC)
	st := &fakeStore{
		policy:        run.CompanionPolicy{Timezone: "Asia/Shanghai"},
		budgetAllowed: true,
		transcriptNew: false,
		digestItems: []run.CompanionDigestItem{{
			ID: "dg11111111111111", TopicKey: "go-gc", MarkdownItem: "- Go GC note", CreatedAt: now.Add(-time.Hour),
		}},
		due: []run.CompanionSchedule{
			{
				ID: "sc_cons111111111", SpaceID: "sp11111111111111", ActorID: "u1", AgentID: "ag11111111111111",
				PrimarySessionID: "ps11111111111111", Name: "夜间整固", Kind: run.ScheduleKindConsolidation,
				Spec: "30 1 * * *", TaskPrompt: "consolidate", Enabled: true, NextFireAt: &now,
			},
			{
				ID: "sc_brief11111111", SpaceID: "sp11111111111111", ActorID: "u1", AgentID: "ag11111111111111",
				PrimarySessionID: "ps11111111111111", Name: "早间简报", Kind: run.ScheduleKindCron,
				Spec: "30 8 * * *", TaskPrompt: "briefing", ConsumeDigest: true, Subagent: "briefing-bot", Enabled: true, NextFireAt: &now,
			},
		},
	}
	sp := &fakeSpawner{}
	d := &ScheduleDispatcher{Store: st, Access: fakeAccess{}, Spawner: sp, Now: func() time.Time { return now }}
	d.Tick(context.Background())

	if st.skipped["sc_cons111111111"] != "skipped_idle" {
		t.Fatalf("expected consolidation with no new messages to skip_idle, got %q", st.skipped["sc_cons111111111"])
	}
	if len(sp.spawned) != 1 {
		t.Fatalf("expected 1 briefing spawn, got %d", len(sp.spawned))
	}
	if !strings.Contains(sp.spawned[0].Task, "Go GC note") || !sp.spawned[0].ConsumeDigest || sp.spawned[0].ScheduleID != "sc_brief11111111" || sp.spawned[0].Subagent != "briefing-bot" {
		t.Fatalf("expected digest items and subagent injected into briefing task, got %+v", sp.spawned[0])
	}
}

func TestDispatcherRevokesSchedulesOnForbidden(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 30, 0, 0, time.UTC)
	st := &fakeStore{
		policy:        run.CompanionPolicy{Timezone: "Asia/Shanghai"},
		budgetAllowed: true,
		due: []run.CompanionSchedule{{
			ID: "sc11111111111111", SpaceID: "sp11111111111111", ActorID: "u1", AgentID: "ag11111111111111",
			PrimarySessionID: "ps11111111111111", Name: "心跳", Kind: run.ScheduleKindCron,
			Spec: "0 */2 * * *", TaskPrompt: "check", Enabled: true, NextFireAt: &now,
		}},
	}
	sp := &fakeSpawner{}
	d := &ScheduleDispatcher{Store: st, Access: fakeAccess{err: identity.ErrForbidden}, Spawner: sp, Now: func() time.Time { return now }}
	d.Tick(context.Background())

	if len(sp.spawned) != 0 {
		t.Fatalf("expected 0 spawns when forbidden")
	}
	if len(st.disabledSpaces) != 1 || st.disabledSpaces[0] != "sp11111111111111:u1" {
		t.Fatalf("expected schedules disabled on forbidden, got %+v", st.disabledSpaces)
	}
}
