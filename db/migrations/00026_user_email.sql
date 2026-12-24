-- +goose NO TRANSACTION
-- +goose Up
ALTER TABLE users
  ADD COLUMN email VARCHAR(254) CHARACTER SET ascii COLLATE ascii_bin NULL AFTER username,
  ADD UNIQUE KEY users_email_unique (email);
