-- +goose NO TRANSACTION
-- +goose Up
CREATE TABLE space_builtin_skills (
  space_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  skill_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  enabled BOOLEAN NOT NULL,
  updated_by CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  updated_at DATETIME(6) NOT NULL DEFAULT UTC_TIMESTAMP(6),
  PRIMARY KEY (space_id, skill_id),
  FOREIGN KEY (space_id) REFERENCES spaces(id),
  FOREIGN KEY (updated_by) REFERENCES users(id)
) ENGINE=InnoDB;
