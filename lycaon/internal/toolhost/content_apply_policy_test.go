package toolhost

import (
	"testing"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

func TestStockImplementContentReviewHoldsWriteDoorAndRestoreVersion(t *testing.T) {
	manifests, _, err := workflowdef.LoadPackManifestsForCatalog(nil)
	if err != nil {
		t.Fatalf("LoadPackManifestsForCatalog: %v", err)
	}
	impl, ok := manifests[workflowdef.ManifestKey("implement", "1.0.0")]
	if !ok {
		t.Fatal("implement@1.0.0 missing from stock manifests")
	}
	if impl.Controls.ContentReview == nil {
		t.Fatal("implement@1.0.0 missing controls.content_review")
	}
	phase := &PhaseContentReview{
		Tools: impl.Controls.ContentReview.Tools,
		Paths: impl.Controls.ContentReview.Paths,
	}

	// Active write-door mutations (WriteTool.Execute, PublishAccepted, managedwrite,
	// query yq -i, mutation patch/tee/redirects) publish operation identity "write",
	// and RestoreVersionTool publishes "restore_version".
	for _, op := range []string{"write", "restore_version"} {
		if !phaseRequiresReview(phase, op, "src/app.go", false) {
			t.Fatalf("implement@1.0.0 content_review must hold %q", op)
		}
	}
	if phaseRequiresReview(phase, "read", "src/app.go", false) {
		t.Fatal("implement@1.0.0 content_review must not hold read")
	}
}
