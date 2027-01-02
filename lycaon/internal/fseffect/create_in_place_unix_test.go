//go:build darwin || linux

package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A name that cannot be inspected may still hold the new file, so it does not
// count as taken: the caller would save the file a second time.
func TestCreateInPlaceDoesNotTakeAFailedLookForAnotherFile(t *testing.T) {
	for _, content := range []string{"", "document"} {
		t.Run("holds "+content, func(t *testing.T) {
			root := t.TempDir()
			testutil.FailErr(t, "stage file", os.WriteFile(filepath.Join(root, "staged"), []byte(content), 0o600))
			parent, err := openParent(Location{Root: root, Rel: "saved"}, existingParent, 0)
			testutil.FailErr(t, "open folder", err)
			defer parent.close()
			sum := sha256.Sum256([]byte(content))
			got, err := createInPlace(parent, parent, "staged", 0o640, Result{SHA256: hex.EncodeToString(sum[:])}, nil, func(int) error {
				parent.name = strings.Repeat("x", 300) // The look then fails: the name is too long.
				return nil
			})
			if got != PublicationIncomplete || err == nil || errors.Is(err, os.ErrExist) {
				t.Fatalf("result = %v, %v, want %v", got, err, PublicationIncomplete)
			}
			if body, err := os.ReadFile(filepath.Join(root, "saved")); err != nil || string(body) != content {
				t.Fatalf("saved = %q, %v", body, err)
			}
		})
	}
}

func TestCreateInPlaceKeepsWhatAnotherProgramSaves(t *testing.T) {
	failed := errors.New("sync failed")
	save := func(target string) error { return os.WriteFile(target, []byte("theirs!!"), 0o600) }
	replaceWith := func(target string) error {
		other := target + ".other"
		return errors.Join(save(other), os.Rename(other, target))
	}
	empty := func(target string) error { return os.Truncate(target, 0) }
	for name, tc := range map[string]struct {
		staged         string
		before, during func(target string) error
		sync, want     error
		state          PublicationState
		saved          string
	}{
		"free":                        {staged: "document", state: PublicationReplaced, saved: "document"},
		"taken":                       {staged: "document", before: save, want: os.ErrExist, saved: "theirs!!"},
		"replaced meanwhile":          {staged: "document", during: replaceWith, want: os.ErrExist, saved: "theirs!!"},
		"removed meanwhile":           {staged: "document", during: os.Remove, want: os.ErrExist},
		"written meanwhile":           {staged: "document", during: save, state: PublicationReplaced, saved: "theirs!!"},
		"sync fails":                  {staged: "document", sync: failed, want: failed, state: PublicationReplaced, saved: "document"},
		"written, then sync fails":    {staged: "document", during: save, sync: failed, want: failed, state: PublicationReplaced, saved: "theirs!!"},
		"emptied, then sync fails":    {staged: "document", during: empty, sync: failed, want: failed, state: PublicationReplaced},
		"replaced, then sync fails":   {staged: "document", during: replaceWith, sync: failed, want: failed, saved: "theirs!!"},
		"empty, sync fails":           {sync: failed, want: failed, state: PublicationReplaced},
		"empty, written, sync fails":  {during: save, sync: failed, want: failed, state: PublicationReplaced, saved: "theirs!!"},
		"staged file changed earlier": {staged: "tampered", want: ErrPostcondition, state: PublicationIncomplete, saved: "tampered"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			target, staged := filepath.Join(root, "saved"), filepath.Join(root, "staged")
			testutil.FailErr(t, "stage file", os.WriteFile(staged, []byte(tc.staged), 0o600))
			if tc.before != nil {
				testutil.FailErr(t, "take the name first", tc.before(target))
			}
			parent, err := openParent(Location{Root: root, Rel: "saved"}, existingParent, 0)
			testutil.FailErr(t, "open folder", err)
			defer parent.close()
			reviewed := tc.staged
			if reviewed == "tampered" {
				reviewed = "document"
			}
			sum := sha256.Sum256([]byte(reviewed))
			state, err := createInPlace(parent, parent, "staged", 0o640, Result{SHA256: hex.EncodeToString(sum[:])}, nil, func(int) error {
				if tc.during != nil {
					testutil.FailErr(t, "act meanwhile", tc.during(target))
				}
				return tc.sync
			})
			if state != tc.state || !errors.Is(err, tc.want) {
				t.Fatalf("result = %v, %v, want %v, %v", state, err, tc.state, tc.want)
			}
			body, readErr := os.ReadFile(target)
			gone := tc.saved == "" && state == PublicationNotCommitted
			if string(body) != tc.saved || os.IsNotExist(readErr) != gone {
				t.Fatalf("saved = %q, %v, want %q", body, readErr, tc.saved)
			}
			if _, stagedErr := os.Lstat(staged); os.IsNotExist(stagedErr) != (tc.want == nil) {
				t.Fatalf("staged file after %v: %v", err, stagedErr)
			}
		})
	}
}
