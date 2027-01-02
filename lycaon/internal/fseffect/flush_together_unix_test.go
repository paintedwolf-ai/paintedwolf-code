//go:build darwin || linux

package fseffect

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

// stagedTogether stages files and records when each text is stable and when
// each publication begins and ends.
func stagedTogether(t *testing.T, root string, events *[]string) []*Replacement {
	t.Helper()
	var mu sync.Mutex
	record := func(event string) {
		mu.Lock()
		defer mu.Unlock()
		*events = append(*events, event)
	}
	var staged []*Replacement
	for _, rel := range []string{"one", "two", "new/three"} {
		replacement, _, err := StageReplace(ReplaceRequest{
			Location: Location{Root: root, Rel: rel}, Source: strings.NewReader("text of " + rel), Mode: 0o640,
		})
		testutil.FailErr(t, "stage "+rel, err)
		t.Cleanup(replacement.Close)
		handText, publish := replacement.handText, replacement.publish
		replacement.handText = func() (handedText, bool) {
			text, ok := handText()
			stable := text.stable
			text.stable = func() {
				record("stable " + rel)
				stable()
			}
			return text, ok
		}
		replacement.publish = func(sync folderSync) (Result, error) {
			record("publish " + rel)
			return publish(sync)
		}
		staged = append(staged, replacement)
	}
	return staged
}

func TestTextsAreStableBeforeTheFirstName(t *testing.T) {
	for _, together := range []bool{false, true} {
		root, events := t.TempDir(), []string{}
		staged := stagedTogether(t, root, &events)
		if together {
			testutil.FailErr(t, "commit together", CommitTogether(staged))
		} else {
			FlushTexts(staged)
			for _, replacement := range staged {
				result, err := replacement.Commit()
				testutil.FailErr(t, "commit", err)
				if result.Publication != PublicationDurable || !result.Verified {
					t.Fatalf("publication = %+v", result)
				}
			}
		}
		if len(events) != 6 {
			t.Fatalf("events = %v", events)
		}
		stableEvents := slices.Sorted(slices.Values(events[:3]))
		publishEvents := slices.Sorted(slices.Values(events[3:]))
		wantStable := []string{"stable new/three", "stable one", "stable two"}
		wantPublish := []string{"publish new/three", "publish one", "publish two"}
		if !slices.Equal(stableEvents, wantStable) || !slices.Equal(publishEvents, wantPublish) {
			t.Fatalf("order = %v", events)
		}
		for _, rel := range []string{"one", "two", "new/three"} {
			path := filepath.Join(root, rel)
			raw, err := os.ReadFile(path)
			testutil.FailErr(t, "read "+rel, err)
			info, err := os.Stat(path)
			testutil.FailErr(t, "stat "+rel, err)
			if string(raw) != "text of "+rel || info.Mode().Perm() != 0o640 {
				t.Fatalf("%s holds %q with mode %v", rel, raw, info.Mode())
			}
		}
	}
}

func TestATextChangedAfterItsFlushIsNotTakenAsStable(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "text")
	testutil.FailErr(t, "create", err)
	defer func() { _ = file.Close() }()
	var stable unix.Stat_t
	testutil.FailErr(t, "stat", unix.Fstat(int(file.Fd()), &stable))
	if !unchangedSince(int(file.Fd()), &stable) || unchangedSince(int(file.Fd()), nil) {
		t.Fatal("an untouched text was not recognized")
	}
	_, err = file.WriteString("more")
	testutil.FailErr(t, "write", err)
	if unchangedSince(int(file.Fd()), &stable) {
		t.Fatal("a changed text counts as stable")
	}
}
