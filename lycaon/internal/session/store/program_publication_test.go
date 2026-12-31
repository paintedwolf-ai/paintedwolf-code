package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestProgramPublicationRecovery(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "publication.db")
	database := testdbfixture.OpenPath(t, path)
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := NewSQL(database)
	chat, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	child, err := st.Sessions.CreateChild(ctx, chat, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child", err)
	const programID = "first-program"
	seedPublicationProgram(t, st, child.ID, programID)
	target := evidence.ProgramProvenanceTarget{SessionID: child.ID, ChatSessionID: chat.ID, ProjectDir: child.WorkspacePath}
	const url = "https://example.invalid/custody"
	prov := evidence.ProgramHTTPProvenance{ProgramID: programID, ObservedURLs: []string{url},
		UntrustedContent: true, Origins: []evidence.FileOrigin{
			{Path: "repo", Folder: true, URLs: []string{url}},
			{Path: "repo/own.txt", URLs: []string{}},
			{Path: "report.txt", URLs: []string{url}},
		}}

	if err := st.Evidence.BeginProgramPublication(ctx, chat.ID, programID); err == nil {
		t.Fatal("another session began the child program publication")
	}
	testutil.FailErr(t, "begin publication", st.Evidence.BeginProgramPublication(ctx, child.ID, programID))
	if err := st.Evidence.CommitProgramPublication(ctx, child.ID, programID); err == nil {
		t.Fatal("commit accepted a preparing publication")
	}
	if err := st.Evidence.MarkProgramPublicationMaterialized(ctx, child.ID, programID); err == nil {
		t.Fatal("materialization accepted a preparing publication")
	}
	testutil.FailErr(t, "stage intent", st.Evidence.StageProgramPublication(ctx, target, prov))
	testutil.FailErr(t, "stage identical intent", st.Evidence.StageProgramPublication(ctx, target, prov))
	changed := prov
	changed.Origins = prov.Origins[:1]
	if err := st.Evidence.StageProgramPublication(ctx, target, changed); err == nil {
		t.Fatal("staging replaced existing intent")
	}

	testutil.FailErr(t, "close store after staging", database.Close())
	database = testdbfixture.OpenPath(t, path)
	st = NewSQL(database)
	key := evidence.ProgramPublicationKey{SessionID: child.ID, ProgramID: programID}
	assertRecoverablePublications(t, st, "", key)

	_, err = st.DB().ExecContext(ctx, `CREATE TRIGGER reject_chat_publication BEFORE INSERT ON evidence_records
		WHEN NEW.session_id IN (SELECT id FROM sessions WHERE parent_session_id IS NULL)
		BEGIN SELECT RAISE(ABORT, 'chat custody rejected'); END`)
	testutil.FailErr(t, "inject chat evidence failure", err)
	if err := st.Evidence.CommitProgramPublication(ctx, child.ID, programID); err == nil {
		t.Fatal("chat write failure did not abort the publication")
	}
	assertRecoverablePublications(t, st, "", key)
	if err := st.Evidence.MarkProgramPublicationMaterialized(ctx, child.ID, programID); err == nil {
		t.Fatal("failed settlement left the publication committed")
	}
	for _, sessionID := range []string{chat.ID, child.ID} {
		ledger, err := st.Evidence.LoadLedger(ctx, sessionID)
		testutil.FailErr(t, "read rolled-back ledger", err)
		if len(ledger.Handles) != 0 || st.Evidence.SessionUntrustedContent(sessionID) {
			t.Fatalf("failed settlement changed evidence for %s", sessionID)
		}
	}

	_, err = st.DB().ExecContext(ctx, `DROP TRIGGER reject_chat_publication`)
	testutil.FailErr(t, "remove evidence failure", err)
	testutil.FailErr(t, "commit exact staged intent", st.Evidence.CommitProgramPublication(ctx, child.ID, programID))
	assertRecoverablePublications(t, st, "", key)
	testutil.FailErr(t, "close store after settlement", database.Close())
	st = NewSQL(testdbfixture.OpenPath(t, path))
	testutil.FailErr(t, "repeat publication begin", st.Evidence.BeginProgramPublication(ctx, child.ID, programID))
	testutil.FailErr(t, "repeat publication stage", st.Evidence.StageProgramPublication(ctx, target, prov))
	testutil.FailErr(t, "repeat publication commit", st.Evidence.CommitProgramPublication(ctx, child.ID, programID))
	// One record for each kind of origin; only the child also read the content.
	for sessionID, records := range map[string]int{chat.ID: 3, child.ID: 4} {
		ledger, err := st.Evidence.LoadLedger(ctx, sessionID)
		testutil.FailErr(t, "read settled ledger", err)
		if len(ledger.Handles) != records {
			t.Fatalf("settlement created %d records in %s, want %d", len(ledger.Handles), sessionID, records)
		}
		for path, want := range map[string][]string{"report.txt": {url}, "repo/src/main.go": {url}, "repo/own.txt": nil, "other.txt": nil} {
			urls, err := externalCustody(ctx, st, sessionID, target.ProjectDir, path)
			testutil.FailErr(t, "read committed custody", err)
			if !slices.Equal(urls, want) {
				t.Errorf("custody of %s for %s = %v, want %v", path, sessionID, urls, want)
			}
		}
	}
	if !st.Evidence.SessionUntrustedContent(child.ID) || st.Evidence.SessionUntrustedContent(chat.ID) {
		t.Fatal("settlement should mark only the consuming session untrusted")
	}
	testutil.FailErr(t, "acknowledge output materialization", st.Evidence.MarkProgramPublicationMaterialized(ctx, child.ID, programID))
	testutil.FailErr(t, "repeat materialization acknowledgment", st.Evidence.MarkProgramPublicationMaterialized(ctx, child.ID, programID))
	assertRecoverablePublications(t, st, "")
}

func TestProgramPublicationRecoveryPagesAndIntentLimits(t *testing.T) {
	ctx := t.Context()
	st := newSQLTestStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	target := evidence.ProgramProvenanceTarget{SessionID: sess.ID, ProjectDir: sess.WorkspacePath}
	for _, programID := range []string{"a-committed", "b-staged", "c-preparing"} {
		seedPublicationProgram(t, st, sess.ID, programID)
		testutil.FailErr(t, "begin publication", st.Evidence.BeginProgramPublication(ctx, sess.ID, programID))
		if programID != "c-preparing" {
			testutil.FailErr(t, "stage intent with no provenance", st.Evidence.StageProgramPublication(ctx, target, evidence.ProgramHTTPProvenance{ProgramID: programID, Origins: []evidence.FileOrigin{}}))
		}
	}
	testutil.FailErr(t, "commit intent with no provenance", st.Evidence.CommitProgramPublication(ctx, sess.ID, "a-committed"))
	first := evidence.ProgramPublicationKey{SessionID: sess.ID, ProgramID: "a-committed", State: "committed"}
	second := evidence.ProgramPublicationKey{SessionID: sess.ID, ProgramID: "b-staged", State: "staged"}
	keys, err := st.Evidence.ListRecoverableProgramPublications(ctx, "", 1)
	testutil.FailErr(t, "list first recovery item", err)
	if !slices.Equal(keys, []evidence.ProgramPublicationKey{first}) {
		t.Fatalf("first publication page = %v", keys)
	}
	assertRecoverablePublications(t, st, first.ProgramID, second)
	assertRecoverablePublications(t, st, second.ProgramID)
	if _, err := st.Evidence.ListRecoverableProgramPublications(ctx, "", 0); err == nil {
		t.Fatal("invalid recovery page was accepted")
	}
	for _, value := range []string{strings.Repeat("x", maxProgramPublicationIntentBytes), strings.Repeat("\"", maxProgramPublicationIntentBytes/2), "\xff"} {
		prov := evidence.ProgramHTTPProvenance{ProgramID: "c-preparing", Origins: []evidence.FileOrigin{{Path: value, URLs: []string{}}}}
		if err := st.Evidence.StageProgramPublication(ctx, target, prov); err == nil {
			t.Fatal("oversized or non-UTF-8 publication intent was accepted")
		}
	}
	assertRecoverablePublications(t, st, "", first, second)
}

func TestDelayedProgramPublicationPreservesCustodyOrder(t *testing.T) {
	ctx := t.Context()
	st := newSQLTestStore(t)
	chat, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	child, err := st.Sessions.CreateChild(ctx, chat, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child", err)
	target := evidence.ProgramProvenanceTarget{SessionID: child.ID, ChatSessionID: chat.ID, ProjectDir: child.WorkspacePath}

	for _, input := range []struct{ id, url string }{
		{"z-older", "https://example.invalid/older"},
		{"a-newer", "https://example.invalid/newer"},
	} {
		seedPublicationProgram(t, st, child.ID, input.id)
		testutil.FailErr(t, "begin publication", st.Evidence.BeginProgramPublication(ctx, child.ID, input.id))
		testutil.FailErr(t, "stage custody paths", st.Evidence.StageProgramPublication(ctx, target, evidence.ProgramHTTPProvenance{
			ProgramID: input.id, Origins: []evidence.FileOrigin{
				{Path: "replaced.txt", URLs: []string{input.url}},
				{Path: "shared.txt", URLs: []string{input.url}},
			},
		}))
	}
	_, _, err = st.Evidence.CommitEvidenceToolOutput(ctx, child.ID, target.ProjectDir, "write",
		map[string]any{"path": "replaced.txt"}, evidence.ToolOutput{Body: "wrote replaced.txt"}, "", nil)
	testutil.FailErr(t, "record child replacement ahead of delayed publications", err)
	_, err = st.Evidence.CommitProgramHTTPProvenance(ctx, evidence.ProgramProvenanceTarget{SessionID: chat.ID, ProjectDir: target.ProjectDir},
		evidence.ProgramHTTPProvenance{Origins: []evidence.FileOrigin{{Path: "replaced.txt"}}})
	testutil.FailErr(t, "record chat replacement ahead of delayed publications", err)

	testutil.FailErr(t, "commit newer staged publication first", st.Evidence.CommitProgramPublication(ctx, child.ID, "a-newer"))
	testutil.FailErr(t, "commit older staged publication last", st.Evidence.CommitProgramPublication(ctx, child.ID, "z-older"))
	for _, sessionID := range []string{chat.ID, child.ID} {
		urls, err := st.Evidence.ExternalCustodyForPaths(ctx, sessionID, target.ProjectDir, []string{"shared.txt"})
		testutil.FailErr(t, "read final staged custody", err)
		if !slices.Equal(urls.URLs, []string{"https://example.invalid/newer"}) {
			t.Fatalf("staged custody order for %s = %v", sessionID, urls.URLs)
		}
		urls, err = st.Evidence.ExternalCustodyForPaths(ctx, sessionID, target.ProjectDir, []string{"replaced.txt"})
		testutil.FailErr(t, "read final replacement custody", err)
		if len(urls.URLs) != 0 {
			t.Fatalf("delayed publication replaced later local custody for %s: %v", sessionID, urls.URLs)
		}
	}
}

// "No outside origin" is always stated. A staged publication that leaves an
// origin out, or carries one in a form this version does not know, stays pending.
func TestStagedPublicationWithoutStatedOriginsIsRefused(t *testing.T) {
	ctx := t.Context()
	st := newSQLTestStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	const programID = "program"
	seedPublicationProgram(t, st, sess.ID, programID)
	testutil.FailErr(t, "begin publication", st.Evidence.BeginProgramPublication(ctx, sess.ID, programID))
	target := evidence.ProgramProvenanceTarget{SessionID: sess.ID, ProjectDir: sess.WorkspacePath}
	for _, unstated := range [][]evidence.FileOrigin{nil, {{Path: "page.txt"}}, {{URLs: []string{}}}} {
		if err := st.Evidence.StageProgramPublication(ctx, target, evidence.ProgramHTTPProvenance{ProgramID: programID, Origins: unstated}); err == nil {
			t.Fatalf("staged unstated origins %#v", unstated)
		}
	}
	testutil.FailErr(t, "stage publication", st.Evidence.StageProgramPublication(ctx, target, evidence.ProgramHTTPProvenance{
		ProgramID: programID, Origins: []evidence.FileOrigin{{Path: "page.txt", URLs: []string{"https://example.invalid/"}}},
	}))
	for _, origins := range []string{
		`"CustodyPaths":["page.txt"]`,
		`"Origins":[],"CustodyPaths":["page.txt"]`,
		`"Origins":null`,
		`"Origins":[{"Path":"page.txt","Folder":false}]`,
		`"Origins":[{"Path":"page.txt","Folder":false,"URLs":null}]`,
	} {
		intent := `{"target":{"SessionID":"` + sess.ID + `"},"provenance":{"ProgramID":"` + programID + `",` + origins + `}}`
		_, err := st.DB().ExecContext(ctx, `UPDATE invocation_program_publications SET intent_json = ?, intent_digest = ? WHERE program_id = ?`,
			intent, programPublicationDigest(intent, nil), programID)
		testutil.FailErr(t, "replace the staged intent", err)
		if err := st.Evidence.CommitProgramPublication(ctx, sess.ID, programID); err == nil {
			t.Fatalf("committed an intent with %s", origins)
		}
		assertRecoverablePublications(t, st, "", evidence.ProgramPublicationKey{SessionID: sess.ID, ProgramID: programID})
	}
}

func seedPublicationProgram(t *testing.T, st *Repositories, sessionID, programID string) {
	t.Helper()
	receiptID := "receipt-" + programID
	_, err := st.DB().ExecContext(t.Context(), `INSERT INTO invocation_receipts
		(id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle,
		reversibility, evidence_policy, recovery_policy, status, started_at)
		VALUES (?, ?, ?, ?, 'command', '', '', 'command', 'effect_attempt', 'irreversible', 'result', 'abandon', 'running', '')`,
		receiptID, testdbseed.DefaultProjectID, sessionID, programID)
	testutil.FailErr(t, "seed invocation receipt", err)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO invocation_programs
		(id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest,
		source_ref, source_exact, plan_ref, syntax_validated, state, started_at)
		VALUES (?, ?, ?, 1, '', '', '', '', 0, '', 0, 'running', '')`,
		programID, receiptID, "root-"+programID)
	testutil.FailErr(t, "seed program receipt", err)
}

func assertRecoverablePublications(t *testing.T, st *Repositories, after string, want ...evidence.ProgramPublicationKey) {
	t.Helper()
	got, err := st.Evidence.ListRecoverableProgramPublications(t.Context(), after, 64)
	testutil.FailErr(t, "list recoverable publications", err)
	if len(got) != len(want) {
		t.Fatalf("recoverable publications after %q = %v, want %v", after, got, want)
	}
	for i := range want {
		if got[i].SessionID != want[i].SessionID || got[i].ProgramID != want[i].ProgramID {
			t.Fatalf("recoverable publications after %q = %v, want %v", after, got, want)
		}
		if want[i].State != "" && got[i].State != want[i].State {
			t.Fatalf("recoverable publications[%d].State = %q, want %q", i, got[i].State, want[i].State)
		}
	}
}

func TestProgramPublicationPagedArchiveAtEntryLimit(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "paged-archive.db")
	projectDir := t.TempDir()
	database := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, projectDir)
	st := NewSQL(database)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	const (
		programID   = "archive-25k"
		entryCount  = 25000
		downloadURL = "https://downloads.example.invalid/release/archive-25k.tar.gz"
	)
	seedPublicationProgram(t, st, sess.ID, programID)
	target := evidence.ProgramProvenanceTarget{SessionID: sess.ID, ProjectDir: sess.WorkspacePath}
	longPrefix := "unpacked/" + strings.Repeat("nested-segment/", 8)
	origins := make([]evidence.FileOrigin, entryCount)
	for i := range entryCount {
		origins[i] = evidence.FileOrigin{
			Path: fmt.Sprintf("%sdir-%03d/entry-%05d.txt", longPrefix, i/100, i),
			URLs: []string{downloadURL},
		}
	}
	prov := evidence.ProgramHTTPProvenance{
		ProgramID:        programID,
		ObservedURLs:     []string{downloadURL},
		UntrustedContent: true,
		Origins:          origins,
	}

	testutil.FailErr(t, "begin publication", st.Evidence.BeginProgramPublication(ctx, sess.ID, programID))
	testutil.FailErr(t, "stage 25k-entry archive publication", st.Evidence.StageProgramPublication(ctx, target, prov))

	var headerLen, pageCount int
	testutil.FailErr(t, "read staged header size", st.DB().QueryRowContext(ctx,
		`SELECT length(CAST(intent_json AS BLOB)) FROM invocation_program_publications WHERE program_id = ?`, programID).Scan(&headerLen))
	testutil.FailErr(t, "count staged pages", st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM invocation_program_publication_pages WHERE program_id = ?`, programID).Scan(&pageCount))
	if headerLen > maxProgramPublicationIntentBytes {
		t.Fatalf("staged header size %d exceeds 1 MiB limit", headerLen)
	}
	if pageCount < 2 {
		t.Fatalf("expected multi-page staging for 25,000 long paths, got %d page(s)", pageCount)
	}

	// Reopen store after staging (simulating restart before commit) and finish recovery.
	testutil.FailErr(t, "close store after staging", database.Close())
	database = testdbfixture.OpenPath(t, dbPath)
	st = NewSQL(database)
	assertRecoverablePublications(t, st, "", evidence.ProgramPublicationKey{SessionID: sess.ID, ProgramID: programID})
	testutil.FailErr(t, "commit recovered 25k publication", st.Evidence.CommitProgramPublication(ctx, sess.ID, programID))

	var remainingPages int
	testutil.FailErr(t, "count pages after commit", st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM invocation_program_publication_pages WHERE program_id = ?`, programID).Scan(&remainingPages))
	if remainingPages != 0 {
		t.Fatalf("staged pages not cleaned up after commit: %d remain", remainingPages)
	}

	// Reopen again and verify both the first and the last unpacked file carry the download URL.
	testutil.FailErr(t, "close store after commit", database.Close())
	database = testdbfixture.OpenPath(t, dbPath)
	st = NewSQL(database)
	for _, checkPath := range []string{origins[0].Path, origins[entryCount-1].Path} {
		urls, err := externalCustody(ctx, st, sess.ID, target.ProjectDir, checkPath)
		testutil.FailErr(t, "read custody for "+checkPath, err)
		if !slices.Equal(urls, []string{downloadURL}) {
			t.Fatalf("custody of %s = %v, want [%s]", checkPath, urls, downloadURL)
		}
	}
}

func TestProgramPublicationStopBetweenPagesNeverSilentlyShort(t *testing.T) {
	ctx := t.Context()
	const downloadURL = "https://downloads.example.invalid/release/paged.tar.gz"
	longPrefix := "unpacked/" + strings.Repeat("nested-segment/", 8)
	makeOrigins := func(n int) []evidence.FileOrigin {
		origins := make([]evidence.FileOrigin, n)
		for i := range n {
			origins[i] = evidence.FileOrigin{
				Path: fmt.Sprintf("%sdir-%03d/entry-%05d.txt", longPrefix, i/100, i),
				URLs: []string{downloadURL},
			}
		}
		return origins
	}
	origins := makeOrigins(3000)

	t.Run("stop_between_two_pages_rolls_back_and_retries_whole", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "stop-between-pages.db")
		database := testdbfixture.OpenPath(t, dbPath)
		testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
		st := NewSQL(database)
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		const programID = "stop-mid-stage"
		seedPublicationProgram(t, st, sess.ID, programID)
		target := evidence.ProgramProvenanceTarget{SessionID: sess.ID, ProjectDir: sess.WorkspacePath}
		prov := evidence.ProgramHTTPProvenance{ProgramID: programID, ObservedURLs: []string{downloadURL}, UntrustedContent: true, Origins: origins}

		testutil.FailErr(t, "begin publication", st.Evidence.BeginProgramPublication(ctx, sess.ID, programID))
		_, err = st.DB().ExecContext(ctx, `CREATE TRIGGER stop_after_first_page BEFORE INSERT ON invocation_program_publication_pages
			WHEN NEW.page_index = 1
			BEGIN SELECT RAISE(ABORT, 'stopped between pages'); END`)
		testutil.FailErr(t, "install page stop trigger", err)

		if err := st.Evidence.StageProgramPublication(ctx, target, prov); err == nil {
			t.Fatal("staging succeeded despite stop between page 0 and page 1")
		}
		var pageCount int
		testutil.FailErr(t, "count pages after aborted stage", st.DB().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM invocation_program_publication_pages WHERE program_id = ?`, programID).Scan(&pageCount))
		if pageCount != 0 {
			t.Fatalf("aborted multi-page staging left %d orphaned page(s)", pageCount)
		}
		if err := st.Evidence.CommitProgramPublication(ctx, sess.ID, programID); err == nil {
			t.Fatal("commit succeeded after aborted multi-page staging")
		}

		_, err = st.DB().ExecContext(ctx, `DROP TRIGGER stop_after_first_page`)
		testutil.FailErr(t, "drop trigger", err)
		testutil.FailErr(t, "retry staging whole publication", st.Evidence.StageProgramPublication(ctx, target, prov))
		testutil.FailErr(t, "close store before commit", database.Close())
		database = testdbfixture.OpenPath(t, dbPath)
		st = NewSQL(database)
		testutil.FailErr(t, "commit retried publication", st.Evidence.CommitProgramPublication(ctx, sess.ID, programID))
		for _, checkPath := range []string{origins[0].Path, origins[len(origins)-1].Path} {
			urls, err := externalCustody(ctx, st, sess.ID, target.ProjectDir, checkPath)
			testutil.FailErr(t, "read custody", err)
			if !slices.Equal(urls, []string{downloadURL}) {
				t.Fatalf("custody of %s = %v, want [%s]", checkPath, urls, downloadURL)
			}
		}
	})

	t.Run("missing_page_on_recovery_fails_explicitly", func(t *testing.T) {
		st := newSQLTestStore(t)
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		const programID = "missing-page"
		seedPublicationProgram(t, st, sess.ID, programID)
		target := evidence.ProgramProvenanceTarget{SessionID: sess.ID, ProjectDir: sess.WorkspacePath}
		prov := evidence.ProgramHTTPProvenance{ProgramID: programID, ObservedURLs: []string{downloadURL}, UntrustedContent: true, Origins: origins}

		testutil.FailErr(t, "begin publication", st.Evidence.BeginProgramPublication(ctx, sess.ID, programID))
		testutil.FailErr(t, "stage publication", st.Evidence.StageProgramPublication(ctx, target, prov))
		_, err = st.DB().ExecContext(ctx, `DELETE FROM invocation_program_publication_pages WHERE program_id = ? AND page_index = 1`, programID)
		testutil.FailErr(t, "delete second page", err)

		if err := st.Evidence.CommitProgramPublication(ctx, sess.ID, programID); err == nil {
			t.Fatal("commit silently succeeded with a missing page")
		}
		if _, err := st.Evidence.ExternalCustody(ctx, sess.ID, target.ProjectDir, ""); err == nil {
			t.Fatal("an incomplete staged publication yielded an answer about the files")
		}
		committed, err := st.Evidence.ExternalCustody(ctx, sess.ID, target.ProjectDir, programID)
		testutil.FailErr(t, "read committed records without the damaged stage", err)
		for _, checkPath := range []string{origins[0].Path, origins[len(origins)-1].Path} {
			if got := committed.Of(checkPath, nil); got.Held {
				t.Fatalf("failed commit leaked custody for %s: %+v", checkPath, got)
			}
		}
	})
}

func TestProgramPublicationRefusesMissingURLSetIndexAndNullURLSet(t *testing.T) {
	ctx := t.Context()
	st := newSQLTestStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	const programID = "bad-url-set"
	seedPublicationProgram(t, st, sess.ID, programID)
	target := evidence.ProgramProvenanceTarget{SessionID: sess.ID, ProjectDir: sess.WorkspacePath}
	testutil.FailErr(t, "begin publication", st.Evidence.BeginProgramPublication(ctx, sess.ID, programID))
	testutil.FailErr(t, "stage valid baseline", st.Evidence.StageProgramPublication(ctx, target, evidence.ProgramHTTPProvenance{
		ProgramID: programID, Origins: []evidence.FileOrigin{{Path: "a.txt", URLs: []string{"https://example.invalid/a"}}},
	}))

	for _, tc := range []struct {
		name    string
		payload string
	}{
		{"missing reference", `{"url_sets":[["https://example.invalid/a"]],"origins":[{"p":"a.txt"}]}`},
		{"null addresses", `{"url_sets":[null],"origins":[{"p":"a.txt","u":0}]}`},
		{"invalid reference", `{"url_sets":[[]],"origins":[{"p":"a.txt","u":1}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var header string
			testutil.FailErr(t, "get valid header", st.DB().QueryRowContext(ctx, `SELECT intent_json FROM invocation_program_publications WHERE program_id=?`, programID).Scan(&header))
			page, err := json.Marshal([]byte(tc.payload))
			testutil.FailErr(t, "encode page", err)
			digest := programPublicationDigest(header, []string{string(page)})
			_, err = st.DB().ExecContext(ctx, `UPDATE invocation_program_publications SET intent_digest=? WHERE program_id=?`, digest, programID)
			testutil.FailErr(t, "update digest", err)
			_, err = st.DB().ExecContext(ctx, `UPDATE invocation_program_publication_pages SET page_json=? WHERE program_id=? AND page_index=0`, string(page), programID)
			testutil.FailErr(t, "overwrite page", err)
			if err := st.Evidence.CommitProgramPublication(ctx, sess.ID, programID); err == nil {
				t.Fatalf("%s: CommitProgramPublication accepted invalid origin encoding", tc.name)
			}
		})
	}
}

func TestProgramPublicationConcurrentPublishersCommitCleanly(t *testing.T) {
	ctx := t.Context()
	st := newSQLTestStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	const (
		programID   = "concurrent-paged"
		downloadURL = "https://downloads.example.invalid/concurrent.tar.gz"
	)
	seedPublicationProgram(t, st, sess.ID, programID)
	target := evidence.ProgramProvenanceTarget{SessionID: sess.ID, ProjectDir: sess.WorkspacePath}
	longPrefix := "unpacked/" + strings.Repeat("nested-segment/", 8)
	origins := make([]evidence.FileOrigin, 3000)
	for i := range origins {
		origins[i] = evidence.FileOrigin{
			Path: fmt.Sprintf("%sdir-%03d/entry-%05d.txt", longPrefix, i/100, i),
			URLs: []string{downloadURL},
		}
	}
	testutil.FailErr(t, "begin publication", st.Evidence.BeginProgramPublication(ctx, sess.ID, programID))
	testutil.FailErr(t, "stage publication", st.Evidence.StageProgramPublication(ctx, target, evidence.ProgramHTTPProvenance{
		ProgramID: programID, ObservedURLs: []string{downloadURL}, UntrustedContent: true, Origins: origins,
	}))

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = st.Evidence.CommitProgramPublication(ctx, sess.ID, programID)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("publisher %d failed: %v", i, err)
		}
	}
	urls, err := externalCustody(ctx, st, sess.ID, target.ProjectDir, origins[len(origins)-1].Path)
	testutil.FailErr(t, "read custody after concurrent commit", err)
	if !slices.Equal(urls, []string{downloadURL}) {
		t.Fatalf("custody = %v, want [%s]", urls, downloadURL)
	}
}

func TestProgramPublicationFallbackMergesSameFolderURLs(t *testing.T) {
	ctx := t.Context()
	st := newSQLTestStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	const programID = "merge-two-archives"
	seedPublicationProgram(t, st, sess.ID, programID)
	target := evidence.ProgramProvenanceTarget{SessionID: sess.ID, ProjectDir: sess.WorkspacePath}
	testutil.FailErr(t, "begin publication", st.Evidence.BeginProgramPublication(ctx, sess.ID, programID))

	const urlA = "https://a.example/one.tar"
	const urlB = "https://b.example/two.tar"
	testutil.FailErr(t, "record first archive fallback", st.Evidence.RecordProgramPublicationFallback(ctx, target, evidence.ProgramHTTPProvenance{
		ProgramID:        programID,
		ObservedURLs:     []string{urlA},
		UntrustedContent: true,
		Origins:          []evidence.FileOrigin{{Path: "out", Folder: true, URLs: []string{urlA}}},
	}))
	testutil.FailErr(t, "record second archive fallback into same folder", st.Evidence.RecordProgramPublicationFallback(ctx, target, evidence.ProgramHTTPProvenance{
		ProgramID:        programID,
		ObservedURLs:     []string{urlB},
		UntrustedContent: true,
		Origins:          []evidence.FileOrigin{{Path: "out", Folder: true, URLs: []string{urlB}}},
	}))

	// Commit without staging must fail; abandoning settles fallback origins while marking output abandoned.
	if err := st.Evidence.CommitProgramPublication(ctx, sess.ID, programID); err == nil {
		t.Fatal("expected CommitProgramPublication to reject preparing publication")
	}
	testutil.FailErr(t, "recover fallback on abandon", st.Evidence.AbandonProgramPublication(ctx, sess.ID, programID))
	urls, err := externalCustody(ctx, st, sess.ID, target.ProjectDir, "out/file.txt")
	testutil.FailErr(t, "read recovered custody", err)
	slices.Sort(urls)
	want := []string{urlA, urlB}
	if !slices.Equal(urls, want) {
		t.Fatalf("recovered custody for out/file.txt = %v, want %v", urls, want)
	}
}

func TestEvidenceVersionUsesCoveringIndexPlan(t *testing.T) {
	ctx := t.Context()
	st := newSQLTestStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	explainPlan := func(query string, args ...any) string {
		rows, err := st.DB().QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		testutil.FailErr(t, "explain query plan", err)
		defer func() { _ = rows.Close() }()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			testutil.FailErr(t, "scan plan", rows.Scan(&id, &parent, &notused, &detail))
			lines = append(lines, detail)
		}
		testutil.FailErr(t, "plan rows err", rows.Err())
		return strings.Join(lines, "\n")
	}

	maxSeqPlan := explainPlan(
		`SELECT CAST(COALESCE(MAX(CAST(json_extract(line_ranges, '$.custody_seq') AS INTEGER)), 0) AS INTEGER) AS max_custody_seq
		 FROM evidence_records
		 WHERE session_id = ? AND json_extract(line_ranges, '$.custody_seq') IS NOT NULL`,
		sess.ID,
	)
	if !strings.Contains(maxSeqPlan, "idx_evidence_records_custody_seq") || strings.Contains(maxSeqPlan, "SCAN ") {
		t.Fatalf("MaxCustodySeq query plan must use idx_evidence_records_custody_seq without scan:\n%s", maxSeqPlan)
	}

	ver0, err := st.Evidence.EvidenceVersion(ctx, sess.ID, "")
	testutil.FailErr(t, "initial version", err)
	if ver0.MaxCustodySeq != 0 || ver0.HasStaged {
		t.Fatalf("initial EvidenceVersion = %+v, want {MaxCustodySeq:0 HasStaged:false}", ver0)
	}

	const progID = "prog-ver-check"
	seedPublicationProgram(t, st, sess.ID, progID)
	target := evidence.ProgramProvenanceTarget{SessionID: sess.ID, ProjectDir: sess.WorkspacePath}
	testutil.FailErr(t, "begin", st.Evidence.BeginProgramPublication(ctx, sess.ID, progID))
	testutil.FailErr(t, "stage", st.Evidence.StageProgramPublication(ctx, target, evidence.ProgramHTTPProvenance{
		ProgramID:        progID,
		ObservedURLs:     []string{"https://example.test/doc"},
		UntrustedContent: true,
		Origins:          []evidence.FileOrigin{{Path: "doc.txt", URLs: []string{"https://example.test/doc"}}},
	}))

	verStaged, err := st.Evidence.EvidenceVersion(ctx, sess.ID, "")
	testutil.FailErr(t, "staged version", err)
	if !verStaged.HasStaged {
		t.Fatalf("staged EvidenceVersion = %+v, want HasStaged=true", verStaged)
	}

	testutil.FailErr(t, "commit", st.Evidence.CommitProgramPublication(ctx, sess.ID, progID))
	verCommitted, err := st.Evidence.EvidenceVersion(ctx, sess.ID, "")
	testutil.FailErr(t, "committed version", err)
	if verCommitted.MaxCustodySeq == 0 || verCommitted.HasStaged {
		t.Fatalf("committed EvidenceVersion = %+v, want MaxCustodySeq>0 and HasStaged=false", verCommitted)
	}
}

func TestMarkProgramPublicationDamaged(t *testing.T) {
	ctx := t.Context()
	st := newSQLTestStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	progID := "prog-damaged-1"
	seedPublicationProgram(t, st, sess.ID, progID)
	target := evidence.ProgramProvenanceTarget{SessionID: sess.ID, ProjectDir: sess.WorkspacePath}
	testutil.FailErr(t, "begin", st.Evidence.BeginProgramPublication(ctx, sess.ID, progID))
	if err := st.Evidence.MarkProgramPublicationDamaged(ctx, sess.ID, progID, "corrupt"); err == nil {
		t.Fatal("expected MarkProgramPublicationDamaged to reject preparing publication")
	}
	testutil.FailErr(t, "stage", st.Evidence.StageProgramPublication(ctx, target, evidence.ProgramHTTPProvenance{
		ProgramID: progID, Origins: []evidence.FileOrigin{},
	}))
	testutil.FailErr(t, "commit", st.Evidence.CommitProgramPublication(ctx, sess.ID, progID))
	if err := st.Evidence.MarkProgramPublicationDamaged(ctx, sess.ID, progID, "   "); err == nil {
		t.Fatal("expected MarkProgramPublicationDamaged to reject empty error")
	}

	testutil.FailErr(t, "mark damaged", st.Evidence.MarkProgramPublicationDamaged(ctx, sess.ID, progID, "stdout: corrupt stream"))
	assertRecoverablePublications(t, st, "")
	if err := st.Evidence.MarkProgramPublicationMaterialized(ctx, sess.ID, progID); err == nil {
		t.Fatal("expected MarkProgramPublicationMaterialized to reject damaged publication")
	}
}

func TestOriginAddressesSurviveJournalAndPublicationBoundaries(t *testing.T) {
	ctx := t.Context()
	urls := make([]string, 300)
	for i := range urls {
		urls[i] = fmt.Sprintf("https://example.invalid/%03d/%s", i, strings.Repeat("x", 4096))
	}
	for _, state := range []string{"interrupted", "staged", "torn journal"} {
		t.Run(state, func(t *testing.T) {
			st := newSQLTestStore(t)
			sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			target := evidence.ProgramProvenanceTarget{SessionID: sess.ID, ProjectDir: sess.WorkspacePath}
			const id = "addresses"
			seedPublicationProgram(t, st, sess.ID, id)
			testutil.FailErr(t, "prepare", st.Evidence.BeginProgramPublication(ctx, sess.ID, id))
			prov := evidence.ProgramHTTPProvenance{ProgramID: id, Origins: []evidence.FileOrigin{
				{Path: "download", URLs: urls},
				{Path: "folder", URLs: urls, Folder: true},
				{Path: "unknown", External: true, URLs: []string{}},
			}}
			testutil.FailErr(t, "announce", st.Evidence.RecordProgramPublicationFallback(ctx, target, prov))
			check := func() {
				t.Helper()
				ledger, err := st.Evidence.ExternalCustody(ctx, sess.ID, sess.WorkspacePath, "")
				testutil.FailErr(t, "read origins", err)
				for _, name := range []string{"download", "folder/item"} {
					if got := ledger.Of(name, nil); !got.Held || !slices.Equal(got.URLs, urls) {
						t.Fatalf("%s held=%t with %d addresses, want all %d", name, got.Held, len(got.URLs), len(urls))
					}
				}
				if got := ledger.Of("unknown", nil); !got.Held || len(got.URLs) != 0 {
					t.Fatalf("outside content without an address: %+v", got)
				}
			}
			check()
			switch state {
			case "interrupted":
				testutil.FailErr(t, "recover", st.Evidence.AbandonProgramPublication(ctx, sess.ID, id))
			case "staged":
				testutil.FailErr(t, "stage", st.Evidence.StageProgramPublication(ctx, target, prov))
				check()
				testutil.FailErr(t, "commit", st.Evidence.CommitProgramPublication(ctx, sess.ID, id))
			case "torn journal":
				_, err := st.DB().ExecContext(ctx, `DELETE FROM invocation_program_publication_fallbacks WHERE write_id=? AND portion_index=1`, id)
				testutil.FailErr(t, "interrupt journal", err)
				if _, err := st.Evidence.ExternalCustody(ctx, sess.ID, sess.WorkspacePath, ""); err == nil {
					t.Fatal("read partial addresses")
				}
				if err := st.Evidence.AbandonProgramPublication(ctx, sess.ID, id); err == nil {
					t.Fatal("settled incomplete announcement")
				}
				return
			}
			check()
		})
	}
}

func TestRecoverDirectWritesSkipsDamagedRecordAndRecoversLaterChat(t *testing.T) {
	ctx := t.Context()
	st := newSQLTestStore(t)
	chatDamaged, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create damaged chat", err)
	chatHealthy, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create healthy chat", err)

	// Insert a damaged direct-write fallback row that sorts before the healthy one.
	_, err = st.DB().ExecContext(ctx,
		`INSERT INTO invocation_program_publication_fallbacks (write_id, portion_index, session_id, chat_session_id, fallback_json, fallback_digest)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		"01-damaged-direct", 0, chatDamaged.ID, "", "{}", strings.Repeat("0", 64),
	)
	testutil.FailErr(t, "seed damaged direct write", err)

	// Record a healthy direct-write fallback row in a second chat.
	testutil.FailErr(t, "record healthy direct write", st.Evidence.RecordProgramPublicationFallback(
		ctx,
		evidence.ProgramProvenanceTarget{SessionID: chatHealthy.ID, ProjectDir: chatHealthy.WorkspacePath},
		evidence.ProgramHTTPProvenance{
			DirectWriteID: "02-healthy-direct",
			Tool:          "python",
			Origins:       []evidence.FileOrigin{{Path: "out.txt", External: true, URLs: []string{"https://example.test/data"}}},
		},
	))

	// Recovery must succeed overall, skip the damaged record, and recover the healthy chat.
	testutil.FailErr(t, "RecoverDirectWrites", st.Evidence.RecoverDirectWrites(ctx))

	// Healthy chat recovered its origin.
	healthyOrigins, err := st.Evidence.ExternalCustody(ctx, chatHealthy.ID, chatHealthy.WorkspacePath, "")
	testutil.FailErr(t, "healthy ExternalCustody", err)
	got := healthyOrigins.Of("out.txt", nil)
	if !got.Held || len(got.URLs) != 1 || got.URLs[0] != "https://example.test/data" {
		t.Fatalf("healthy recovered origin = %+v, want https://example.test/data", got)
	}

	// Damaged chat kept its record so reads still fail closed (FILE_ORIGIN_UNREADABLE).
	if _, err := st.Evidence.ExternalCustody(ctx, chatDamaged.ID, chatDamaged.WorkspacePath, ""); err == nil {
		t.Fatal("damaged chat ExternalCustody succeeded; want error because damaged record must remain")
	}
}
