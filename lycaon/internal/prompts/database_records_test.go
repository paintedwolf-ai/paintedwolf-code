package prompts_test

import (
	"slices"
	"testing"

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
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load shipped profiles", err)
	root := projectroot.RootRef{ID: "src", Label: "src", Variable: "src", Path: "/src", IsPrimary: true}
	listed, absent := 0, 0
	for _, profile := range profiles {
		for _, empty := range []bool{false, true} {
			grant := profile
			if empty {
				grant.Records = []recordrelations.Kind{}
			}
			for _, openable := range []bool{false, true} {
				reader, err := prompts.NewReader(prompts.HostFacts{
					Profiles:       []sandbox.ToolProfile{grant},
					RootCount:      1,
					FolderDatabase: openable,

					RecordsDatabase: records,
					SessionMode:     "agent",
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
					t.Errorf("%s empty grant %t: row %t with %v, readable %v", profile.ID, empty, present, claim.Subjects, want)
				}
				for _, subject := range want {
					if !slices.Contains(claim.Subjects, subject) {
						t.Errorf("%s empty grant %t: %q is readable and not named", profile.ID, empty, subject)
					}
				}
				if present {
					listed++
				} else {
					absent++
				}

				if present && (claim.Operand != records || empty) {
					t.Errorf("%s: unexpected database %q with empty grant %t", profile.ID, claim.Operand, empty)
				}
				projected, _ := vars["workspace_roots"].([]map[string]any)
				discovery := 0
				if claim.Index {
					discovery++
				}
				folderListed := false
				for _, row := range projected {
					if db, ok := row["database"].(prompts.DatabaseClaim); ok {
						folderListed = true
						if db.Index {
							discovery++
						}
					}
				}
				if discovery > 1 || (discovery == 1) != (present || folderListed) {
					t.Errorf("%s: %d discovery commands for records %t, folder %t", profile.ID, discovery, present, folderListed)
				}
			}
		}
	}
	if listed == 0 || absent == 0 {
		t.Fatalf("the shipped profiles reach one state only: %d listed, %d absent", listed, absent)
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
			SessionMode: "agent",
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
