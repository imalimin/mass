-- +goose NO TRANSACTION
-- +goose Up
CREATE TABLE companion_watchers (
  id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
  space_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  actor_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  agent_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  primary_session_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  name VARCHAR(100) NOT NULL,
  driver ENUM('http_json') NOT NULL DEFAULT 'http_json',
  interval_seconds INT UNSIGNED NOT NULL,
  active_window_json JSON NULL,
  config_json JSON NOT NULL,
  cursor_state_json JSON NULL,
  topic_key VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  cooldown_seconds INT UNSIGNED NOT NULL DEFAULT 1800,
  wake_prompt_template TEXT NOT NULL,
  enabled BOOLEAN NOT NULL DEFAULT TRUE,
  next_check_at DATETIME(6) NOT NULL,
  active_run_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NULL,
  last_run_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NULL,
  consecutive_errors SMALLINT UNSIGNED NOT NULL DEFAULT 0,
  last_checked_at DATETIME(6) NULL,
  last_triggered_at DATETIME(6) NULL,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  KEY due_watchers (enabled, next_check_at, id),
  KEY primary_watchers (primary_session_id, id),
  KEY watcher_active_run (active_run_id),
  KEY watcher_last_run (last_run_id),
  FOREIGN KEY (primary_session_id) REFERENCES sessions(id),
  CHECK (id REGEXP '^[a-z2-7]{16}$')
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE companion_webhooks (
  id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
  space_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  actor_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  agent_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  primary_session_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  name VARCHAR(100) NOT NULL,
  debounce_seconds INT UNSIGNED NOT NULL DEFAULT 15,
  filter_expr JSON NULL,
  wake_prompt_template TEXT NOT NULL,
  pending_events_json MEDIUMTEXT CHARACTER SET utf8mb4 NULL,
  pending_flush_at DATETIME(6) NULL,
  active_run_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NULL,
  last_run_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NULL,
  enabled BOOLEAN NOT NULL DEFAULT TRUE,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  KEY due_webhooks (enabled, pending_flush_at, id),
  KEY primary_webhooks (primary_session_id, id),
  KEY webhook_active_run (active_run_id),
  KEY webhook_last_run (last_run_id),
  FOREIGN KEY (primary_session_id) REFERENCES sessions(id),
  CHECK (id REGEXP '^[a-z2-7]{16}$')
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

ALTER TABLE space_openapi_tokens
  ADD COLUMN permissions VARCHAR(255) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '*';
