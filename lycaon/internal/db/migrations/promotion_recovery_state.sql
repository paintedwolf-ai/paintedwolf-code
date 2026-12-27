ALTER TABLE project_promotions ADD COLUMN destination_identity TEXT NOT NULL DEFAULT '';
ALTER TABLE project_promotions ADD COLUMN cancel_requested INTEGER NOT NULL DEFAULT 0 CHECK (cancel_requested IN (0, 1));
ALTER TABLE project_promotions ADD COLUMN recovery_code TEXT NOT NULL DEFAULT '' CHECK (recovery_code IN ('',
    -- values:internal/project.PromotionRecoveryCode
    'draft_changed', 'destination_not_empty', 'cleanup_failed', 'step_failed'
));
