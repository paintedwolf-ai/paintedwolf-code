ALTER TABLE worker_messages ADD COLUMN kind TEXT NOT NULL DEFAULT 'note' CHECK (kind = 'note' OR (kind = 'instruction' AND recipient_role = 'worker'));
