package sourcenav_test

import (
	"strings"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
)

func TestCommittedDeclarationAmbiguityUsesFinalRevision(t *testing.T) {
	warmGoGrammar(t)
	const original = "package local\nfunc Run(){Run()}\n"
	const edited = "package local\nfunc Run(){Run();Run()}\n"
	const renamed = "package local\nfunc Renamed(){Run()}\n"
	for _, tc := range []struct {
		name, before, after string
		ambiguous           bool
	}{
		{"create", "", original, true},
		{"body", original, edited, true},
		{"rename", original, renamed, false},
		{"delete", original, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := navcapture.CaptureManifest{ScopeID: "project", RootID: "a", ViewID: "overlay", Revision: 1, Enumerated: true, Files: []navcapture.PinnedFile{
				{RootID: "a", Path: "pkg/source.go", OverlayBytes: []byte(original)},
				{RootID: "b", Path: "pkg/source.go", OverlayBytes: []byte("package other\nfunc Run(){}\n")},
				{RootID: "a", Path: "caller/use.go", OverlayBytes: []byte("package user\nfunc Use(){Run()}\n")},
			}}
			pub := &stubPublisher{pointer: "@output/reach/result.txt", ok: true}
			svc := sourcenav.NewService(navcapture.NewCaptureIndex(nil, nil, 32, 1<<20), stubManifests{manifest: manifest, ok: true}, pub)
			defer svc.ClearSession("session")
			note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
				SessionID: "session", TurnID: "turn", CallerID: "coordinator",
				Observation: guidance.SourceNavObservation{Writes: []guidance.SourceNavCommittedWrite{{
					Path: "pkg/source.go", RootID: "a", ViewID: "overlay", BeforeRevision: "before", AfterRevision: "after",
					BeforeAbsent: tc.before == "", AfterAbsent: tc.after == "", BeforeBytes: []byte(tc.before), AfterBytes: []byte(tc.after),
				}}},
			})
			if !ok || !note.CoverageComplete || note.DistinctFiles != 1 || note.DistinctSites != 1 || note.Ambiguous != tc.ambiguous {
				t.Fatalf("unexpected call selection: %+v", note)
			}
			if len(pub.bodies) != 1 || !strings.Contains(pub.bodies[0], "caller/use.go") || strings.Contains(pub.bodies[0], "pkg/source.go:") || strings.Contains(note.Summary, "caller/use.go") == tc.ambiguous {
				t.Fatalf("summary=%q lists=%q", note.Summary, pub.bodies)
			}
		})
	}
}

func TestAreaDeclarationCountsAreBoundToOneRevisionAndView(t *testing.T) {
	warmGoGrammar(t)
	manifest := navcapture.CaptureManifest{ScopeID: "project", RootID: "a", ViewID: "primary", Revision: 1, Enumerated: true, Files: []navcapture.PinnedFile{
		{RootID: "a", Path: "pkg/nested/local.go", OverlayBytes: []byte("package local\nfunc Use(){Run()}\n")},
		{RootID: "b", Path: "pkg/nested/other.go", OverlayBytes: []byte("package other\nfunc Call(){Run()}\n")},
	}}
	for _, count := range []int{1, 2} {
		read := guidance.SourceNavAreaRead{RootID: "a", ViewID: "primary", Path: "pkg/source.go", Revision: "v2", Dir: "pkg", FirstLine: 2, LastLine: 4, Language: "go", DeclaredCallables: []string{"Run"}}
		old := read
		old.Revision = "v1"
		obs := guidance.SourceNavObservation{AreaReads: []guidance.SourceNavAreaRead{old, read, read}}
		for _, key := range [][3]string{{"a", "primary", "v1"}, {"a", "overlay", "v2"}, {"b", "primary", "v2"}} {
			obs.StoreReadCache(key[0], key[1], read.Path, key[2], nil, &guidance.SourceNavParsedUnits{DeclarationCounts: map[string]int{"Run": 8}})
		}
		obs.StoreReadCache("a", "primary", read.Path, "v2", nil, &guidance.SourceNavParsedUnits{DeclarationCounts: map[string]int{"Run": count}})
		pub := &stubPublisher{pointer: "@output/reach/area.txt", ok: true}
		svc := sourcenav.NewService(navcapture.NewCaptureIndex(nil, nil, 32, 1<<20), stubManifests{manifest: manifest, ok: true}, pub)
		note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{SessionID: "session", TurnID: "turn", CallerID: "coordinator", Observation: obs})
		svc.ClearSession("session")
		if !ok || !note.CoverageComplete || note.DistinctSites != 1 || note.Ambiguous != (count > 1) || len(pub.bodies) != 1 || !strings.Contains(pub.bodies[0], "other.go") || strings.Contains(pub.bodies[0], "local.go") {
			t.Fatalf("declarations=%d note=%+v bodies=%q", count, note, pub.bodies)
		}
	}
}

func TestWriteCallExamplesRequireCompleteReadableLists(t *testing.T) {
	warmGoGrammar(t)
	const pointer = "@output/reach/list.txt"
	for _, tc := range []struct {
		name                        string
		partial, withhold, longPath bool
	}{
		{name: "complete"},
		{name: "incomplete snapshot", partial: true},
		{name: "publication refused", withhold: true},
		{name: "example exceeds note budget", longPath: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := "caller/use.go"
			if tc.longPath {
				path = strings.Repeat("pkg/", 64) + path
			}
			manifest := navcapture.CaptureManifest{ScopeID: "project", RootID: "a", ViewID: "primary", Revision: 1, Enumerated: !tc.partial, Files: []navcapture.PinnedFile{
				{RootID: "a", Path: path, OverlayBytes: []byte("package user\nfunc Use(){Run()}\n")},
			}}
			pub := &stubPublisher{pointer: pointer, ok: !tc.withhold}
			svc := sourcenav.NewService(navcapture.NewCaptureIndex(nil, nil, 32, 1<<20), stubManifests{manifest: manifest, ok: true}, pub)
			defer svc.ClearSession("session")
			note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
				SessionID: "session", TurnID: "turn", CallerID: "coordinator",
				Observation: guidance.SourceNavObservation{Writes: []guidance.SourceNavCommittedWrite{{
					RootID: "a", ViewID: "primary", Path: "pkg/run.go", BeforeAbsent: true, AfterRevision: "after", AfterBytes: []byte("package local\nfunc Run(){}\n"),
				}}},
			})
			if !ok || note.DistinctSites != 1 || note.CoverageComplete == tc.partial || len(note.Summary) > sourcenav.MaxNoteBytes {
				t.Fatalf("unexpected coverage or budget: %+v", note)
			}
			example := !tc.partial && !tc.withhold && !tc.longPath
			if strings.Contains(note.Summary, "caller/use.go") != example || strings.Contains(note.Summary, pointer) == tc.withhold {
				t.Fatalf("unexpected example or pointer: %+v", note)
			}
		})
	}
}

func TestDualReachMultiFileCollisionBudget(t *testing.T) {
	warmGoGrammar(t)
	const host = "aa453eab-0abe-40ab-b41c-5bcf2ef7be3e"
	const pointer = "@output/reach/" + host + ".txt"
	const alternate = `recall(query="handle:reach#` + host + `")`
	for _, name := range []string{"Run", "LongCallableNameForRevisionCollision"} {
		t.Run(name, func(t *testing.T) {
			// Exercise the actual selector byte limits independently of parse latency.
			synctest.Test(t, func(t *testing.T) {
				manifest := navcapture.CaptureManifest{ScopeID: "project", RootID: "a", ViewID: "primary", Revision: 1, Enumerated: true, Files: []navcapture.PinnedFile{
					{RootID: "a", Path: "caller/use.go", OverlayBytes: []byte("package user\nfunc Use(){" + name + "();Zulu()}\nfunc " + name + "(){}\n")},
				}}
				pub := &stubPublisher{pointer: pointer, alternate: alternate, ok: true}
				svc := sourcenav.NewService(navcapture.NewCaptureIndex(nil, nil, 32, 1<<20), stubManifests{manifest: manifest, ok: true}, pub)
				defer svc.ClearSession("session")
				changes := []guidance.SourceNavCommittedWrite{{RootID: "a", ViewID: "primary", Path: "pkg/run.go", BeforeAbsent: true, AfterRevision: "after", AfterBytes: []byte("package local\nfunc " + name + "(){}\nfunc Zulu(){}\n")}, {RootID: "a", ViewID: "primary", Path: "z/file.go", BeforeAbsent: true, AfterRevision: "after", AfterBytes: []byte("package another\nfunc Another(){}\n")}}
				note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{SessionID: "session", TurnID: "turn", CallerID: "coordinator", Observation: guidance.SourceNavObservation{Writes: changes}})
				if !ok || !note.Ambiguous || !note.CoverageComplete || note.DistinctSites != 2 || note.DistinctFiles != 1 || len(note.Summary) > sourcenav.MaxNoteBytes-48 || note.Pointer != pointer || !strings.Contains(note.Summary, pointer) || !strings.Contains(note.Summary, changes[0].Path) || !strings.Contains(note.Summary, name) || strings.Contains(note.Summary, "caller/use.go") {
					t.Fatalf("lost multi-file attribution or primary selector: %+v", note)
				}
				if !strings.HasSuffix(note.DedupKey, "|"+name+",Zulu") || len(pub.bodies) != 1 ||
					!strings.Contains(pub.bodies[0], "caller/use.go:2 "+name+"\n") || !strings.Contains(pub.bodies[0], "caller/use.go:2 Zulu\n") {
					t.Fatalf("incorrect changed-name attribution: %+v %q", note, pub.bodies)
				}
				if len(name) > 30 && strings.Contains(note.Summary, alternate) {
					t.Fatal("over-budget selector pair in long-name note")
				}
			})
		})
	}
}
