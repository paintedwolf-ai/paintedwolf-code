//go:build !windows

package navigationref

import (
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSourceLinksRetainLiteralBackslashesThroughStorage(t *testing.T) {
	p := &project.Project{ID: "p", Roots: []project.Root{{ID: "r", Label: "main", Path: t.TempDir(), IsPrimary: true}}}
	const literal, nested = `a\b.go`, "a/b.go"
	var targets api.SourceContext
	for _, name := range []string{literal, nested} {
		targets.Locations = append(targets.Locations, api.NavigationTarget{
			ProjectID: p.ID, RootID: "r", Path: name, EntryKind: api.NavigationEntryKindFile,
		})
	}
	for _, tc := range []struct{ name, link string }{
		{literal, "[literal](source://r/a%5Cb.go)"},
		{nested, "[nested](source://r/a/b.go)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := "`" + tc.name + "`"
			context := sourceref.Mentioned(&targets, text)
			response := sourceref.ForResponseWithAreas([]api.Message{{Content: text, SourceContext: context}}, text, projectroot.SessionAreas{}, nil)
			if len(response.Locations) != 1 || response.Locations[0].Path != tc.name {
				t.Errorf("wrong location for %q: %+v", tc.name, response)
			}
			for _, prose := range []string{text, tc.link} {
				refs := BuildProjectPathReferences(p, prose, response, "r")
				raw, err := sourceref.EncodeMetadata(refs, response)
				testutil.FailErr(t, "encode navigation", err)
				stored, err := sourceref.DecodeMetadata(raw)
				testutil.FailErr(t, "decode navigation", err)
				if len(stored.Refs) != 1 || stored.Refs[0].Path != tc.name || stored.Refs[0].RootID != "r" {
					t.Errorf("destination changed for %q: %+v", prose, stored.Refs)
				}
			}
		})
	}
}
