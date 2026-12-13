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
		name        string
		offered     []string
		modes       map[string]map[string]bool
		sessionMode string
		want        bool
	}{
		{
			name:    "readonly_patch_dry_run_only_is_not_mutation_capable",
			offered: []string{"command"},
			modes: map[string]map[string]bool{
				"patch": {"dry-run": true},
			},
			want: false,
		},
		{
			name:    "tee_without_write_mode_is_not_mutation_capable",
			offered: []string{"command"},
			modes: map[string]map[string]bool{
				"tee": {},
			},
			want: false,
		},
		{
			name:    "authorized_patch_mutation_control_is_mutation_capable",
			offered: []string{"command"},
			modes: map[string]map[string]bool{
				"patch": {"dry-run": true, "mutation": true},
			},
			want: true,
		},
		{
			name:    "authorized_tee_each_target_is_mutation_capable",
			offered: []string{"command"},
			modes: map[string]map[string]bool{
				"tee": {"each-target": true},
			},
			want: true,
		},
		{
			name:        "ask_mode_clamps_mutation_capable",
			offered:     []string{"command"},
			sessionMode: string(api.SessionModeAsk),
			modes: map[string]map[string]bool{
				"patch": {"dry-run": true, "mutation": true},
				"tee":   {"each-target": true},
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := toolreach.Freeze(tc.offered, nil).WithProgramModes(func(name, mode string) bool {
				return tc.modes[name][mode]
			})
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
