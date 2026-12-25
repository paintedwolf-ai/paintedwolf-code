package settings

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
)

const retainedApprovalSettings = `approval_posture: balanced
rules:
  - category: host
    pattern: blocked.example
    effect: deny
grants:
  - id: retained-host
    category: host
    pattern: allowed.example
    title: Allow host
    scope: device
    granted_by_person_id: person-1
`

func incompatibleSecretLease(expires time.Time, unknownField bool) string {
	lease := fmt.Sprintf(`  - id: incompatible-secret
    category: secret
    scope: project
    project_id: project-id
    pattern: %s
    title: Allow for 1 hour
    granted_by_person_id: person-1
    expires_at: %s
    secret_destination_id: provider
    secret_fingerprints: [sf1_one]
`, secretmatch.FingerprintDigest([]secretmatch.SecretFingerprint{"sf1_one"}), expires.Format(time.RFC3339))
	if unknownField {
		lease += "    secret_surface: model_request\n"
	}
	return lease
}

func TestIncompatibleSecretLeaseRequiresExplicitRecovery(t *testing.T) {
	for _, unknownField := range []bool{false, true} {
		for _, expired := range []bool{false, true} {
			t.Run(fmt.Sprintf("unknown-field=%t/expired=%t", unknownField, expired), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "approvals.yaml")
				ttl := time.Hour
				if expired {
					ttl = -time.Hour
				}
				raw := []byte(retainedApprovalSettings + incompatibleSecretLease(time.Now().UTC().Add(ttl), unknownField))
				testutil.FailErr(t, "write incompatible approvals", os.WriteFile(path, raw, 0o600))
				store, err := NewApprovalStoreAt(path)
				if err == nil || store != nil {
					t.Fatalf("incompatible authority loaded: store=%v, err=%v", store, err)
				}
				for _, detail := range []string{path, "file is unchanged", "remove only that grant"} {
					if !strings.Contains(err.Error(), detail) {
						t.Fatalf("recovery error missing %q: %v", detail, err)
					}
				}
				if !unknownField && !strings.Contains(err.Error(), "incompatible-secret") {
					t.Fatalf("invalid grant is unidentified: %v", err)
				}
				after, readErr := os.ReadFile(path)
				testutil.FailErr(t, "read refused approvals", readErr)
				if !bytes.Equal(after, raw) {
					t.Fatal("refusing incompatible authority changed the approvals file")
				}
			})
		}
	}
}

func TestSecretLeaseRecoveryPreservesOtherApprovalsAndRequiresReapproval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "approvals.yaml")
	lease := incompatibleSecretLease(time.Now().UTC().Add(time.Hour), true)
	raw := []byte(retainedApprovalSettings + lease)
	testutil.FailErr(t, "write incompatible approvals", os.WriteFile(path, raw, 0o600))
	if _, err := NewApprovalStoreAt(path); err == nil {
		t.Fatal("incompatible lease was accepted")
	}
	recovered := bytes.TrimSuffix(raw, []byte(lease))
	testutil.FailErr(t, "remove reviewed incompatible lease", os.WriteFile(path, recovered, 0o600))
	store, err := NewApprovalStoreAt(path)
	testutil.FailErr(t, "load recovered approvals", err)
	if store.Posture() != gate.PostureBalanced || len(store.OverlayRules()) != 1 {
		t.Fatal("recovery lost posture or policy")
	}
	grants := store.GlobalGrants()
	if len(grants) != 1 || grants[0].ID != "retained-host" {
		t.Fatalf("recovery changed unrelated grants: %+v", grants)
	}
	approvalGate := NewRuleApprovalGate(store, emptySources()).(*RuleApprovalGate)
	if approvalGate.SecretFingerprintsCovered("", "project-id", "provider", "model_request", []string{"sf1_one"}) {
		t.Fatal("removing the incompatible lease retained secret authority")
	}
	putSecretGrant(t, store, "reviewed-secret", "project-id", t.TempDir(), []secretmatch.SecretFingerprint{"sf1_one"})
	reloaded, err := NewApprovalStoreAt(path)
	testutil.FailErr(t, "reload reviewed recipient lease", err)
	approvalGate = NewRuleApprovalGate(reloaded, emptySources()).(*RuleApprovalGate)
	if !approvalGate.SecretFingerprintsCovered("", "project-id", "provider", "model_request", []string{"sf1_one"}) {
		t.Fatal("new approval did not restore the reviewed recipient authority")
	}
	if approvalGate.SecretFingerprintsCovered("", "project-id", "other-provider", "model_request", []string{"sf1_one"}) {
		t.Fatal("new approval widened to another recipient")
	}
}

func TestLocalPortYAMLRefusesMissingPortAndPortZeroWithoutMutation(t *testing.T) {
	invalidCases := []struct {
		name string
		yaml string
	}{
		{
			name: "missing port without any_port",
			yaml: `grants:
  - id: bad_missing_port
    scope: device
    category: local_port
    pattern: "any (listen)"
    local_port:
      listen: true
    title: Allow on this device
    granted_by_person_id: person-1
    coverage: listening on any local port
`,
		},
		{
			name: "port zero without any_port",
			yaml: `grants:
  - id: bad_zero_port
    scope: device
    category: local_port
    pattern: "0 (connect)"
    local_port:
      port: 0
      connect: true
    title: Allow on this device
    granted_by_person_id: person-1
    coverage: connecting to local port 0
`,
		},
		{
			name: "both any_port and specific port",
			yaml: `grants:
  - id: bad_both_port
    scope: device
    category: local_port
    pattern: "8080 (listen)"
    local_port:
      port: 8080
      any_port: true
      listen: true
    title: Allow on this device
    granted_by_person_id: person-1
    coverage: listening on local port 8080
`,
		},
		{
			name: "missing direction",
			yaml: `grants:
  - id: bad_no_dir
    scope: device
    category: local_port
    pattern: "8080"
    local_port:
      port: 8080
    title: Allow on this device
    granted_by_person_id: person-1
    coverage: local port 8080
`,
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "approvals.yaml")
			orig := []byte(tc.yaml)
			testutil.FailErr(t, "write invalid approvals.yaml", os.WriteFile(path, orig, 0o600))
			_, err := NewApprovalStoreAt(path)
			if err == nil {
				t.Fatalf("NewApprovalStoreAt unexpectedly accepted %s", tc.name)
			}
			if !strings.Contains(err.Error(), "local_port") {
				t.Fatalf("refusal error %q did not cite local_port", err)
			}
			after, err := os.ReadFile(path)
			testutil.FailErr(t, "read approvals.yaml after refusal", err)
			if !bytes.Equal(orig, after) {
				t.Fatalf("refused approvals.yaml was mutated:\nbefore:\n%s\nafter:\n%s", orig, after)
			}
		})
	}

	// Valid explicit any_port: true and specific port: 8765 load cleanly.
	validPath := filepath.Join(t.TempDir(), "approvals.yaml")
	validYAML := []byte(`grants:
  - id: good_any_port
    scope: device
    category: local_port
    pattern: "any (listen)"
    local_port:
      any_port: true
      listen: true
    title: Allow on this device
    granted_by_person_id: person-1
    coverage: listening on any local port
  - id: good_specific_port
    scope: device
    category: local_port
    pattern: "8765 (connect)"
    local_port:
      port: 8765
      connect: true
    title: Allow on this device
    granted_by_person_id: person-1
    coverage: connecting to local port 8765
`)
	testutil.FailErr(t, "write valid approvals.yaml", os.WriteFile(validPath, validYAML, 0o600))
	store, err := NewApprovalStoreAt(validPath)
	testutil.FailErr(t, "load valid local_port approvals.yaml", err)
	if len(store.GlobalGrants()) != 2 {
		t.Fatalf("loaded grants = %d, want 2", len(store.GlobalGrants()))
	}
}
