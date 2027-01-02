package projectignore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSecretRemoveRefusesAmbiguousAndRefusedEntries(t *testing.T) {
	root := t.TempDir()
	ignorePath := Path(root)
	testutil.FailErr(t, "mkdir ignore dir", os.MkdirAll(filepath.Dir(ignorePath), 0o700))
	testutil.FailErr(t, "write overlay marker", os.WriteFile(filepath.Join(filepath.Dir(ignorePath), "overlay.yaml"), []byte("overlay_format: 3\n"), 0o600))

	// Two identical entries without an ID share one key; two duplicate-ID entries are refused by List.
	const dupID = "11111111-1111-4111-8111-111111111111"
	const uniqueID = "22222222-2222-4222-8222-222222222222"
	yamlBody := "version: 1\nsecrets:\n" +
		"  - value: tok-ambiguous\n    reason: fixture\n" +
		"  - value: tok-ambiguous\n    reason: fixture\n" +
		"  - id: " + dupID + "\n    value: tok-dup-1\n    reason: dup one\n" +
		"  - id: " + dupID + "\n    value: tok-dup-2\n    reason: dup two\n" +
		"  - id: " + uniqueID + "\n    value: tok-unique\n    reason: unique\n"
	testutil.FailErr(t, "write ignore file", os.WriteFile(ignorePath, []byte(yamlBody), 0o600))

	svc := &SecretService{
		Roots: func(context.Context, string) ([]Root, error) {
			return []Root{{ID: "r1", Path: root}}, nil
		},
	}

	// Ambiguous key without ID must be refused with ErrConflict and leave both entries intact.
	ambiguousKey := (SecretEntry{Value: "tok-ambiguous", Reason: "fixture"}).Key()
	if err := svc.Remove(t.Context(), "p1", "r1", ambiguousKey); !errors.Is(err, ErrConflict) {
		t.Fatalf("Remove(ambiguous) = %v, want ErrConflict", err)
	}

	// Duplicate-ID entries refused by List must not match Remove either.
	if err := svc.Remove(t.Context(), "p1", "r1", dupID); !errors.Is(err, ErrEntryNotFound) {
		t.Fatalf("Remove(refused dupID) = %v, want ErrEntryNotFound", err)
	}

	// Unique valid entry still removes cleanly.
	testutil.FailErr(t, "remove unique entry", svc.Remove(t.Context(), "p1", "r1", uniqueID))

	entries, defects, err := ReadSecrets(root)
	testutil.FailErr(t, "read remaining secrets", err)
	if len(entries) != 2 {
		t.Fatalf("remaining valid entries = %d, want 2 (both ambiguous entries preserved)", len(entries))
	}
	if len(defects) == 0 {
		t.Fatal("expected refused duplicate-ID entries to remain untouched as defects")
	}
}
