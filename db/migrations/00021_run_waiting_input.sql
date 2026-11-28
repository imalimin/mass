-- +goose NO TRANSACTION
-- +goose Up
ALTER TABLE runs
 MODIFY COLUMN status ENUM('queued','running','waiting_input','succeeded','failed','cancelled') NOT NULL,
 ADD COLUMN wait_expires_at DATETIME(6) NULL,
 ADD KEY run_waiting_expiry (status,wait_expires_at,id);
