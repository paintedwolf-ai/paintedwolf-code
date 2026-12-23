package graph

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDetachedIndexLimitsAndOmittedEvidence(t *testing.T) {
	huge := strings.Repeat("x", MaxFileBytes)
	id := Identity{RootID: "root", Label: "name", SnapshotID: "version", Visibility: "principal"}
	target := CallTarget{Path: "a.py", Digest: strings.Repeat("0", 64), Name: "helper", Language: "python", StartByte: 1, EndByte: 11}
	x := &callIndex{byDeclaration: map[CallTarget]string{target: "helper"}, byID: map[string]*CallResult{"helper": {TargetID: "helper", Ambiguous: true, Candidates: []CallSite{{Path: "use.py", ID: "candidate"}}}}, admit: func() error { t.Fatal("retained live charge callback"); return nil }}
	ctx := t.Context()
	small, err := x.detachedBytes(ctx, id)
	testutil.FailErr(t, "x.detachedBytes failed", err)
	prior := x.byID["helper"]
	prior.Scope, prior.Complete, prior.Reason = Identity{RootID: huge[:4]}, true, huge[:5]
	d, err := x.detach(ctx)
	if err != nil || d.admit != nil {
		t.Fatal("retained source charge closure")
	}
	if held := d.byID["helper"]; held.Scope != (Identity{}) || held.Complete || held.Reason != "" {
		t.Fatal("retained a prior reader's authority or conclusion")
	}
	x.byID["helper"].Candidates[0].Path = huge
	large, err := x.detachedBytes(ctx, id)
	if err != nil || large-small < int64(len(huge)-len("use.py")) {
		t.Fatal("lost string accounting")
	}
	got, err := d.result(id, target, MaxCallSites)
	if err != nil || got.Complete || !got.Ambiguous || len(got.Candidates) != 1 || got.Candidates[0].Path != "use.py" {
		t.Fatalf("candidate mutation %+v", got)
	}
	for _, size := range []int{33, MaxCallSites + 1} {
		sites := make([]CallSite, size)
		for i := range sites {
			sites[i] = CallSite{Path: huge}
		}
		x.byID["helper"].Candidates = sites
		if _, err := x.detachedBytes(ctx, id); !errors.Is(err, ErrLimit) {
			t.Fatal("unbounded retained payload")
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := x.detach(canceled); !errors.Is(err, context.Canceled) {
		t.Fatal("cloned a canceled index")
	}
}
