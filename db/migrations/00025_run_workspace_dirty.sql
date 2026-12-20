-- +goose NO TRANSACTION
-- +goose Up
ALTER TABLE runs
 ADD COLUMN workspace_dirty TINYINT(1) NOT NULL DEFAULT 0;
