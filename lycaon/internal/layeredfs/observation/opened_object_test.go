package observation

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

// objectSteps are what can happen to a file while programs hold it open.
var objectSteps = []string{"open", "replace", "rewrite", "remove", "read first", "read last"}

type heldFile struct {
	handle layeredfs.HandleID
	object *string
}

// TestAReadIsRecordedAsTheVersionItReturned drives every order of opening, changing and reading one file.
func TestAReadIsRecordedAsTheVersionItReturned(t *testing.T) {
	fx := newTestFixture(t, VisibilityFacts{
		AdapterName: "fuse-linux", UntouchedVisibility: VisibilityLive, SupportsInvalidation: true,
		AttributionCompleteness: CompletenessComplete,
	})
	for sequence := range len(objectSteps) * len(objectSteps) * len(objectSteps) * len(objectSteps) {
		var steps []string
		for rest := sequence; len(steps) < 4; rest /= len(objectSteps) {
			steps = append(steps, objectSteps[rest%len(objectSteps)])
		}
		for _, announced := range []bool{false, true} {
			name := fmt.Sprintf("%s, announced=%v", strings.Join(steps, ", "), announced)
			checkRecordedVersions(t, fx, fmt.Sprintf("file-%d-%v", sequence, announced), name, steps, announced)
		}
	}
}

func checkRecordedVersions(t *testing.T, fx *testFixture, rel, name string, steps []string, announced bool) {
	t.Helper()
	path := layeredfs.QualifiedPath{RootID: "root-a", Rel: rel}
	abs := filepath.Join(fx.trunkA, rel)
	initial := "version 0"
	current := &initial
	writeTrunkInPlace(t, fx.trunkA, rel, []byte(initial))
	var held []heldFile
	open := func() {
		if current == nil {
			return
		}
		handle, _, err := fx.core.Open(path, layeredfs.OpenReadOnly, 0)
		testutil.FailErr(t, name+": open", err)
		held = append(held, heldFile{handle, current})
	}
	changed := func(kind TrunkChangeKind) {
		if announced {
			fx.tracker.RecordTrunkChange(TrunkChangeEvent{Path: path, Kind: kind})
		}
	}
	open()
	for i, step := range slices.Concat(steps, []string{"read first"}) {
		content := fmt.Sprintf("version %d of another size%s", i+1, strings.Repeat(".", i))
		switch step {
		case "open":
			open()
		case "replace":
			writeTrunkAtomicReplace(t, fx.trunkA, rel, []byte(content))
			current = &content
			changed(TrunkAtomicReplace)
			// Verify an already-open handle still reads its original object after atomic replacement.
			if len(held) > 0 && held[0].object != current {
				buf := make([]byte, len(*held[0].object))
				n, rErr := fx.core.ReadHandle(held[0].handle, buf, 0)
				testutil.FailErr(t, name+": read old handle after replace", rErr)
				if string(buf[:n]) != *held[0].object {
					t.Fatalf("%s: old handle after replace read %q, want original %q", name, string(buf[:n]), *held[0].object)
				}
			}
		case "rewrite":
			writeTrunkInPlace(t, fx.trunkA, rel, []byte(content))
			if current == nil {
				current = new(string)
			}
			*current = content
			changed(TrunkWriteInPlace)
		case "remove":
			if current != nil {
				testutil.FailErr(t, name+": remove", os.Remove(abs))
				current = nil
				changed(TrunkDelete)
			}
		case "read first":
			checkRecordedRead(t, fx, name, path, held[0], current, announced)
		case "read last":
			checkRecordedRead(t, fx, name, path, held[len(held)-1], current, announced)
		}
	}
	for _, file := range held {
		testutil.FailErr(t, name+": close", fx.core.CloseHandle(file.handle))
	}
}

func checkRecordedRead(
	t *testing.T, fx *testFixture, name string, path layeredfs.QualifiedPath, file heldFile, current *string, announced bool,
) {
	t.Helper()
	buf := make([]byte, 4)
	n, err := fx.core.ReadHandle(file.handle, buf, 2)
	testutil.FailErr(t, name+": read", err)
	if got, want := string(buf[:n]), (*file.object)[2:6]; got != want {
		t.Fatalf("%s: read %q, want %q", name, got, want)
	}
	recorded, ok := fx.tracker.LatestObservationForPath(path)
	if !ok || recorded.Kind != layeredfs.ObserveRead {
		t.Fatalf("%s: the read was not recorded: %+v", name, recorded)
	}
	if recorded.SHA256 != sha256Hex([]byte(*file.object)) || recorded.Size != int64(len(*file.object)) {
		t.Errorf("%s: recorded %d bytes with digest %.8s, but the read came from %q",
			name, recorded.Size, recorded.SHA256, *file.object)
	}
	if !announced {
		return
	}
	freshness := fx.tracker.EvaluateReceiptFreshness(VerificationBinding{
		ObservedSources: []SourceObservation{recorded}, ReadAttributionCompleteness: CompletenessComplete,
	}, "")
	if superseded := current != file.object; superseded != freshness.Stale {
		t.Errorf("%s: a read of %q reported outdated = %v, want %v", name, *file.object, freshness.Stale, superseded)
	}
}
