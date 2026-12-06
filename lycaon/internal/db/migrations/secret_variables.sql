ALTER TABLE managed_secrets ADD COLUMN variable TEXT NOT NULL DEFAULT '' CHECK (length(variable) <= 64);
