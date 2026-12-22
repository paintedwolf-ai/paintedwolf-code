package compaction

import (
	"testing"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCompactionRetainsRepresentedSessionAreaIdentitiesAndDropsUnrelated(t *testing.T) {
	parentAreas := projectroot.SessionAreas{
		Scratch: "/Users/me/.config/paintedwolf-dev/scratch/parent-u7",
		Output:  "/Users/me/.config/paintedwolf-dev/output/parent-u7",
	}
	workerAreas := projectroot.SessionAreas{
		Scratch: "/Users/me/.config/paintedwolf-dev/scratch/worker-w9",
		Output:  "/Users/me/.config/paintedwolf-dev/output/worker-w9",
	}
	dash := api.NavigationTarget{
		ProjectID: "p", RootID: "outside",
		Path:      "Users/me/.config/paintedwolf-dev/scratch/parent-u7/dashboard.json",
		EntryKind: api.NavigationEntryKindFile, FileID: "fid-dash",
	}
	outFile := api.NavigationTarget{
		ProjectID: "p", RootID: "outside",
		Path:      "Users/me/.config/paintedwolf-dev/output/parent-u7/prog.stdout",
		EntryKind: api.NavigationEntryKindFile, FileID: "fid-out",
	}
	unrelated := api.NavigationTarget{
		ProjectID: "p", RootID: "outside",
		Path:      "Users/me/.config/paintedwolf-dev/scratch/parent-u7/unrelated.txt",
		EntryKind: api.NavigationEntryKindFile, FileID: "fid-unrelated",
	}
	workerFile := api.NavigationTarget{
		ProjectID: "p", RootID: "outside",
		Path:      "Users/me/.config/paintedwolf-dev/scratch/worker-w9/x",
		EntryKind: api.NavigationEntryKindFile, FileID: "fid-worker-x",
	}

	// Chunk projection retains represented $scratch/@scratch/$output/@output and drops unrelated.
	for _, spelling := range []struct {
		text   string
		target api.NavigationTarget
	}{
		{"$scratch/dashboard.json", dash},
		{"@scratch/dashboard.json", dash},
		{"$output/prog.stdout", outFile},
		{"@output/prog.stdout", outFile},
	} {
		msg := ContextMessage{
			ID:      "m1",
			Role:    string(api.MessageRoleTool),
			Content: "wrote " + spelling.text + " and $scratch/unrelated.txt",
			ContextMessageProvenance: ContextMessageProvenance{
				SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{spelling.target, unrelated}},
			},
		}
		projected := applyChunkProjection(msg, messageview.ChunkProjection{
			Content: "summary mentions " + spelling.text,
			Meta:    &api.CompactedChunkMeta{Strategy: "summarize"},
		}, parentAreas)
		if projected.SourceContext == nil || len(projected.SourceContext.Locations) != 1 || projected.SourceContext.Locations[0] != spelling.target {
			t.Fatalf("chunk projection for %q retained %+v, want only %+v", spelling.text, projected.SourceContext, spelling.target)
		}
	}

	// Session compaction replacement retains represented session-area identities and drops unrelated.
	structured := compactionSummary{
		SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{dash, outFile, unrelated}},
	}
	replaced := compactionReplacement(nil, nil, structured, "Carry forward $scratch/dashboard.json and @output/prog.stdout.", parentAreas)
	if len(replaced) != 2 || replaced[1].SourceContext == nil || len(replaced[1].SourceContext.Locations) != 2 {
		t.Fatalf("compactionReplacement SourceContext = %+v, want dash and outFile only", replaced[1].SourceContext)
	}
	for _, loc := range replaced[1].SourceContext.Locations {
		if loc.FileID == unrelated.FileID {
			t.Fatalf("unrelated location survived compactionReplacement: %+v", loc)
		}
	}

	// Worker summary chunk projection resolves against worker's session areas via AreasForSession.
	info := SessionInfo{
		ID:           "parent-sess",
		SessionAreas: parentAreas,
		AreasForSession: func(id string) projectroot.SessionAreas {
			if id == "worker-sess" {
				return workerAreas
			}
			return parentAreas
		},
	}
	workerMsg := ContextMessage{
		ID:            "m-worker",
		Role:          string(api.MessageRoleUser),
		Content:       "worker wrote $scratch/x",
		WorkerSummary: &api.WorkerSummaryMeta{ChildSessionID: "worker-sess"},
		ContextMessageProvenance: ContextMessageProvenance{
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{workerFile, unrelated}},
		},
	}
	workerProjected := applyChunkProjection(workerMsg, messageview.ChunkProjection{
		Content: "compacted worker summary: $scratch/x",
		Meta:    &api.CompactedChunkMeta{Strategy: "summarize"},
	}, chunkMessageAreas(info, workerMsg))
	if workerProjected.SourceContext == nil || len(workerProjected.SourceContext.Locations) != 1 || workerProjected.SourceContext.Locations[0] != workerFile {
		t.Fatalf("worker chunk projection retained %+v, want %+v", workerProjected.SourceContext, workerFile)
	}
}
