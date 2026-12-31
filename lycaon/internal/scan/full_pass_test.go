package scan

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestFullPassCompletionCannotPrecedeItsRequestOrStart(t *testing.T) {
	requested := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	for _, started := range []time.Time{{}, requested.Add(time.Second)} {
		for _, completed := range []time.Time{requested.Add(-time.Hour), requested.Add(2 * time.Second)} {
			pass := FullPass{RequestedAt: requested, StartedAt: started, Members: []FullPassMember{{Scan: &api.CodeScan{CompletedAt: &completed}}}}
			got := pass.completedAt()
			if got.Before(requested) || (!started.IsZero() && got.Before(started)) {
				t.Fatalf("completion %s precedes request %s or start %s", got, requested, started)
			}
			if completed.After(started) && completed.After(requested) && !got.Equal(completed) {
				t.Fatalf("completion = %s, want latest member %s", got, completed)
			}
		}
	}
}

func TestParseRequiredRootsRejectsMissingScannersField(t *testing.T) {
	for _, tc := range []struct {
		name        string
		raw         string
		wantCorrupt bool
		want        []string
	}{
		{
			name:        "missing scanners key is corrupt",
			raw:         `[{"root_id":"r1","incarnation":"inc-1","canonical_path":"/a"}]`,
			wantCorrupt: true,
		},
		{
			name:        "null scanners is corrupt",
			raw:         `[{"root_id":"r1","incarnation":"inc-1","canonical_path":"/a","scanners":null}]`,
			wantCorrupt: true,
		},
		{
			name: "empty scanners array is valid",
			raw:  `[{"root_id":"r1","incarnation":"inc-1","canonical_path":"/a","scanners":[]}]`,
			want: []string{},
		},
		{
			name: "populated scanners array is valid",
			raw:  `[{"root_id":"r1","incarnation":"inc-1","canonical_path":"/a","scanners":["sast"]}]`,
			want: []string{"sast"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roots, err := parseRequiredRoots("pass-1", tc.raw)
			if tc.wantCorrupt {
				if !errors.Is(err, ErrCorruptPassRoots) {
					t.Fatalf("parseRequiredRoots err = %v, want ErrCorruptPassRoots", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseRequiredRoots unexpected err: %v", err)
			}
			if len(roots) != 1 || !slices.Equal(roots[0].Scanners, tc.want) {
				t.Fatalf("roots = %+v, want 1 root with scanners %v", roots, tc.want)
			}
		})
	}
}
