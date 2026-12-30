package survey

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEncodeRepoResponseFitsSnapshotAsValidJSON(t *testing.T) {
	resp := RepoResponse{
		Bundle:    "large",
		Path:      ".",
		View:      repoViewDigest,
		Digest:    "complete digest",
		Total:     1_000,
		ProbesRun: 60,
		Snapshot:  make([]snapshotEntry, 1_000),
	}
	for i := range resp.Snapshot {
		resp.Snapshot[i] = snapshotEntry{
			Handle: fmt.Sprintf("snap#%04d", i),
			Kind:   "grep",
			Path:   fmt.Sprintf("internal/package_%04d/file.go", i),
			Body:   strings.Repeat("x", 200),
		}
	}

	original := slices.Clone(resp.Snapshot)
	originalCount := len(original)
	out, err := capRepoResponse(&resp)
	testutil.FailErr(t, "encode repo response", err)
	if len(out) > surveyRepoMaxResponseBytes {
		t.Fatalf("response bytes = %d want <= %d", len(out), surveyRepoMaxResponseBytes)
	}
	var decoded RepoResponse
	testutil.FailErr(t, "decode repo response", json.Unmarshal([]byte(out), &decoded))
	if !decoded.Truncated {
		t.Fatal("expected truncated snapshot")
	}
	if decoded.Total != resp.Total || decoded.Digest != resp.Digest {
		t.Fatalf("coverage changed: total=%d digest=%q", decoded.Total, decoded.Digest)
	}
	if len(decoded.Snapshot) == 0 || len(decoded.Snapshot) >= originalCount {
		t.Fatalf("snapshot size = %d want a non-empty fitted prefix", len(decoded.Snapshot))
	}
	if !slices.Equal(decoded.Snapshot, original[:len(decoded.Snapshot)]) {
		t.Fatalf("decoded snapshot is not the ordered prefix of original entries")
	}
	capture := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "p"},
		Source: tools.InvocationSource{ActiveRootID: "r",
			Roots: []projectroot.RootRef{{ID: "r", Path: t.TempDir()}}},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	recordRepoSources(capture, resp)
	if capture.Effects.Out.SourceContext == nil || len(capture.Effects.Out.SourceContext.Locations) != len(decoded.Snapshot) {
		t.Fatalf("fitted survey sources = %+v", capture.Effects.Out.SourceContext)
	}
	for i, loc := range capture.Effects.Out.SourceContext.Locations {
		want := original[i]
		if loc.ProjectID != "p" || loc.RootID != "r" || loc.Path != want.Path || loc.EntryKind != api.NavigationEntryKindFile {
			t.Fatalf("location[%d] = %+v, want project=p root=r path=%q kind=%q", i, loc, want.Path, api.NavigationEntryKindFile)
		}
	}
}
