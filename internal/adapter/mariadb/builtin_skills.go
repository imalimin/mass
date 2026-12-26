package mariadb

import (
	"context"
	"database/sql"
	"time"

	"github.com/imalimin/mass/internal/app/catalog"
)

func (s *Store) ListBuiltinSkillStates(ctx context.Context, actor, space string) (map[string]catalog.BuiltinSkillState, error) {
	states := make(map[string]catalog.BuiltinSkillState)
	err := s.scopedRead(ctx, actor, space, false, func(q sqlQuerier) error {
		rows, err := q.QueryContext(ctx,
			"SELECT skill_id, enabled, updated_at FROM space_builtin_skills WHERE space_id=?",
			space)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var st catalog.BuiltinSkillState
			if err := rows.Scan(&st.SkillID, &st.Enabled, &st.UpdatedAt); err != nil {
				return err
			}
			states[st.SkillID] = st
		}
		return rows.Err()
	})
	return states, err
}

func (s *Store) SetBuiltinSkillEnabled(ctx context.Context, actor, space, skillID string, enabled bool) (catalog.BuiltinSkillState, error) {
	var state catalog.BuiltinSkillState
	now := time.Now().UTC().Truncate(time.Microsecond)
	err := s.scoped(ctx, actor, space, false, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO space_builtin_skills(space_id, skill_id, enabled, updated_by, updated_at)
			 VALUES(?, ?, ?, ?, ?)
			 ON DUPLICATE KEY UPDATE enabled=VALUES(enabled), updated_by=VALUES(updated_by), updated_at=VALUES(updated_at)`,
			space, skillID, enabled, actor, now); err != nil {
			return err
		}
		action := "builtin_skill.disabled"
		if enabled {
			action = "builtin_skill.enabled"
		}
		if err := audit(ctx, tx, actor, space, action, catalog.BuiltinSkillAuditTargetID(skillID)); err != nil {
			return err
		}
		state = catalog.BuiltinSkillState{
			SkillID:   skillID,
			Enabled:   enabled,
			UpdatedAt: now,
		}
		return nil
	})
	return state, err
}
