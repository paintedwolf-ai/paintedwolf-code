package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func diskIgnoresCase(t *testing.T) bool {
	t.Helper()
	root := t.TempDir()
	testutil.FailErr(t, "write probe", os.WriteFile(filepath.Join(root, "probe"), nil, 0o600))
	_, err := os.Lstat(filepath.Join(root, "PROBE"))
	return err == nil
}

func TestLookAtStepNamesExactlyOneState(t *testing.T) {
	foldsCase := diskIgnoresCase(t)
	write := func(name, body string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			t.Helper()
			path := filepath.Join(root, name)
			testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o700))
			testutil.FailErr(t, "write "+name, os.WriteFile(path, []byte(body), 0o600))
		}
	}
	link := func(from, to string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			t.Helper()
			testutil.FailErr(t, "link "+to, os.Link(filepath.Join(root, from), filepath.Join(root, to)))
		}
	}
	for _, tc := range []struct {
		name     string
		from, to string
		seed     []func(*testing.T, string)
		want     StepState
		oneEntry bool
		disk     string
	}{
		{name: "old name only", from: "a", to: "b", seed: []func(*testing.T, string){write("a", "old")}, want: StepUntouched},
		{name: "new name only", from: "a", to: "b", seed: []func(*testing.T, string){write("b", "new")}, want: StepDone},
		{name: "two entries", from: "a", to: "b", seed: []func(*testing.T, string){write("a", "old"), write("b", "new")}, want: StepBothNames},
		{name: "nothing", from: "a", to: "b", want: StepUnexpected},
		{name: "old name changed", from: "a", to: "b", seed: []func(*testing.T, string){write("a", "other")}, want: StepUnexpected},
		{name: "new name taken", from: "a", to: "b", seed: []func(*testing.T, string){write("a", "old"), write("b", "other")}, want: StepUnexpected},
		{name: "hard link by someone else", from: "a", to: "b", seed: []func(*testing.T, string){write("a", "old"), link("a", "b")}, want: StepUnexpected},
		{name: "moved with old content", from: "a", to: "b", seed: []func(*testing.T, string){write("b", "old")}, want: StepUnexpected},
		{name: "case variants as two entries", from: "a", to: "A", seed: []func(*testing.T, string){write("a", "old"), write("A", "new")}, want: StepBothNames, disk: "keeps case"},
		{name: "case before the rename", from: "a", to: "A", seed: []func(*testing.T, string){write("a", "old")}, want: StepUntouched, oneEntry: true, disk: "ignores case"},
		{name: "case renamed with old content", from: "a", to: "A", seed: []func(*testing.T, string){write("A", "old")}, want: StepRenamed, oneEntry: true, disk: "ignores case"},
		{name: "case renamed with new content", from: "a", to: "A", seed: []func(*testing.T, string){write("A", "new")}, want: StepDone, oneEntry: true, disk: "ignores case"},
		{name: "third spelling", from: "ab", to: "AB", seed: []func(*testing.T, string){write("Ab", "old")}, want: StepUnexpected, disk: "ignores case"},
		{name: "spelling of the folder", from: "dir/a", to: "DIR/a", seed: []func(*testing.T, string){write("dir/a", "old")}, want: StepUnexpected, disk: "ignores case"},
		{name: "new spelling of the folder with new content", from: "dir/a", to: "DIR/a", seed: []func(*testing.T, string){write("DIR/a", "new")}, want: StepUnexpected, disk: "ignores case"},
		{name: "new spelling of the folder with old content", from: "dir/a", to: "DIR/a", seed: []func(*testing.T, string){write("DIR/a", "old")}, want: StepUnexpected, disk: "ignores case"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.disk != "" && (tc.disk == "ignores case") != foldsCase {
				t.Skipf("needs a disk that %s", tc.disk)
			}
			root := t.TempDir()
			for _, seed := range tc.seed {
				seed(t, root)
			}
			side := func(name, body string) Endpoint {
				sum := sha256.Sum256([]byte(body))
				return Endpoint{Location: Location{Root: root, Rel: name}, Kind: EndpointFile, SHA256: hex.EncodeToString(sum[:])}
			}
			view := LookAtStep(side(tc.from, "old"), side(tc.to, "new"))
			if view.State != tc.want || view.OneEntry != tc.oneEntry || (view.Reason == nil) != (tc.want != StepUnexpected) {
				t.Fatalf("view = %+v, want state %d with one entry %v", view, tc.want, tc.oneEntry)
			}
		})
	}
}
