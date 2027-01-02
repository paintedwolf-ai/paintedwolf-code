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

func TestBoundaryProtectedWriteApprovalScope(t *testing.T) {
	self := requireLiveBoundary(t)
	parent := t.TempDir()
	configDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	data := filepath.Join(parent, "data")
	certificate := filepath.Join(data, "certificate.pem")
	credential := filepath.Join(data, "credentials")
	control := filepath.Join(configDir, "api.token")
	for _, path := range []string{certificate, credential, control} {
		testutil.FailErr(t, "create fixture directory", os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "create synthetic protected fixture", os.WriteFile(path, []byte("synthetic fixture\n"), 0o600))
	}
	confine.SetCredentialStorePathsSource(func() []string { return []string{data} })
	t.Cleanup(func() { confine.SetCredentialStorePathsSource(nil) })
	for _, tc := range []struct {
		name               string
		grant              string
		reviewedRoot       string
		certificateAllowed bool
		credentialAllowed  bool
	}{
		{name: "unapproved"},
		{name: "certificate", grant: certificate, certificateAllowed: true},
		{name: "credential", grant: credential, credentialAllowed: true},
		{name: "directory", grant: parent + string(filepath.Separator), certificateAllowed: true, credentialAllowed: true},
		{name: "reviewed directory", reviewedRoot: parent},
		{name: "reviewed and protected directories", reviewedRoot: parent, grant: data + string(filepath.Separator), certificateAllowed: true, credentialAllowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			boundary := confine.Confinement{Roots: []string{parent}}
			if tc.reviewedRoot != "" {
				boundary.GrantedWriteRoots = []string{tc.reviewedRoot}
			}
			if tc.grant != "" {
				boundary.ProtectedWriteGrants = []confine.ProtectedPathGrant{confine.NewProtectedPathGrant(tc.grant)}
			}
			for _, probe := range []struct {
				path    string
				allowed bool
			}{
				{certificate, tc.certificateAllowed}, {credential, tc.credentialAllowed}, {control, false},
			} {
				code, output := confinedRun(t, self, boundary, "/bin/sh", "-c", `printf approved > "$1"`, "write-fixture", probe.path)
				if (code == 0) != probe.allowed {
					t.Fatalf("write %s exit=%d allowed=%v output=%s", probe.path, code, probe.allowed, output)
				}
			}
		})
	}
}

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
	prevKeys := confine.SetKeyMaterialSource(func() confine.KeyMaterial { return confine.KeyMaterial{Paths: keys} })
	prevStores := confine.SetCredentialStorePathsSource(func() []string { return stores })
	t.Cleanup(func() {
		confine.SetKeyMaterialSource(prevKeys)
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
			if err := confine.ValidateGrantedWriteRoots(req.GrantedWriteRoots, ""); err != nil {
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

// TestProtectedGrantsPlatformParity verifies D6, D7, and D24 (evidence §6.2):
// macOS and Linux give identical read/write verdicts for exact protected grants
// on key material and credential stores, including pre-created new protected files.
func TestProtectedGrantsPlatformParity(t *testing.T) {
	self := requireLiveBoundary(t)
	installBundledFloorPacks(t)
	t.Setenv("LYCAON_SANDBOX_NETWORK", "deny")
	admissiontest.Enable(t)

	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	state := filepath.Join(home, ".config", "paintedwolf-probe")
	t.Setenv("LYCAON_CONFIG_DIR", state)

	sshDir := filepath.Join(home, ".ssh")
	key := filepath.Join(sshDir, "id_ed25519")
	otherKey := filepath.Join(sshDir, "other_key")
	newKey := filepath.Join(sshDir, "new_key")
	awsCreds := filepath.Join(home, ".aws", "credentials")
	netrc := filepath.Join(home, ".netrc")
	approvals := filepath.Join(state, "approvals.yaml")

	seed := map[string]string{
		key:       "PRIVATE-KEY",
		otherKey:  "OTHER-KEY",
		awsCreds:  "AWS-SECRET",
		netrc:     "NETRC-SECRET",
		approvals: "STATE",
	}
	for p, body := range seed {
		testutil.FailErr(t, "mkdir "+p, os.MkdirAll(filepath.Dir(p), 0o700))
		testutil.FailErr(t, "seed "+p, os.WriteFile(p, []byte(body), 0o600))
	}

	proj := fspath.CanonicalPath(t.TempDir())

	cases := []struct {
		name      string
		writes    []string
		reads     []string
		precreate string
		targets   []string
		want      map[string]rwVerdict
	}{
		{
			name:    "write key file",
			writes:  []string{key},
			targets: []string{key, otherKey, awsCreds, approvals},
			want: map[string]rwVerdict{
				key:       {read: true, write: true},
				otherKey:  {read: false, write: false},
				awsCreds:  {read: true, write: false},
				approvals: {read: false, write: false},
			},
		},
		{
			name:    "write ssh folder",
			writes:  []string{sshDir + string(filepath.Separator)},
			targets: []string{key, otherKey, awsCreds, approvals},
			want: map[string]rwVerdict{
				key:       {read: true, write: true},
				otherKey:  {read: true, write: true},
				awsCreds:  {read: true, write: false},
				approvals: {read: false, write: false},
			},
		},
		{
			name:      "write precreated new key",
			writes:    []string{newKey},
			precreate: newKey,
			targets:   []string{newKey, key, otherKey},
			want: map[string]rwVerdict{
				newKey:   {read: true, write: true},
				key:      {read: false, write: false},
				otherKey: {read: false, write: false},
			},
		},
		{
			name:    "write aws credentials",
			writes:  []string{awsCreds},
			targets: []string{awsCreds, key, netrc, approvals},
			want: map[string]rwVerdict{
				awsCreds:  {read: true, write: true},
				key:       {read: false, write: false},
				netrc:     {read: true, write: false},
				approvals: {read: false, write: false},
			},
		},
		{
			name:    "read key file",
			reads:   []string{key},
			targets: []string{key, otherKey},
			want: map[string]rwVerdict{
				key:      {read: true, write: false},
				otherKey: {read: false, write: false},
			},
		},
		{
			name:    "read ssh folder",
			reads:   []string{sshDir + string(filepath.Separator)},
			targets: []string{key, otherKey},
			want: map[string]rwVerdict{
				key:      {read: true, write: false},
				otherKey: {read: true, write: false},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.precreate != "" {
				testutil.FailErr(t, "precreate "+tc.precreate, os.WriteFile(tc.precreate, nil, 0o600))
				t.Cleanup(func() { _ = os.Remove(tc.precreate) })
			}
			req := hitl.ActionConfineRequest(hitl.ActionConfineInputs{
				Roots:             liveBoundaryRoots(proj),
				OverlayWriteRoots: tc.writes,
				OverlayReadPaths:  tc.reads,
			})
			c, ok := confine.ConfinementFor(req, "ua02-protected-parity")
			if !ok {
				t.Fatalf("ConfinementFor refused %q", tc.name)
			}
			got := probeReadWriteVerdicts(t, self, *c, tc.targets)
			for _, target := range tc.targets {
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
				if string(data) != body {
					testutil.FailErr(t, "restore "+p, os.WriteFile(p, []byte(body), 0o600))
				}
			}
		})
	}
}

// TestExactFileGrantsPlatformParity verifies D7, D18, and D24 (evidence §6.3):
// ordinary exact file grants (existing and pre-created) allow writing only that
// file and refuse siblings, renames, and directory creation equally on macOS and Linux.
func TestExactFileGrantsPlatformParity(t *testing.T) {
	self := requireLiveBoundary(t)
	t.Setenv("LYCAON_SANDBOX_NETWORK", "deny")
	admissiontest.Enable(t)

	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(home, ".config", "paintedwolf-probe"))

	docs := filepath.Join(home, "Documents")
	notes := filepath.Join(docs, "notes.txt")
	other := filepath.Join(docs, "other.txt")
	newFile := filepath.Join(docs, "new.txt")
	sibling := filepath.Join(docs, "sibling.txt")
	deep := filepath.Join(docs, "sub", "deep.txt")
	newDir := filepath.Join(docs, "newdir")

	testutil.FailErr(t, "mkdir docs/sub", os.MkdirAll(filepath.Join(docs, "sub"), 0o700))
	testutil.FailErr(t, "seed notes", os.WriteFile(notes, []byte("n"), 0o600))
	testutil.FailErr(t, "seed other", os.WriteFile(other, []byte("o"), 0o600))

	proj := fspath.CanonicalPath(t.TempDir())

	script := `for op in "$@"; do set -- $op; k=$1; p=$2
case $k in
append) printf x >> "$p" 2>/dev/null && r=ok || r=refused;;
create) printf x > "$p" 2>/dev/null && r=ok || r=refused;;
truncate) printf y > "$p" 2>/dev/null && r=ok || r=refused;;
rename) mv "$p" "$p.tmp" 2>/dev/null && mv "$p.tmp" "$p" && r=ok || r=refused;;
mkdir) mkdir "$p" 2>/dev/null && r=ok || r=refused;;
esac; echo "$k|$p|$r"; done`

	cases := []struct {
		name      string
		grant     string
		precreate string
		ops       []string
		want      map[string]bool
	}{
		{
			name:  "existing file",
			grant: notes,
			ops: []string{
				"append " + notes,
				"truncate " + notes,
				"append " + other,
				"create " + sibling,
				"create " + deep,
				"rename " + notes,
				"mkdir " + newDir,
			},
			want: map[string]bool{
				"append|" + notes:   true,
				"truncate|" + notes: true,
				"append|" + other:   false,
				"create|" + sibling: false,
				"create|" + deep:    false,
				"rename|" + notes:   false,
				"mkdir|" + newDir:   false,
			},
		},
		{
			name:      "precreated missing file",
			grant:     newFile,
			precreate: newFile,
			ops: []string{
				"truncate " + newFile,
				"append " + newFile,
				"append " + other,
				"create " + sibling,
				"create " + deep,
				"mkdir " + newDir,
			},
			want: map[string]bool{
				"truncate|" + newFile: true,
				"append|" + newFile:   true,
				"append|" + other:     false,
				"create|" + sibling:   false,
				"create|" + deep:      false,
				"mkdir|" + newDir:     false,
			},
		},
		{
			name:  "folder",
			grant: docs,
			ops: []string{
				"append " + notes,
				"truncate " + notes,
				"append " + other,
				"create " + newFile,
				"create " + sibling,
				"create " + deep,
				"rename " + notes,
				"mkdir " + newDir,
			},
			want: map[string]bool{
				"append|" + notes:   true,
				"truncate|" + notes: true,
				"append|" + other:   true,
				"create|" + newFile: true,
				"create|" + sibling: true,
				"create|" + deep:    true,
				"rename|" + notes:   true,
				"mkdir|" + newDir:   true,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.precreate != "" {
				testutil.FailErr(t, "precreate "+tc.precreate, os.WriteFile(tc.precreate, nil, 0o644))
			}
			req := hitl.ActionConfineRequest(hitl.ActionConfineInputs{
				Roots:             liveBoundaryRoots(proj),
				OverlayWriteRoots: []string{tc.grant},
			})
			c, ok := confine.ConfinementFor(req, "ua02-exact-parity")
			if !ok {
				t.Fatalf("ConfinementFor refused %q", tc.name)
			}
			args := append([]string{"-c", script, "probe"}, tc.ops...)
			cmd, closeCommand, err := confinetest.Command(t.Context(), self, "/bin/sh", args, *c)
			testutil.FailErr(t, "build confined command", err)
			out, err := cmd.CombinedOutput()
			closeCommand()
			testutil.FailErr(t, "run confined command", err)

			got := make(map[string]bool, len(tc.ops))
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				parts := strings.Split(line, "|")
				if len(parts) != 3 {
					continue
				}
				got[parts[0]+"|"+parts[1]] = parts[2] == "ok"
			}
			for key, wantOK := range tc.want {
				actualOK, present := got[key]
				if !present {
					t.Errorf("missing verdict for %s", key)
					continue
				}
				if actualOK != wantOK {
					t.Errorf("%s: got ok=%v, want ok=%v", strings.ReplaceAll(key, home, "~"), actualOK, wantOK)
				}
			}
			for _, p := range []string{"new.txt", "sibling.txt", "sub/deep.txt", "newdir", "notes.txt.tmp"} {
				_ = os.RemoveAll(filepath.Join(docs, p))
			}
			testutil.FailErr(t, "restore notes", os.WriteFile(notes, []byte("n"), 0o600))
			testutil.FailErr(t, "restore other", os.WriteFile(other, []byte("o"), 0o600))
		})
	}
}
