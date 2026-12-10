-- Deleted groups are kept, hidden from everyone, so a mistake can be undone
-- by clearing deleted_at.
-- +goose Up
ALTER TABLE groups ADD COLUMN archived_at TIMESTAMP;
ALTER TABLE groups ADD COLUMN deleted_at TIMESTAMP;
