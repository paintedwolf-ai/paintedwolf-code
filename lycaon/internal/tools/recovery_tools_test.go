package tools

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRegisterRecoveryFactsProfileMutationCapableModes(t *testing.T) {
	cases := []struct {
		name             string
		offered          []string
		programs         map[string]bool
		modes            map[string]map[string]bool
		sessionMode      string
		assertProgram    string
		assertDeniedMode string
		want             bool
	}{
		{
			name:             "readonly_patch_dry_run_only_is_not_mutation_capable",
			offered:          []string{"command"},
			programs:         map[string]bool{"patch": true},
			modes:            map[string]map[string]bool{"patch": {"dry-run": true}},
			assertProgram:    "patch",
			assertDeniedMode: "mutation",
			want:             false,
		},
		{
			name:             "tee_without_write_mode_is_not_mutation_capable",
			offered:          []string{"command"},
			programs:         map[string]bool{"tee": true},
			modes:            map[string]map[string]bool{"tee": {}},
			assertProgram:    "tee",
			assertDeniedMode: "each-target",
			want:             false,
		},
		{
			name:     "authorized_patch_mutation_control_is_mutation_capable",
			offered:  []string{"command"},
			programs: map[string]bool{"patch": true},
			modes:    map[string]map[string]bool{"patch": {"dry-run": true, "mutation": true}},
			want:     true,
		},
		{
			name:     "authorized_tee_each_target_is_mutation_capable",
			offered:  []string{"command"},
			programs: map[string]bool{"tee": true},
			modes:    map[string]map[string]bool{"tee": {"each-target": true}},
			want:     true,
		},
		{
			name:        "ask_mode_clamps_mutation_capable",
			offered:     []string{"command"},
			sessionMode: string(api.SessionModeAsk),
			programs:    map[string]bool{"patch": true, "tee": true},
			modes: map[string]map[string]bool{
				"patch": {"dry-run": true, "mutation": true},
				"tee":   {"each-target": true},
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := toolreach.Offered(tc.offered).WithProgramTable(
				toolreach.NewProgramTable(tc.programs, tc.modes),
			)
			if tc.assertProgram != "" {
				if !req.Program(tc.assertProgram) {
					t.Fatalf("expected Program(%q) reach to be true in fixture", tc.assertProgram)
				}
				if req.ProgramMode(tc.assertProgram, tc.assertDeniedMode) {
					t.Fatalf("expected ProgramMode(%q, %q) to be denied in fixture", tc.assertProgram, tc.assertDeniedMode)
				}
			}
			ctx := toolreach.WithRequest(context.Background(), req)
			gc := &oar.GuardContext{}
			gc.Session.SessionMode = tc.sessionMode
			RegisterRecoveryFacts(ctx, gc)
			if gc.Workers.ProfileMutationCapable != tc.want {
				t.Fatalf("ProfileMutationCapable = %v, want %v", gc.Workers.ProfileMutationCapable, tc.want)
			}
		})
	}
}
