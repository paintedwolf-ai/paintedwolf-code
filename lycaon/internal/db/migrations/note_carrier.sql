ALTER TABLE messages ADD COLUMN note_carrier_id TEXT NOT NULL DEFAULT '' CHECK (note_carrier_id = '' OR kind = 'agent_note');
