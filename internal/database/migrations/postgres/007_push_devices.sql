-- Devices that get push notifications. A device belongs to the session it
-- registered with, so anything that ends the session also unregisters it.
-- +goose Up
CREATE TABLE push_devices (
    token        TEXT PRIMARY KEY,
    session_hash TEXT NOT NULL REFERENCES sessions(token_hash) ON DELETE CASCADE
);
CREATE INDEX idx_push_devices_session ON push_devices(session_hash);
