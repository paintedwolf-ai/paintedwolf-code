package extpacks

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWalkPackTreeMatchesDirectPolicyIdentityAndPreservesRawIntegrity(t *testing.T) {
	root := t.TempDir()
	manifest := `extension_api: 1
id: acme/policy-id
version: 1.0.0
summary: Policy identity test pack
compatibility:
  extension_api: 1
`
	policyYAML := `spec_version: "1.0"
id: DECLARED_RULE
namespace: acme.example
kind: policy
on: tool.pre_invoke
effect: warn
`
	testutil.FailErr(t, "mkdir policy", os.MkdirAll(filepath.Join(root, "policy"), 0o755))
	testutil.FailErr(t, "write manifest", os.WriteFile(filepath.Join(root, "extension.yaml"), []byte(manifest), 0o600))
	testutil.FailErr(t, "write policy", os.WriteFile(filepath.Join(root, "policy", "file_name_differs.yaml"), []byte(policyYAML), 0o600))

	man, err := LoadManifest(root)
	testutil.FailErr(t, "LoadManifest", err)
	direct, err := InventoryPack(Pack{ID: "acme/policy-id", Root: OnDisk(root)}, man)
	testutil.FailErr(t, "InventoryPack", err)
	walked, err := walkPackTree(root, "acme/policy-id", true)
	testutil.FailErr(t, "walkPackTree", err)
	wantIntegrity, err := PackTreeIntegrity(root)
	testutil.FailErr(t, "PackTreeIntegrity", err)

	if walked.Integrity != wantIntegrity {
		t.Fatalf("walked integrity = %q, want %q", walked.Integrity, wantIntegrity)
	}
	const wantID = "policy/acme.example/DECLARED_RULE"
	if len(direct.Units) != 1 || direct.Units[0].ID != wantID {
		t.Fatalf("direct units = %+v, want single unit %q", direct.Units, wantID)
	}
	if len(walked.Units) != 1 || walked.Units[0].ID != wantID {
		t.Fatalf("walked units = %+v, want single unit %q", walked.Units, wantID)
	}
	if string(walked.Units[0].Content) != string(direct.Units[0].Content) {
		t.Fatalf("walked content diverged from direct reader")
	}
}
