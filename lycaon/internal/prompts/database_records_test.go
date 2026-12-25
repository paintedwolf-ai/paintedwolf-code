package prompts_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The session records are listed for exactly the readers who can query them,
// with a word for each thing they can read there and for nothing else. Of all
// listed databases one carries the discovery command.
func TestSessionRecordsRowFollowsReach(t *testing.T) {
	const records, folder = `"$db/records.db"`, `"$db/src.db"`
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load shipped profiles", err)
	root := projectroot.RootRef{ID: "src", Label: "src", Variable: "src", Path: "/src", IsPrimary: true}
	listed, absent := 0, 0
	for _, profile := range profiles {
		for _, denied := range append([]recordrelations.Kind{""}, recordrelations.Kinds()...) {
			for _, openable := range []bool{false, true} {
				reader, err := prompts.NewReader(prompts.HostFacts{
					Profiles:          profiles,
					RootCount:         1,
					FolderDatabase:    openable,
					DeniedRecordKinds: map[recordrelations.Kind]bool{denied: denied != ""},
					RecordsDatabase:   records,
				}, prompts.TurnProjection{ProfileID: profile.ID, Declared: true})
				testutil.FailErr(t, "build "+profile.ID, err)
				rows, _ := prompts.WorkspaceRootRows([]projectroot.RootRef{root}, "src")
				if openable {
					row := rows[0]
					row["database_root_generation"] = int64(1)
					row["database_candidate"] = prompts.DatabaseCandidate{FolderBinding: prompts.BindFolder(root, profile.ID), RootGeneration: 1, Operand: folder}
				}
				vars, err := prompts.Vars(reader, map[string]any{"workspace_roots": rows})
				testutil.FailErr(t, "vars", err)

				var want []string
				for _, rel := range recordrelations.All() {
					if rel.Subject != "" && reader.CanQueryTable(string(rel.Name)) && !slices.Contains(want, rel.Subject) {
						want = append(want, rel.Subject)
					}
				}
				claim, present := vars["records_database"].(prompts.RecordsClaim)
				if present != (len(want) > 0) || len(claim.Subjects) != len(want) {
					t.Errorf("%s with %q denied: row %t with %v, readable %v", profile.ID, denied, present, claim.Subjects, want)
				}
				for _, subject := range want {
					if !slices.Contains(claim.Subjects, subject) {
						t.Errorf("%s with %q denied: %q is readable and not named", profile.ID, denied, subject)
					}
				}
				if present {
					listed++
				} else {
					absent++
				}

				text, err := engine.Render(t.Context(), "partials/workspace-roots.md", vars)
				testutil.FailErr(t, "render", err)
				if strings.Contains(text, records) != present {
					t.Errorf("%s with %q denied: the prompt and the claim disagree", profile.ID, denied)
				}
				if folderListed := strings.Contains(text, folder); folderListed != reader.CanQueryTable("definitions") && profile.CommandScope != recordrelations.CommandScopeRecords {
					t.Errorf("%s: a folder's database is listed %t, its tables readable %t", profile.ID, folderListed, !folderListed)
				}
				discovery := 0
				for _, operand := range []string{records, folder} {
					discovery += strings.Count(text, "sqlite3 "+operand)
				}
				if databases := strings.Count(text, records) + strings.Count(text, folder); discovery != min(databases, 1) {
					t.Errorf("%s with %q denied: %d of %d databases carry the discovery command", profile.ID, denied, discovery, databases)
				}
			}
		}
	}
	if listed == 0 || absent == 0 {
		t.Fatalf("the shipped profiles reach one state only: %d listed, %d absent", listed, absent)
	}
}

// Missing records are reported to exactly the readers who would be told of them
// otherwise. A rule that cannot be read denies nobody by itself.
func TestMissingRecordsAreReportedToTheirReaders(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load shipped profiles", err)
	vars := func(profileID string, host prompts.HostFacts) map[string]any {
		host.Profiles, host.RootCount = profiles, 1
		reader, err := prompts.NewReader(host, prompts.TurnProjection{ProfileID: profileID, Declared: true})
		testutil.FailErr(t, "build "+profileID, err)
		out, err := prompts.Vars(reader, nil)
		testutil.FailErr(t, "vars", err)
		return out
	}
	denials := map[string]map[recordrelations.Kind]bool{"nothing": nil, "everything": recordrelations.AllKinds()}
	for _, kind := range recordrelations.Kinds() {
		denials[string(kind)] = map[recordrelations.Kind]bool{kind: true}
	}
	reported, silent := 0, 0
	for _, profile := range profiles {
		for name, denied := range denials {
			for _, gap := range []prompts.RecordsGap{"", prompts.RecordRulesUnread, prompts.RecordsUnread, prompts.RecordsNoAssignment} {
				known := denied
				if gap == prompts.RecordRulesUnread {
					known = nil
				}
				_, readable := vars(profile.ID, prompts.HostFacts{DeniedRecordKinds: known, RecordsDatabase: "records"})["records_database"]
				got, present := vars(profile.ID, prompts.HostFacts{DeniedRecordKinds: denied, RecordsGap: gap})["records_gap"]
				if want := readable && gap != ""; present != want || present && got != string(gap) {
					t.Errorf("%s with %s denied and gap %q: reported %v, want it %t", profile.ID, name, gap, got, want)
				}
				if present {
					reported++
				} else {
					silent++
				}
			}
		}
	}
	if reported == 0 || silent == 0 {
		t.Fatalf("one state only: %d reported, %d silent", reported, silent)
	}
}

// Reviews are named to a worker only while it holds one, since it can have no
// rows of them otherwise.
func TestReviewAssignmentNamesReviewRecords(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load shipped profiles", err)
	subjects := func(profileID string, assignments map[string]bool) []string {
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles: profiles, RootCount: 1, ReviewAssignments: assignments,
		}, prompts.TurnProjection{ProfileID: profileID, Declared: true})
		testutil.FailErr(t, "build "+profileID, err)
		vars, err := prompts.Vars(reader, nil)
		testutil.FailErr(t, "vars", err)
		claim, _ := vars["records_database"].(prompts.RecordsClaim)
		return claim.Subjects
	}
	var reviews []string
	for _, rel := range recordrelations.All() {
		if rel.WorkerRows == recordrelations.WorkerRowsReviewAssignment {
			reviews = append(reviews, rel.Subject)
		}
	}
	gained := 0
	for _, profile := range profiles {
		if profile.ID == prompts.CoordinatorProfileID {
			continue
		}
		without := subjects(profile.ID, nil)
		for _, subject := range subjects(profile.ID, map[string]bool{"assignment": true}) {
			if slices.Contains(without, subject) {
				continue
			}
			gained++
			if !slices.Contains(reviews, subject) {
				t.Errorf("%s: a review assignment adds %q", profile.ID, subject)
			}
		}
	}
	if gained == 0 {
		t.Error("a review assignment names no records to any worker")
	}
}
