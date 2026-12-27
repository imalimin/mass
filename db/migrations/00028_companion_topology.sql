-- +goose NO TRANSACTION
-- +goose Up
ALTER TABLE sessions
  ADD COLUMN kind ENUM('standard','companion_primary','background_episode') NOT NULL DEFAULT 'standard',
  ADD COLUMN parent_session_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NULL,
  ADD COLUMN primary_actor_slot CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NULL,
  ADD UNIQUE KEY uniq_companion_primary (space_id, agent_id, primary_actor_slot),
  ADD KEY episode_children (parent_session_id, updated_at, id);

ALTER TABLE sessions
  ADD FOREIGN KEY (parent_session_id) REFERENCES sessions(id);

ALTER TABLE runs
  ADD COLUMN lane ENUM('interactive','ambient') NOT NULL DEFAULT 'interactive',
  ADD KEY run_lane_status (lane, status, id);

CREATE TABLE companion_pending_deliveries (
  id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
  parent_session_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  source_session_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  source_run_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  idempotency_key VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NULL,
  payload_json MEDIUMTEXT CHARACTER SET utf8mb4 NOT NULL,
  created_at DATETIME(6) NOT NULL,
  flushed_at DATETIME(6) NULL,
  KEY pending_by_parent (parent_session_id, flushed_at, created_at, id),
  UNIQUE KEY uniq_source_idem (source_run_id, idempotency_key),
  FOREIGN KEY (parent_session_id) REFERENCES sessions(id),
  CHECK (id REGEXP '^[a-z2-7]{16}$')
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
