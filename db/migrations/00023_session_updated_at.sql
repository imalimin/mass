-- +goose NO TRANSACTION
-- +goose Up
ALTER TABLE sessions
 ADD COLUMN updated_at DATETIME(6) NULL;

UPDATE sessions s
LEFT JOIN (
 SELECT session_id, MAX(COALESCE(finished_at, started_at)) AS last_run_at
 FROM runs
 GROUP BY session_id
) r ON r.session_id = s.id
SET s.updated_at = COALESCE(GREATEST(s.created_at, r.last_run_at), s.created_at);

ALTER TABLE sessions
 MODIFY COLUMN updated_at DATETIME(6) NOT NULL,
 ADD KEY visible_sessions_updated (space_id, hide, updated_at, id),
 ADD KEY agent_sessions_updated (space_id, agent_id, hide, updated_at, id);
