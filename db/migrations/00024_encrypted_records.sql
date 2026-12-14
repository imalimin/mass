-- +goose NO TRANSACTION
-- +goose Up
CREATE TABLE encrypted_records (
 space_id CHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 owner_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 name VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 key_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 ciphertext MEDIUMBLOB NOT NULL,
 metadata JSON NOT NULL,
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY(space_id,owner_id,name),
 FOREIGN KEY(space_id) REFERENCES spaces(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
