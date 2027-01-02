package recovery

import (
	"fmt"
	"os"
	"strings"
)

func readRetentionClaim(path, id string) (RetentionClaim, error) {
	var claim RetentionClaim
	info, err := os.Lstat(path)
	if err != nil {
		return claim, err
	}
	if !info.Mode().IsRegular() {
		return claim, fmt.Errorf("%w: unexpected retention entry %s", ErrCorruptRecoveryMetadata, path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return claim, err
	}
	if err := decodeVersionedJSON(raw, &claim); err != nil {
		return claim, err
	}
	return claim, claim.validate(id)
}

func (claim RetentionClaim) validate(id string) error {
	if strings.TrimSpace(id) == "" || claim.ClaimID != id || claim.WorkerID == "" || claim.HolderID == "" {
		return fmt.Errorf("%w: missing or inconsistent holder of %s", ErrCorruptRecoveryMetadata, id)
	}
	switch claim.Kind {
	case ClaimActiveView, ClaimUnresolvedSettlement, ClaimStackedChild, ClaimPromotion, ClaimCheckpoint:
	default:
		return fmt.Errorf("%w: unknown retention kind %q", ErrCorruptRecoveryMetadata, claim.Kind)
	}
	if strings.HasPrefix(id, "claim-stacked-") &&
		(claim.Kind != ClaimStackedChild || claim.HolderID != claim.WorkerID || len(claim.CheckpointIDs) == 0 ||
			id != "claim-stacked-"+claim.WorkerID+"-"+claim.CheckpointIDs[0]) {
		return fmt.Errorf("%w: inconsistent stacked claim %s", ErrCorruptRecoveryMetadata, id)
	}
	if strings.HasPrefix(id, "claim-promote-") && (claim.Kind != ClaimPromotion || id != stackedPromotionClaim(claim.HolderID)) {
		return fmt.Errorf("%w: inconsistent landing claim %s", ErrCorruptRecoveryMetadata, id)
	}
	if cp, reserved := strings.CutPrefix(id, "claim-cp-"); reserved {
		if claim.Kind != ClaimCheckpoint || claim.HolderID != cp || len(claim.CheckpointIDs) == 0 || claim.CheckpointIDs[0] != cp {
			return fmt.Errorf("%w: inconsistent checkpoint claim %s", ErrCorruptRecoveryMetadata, id)
		}
	}
	return nil
}

// Only an independently attributable record can exclude a damaged claim.
// A stacked child can include dashes in its name, so a possible match blocks.
func (c *Coordinator) otherWorkerClaim(id, worker string) bool {
	if strings.HasPrefix(id, "claim-stacked-") {
		return !strings.HasPrefix(id, "claim-stacked-"+worker+"-")
	}
	cp, ok := strings.CutPrefix(id, "claim-cp-")
	if !ok {
		cp, ok = strings.CutPrefix(id, "claim-promote-")
	}
	if !ok || c.cfg.CheckpointStore == nil {
		return false
	}
	m, err := c.cfg.CheckpointStore.ReadManifest(cp)
	return err == nil && m.WorkerID != "" && m.WorkerID != worker
}
