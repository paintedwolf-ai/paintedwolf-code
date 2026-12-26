package command

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

type custodyStepOwner int

const (
	stepA custodyStepOwner = iota
	stepB
)

func allInterleavings(nA, nB int) [][]custodyStepOwner {
	var out [][]custodyStepOwner
	cur := make([]custodyStepOwner, 0, nA+nB)
	var dfs func(a, b int)
	dfs = func(a, b int) {
		if a == nA && b == nB {
			out = append(out, slices.Clone(cur))
			return
		}
		if a < nA {
			cur = append(cur, stepA)
			dfs(a+1, b)
			cur = cur[:len(cur)-1]
		}
		if b < nB {
			cur = append(cur, stepB)
			dfs(a, b+1)
			cur = cur[:len(cur)-1]
		}
	}
	dfs(0, 0)
	return out
}

type interleavingScenario struct {
	name          string
	initialF      string // "" if local, URL if outside
	aFetchURL     string // "" if A overwrites F locally, URL if A fetches F from outside
	bCopiesToG    bool   // true: B copies F->G; false: B overwrites F locally
}

func seedInterleavingProgram(t *testing.T, database *db.Store, st *sessionstore.Repositories, sessionID, receiptID, programID string) {
	t.Helper()
	ctx := t.Context()
	_, err := database.ExecContext(ctx, `INSERT INTO invocation_receipts
		(id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle,
		reversibility, evidence_policy, recovery_policy, status, started_at)
		VALUES (?, ?, ?, ?, 'command', '', '', 'command', 'effect_attempt', 'irreversible', 'result', 'abandon', 'running', '')`,
		receiptID, testdbseed.DefaultProjectID, sessionID, programID,
	)
	testutil.FailErr(t, "seed receipt", err)
	_, err = database.ExecContext(ctx, `INSERT INTO invocation_programs
		(id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest,
		source_ref, source_exact, plan_ref, syntax_validated, state, started_at)
		VALUES (?, ?, ?, 1, '', '', '', '', 0, '', 0, 'running', '')`,
		programID, receiptID, "root-"+programID,
	)
	testutil.FailErr(t, "seed program", err)
	testutil.FailErr(t, "begin pub", st.Evidence.BeginProgramPublication(ctx, sessionID, programID))
}

func newInterleavingRun(st *sessionstore.Repositories, sessionID, dir string) *programRun {
	return &programRun{
		tc: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sessionID},
			Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: dir, IsPrimary: true}}},
		},
		custody: st.Evidence,
	}
}

func stageInterleavingRun(ctx context.Context, st *sessionstore.Repositories, run *programRun, sessionID, dir, progID string, obsURLs []string) error {
	origins, err := run.provenance.origins.changes(func() (evidence.RecordedOrigins, error) {
		stored, _, err := run.storedCustody(ctx)
		return stored, err
	})
	if err != nil {
		return err
	}
	return st.Evidence.StageProgramPublication(ctx, evidence.ProgramProvenanceTarget{
		SessionID:  sessionID,
		ProjectDir: dir,
	}, evidence.ProgramHTTPProvenance{
		ProgramID:        progID,
		ObservedURLs:     obsURLs,
		UntrustedContent: len(obsURLs) > 0,
		Origins:          origins,
	})
}

// TestOriginInterleavingsPreserveExternalOrigin exhaustively checks all C(10,5)=252
// interleavings of {read, write, record, stage, commit} for two concurrent
// commands across copy and overwrite, with F starting from outside and local.
func TestOriginInterleavingsPreserveExternalOrigin(t *testing.T) {
	const (
		urlInit = "https://init.example/f"
		urlA    = "https://a.example/f"
	)
	scenarios := []interleavingScenario{
		{name: "outside_F_A_overwrites_B_copies", initialF: urlInit, aFetchURL: "", bCopiesToG: true},
		{name: "outside_F_A_fetches_B_overwrites", initialF: urlInit, aFetchURL: urlA, bCopiesToG: false},
		{name: "local_F_A_fetches_B_overwrites", initialF: "", aFetchURL: urlA, bCopiesToG: false},
		{name: "local_F_A_fetches_B_copies", initialF: "", aFetchURL: urlA, bCopiesToG: true},
	}
	orders := allInterleavings(5, 5)
	if len(orders) != 252 {
		t.Fatalf("expected 252 interleavings, got %d", len(orders))
	}
	ctx := t.Context()

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			database := testdbfixture.Open(t, sc.name+".db")
			st := sessionstore.NewSQL(database)
			dir := t.TempDir()
			fAbs := filepath.Join(dir, "f.txt")
			gAbs := filepath.Join(dir, "g.txt")

			for idx, order := range orders {
				sessID := fmt.Sprintf("sess-%d", idx)
				testdbseed.InsertSession(t, database, sessID, testdbseed.DefaultProjectID)
				if sc.initialF != "" {
					initProg := fmt.Sprintf("init-%d", idx)
					seedInterleavingProgram(t, database, st, sessID, "rcpt-"+initProg, initProg)
					testutil.FailErr(t, "stage init", st.Evidence.StageProgramPublication(ctx, evidence.ProgramProvenanceTarget{
						SessionID: sessID, ProjectDir: dir,
					}, evidence.ProgramHTTPProvenance{
						ProgramID: initProg, ObservedURLs: []string{sc.initialF}, UntrustedContent: true,
						Origins: []evidence.FileOrigin{{Path: "f.txt", URLs: []string{sc.initialF}}},
					}))
					testutil.FailErr(t, "commit init", st.Evidence.CommitProgramPublication(ctx, sessID, initProg))
				}

				progA := fmt.Sprintf("progA-%d", idx)
				progB := fmt.Sprintf("progB-%d", idx)
				seedInterleavingProgram(t, database, st, sessID, "rcpt-"+progA, progA)
				seedInterleavingProgram(t, database, st, sessID, "rcpt-"+progB, progB)

				runA := newInterleavingRun(st, sessID, dir)
				runB := newInterleavingRun(st, sessID, dir)
				var obsA, obsB func(...evidence.FileChange)

				disk := map[string]string{"f.txt": sc.initialF}
				var bRead string
				var stepPosA, stepPosB [5]int
				aIdx, bIdx := 0, 0

				for pos, who := range order {
					if who == stepA {
						stepPosA[aIdx] = pos
						switch aIdx {
						case 0: // read/begin
							var err error
							obsA, err = runA.fileChangeObserver(ctx, nil)()
							testutil.FailErr(t, "A begin", err)
						case 1: // write
							disk["f.txt"] = sc.aFetchURL
						case 2: // record
							if sc.aFetchURL != "" {
								obsA(evidence.FileChange{Kind: evidence.FileWritten, Path: fAbs, HasURLs: true, URLs: []string{sc.aFetchURL}})
							} else {
								obsA(evidence.FileChange{Kind: evidence.FileWritten, Path: fAbs})
							}
						case 3: // stage
							var urls []string
							if sc.aFetchURL != "" {
								urls = []string{sc.aFetchURL}
							}
							testutil.FailErr(t, "A stage", stageInterleavingRun(ctx, st, runA, sessID, dir, progA, urls))
						case 4: // commit
							testutil.FailErr(t, "A commit", st.Evidence.CommitProgramPublication(ctx, sessID, progA))
						}
						aIdx++
					} else {
						stepPosB[bIdx] = pos
						switch bIdx {
						case 0: // read/begin
							var err error
							obsB, err = runB.fileChangeObserver(ctx, nil)()
							testutil.FailErr(t, "B begin", err)
							bRead = disk["f.txt"]
						case 1: // write
							if sc.bCopiesToG {
								disk["g.txt"] = bRead
							} else {
								disk["f.txt"] = ""
							}
						case 2: // record
							if sc.bCopiesToG {
								obsB(evidence.FileChange{Kind: evidence.FileWritten, Path: gAbs, From: []string{fAbs}})
							} else {
								obsB(evidence.FileChange{Kind: evidence.FileWritten, Path: fAbs})
							}
						case 3: // stage
							testutil.FailErr(t, "B stage", stageInterleavingRun(ctx, st, runB, sessID, dir, progB, nil))
						case 4: // commit
							testutil.FailErr(t, "B commit", st.Evidence.CommitProgramPublication(ctx, sessID, progB))
						}
						bIdx++
					}
				}

				origins, err := st.Evidence.ExternalCustody(ctx, sessID, dir)
				testutil.FailErr(t, "final custody", err)
				for _, file := range []string{"f.txt", "g.txt"} {
					wantURL := disk[file]
					if wantURL == "" {
						continue
					}
					gotURLs := origins.Of(file)
					if slices.Contains(gotURLs, wantURL) {
						continue
					}
					// The sole residual window is copying a file written by A on
					// disk before A has committed its origin record to the ledger.
					inResidualWindow := file == "g.txt" && sc.bCopiesToG && sc.aFetchURL != "" &&
						stepPosA[1] < stepPosB[0] && stepPosB[2] < stepPosA[4]
					if !inResidualWindow {
						t.Fatalf("order #%d (%v): %s holds outside content %q but recorded origins = %v",
							idx, order, file, wantURL, gotURLs)
					}
				}
			}
		})
	}
}
