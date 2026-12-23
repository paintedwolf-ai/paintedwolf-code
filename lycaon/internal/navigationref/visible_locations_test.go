package navigationref

import (
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestVisibleLocationCovers(t *testing.T) {
	folder := VisibleLocation{Anchor: "var/scratch/chat1", HideDirs: []string{".tmp"}}
	if !folder.Covers("var/scratch/chat1") {
		t.Fatal("folder location must cover its own anchor")
	}
	if !folder.Covers("var/scratch/chat1/prometheus/prometheus.yml") {
		t.Fatal("folder location must cover descendants")
	}
	if folder.Covers("var/scratch/chat1-sibling/file.txt") {
		t.Fatal("folder location must reject sibling prefix collisions")
	}
	if folder.Covers("var/scratch/chat1/.tmp") || folder.Covers("var/scratch/chat1/.tmp/ephemeral.txt") {
		t.Fatal("folder location must reject HideDirs segments")
	}

	exact := VisibleLocation{Anchor: "etc/custom/exact.conf", ExactFile: true}
	if !exact.Covers("etc/custom/exact.conf") {
		t.Fatal("exact-file location must cover its exact anchor")
	}
	if exact.Covers("etc/custom/other.conf") || exact.Covers("etc/custom/exact.conf/child") {
		t.Fatal("exact-file location must not cover siblings or children")
	}
}

func TestVisibleLocationsAdmitCompleteOutsideAddressesWithoutFilesystem(t *testing.T) {
	p := &project.Project{ID: "p", Outside: project.Root{ID: "outside"}}
	opts := BuildOptions{
		VisibleLocations: []VisibleLocation{
			{Anchor: "does-not-exist/scratch/chat1", HideDirs: []string{".tmp"}},
			{Anchor: "does-not-exist/single/exact.txt", ExactFile: true},
		},
	}
	prose := "Inspect `/does-not-exist/scratch/chat1/docker-compose.yml`, " +
		"`/does-not-exist/scratch/chat1/prometheus/`, " +
		"`/does-not-exist/scratch/chat1`, " +
		"[compose](/does-not-exist/scratch/chat1/docker-compose.yml), " +
		"`/does-not-exist/single/exact.txt`, " +
		"`docker-compose.yml`, " +
		"`/etc/hosts`, " +
		"`/does-not-exist/scratch/chat2/secret.yml`, " +
		"`/does-not-exist/scratch/chat1-2/collision.yml`, " +
		"`/does-not-exist/scratch/chat1/.tmp/temp.txt`, " +
		"`/does-not-exist/single/sibling.txt`, and " +
		"[hosts](/etc/hosts)."

	refs := BuildProjectPathReferences(p, prose, nil, "", opts)
	if len(refs) != 6 {
		t.Fatalf("expected 6 references (5 admitted pending + 1 explicit unavailable), got %d: %+v", len(refs), refs)
	}
	for i := 0; i < 5; i++ {
		if refs[i].RootID != "outside" || refs[i].Status != api.NavigationPending || refs[i].FileID != "" {
			t.Fatalf("ref[%d] = %+v, want pending outside ref", i, refs[i])
		}
	}
	if refs[1].Path != "does-not-exist/scratch/chat1/prometheus" {
		t.Fatalf("folder trailing slash not normalized: %+v", refs[1])
	}
	if refs[2].Path != "does-not-exist/scratch/chat1" {
		t.Fatalf("location root path = %+v", refs[2])
	}
	if !refs[3].Explicit {
		t.Fatalf("authored markdown link lost explicit flag: %+v", refs[3])
	}
	if refs[5].Path != "etc/hosts" || !refs[5].Explicit || refs[5].Status != api.NavigationUnavailable {
		t.Fatalf("authored link outside visible locations must be unavailable: %+v", refs[5])
	}
}

func TestVisibleLocationsNeverReplaceBoundFileID(t *testing.T) {
	p := &project.Project{ID: "p", Outside: project.Root{ID: "outside"}}
	ctx := &api.SourceContext{
		Locations: []api.NavigationTarget{{
			ProjectID: "p",
			RootID:    "outside",
			Path:      "does-not-exist/scratch/chat1/recorded.txt",
			EntryKind: api.NavigationEntryKindFile,
			FileID:    "recorded-id",
		}},
	}
	opts := BuildOptions{
		VisibleLocations: []VisibleLocation{{LocationID: "loc-scratch", Anchor: "does-not-exist/scratch/chat1"}},
	}
	refs := BuildProjectPathReferences(p, "See `/does-not-exist/scratch/chat1/recorded.txt`.", ctx, "", opts)
	if len(refs) != 1 || refs[0].FileID != "recorded-id" || refs[0].LocationID != "loc-scratch" || refs[0].Status != api.NavigationResolved {
		t.Fatalf("bound file ID or location ID was replaced or lost: %+v", refs)
	}
}

func TestVisibleLocationsPickMostSpecificOverlappingAnchorAndPersistLocationID(t *testing.T) {
	p := &project.Project{ID: "p", Outside: project.Root{ID: "outside"}}
	opts := BuildOptions{
		VisibleLocations: []VisibleLocation{
			{LocationID: "loc-parent", Anchor: "var/work"},
			{LocationID: "loc-child", Anchor: "var/work/sub"},
			{LocationID: "loc-exact", Anchor: "var/work/sub/exact.yml", ExactFile: true},
		},
	}
	prose := "See `/var/work/root.yml`, `/var/work/sub/nested.yml`, and `/var/work/sub/exact.yml`."
	refs := BuildProjectPathReferences(p, prose, nil, "", opts)
	if len(refs) != 3 {
		t.Fatalf("refs = %+v", refs)
	}
	if refs[0].LocationID != "loc-parent" || refs[1].LocationID != "loc-child" || refs[2].LocationID != "loc-exact" {
		t.Fatalf("overlapping anchors did not pick most specific LocationID: %+v", refs)
	}
	encoded, err := sourceref.EncodeMetadata(refs, nil)
	if err != nil {
		t.Fatalf("encode metadata: %v", err)
	}
	decoded, err := sourceref.DecodeMetadata(encoded)
	if err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	if len(decoded.Refs) != 3 || decoded.Refs[0].LocationID != "loc-parent" || decoded.Refs[1].LocationID != "loc-child" || decoded.Refs[2].LocationID != "loc-exact" {
		t.Fatalf("location_id did not survive persistence round-trip: %+v", decoded.Refs)
	}
}

func TestVisibleLocationsStampBareBoundAndAmbiguousOutsideCandidates(t *testing.T) {
	p := &project.Project{ID: "p", Outside: project.Root{ID: "outside"}}
	ctx := &api.SourceContext{
		Locations: []api.NavigationTarget{
			{ProjectID: "p", RootID: "outside", Path: "var/scratch/chat1/docker-compose.yml", EntryKind: api.NavigationEntryKindFile, FileID: "file-unique"},
			{ProjectID: "p", RootID: "outside", Path: "var/scratch/chat1/a/shared.yml", EntryKind: api.NavigationEntryKindFile, FileID: "file-a"},
			{ProjectID: "p", RootID: "outside", Path: "var/scratch/chat2/b/shared.yml", EntryKind: api.NavigationEntryKindFile, FileID: "file-b"},
		},
	}
	opts := BuildOptions{
		VisibleLocations: []VisibleLocation{
			{LocationID: "loc-1", Anchor: "var/scratch/chat1"},
			{LocationID: "loc-2", Anchor: "var/scratch/chat2"},
		},
	}
	refs := BuildProjectPathReferences(p, "Updated `docker-compose.yml` and `shared.yml`.", ctx, "", opts)
	if len(refs) != 2 {
		t.Fatalf("refs = %+v", refs)
	}
	if refs[0].FileID != "file-unique" || refs[0].LocationID != "loc-1" || refs[0].Status != api.NavigationResolved {
		t.Fatalf("bare-name bound outside ref missed LocationID: %+v", refs[0])
	}
	if refs[1].Status != api.NavigationAmbiguous || len(refs[1].Candidates) != 2 {
		t.Fatalf("ambiguous outside ref = %+v", refs[1])
	}
	if refs[1].Candidates[0].LocationID != "loc-1" || refs[1].Candidates[1].LocationID != "loc-2" {
		t.Fatalf("ambiguous outside candidates missed LocationID: %+v", refs[1].Candidates)
	}
	encoded, err := sourceref.EncodeMetadata(refs, ctx)
	if err != nil {
		t.Fatalf("encode metadata: %v", err)
	}
	decoded, err := sourceref.DecodeMetadata(encoded)
	if err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	if decoded.Refs[0].LocationID != "loc-1" || decoded.Refs[1].Candidates[0].LocationID != "loc-1" || decoded.Refs[1].Candidates[1].LocationID != "loc-2" {
		t.Fatalf("candidate location_id lost across reload: %+v", decoded.Refs)
	}
}

func TestEnforceVisibleLocationsFailsClosedOnUnadmittedBoundTargetsAndMixedChoosers(t *testing.T) {
	p := &project.Project{ID: "p", Outside: project.Root{ID: "outside"}}
	ctx := &api.SourceContext{
		Locations: []api.NavigationTarget{
			{ProjectID: "p", RootID: "outside", Path: "var/scratch/hidden/secret.yml", EntryKind: api.NavigationEntryKindFile, FileID: "file-hidden"},
			{ProjectID: "p", RootID: "outside", Path: "var/scratch/visible/visible.yml", EntryKind: api.NavigationEntryKindFile, FileID: "file-visible"},
			{ProjectID: "p", RootID: "outside", Path: "var/scratch/visible/shared.yml", EntryKind: api.NavigationEntryKindFile, FileID: "file-shared-vis"},
			{ProjectID: "p", RootID: "outside", Path: "var/scratch/hidden/shared.yml", EntryKind: api.NavigationEntryKindFile, FileID: "file-shared-hid"},
			{ProjectID: "p", RootID: "outside", Path: "var/scratch/hidden/a/allhid.yml", EntryKind: api.NavigationEntryKindFile, FileID: "file-allhid-a"},
			{ProjectID: "p", RootID: "outside", Path: "var/scratch/hidden/b/allhid.yml", EntryKind: api.NavigationEntryKindFile, FileID: "file-allhid-b"},
		},
	}
	opts := BuildOptions{
		SessionAreas: projectroot.SessionAreas{Scratch: "/var/scratch/hidden"},
		VisibleLocations: []VisibleLocation{
			{LocationID: "loc-vis", Anchor: "var/scratch/visible"},
		},
		EnforceVisibleLocations: true,
	}

	// Hidden bound target: inferred mentions are dropped; explicit link stays
	// unavailable with empty FileID. Visible bound target resolves normally.
	// Mixed chooser stays ambiguous with only the admitted candidate; all-hidden
	// chooser drops inferred mentions.
	prose := "Inferred `secret.yml`, `/var/scratch/hidden/secret.yml`, `$scratch/secret.yml`, " +
		"[explicit hidden](/var/scratch/hidden/secret.yml), " +
		"`visible.yml`, `shared.yml`, and `allhid.yml`."
	refs := BuildProjectPathReferences(p, prose, ctx, "", opts)
	if len(refs) != 3 {
		t.Fatalf("expected 3 refs (explicit hidden, visible, mixed chooser), got %d: %+v", len(refs), refs)
	}
	if !refs[0].Explicit || refs[0].Status != api.NavigationUnavailable || refs[0].FileID != "" || refs[0].LocationID != "" {
		t.Fatalf("explicit hidden bound ref must fail closed with empty FileID/LocationID: %+v", refs[0])
	}
	if refs[1].Status != api.NavigationResolved || refs[1].FileID != "file-visible" || refs[1].LocationID != "loc-vis" {
		t.Fatalf("visible bound control ref = %+v", refs[1])
	}
	if refs[2].Status != api.NavigationAmbiguous || len(refs[2].Candidates) != 1 || refs[2].Candidates[0].FileID != "file-shared-vis" || refs[2].Candidates[0].LocationID != "loc-vis" {
		t.Fatalf("mixed chooser must remain ambiguous with only admitted candidate: %+v", refs[2])
	}
}
