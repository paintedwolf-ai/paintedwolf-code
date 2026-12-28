ALTER TABLE turns ADD COLUMN continuation_handoff INTEGER NOT NULL DEFAULT 0 CHECK (continuation_handoff IN (-1, 0, 1));
