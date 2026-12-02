-- +goose NO TRANSACTION
-- +goose Up
ALTER TABLE runtime_nodes
 DROP COLUMN peer_addr;

ALTER TABLE runs
 ADD KEY run_owner_status (owner_node_id,status,id);

CREATE TABLE run_progress (
 run_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 revision BIGINT UNSIGNED NOT NULL DEFAULT 0,
 state_json MEDIUMTEXT NULL,
 updated_at DATETIME(6) NOT NULL,
 control_seq BIGINT UNSIGNED NOT NULL DEFAULT 0,
 control_handled_seq BIGINT UNSIGNED NOT NULL DEFAULT 0,
 control_json MEDIUMTEXT NULL,
 FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE CASCADE
) ENGINE=InnoDB;
