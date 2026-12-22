package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestRecordWriteServiceEffectClassConfinement(t *testing.T) {
	t.Parallel()
	const mod = "github.com/lycaon/lycaon"
	svcPath := mod + "/internal/fx.Apply"

	cases := map[string]struct {
		body   string
		effect recordrelations.EffectClass
		want   invariantstest.Outcome
	}{
		"host_state_clean": {
			body:   "package fx\n\nfunc Apply() error { return nil }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Passes,
		},
		"host_state_reaches_workspace_write": {
			body:   "package fx\n\nimport \"os\"\n\nfunc Apply() error { return helper() }\nfunc helper() error { return os.WriteFile(\"x\", nil, 0o600) }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_reaches_egress": {
			body:   "package fx\n\nimport \"net/http\"\n\nfunc Apply() error { _, err := http.Get(\"https://example.com\"); return err }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"workspace_allows_write_forbids_egress": {
			body:   "package fx\n\nimport \"os\"\n\nfunc Apply() error { return os.WriteFile(\"x\", nil, 0o600) }\n",
			effect: recordrelations.EffectWorkspace,
			want:   invariantstest.Passes,
		},
		"workspace_reaches_egress": {
			body:   "package fx\n\nimport \"net/http\"\n\nfunc Apply() error { _, err := http.Get(\"https://example.com\"); return err }\n",
			effect: recordrelations.EffectWorkspace,
			want:   invariantstest.Violates,
		},
		"missing_service_symbol": {
			body:   "package fx\n\nfunc Other() error { return nil }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := map[string]string{
				"lycaon/internal/fx/fx.go": tc.body,
			}
			rule := invariants.Invariant{
				Name: "fixture-record-write-effect",
				Check: func(r *invariants.Run) {
					forbiddencalls.CheckServiceEffectClass(r, r.Types(), "fixture_rel", svcPath, tc.effect)
				},
			}
			wantCount := 0
			if tc.want == invariantstest.Violates {
				wantCount = 1
			}
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), tc.want, wantCount)
		})
	}
}
