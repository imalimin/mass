package mariadb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// RunControlCommand is an extensible cross-instance control instruction stored
// in run_progress.control_json.
type RunControlCommand struct {
	Seq     uint64          `json:"seq"`
	Command string          `json:"command"`
	ActorID string          `json:"actor_id"`
	Payload json.RawMessage `json:"payload,omitempty"`
	At      time.Time       `json:"at"`
}

// RunProgressRecord holds the latest step-level UI state snapshot and control
// instructions for an active Run.
type RunProgressRecord struct {
	RunID             string
	Revision          uint64
	StateJSON         json.RawMessage
	UpdatedAt         time.Time
	ControlSeq        uint64
	ControlHandledSeq uint64
	Commands          []RunControlCommand
}

// HasCancelCommand reports whether a cancel command has been recorded for this Run.
func (r RunProgressRecord) HasCancelCommand() bool {
	for _, cmd := range r.Commands {
		if cmd.Command == "cancel" {
			return true
		}
	}
	return false
}

// PendingCommands returns control commands not yet acknowledged by the executing instance.
func (r RunProgressRecord) PendingCommands() []RunControlCommand {
	if r.ControlSeq <= r.ControlHandledSeq || len(r.Commands) == 0 {
		return nil
	}
	out := make([]RunControlCommand, 0, len(r.Commands))
	for _, cmd := range r.Commands {
		if cmd.Seq > r.ControlHandledSeq {
			out = append(out, cmd)
		}
	}
	return out
}

// UpsertRunProgress writes the latest step-level UI state snapshot without
// touching the control_* columns. It only writes while the run is still active
// ('queued' or 'running') so an in-flight async sync can never resurrect a row
// after the run transitions to waiting_input or a terminal state.
func (s *Store) UpsertRunProgress(ctx context.Context, runID string, stateJSON []byte) error {
	if s == nil || s.DB == nil || runID == "" {
		return nil
	}
	_, err := s.DB.ExecContext(ctx, `
		INSERT INTO run_progress (run_id, revision, state_json, updated_at)
		SELECT r.id, 1, ?, UTC_TIMESTAMP(6)
		FROM runs r
		WHERE r.id = ? AND r.status IN ('queued', 'running')
		ON DUPLICATE KEY UPDATE
			revision = revision + 1,
			state_json = VALUES(state_json),
			updated_at = VALUES(updated_at)`,
		string(stateJSON), runID,
	)
	return err
}

// ReadRunProgress reads the latest step-level snapshot and control state for runID.
func (s *Store) ReadRunProgress(ctx context.Context, runID string) (RunProgressRecord, bool, error) {
	if s == nil || s.DB == nil || runID == "" {
		return RunProgressRecord{}, false, nil
	}
	var rec RunProgressRecord
	var stateStr, controlStr sql.NullString
	err := s.DB.QueryRowContext(ctx, `
		SELECT run_id, revision, state_json, updated_at, control_seq, control_handled_seq, control_json
		FROM run_progress
		WHERE run_id = ?`,
		runID,
	).Scan(&rec.RunID, &rec.Revision, &stateStr, &rec.UpdatedAt, &rec.ControlSeq, &rec.ControlHandledSeq, &controlStr)
	if errors.Is(err, sql.ErrNoRows) {
		return RunProgressRecord{}, false, nil
	}
	if err != nil {
		return RunProgressRecord{}, false, err
	}
	if stateStr.Valid && stateStr.String != "" {
		rec.StateJSON = json.RawMessage(stateStr.String)
	}
	if controlStr.Valid && controlStr.String != "" {
		_ = json.Unmarshal([]byte(controlStr.String), &rec.Commands)
	}
	return rec, true, nil
}

// DeleteRunProgress removes the transient progress row once the Run reaches a
// committed checkpoint (waiting_input or terminal) in session.jsonl.
func (s *Store) DeleteRunProgress(ctx context.Context, runID string) error {
	if s == nil || s.DB == nil || runID == "" {
		return nil
	}
	_, err := s.DB.ExecContext(ctx, "DELETE FROM run_progress WHERE run_id = ?", runID)
	return err
}

// AppendRunCommand atomically appends a control command for an active Run
// without overwriting state_json. Duplicate unhandled commands of the same
// command type (such as repeated cancel clicks) are deduplicated.
func (s *Store) AppendRunCommand(ctx context.Context, runID, command, actorID string, payload json.RawMessage) (uint64, error) {
	if s == nil || s.DB == nil || runID == "" || command == "" {
		return 0, nil
	}
	var assigned uint64
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT IGNORE INTO run_progress (run_id, revision, state_json, updated_at)
			VALUES (?, 0, NULL, UTC_TIMESTAMP(6))`,
			runID,
		); err != nil {
			return err
		}
		var seq, handled uint64
		var controlStr sql.NullString
		if err := tx.QueryRowContext(ctx, `
			SELECT control_seq, control_handled_seq, control_json
			FROM run_progress
			WHERE run_id = ? FOR UPDATE`,
			runID,
		).Scan(&seq, &handled, &controlStr); err != nil {
			return err
		}
		var cmds []RunControlCommand
		if controlStr.Valid && controlStr.String != "" {
			_ = json.Unmarshal([]byte(controlStr.String), &cmds)
		}
		if command == "cancel" {
			for _, existing := range cmds {
				if existing.Command == "cancel" {
					assigned = existing.Seq
					return nil
				}
			}
		}
		seq++
		cmds = append(cmds, RunControlCommand{
			Seq:     seq,
			Command: command,
			ActorID: actorID,
			Payload: payload,
			At:      time.Now().UTC().Truncate(time.Microsecond),
		})
		raw, err := json.Marshal(cmds)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE run_progress
			SET control_seq = ?, control_json = ?
			WHERE run_id = ?`,
			seq, string(raw), runID,
		); err != nil {
			return err
		}
		assigned = seq
		return nil
	})
	return assigned, err
}

// PollRunCommands fetches active run_progress rows that have unacknowledged
// control commands. Returns immediately with zero DB queries when runIDs is empty.
func (s *Store) PollRunCommands(ctx context.Context, runIDs []string) ([]RunProgressRecord, error) {
	if s == nil || s.DB == nil || len(runIDs) == 0 {
		return nil, nil
	}
	placeholders := strings.Repeat("?,", len(runIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(runIDs))
	for i, id := range runIDs {
		args[i] = id
	}
	rows, err := s.DB.QueryContext(ctx,
		"SELECT run_id, control_seq, control_handled_seq, control_json FROM run_progress WHERE run_id IN ("+placeholders+") AND control_seq > control_handled_seq",
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []RunProgressRecord
	for rows.Next() {
		var rec RunProgressRecord
		var controlStr sql.NullString
		if err := rows.Scan(&rec.RunID, &rec.ControlSeq, &rec.ControlHandledSeq, &controlStr); err != nil {
			return nil, err
		}
		if controlStr.Valid && controlStr.String != "" {
			_ = json.Unmarshal([]byte(controlStr.String), &rec.Commands)
		}
		items = append(items, rec)
	}
	return items, rows.Err()
}

// AckRunCommands advances control_handled_seq monotonically for runID.
func (s *Store) AckRunCommands(ctx context.Context, runID string, handledSeq uint64) error {
	if s == nil || s.DB == nil || runID == "" || handledSeq == 0 {
		return nil
	}
	_, err := s.DB.ExecContext(ctx,
		"UPDATE run_progress SET control_handled_seq = GREATEST(control_handled_seq, ?) WHERE run_id = ?",
		handledSeq, runID,
	)
	return err
}

// SweepTerminalRunProgress cleans up any orphaned run_progress rows whose runs
// are already waiting_input or terminal.
func (s *Store) SweepTerminalRunProgress(ctx context.Context) error {
	if s == nil || s.DB == nil {
		return nil
	}
	_, err := s.DB.ExecContext(ctx, `
		DELETE p FROM run_progress p
		JOIN runs r ON r.id = p.run_id
		WHERE r.status IN ('waiting_input', 'succeeded', 'failed', 'cancelled')`)
	return err
}
