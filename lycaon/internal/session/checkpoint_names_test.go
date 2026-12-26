package session

import (
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
)

func TestCheckpointChoicesAffectOnlyTheNamedFile(t *testing.T) {
	roots := []projectroot.RootRef{{ID: "r", IsPrimary: true}, {ID: "s", Label: "other"}}
	var manifest checkpoint.Manifest
	for _, root := range roots {
		for _, name := range []string{"z", " z", "z ", " "} {
			q := layeredfs.QualifiedPath{RootID: root.ID, Rel: name}
			manifest.Entries = append(manifest.Entries, checkpoint.ManifestEntry{Path: q, Kind: layeredfs.EntryRegular})
		}
	}
	got := CheckpointResolutions(nil, manifest, roots, map[string]checkpoint.ConflictResolution{
		"z":        {Choice: checkpoint.ResolutionKeepTarget},
		"@other/ ": {Choice: checkpoint.ResolutionApplyWorker},
	})
	keep := layeredfs.QualifiedPath{RootID: "r", Rel: "z"}
	apply := layeredfs.QualifiedPath{RootID: "s", Rel: " "}
	if len(got) != 2 || got[keep].Choice != checkpoint.ResolutionKeepTarget || got[apply].Choice != checkpoint.ResolutionApplyWorker {
		t.Fatalf("expected one decision per selected name, got %+v", got)
	}
}
