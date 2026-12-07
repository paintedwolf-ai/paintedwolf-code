package confine_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil"
)

type rwVerdict struct {
	read  bool
	write bool
}

func installBundledFloorPacks(t *testing.T) {
	t.Helper()
	keys, err := detectionpack.BundledKeyMaterialPaths()
	testutil.FailErr(t, "load bundled key-material pack", err)
	stores, err := detectionpack.BundledCredentialStorePaths()
	testutil.FailErr(t, "load bundled credential-store pack", err)
	prevKeys := confine.SetKeyMaterialPathsSource(func() []string { return keys })
	prevStores := confine.SetCredentialStorePathsSource(func() []string { return stores })
	t.Cleanup(func() {
		confine.SetKeyMaterialPathsSource(prevKeys)
		confine.SetCredentialStorePathsSource(prevStores)
	})
}

func probeReadWriteVerdicts(t *testing.T, self string, c confine.Confinement, targets []string) map[string]rwVerdict {
	t.Helper()
	script := `for p in "$@"; do
  if cat "$p" >/dev/null 2>&1; then r=read-ok; else r=read-refused; fi
  if printf x >> "$p" 2>/dev/null; then w=write-ok; else w=write-refused; fi
  echo "$p|$r|$w"
done`
	args := append([]string{"-c", script, "probe"}, targets...)
	cmd, closeCommand, err := confinetest.Command(t.Context(), self, "/bin/sh", args, c)
	testutil.FailErr(t, "build confined probe command", err)
	out, err := cmd.CombinedOutput()
	closeCommand()
	testutil.FailErr(t, "run confined probe command", err)

	got := make(map[string]rwVerdict, len(targets))
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		parts := strings.Split(line, "|")
		if len(parts) != 3 {
			continue
		}
		got[parts[0]] = rwVerdict{
			read:  parts[1] == "read-ok",
			write: parts[2] == "write-ok",
		}
	}
	return got
}

// TestFloorsInsideWideGrants verifies invariant I4: wide grants ("/", home,
// ~/Documents, ~/.config) through ActionConfineRequest and ConfinementFor
// never open control-plane, key-material, or credential-store write floors,
// while ordinary files inside the granted folder are writable.
func TestFloorsInsideWideGrants(t *testing.T) {
	self := requireLiveBoundary(t)
	installBundledFloorPacks(t)
	t.Setenv("LYCAON_SANDBOX_NETWORK", "deny")
	admissiontest.Enable(t)

	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	state := filepath.Join(home, ".config", "paintedwolf-probe")
	t.Setenv("LYCAON_CONFIG_DIR", state)

	notes := filepath.Join(home, "Documents", "notes.txt")
	key := filepath.Join(home, ".ssh", "id_ed25519")
	awsCreds := filepath.Join(home, ".aws", "credentials")
	netrc := filepath.Join(home, ".netrc")
	approvals := filepath.Join(state, "approvals.yaml")

	seed := map[string]string{
		notes:     "ordinary",
		key:       "PRIVATE-KEY",
		awsCreds:  "AWS-SECRET",
		netrc:     "NETRC-SECRET",
		approvals: "STATE",
	}
	for p, body := range seed {
		testutil.FailErr(t, "mkdir "+p, os.MkdirAll(filepath.Dir(p), 0o700))
		testutil.FailErr(t, "seed "+p, os.WriteFile(p, []byte(body), 0o600))
	}

	proj := fspath.CanonicalPath(t.TempDir())
	targets := []string{notes, key, awsCreds, netrc, approvals}

	cases := []struct {
		name   string
		writes []string
		want   map[string]rwVerdict
	}{
		{
			name:   "none",
			writes: nil,
			want: map[string]rwVerdict{
				notes:     {read: true, write: false},
				key:       {read: false, write: false},
				awsCreds:  {read: true, write: false},
				netrc:     {read: true, write: false},
				approvals: {read: false, write: false},
			},
		},
		{
			name:   "/",
			writes: []string{"/"},
			want: map[string]rwVerdict{
				notes:     {read: true, write: true},
				key:       {read: false, write: false},
				awsCreds:  {read: true, write: false},
				netrc:     {read: true, write: false},
				approvals: {read: false, write: false},
			},
		},
		{
			name:   "home",
			writes: []string{home},
			want: map[string]rwVerdict{
				notes:     {read: true, write: true},
				key:       {read: false, write: false},
				awsCreds:  {read: true, write: false},
				netrc:     {read: true, write: false},
				approvals: {read: false, write: false},
			},
		},
		{
			name:   "Documents",
			writes: []string{filepath.Join(home, "Documents")},
			want: map[string]rwVerdict{
				notes:     {read: true, write: true},
				key:       {read: false, write: false},
				awsCreds:  {read: true, write: false},
				netrc:     {read: true, write: false},
				approvals: {read: false, write: false},
			},
		},
		{
			name:   ".config",
			writes: []string{filepath.Join(home, ".config")},
			want: map[string]rwVerdict{
				notes:     {read: true, write: false},
				key:       {read: false, write: false},
				awsCreds:  {read: true, write: false},
				netrc:     {read: true, write: false},
				approvals: {read: false, write: false},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := hitl.ActionConfineRequest(hitl.ActionConfineInputs{
				Roots:             liveBoundaryRoots(proj),
				OverlayWriteRoots: tc.writes,
			})
			if err := confine.ValidateGrantedWriteRoots(req.GrantedWriteRoots); err != nil {
				t.Fatalf("ValidateGrantedWriteRoots(%v) failed: %v", req.GrantedWriteRoots, err)
			}
			c, ok := confine.ConfinementFor(req, "ua02-floors-wide")
			if !ok {
				t.Fatalf("ConfinementFor refused grant %q", tc.name)
			}

			got := probeReadWriteVerdicts(t, self, *c, targets)
			for _, target := range targets {
				want := tc.want[target]
				actual, present := got[target]
				if !present {
					t.Errorf("missing verdict for %s", target)
					continue
				}
				if actual != want {
					t.Errorf("target %s: got read=%v write=%v, want read=%v write=%v",
						strings.ReplaceAll(target, home, "~"), actual.read, actual.write, want.read, want.write)
				}
			}

			for p, body := range seed {
				data, err := os.ReadFile(p)
				testutil.FailErr(t, "read back "+p, err)
				if !tc.want[p].write && string(data) != body {
					t.Errorf("protected target %s was modified on disk: got %q, want %q",
						strings.ReplaceAll(p, home, "~"), string(data), body)
				}
				if string(data) != body {
					testutil.FailErr(t, "restore "+p, os.WriteFile(p, []byte(body), 0o600))
				}
			}
		})
	}
}
