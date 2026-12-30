-- +goose NO TRANSACTION
-- +goose Up
ALTER TABLE companion_schedules
  ADD COLUMN subagent VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL AFTER consume_digest;

ALTER TABLE companion_watchers
  ADD COLUMN subagent VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL AFTER wake_prompt_template;

ALTER TABLE companion_webhooks
  ADD COLUMN subagent VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL AFTER wake_prompt_template;

-- +goose Down
ALTER TABLE companion_webhooks
  DROP COLUMN subagent;

ALTER TABLE companion_watchers
  DROP COLUMN subagent;

ALTER TABLE companion_schedules
  DROP COLUMN subagent;
