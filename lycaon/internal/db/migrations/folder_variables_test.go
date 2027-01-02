package migrations

import (
	"testing"
	"time"
)

func allocateMigratedWithin(t *testing.T, label string, occupied map[string]struct{}) string {
	t.Helper()
	done := make(chan string, 1)
	go func() {
		done <- allocateMigratedRootVariable(label, occupied)
	}()
	select {
	case got := <-done:
		return got
	case <-time.After(2 * time.Second):
		t.Fatalf("allocateMigratedRootVariable(%q) did not terminate within 2s", label)
		return ""
	}
}

func TestAllocateMigratedRootVariableReservedPrefixCollisionsTerminate(t *testing.T) {
	t.Parallel()
	for _, prefix := range []string{"git", "lycaon", "ld", "dyld", "lc"} {
		t.Run(prefix, func(t *testing.T) {
			t.Parallel()
			occupied := map[string]struct{}{}
			first := allocateMigratedWithin(t, prefix, occupied)
			if first != prefix {
				t.Fatalf("first migrated allocation for %q = %q, want %q", prefix, first, prefix)
			}
			occupied[first] = struct{}{}

			second := allocateMigratedWithin(t, "."+prefix, occupied)
			wantSecond := "folder_" + prefix
			if second != wantSecond {
				t.Fatalf("second migrated allocation for %q = %q, want %q", prefix, second, wantSecond)
			}
			occupied[second] = struct{}{}

			third := allocateMigratedWithin(t, prefix+"-", occupied)
			wantThird := "folder_" + prefix + "_2"
			if third != wantThird {
				t.Fatalf("third migrated allocation for %q = %q, want %q", prefix, third, wantThird)
			}
		})
	}
}
