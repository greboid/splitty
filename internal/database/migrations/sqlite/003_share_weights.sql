-- weight keeps what was typed for a split, so it can be edited later: basis
-- points for percent, the count for shares, 1 for an even split's
-- participants. 0 means not recorded (older rows, or not part of the split).
-- +goose Up
ALTER TABLE expense_shares ADD COLUMN weight INTEGER NOT NULL DEFAULT 0;
