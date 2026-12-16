package gates

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// RedBeforeGreenGate enforces empirical reproduction and post-edit verification:
//  1. AfterStep (false-positive repro): test passed before any source edit and no failing repro yet.
//  2. AfterStep (blind edit soft reminder): source edited before any test/repro was run (once per run).
//  3. BeforeStop (unverified/failing edit): blocks stop (FailOnStopLimit=false) if source edits lack
//     a subsequent passing test run.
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
		// 1. False-positive reproduction: tests passed without any failing repro or source edit.
		if len(snap.EditedSourceFiles) == 0 && snap.StepHadTestPass && !snap.HasFailingRepro {
			return GateAction{
				Type:     ActionInjectReminder,
				GateName: g.Name(),
				Priority: g.Priority(),
				ReminderText: "Your test/reproduction command exited 0 before any source code changes, which means the bug or failure mode has not yet been reproduced. " +
					"Test with adversarial boundary inputs (e.g., async/buffered timing, empty/nil values, -1/out-of-bounds indices, truncated input, interleaved state) until you observe an unambiguous failing reproduction before editing source code.",
				Metadata: map[string]any{
					"trigger": "false_positive_repro",
					"step":    snap.Step,
				},
			}, nil
		}
		// 2. Blind edit soft reminder (fires at most once per run).
		if snap.StepHadSourceEdit && !snap.HasFailingRepro && snap.LastTestStep == 0 {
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
					ReminderText: "You edited source files before running any test or reproduction command. " +
						"Please add or run an executable test/verification command to confirm the fix and guard against regressions.",
					Metadata: map[string]any{
						"trigger":             "blind_edit",
						"edited_source_files": snap.EditedSourceFiles,
					},
				}, nil
			}
		}

	case EventBeforeStop:
		if snap.LastSourceEditStep > 0 {
			unverified := snap.LastTestStep <= snap.LastSourceEditStep
			failedOrIncomplete := snap.LastTestExitCode == nil || *snap.LastTestExitCode != 0
			if unverified || failedOrIncomplete {
				reason := "unverified_after_edit"
				detail := fmt.Sprintf(
					"You modified source files (%s) at step %d, but have not run a passing verification/test command since the latest edit.",
					strings.Join(snap.EditedSourceFiles, ", "), snap.LastSourceEditStep,
				)
				if !unverified && failedOrIncomplete {
					reason = "latest_test_failed"
					if snap.LastTestExitCode != nil {
						detail = fmt.Sprintf(
							"Your latest verification/test command at step %d exited with code %d after editing source files (%s).",
							snap.LastTestStep, *snap.LastTestExitCode, strings.Join(snap.EditedSourceFiles, ", "),
						)
					} else {
						detail = fmt.Sprintf(
							"Your latest verification/test command at step %d did not complete cleanly after editing source files (%s).",
							snap.LastTestStep, strings.Join(snap.EditedSourceFiles, ", "),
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
						"last_test_step":        snap.LastTestStep,
					},
				}, nil
			}
		}
	}

	return GateAction{Type: ActionNoop}, nil
}
