package gates

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// RedBeforeGreenGate enforces deterministic post-edit verification:
//  1. AfterStep (blind edit soft reminder): source edited before any verification command was run (once per run).
//  2. BeforeStop (unverified/failing edit): blocks stop (FailOnStopLimit=false) if source edits lack
//     a subsequent passing verification/test run.
type RedBeforeGreenGate struct {
	mu              sync.Mutex
	cooldown        int
	blindEditWarned bool
}

func NewRedBeforeGreenGate(cooldownSteps int) *RedBeforeGreenGate {
	if cooldownSteps <= 0 {
		cooldownSteps = 6
	}
	return &RedBeforeGreenGate{cooldown: cooldownSteps}
}

func (g *RedBeforeGreenGate) Name() string { return "red_before_green" }
func (g *RedBeforeGreenGate) SubscribedEvents() []EventType {
	return []EventType{EventAfterStep, EventBeforeStop}
}
func (g *RedBeforeGreenGate) Priority() int      { return 60 }
func (g *RedBeforeGreenGate) CooldownSteps() int { return g.cooldown }

func (g *RedBeforeGreenGate) Evaluate(_ context.Context, event EventType, snap *RunSnapshot, _ EnvProbe) (GateAction, error) {
	if snap == nil {
		return GateAction{Type: ActionNoop}, nil
	}

	switch event {
	case EventAfterStep:
		// Blind edit soft reminder (fires at most once per run).
		if snap.StepHadSourceEdit && snap.LastVerifyStep == 0 {
			g.mu.Lock()
			alreadyWarned := g.blindEditWarned
			if !alreadyWarned {
				g.blindEditWarned = true
			}
			g.mu.Unlock()
			if !alreadyWarned {
				return GateAction{
					Type:     ActionInjectReminder,
					GateName: g.Name(),
					Priority: g.Priority(),
					ReminderText: "You edited source files before running any verification or test command. " +
						"Please run an executable verification command to confirm your changes and guard against regressions.",
					Metadata: map[string]any{
						"trigger":             "blind_edit",
						"edited_source_files": snap.EditedSourceFiles,
					},
				}, nil
			}
		}

	case EventBeforeStop:
		if snap.LastSourceEditStep > 0 {
			unverified := snap.LastVerifyStep < snap.LastSourceEditStep ||
				(snap.LastVerifyStep == snap.LastSourceEditStep && !snap.StepVerifiedAfterEdit)
			failedOrIncomplete := snap.LastVerifyExitCode == nil || *snap.LastVerifyExitCode != 0
			if unverified || failedOrIncomplete {
				filesLabel := strings.Join(snap.EditedSourceFiles, ", ")
				if filesLabel == "" {
					filesLabel = "workspace source files"
				}
				reason := "unverified_after_edit"
				detail := fmt.Sprintf(
					"You modified %s at step %d, but have not run a passing verification command since the latest edit.",
					filesLabel, snap.LastSourceEditStep,
				)
				if !unverified && failedOrIncomplete {
					reason = "latest_verify_failed"
					if snap.LastVerifyExitCode != nil {
						detail = fmt.Sprintf(
							"Your latest verification command at step %d exited with code %d after editing %s.",
							snap.LastVerifyStep, *snap.LastVerifyExitCode, filesLabel,
						)
					} else {
						detail = fmt.Sprintf(
							"Your latest verification command at step %d did not complete cleanly after editing %s.",
							snap.LastVerifyStep, filesLabel,
						)
					}
				}
				return GateAction{
					Type:            ActionBlockStop,
					GateName:        g.Name(),
					Priority:        g.Priority(),
					FailOnStopLimit: false,
					ReminderText:    detail + " Run an executable verification command now and confirm it exits 0 before finalizing your response.",
					Evidence:        detail,
					Metadata: map[string]any{
						"trigger":               reason,
						"last_source_edit_step": snap.LastSourceEditStep,
						"last_verify_step":      snap.LastVerifyStep,
					},
				}, nil
			}
		}
	}

	return GateAction{Type: ActionNoop}, nil
}
