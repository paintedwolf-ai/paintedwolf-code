//go:build darwin || linux

package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCreateInPlaceKeepsWhatAnotherProgramSaves(t *testing.T) {
	stop := errors.New("stop")
	rename := func(target string) error {
		other := target + ".other"
		return errors.Join(os.WriteFile(other, []byte("theirs"), 0o600), os.Rename(other, target))
	}
	write := func(target string) error { return os.WriteFile(target, []byte("theirs"), 0o600) }
	for name, tc := range map[string]struct {
		before, during func(target string) error
		failure, want  error
		content        string
	}{
		"free":                      {content: "document"},
		"taken":                     {before: write, want: os.ErrExist, content: "theirs"},
		"replaced meanwhile":        {during: rename, want: os.ErrExist, content: "theirs"},
		"written meanwhile":         {during: write, want: os.ErrExist, content: "theirs"},
		"removed meanwhile":         {during: os.Remove, want: os.ErrExist},
		"failed":                    {failure: stop, want: stop},
		"failed after its takeover": {during: rename, failure: stop, want: stop, content: "theirs"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "saved")
			testutil.FailErr(t, "stage file", os.WriteFile(filepath.Join(root, "staged"), []byte("document"), 0o600))
			if tc.before != nil {
				testutil.FailErr(t, "take the name first", tc.before(target))
			}
			parent, err := openParent(Location{Root: root, Rel: "saved"}, false, 0)
			testutil.FailErr(t, "open folder", err)
			defer parent.close()
			err = createInPlace(parent, "staged", 0o640, nil, func(stage) error {
				if tc.during != nil {
					testutil.FailErr(t, "act meanwhile", tc.during(target))
				}
				return tc.failure
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("result = %v, want %v", err, tc.want)
			}
			body, readErr := os.ReadFile(target)
			if string(body) != tc.content || (tc.content == "") != os.IsNotExist(readErr) {
				t.Fatalf("saved = %q, %v, want %q", body, readErr, tc.content)
			}
			_, stagedErr := os.Lstat(filepath.Join(root, "staged"))
			if os.IsNotExist(stagedErr) != (tc.want == nil) {
				t.Fatalf("staged file after %v: %v", err, stagedErr)
			}
		})
	}
}
