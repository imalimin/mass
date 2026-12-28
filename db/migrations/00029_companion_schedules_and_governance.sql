-- +goose NO TRANSACTION
-- +goose Up
CREATE TABLE companion_policies (
  space_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  actor_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  agent_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  paused BOOLEAN NOT NULL DEFAULT FALSE,
  timezone VARCHAR(64) CHARACTER SET ascii NOT NULL DEFAULT 'Asia/Shanghai',
  quiet_hours_start CHAR(5) CHARACTER SET ascii NULL,
  quiet_hours_end CHAR(5) CHARACTER SET ascii NULL,
  max_daily_ambient_runs INT UNSIGNED NOT NULL DEFAULT 48,
  max_daily_ambient_tokens BIGINT UNSIGNED NOT NULL DEFAULT 500000,
  budget_day DATE NOT NULL,
  used_daily_runs INT UNSIGNED NOT NULL DEFAULT 0,
  used_daily_tokens BIGINT UNSIGNED NOT NULL DEFAULT 0,
  updated_at DATETIME(6) NOT NULL,
  PRIMARY KEY (space_id, actor_id, agent_id),
  FOREIGN KEY (space_id) REFERENCES spaces(id),
  FOREIGN KEY (actor_id) REFERENCES users(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE companion_schedules (
  id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
  space_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  actor_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  agent_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  primary_session_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  name VARCHAR(100) NOT NULL,
  kind ENUM('once','cron','consolidation') NOT NULL,
  spec VARCHAR(128) CHARACTER SET ascii NOT NULL,
  task_prompt TEXT NOT NULL,
  consume_digest BOOLEAN NOT NULL DEFAULT FALSE,
  enabled BOOLEAN NOT NULL DEFAULT TRUE,
  next_fire_at DATETIME(6) NULL,
  active_run_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NULL,
  consecutive_failures SMALLINT UNSIGNED NOT NULL DEFAULT 0,
  last_fired_at DATETIME(6) NULL,
  last_status VARCHAR(32) CHARACTER SET ascii NOT NULL DEFAULT '',
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  KEY due_schedules (enabled, next_fire_at, id),
  KEY primary_schedules (primary_session_id, id),
  KEY active_schedule_runs (active_run_id),
  FOREIGN KEY (primary_session_id) REFERENCES sessions(id),
  CHECK (id REGEXP '^[a-z2-7]{16}$')
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE companion_topic_cooldowns (
  space_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  actor_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  agent_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  topic_key VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  cooldown_until DATETIME(6) NOT NULL,
  last_summary_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  PRIMARY KEY (space_id, actor_id, agent_id, topic_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE companion_digest_items (
  id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
  space_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  actor_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  agent_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  source_run_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  topic_key VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  markdown_item TEXT NOT NULL,
  reference_uri VARCHAR(512) NULL,
  consumed_by_run_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NULL,
  created_at DATETIME(6) NOT NULL,
  KEY pending_digest (space_id, actor_id, agent_id, consumed_by_run_id, created_at),
  CHECK (id REGEXP '^[a-z2-7]{16}$')
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

ALTER TABLE runs
  ADD COLUMN delivery_disposition ENUM('delivered','digest','silent') NULL,
  ADD COLUMN schedule_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NULL,
  ADD COLUMN total_tokens BIGINT UNSIGNED NOT NULL DEFAULT 0,
  ADD KEY run_schedule (schedule_id, id);
