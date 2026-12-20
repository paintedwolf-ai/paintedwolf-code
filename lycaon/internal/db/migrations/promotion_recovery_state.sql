ALTER TABLE project_promotions ADD COLUMN draft_identity TEXT NOT NULL DEFAULT '';
ALTER TABLE project_promotions ADD COLUMN draft_moved INTEGER NOT NULL DEFAULT 0;
ALTER TABLE project_promotions ADD COLUMN recovery_code TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN promotion_residual_code TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN promotion_residual_path TEXT NOT NULL DEFAULT '';
