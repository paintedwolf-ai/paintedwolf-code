ALTER TABLE project_promotions ADD COLUMN draft_identity TEXT NOT NULL DEFAULT '';
ALTER TABLE project_promotions ADD COLUMN draft_moved INTEGER NOT NULL DEFAULT 0;
ALTER TABLE project_promotions ADD COLUMN recovery_code TEXT NOT NULL DEFAULT '' CHECK (recovery_code IN ('',
    -- values:internal/project.PromotionRecoveryCode
    'draft_changed', 'destination_not_empty', 'cleanup_failed', 'removal_conflict', 'step_failed'
));
ALTER TABLE projects ADD COLUMN promotion_residual_code TEXT NOT NULL DEFAULT '' CHECK (promotion_residual_code IN ('',
    -- values:internal/project.PromotionResidualCode
    'unowned_draft_content'
));
ALTER TABLE projects ADD COLUMN promotion_residual_path TEXT NOT NULL DEFAULT '';
