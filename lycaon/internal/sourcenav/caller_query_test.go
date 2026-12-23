package sourcenav_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
)

// queryingManifests words caller queries, or none for a reader that cannot run
// them.
type queryingManifests struct {
	stubManifests
	unreachable bool
}

func (q queryingManifests) CallerQuery(context.Context, navcapture.CaptureManifest) sourcenav.CallerQuery {
	if q.unreachable {
		return nil
	}
	return func(path, name string) string { return "query " + path + " " + name }
}

// A list names a caller query only when path and name identify the changed
// function and the reader can run the query over files it may read.
func TestReachListNamesCallerQueriesOnlyWhenTheyIdentifyTheFunction(t *testing.T) {
	warmGoGrammar(t)
	const before = "package local\nfunc Run(){}\n"
	const other = "package other\nfunc Run(){}\n"
	for _, tc := range []struct {
		name, after, other    string
		withhold, unreachable bool
		want                  string
	}{
		{name: "shared name", after: "package local\nfunc Run(){Stop()}\n", other: other, want: "callers: query pkg/source.go Run\n"},
		{name: "own name", after: "package local\nfunc Run(){Stop()}\n", other: "package other\n"},
		{name: "renamed onto a shared name", after: "package local\nfunc Halt(){}\n", other: "package other\nfunc Halt(){}\n", want: "callers: query pkg/source.go Halt\n"},
		{name: "removed", after: "package local\n", other: other + "type T struct{}\nfunc (T) Run(){}\n"},
		{name: "declared twice in the file", after: "package local\nfunc Run(){Stop()}\ntype T struct{}\nfunc (T) Run(){}\n", other: other},
		{name: "withheld file", after: "package local\nfunc Run(){Stop()}\n", other: other, withhold: true},
		{name: "reader without the database", after: "package local\nfunc Run(){Stop()}\n", other: other, unreachable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hidden := pinned(t, "a", "private/key.go", []byte("package private\n"))
			hidden.Withheld = tc.withhold
			manifest := navcapture.CaptureManifest{ScopeID: "project", RootID: "a", ViewID: "primary", Revision: 1, Enumerated: true, Files: []navcapture.PinnedFile{
				pinned(t, "a", "pkg/source.go", []byte(tc.after)),
				pinned(t, "a", "other/source.go", []byte(tc.other)),
				pinned(t, "a", "caller/use.go", []byte("package user\nfunc Use(){Run();Halt()}\n")),
				hidden,
			}}
			pub := &stubPublisher{pointer: "@output/reach/result.txt", ok: true}
			provider := queryingManifests{stubManifests: stubManifests{manifest: manifest, ok: true}, unreachable: tc.unreachable}
			svc := sourcenav.NewService(navcapture.NewCaptureIndex(nil, nil, 32, 1<<20), provider, pub)
			defer svc.ClearSession("session")
			if _, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
				EnabledPolicies: everyPolicy, SessionID: "session", TurnID: "turn", CallerID: "coordinator",
				Observation: guidance.SourceNavObservation{Writes: []guidance.SourceNavCommittedWrite{{
					Path: "pkg/source.go", RootID: "a", ViewID: "primary", BeforeRevision: "before", AfterRevision: "after",
					BeforeBytes: []byte(before), AfterBytes: []byte(tc.after),
				}}},
			}); !ok || len(pub.bodies) == 0 {
				t.Fatalf("no list: %q", pub.bodies)
			}
			var got strings.Builder
			for line := range strings.Lines(pub.bodies[0]) {
				if strings.HasPrefix(line, "callers: ") {
					got.WriteString(line)
				}
			}
			if got.String() != tc.want {
				t.Fatalf("caller queries = %q, want %q in %s", got.String(), tc.want, pub.bodies[0])
			}
		})
	}
}
