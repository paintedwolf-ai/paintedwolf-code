package security

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/contentblob"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/project"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/storedtext"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const (
	fixtureNow = "2026-01-01T00:00:00Z"
	// parentID names the row that rows of other declared tables belong to.
	parentID = "declared-parent"
)

// noFileChange is why nothing can change between a sweep's read and its write
// of an output file: the file is named by the digest of its text.
var noFileChange = map[string]bool{"message_spill_refs": true, "compaction_spill_refs": true, "pending_compaction_spill_refs": true}

var (
	ownRows    = regexp.MustCompile(`^(\w+) = \?1$`)
	memberRows = regexp.MustCompile(`^(\w+) IN \(SELECT (?:\w+\.)?(\w+) FROM (\w+)(?: (\w+))?(?: JOIN (\w+) (\w+) ON \w+\.(\w+) = \w+\.(\w+))? WHERE (?:\w+\.)?(\w+) = \?1\)$`)
)

// fillDeclaredStores stores a row with the token in every table the declaration
// says a sweep screens, reached the way the declaration selects it.
func (r *recordedResults) fillDeclaredStores() {
	r.t.Helper()
	r.execute(`PRAGMA foreign_keys = OFF; PRAGMA ignore_check_constraints = ON`)
	tables := storedtext.Declared().Tables
	filled := map[string]map[string]any{}
	set := func(table, column string, value any) {
		if filled[table] == nil {
			filled[table] = map[string]any{}
		}
		filled[table][column] = value
	}
	for name, table := range tables {
		for _, rows := range table.Screened {
			for _, column := range rows.Text {
				set(name, column, says(name))
			}
			for _, column := range rows.JSON {
				set(name, column, `{"use":["`+says(name)+`"]}`)
			}
			if len(rows.Settled) > 0 {
				set(name, rows.Session, "root-1")
				set(name, rows.Settled[0], fixtureNow)
				continue
			}
			if own := ownRows.FindStringSubmatch(rows.Where); own != nil {
				set(name, own[1], "root-1")
				continue
			}
			member := memberRows.FindStringSubmatch(rows.Where)
			if member == nil {
				r.t.Fatalf("%s selects its rows in a way this test cannot follow: %s", name, rows.Where)
			}
			set(name, member[1], parentID)
			set(member[3], member[2], parentID)
			last := member[3]
			if member[5] != "" {
				set(member[3], member[8], parentID)
				set(member[5], member[7], parentID)
				last = member[5]
			}
			set(last, member[9], "root-1")
		}
	}
	// Rules about who may write a row are not what is tested here.
	for name := range filled {
		for _, trigger := range r.strings(`SELECT name FROM sqlite_master WHERE type = 'trigger' AND tbl_name = ? AND sql LIKE '%RAISE(ABORT%'`, name) {
			r.execute(`DROP TRIGGER "` + trigger + `"`)
		}
	}
	number := 100000
	for _, name := range slices.Sorted(maps.Keys(filled)) {
		if name == "sessions" {
			r.execute(`UPDATE sessions SET title = ?, doom_loop_json = ?`, filled[name]["title"], filled[name]["doom_loop_json"])
			continue
		}
		number++
		testdbseed.InsertRow(r.t, r.runtime.database, name, number, filled[name])
	}
	output := []byte(says("invocation_program_outputs"))
	testdbseed.InsertRow(r.t, r.runtime.database, "invocation_program_outputs", number+1, map[string]any{
		"program_id": parentID, "stream": "arguments", "blob_json": "{}", "mappings_json": "[]", "inline_body": output, "inline_digest": digestOf(output),
	})
	r.deliver("root-1", "http_request", map[string]any{"method": "GET", "url": "https://example.test/?key=" + copiedToken},
		jsonText(r.t, map[string]any{"status": 200, "body": "use " + copiedToken}))
	for name, table := range tables {
		for _, column := range table.Owned {
			r.execute(`UPDATE "`+name+`" SET "`+column+`" = replace("`+column+`", ?1, ?2) WHERE typeof("`+column+`") = 'text' AND instr("`+column+`", ?1) > 0`, copiedToken, copiedToken+" in "+name)
		}
	}
}

func says(table string) string { return "use " + copiedToken + " in " + table }

func digestOf(text []byte) string {
	sum := sha256.Sum256(text)
	return hex.EncodeToString(sum[:])
}

func (r *recordedResults) execute(statement string, args ...any) {
	r.t.Helper()
	_, err := r.runtime.database.ExecContext(r.t.Context(), statement, args...)
	testutil.FailErr(r.t, statement, err)
}

// changeStore writes newer text to a table, as another part of the app would.
func (r *recordedResults) changeStore(table string) {
	r.t.Helper()
	was, now := copiedToken+" in "+table, copiedToken+" in "+table+", newer"
	switch table {
	case "model_outputs":
		body := jsonText(r.t, map[string]any{"content": "The token is " + now})
		sha, size, stored, err := contentblob.Write(r.t.Context(), contentblob.StoreFor(r.dataDir, testdbseed.DefaultProjectID), []byte(body))
		testutil.FailErr(r.t, "write a newer output", err)
		testutil.FailErr(r.t, "register a newer output", db.New(r.runtime.database).UpsertContentBlobObject(r.t.Context(), db.UpsertContentBlobObjectParams{
			ProjectID: testdbseed.DefaultProjectID, Sha256: sha, ByteSize: size, StoredSize: stored, CreatedAt: fixtureNow,
		}))
		r.execute(`UPDATE model_outputs SET content_blob_sha256 = ? WHERE session_id = 'root-1'`, sha)
	case "invocation_program_outputs":
		output := []byte("use " + now)
		r.execute(`UPDATE invocation_program_outputs SET inline_body = ?, inline_digest = ? WHERE program_id = ?`, output, digestOf(output), parentID)
	default:
		for _, column := range storedtext.Declared().Tables[table].Columns() {
			r.execute(`UPDATE "`+table+`" SET "`+column+`" = replace("`+column+`", ?1, ?2) WHERE typeof("`+column+`") = 'text' AND instr("`+column+`", ?1) > 0`, was, now)
		}
	}
}

// storedBy returns all text a table holds, its bodies outside the row included.
func (r *recordedResults) storedBy(table string) string {
	r.t.Helper()
	var all []string
	for _, column := range storedtext.Declared().Tables[table].Columns() {
		all = append(all, r.strings(`SELECT CAST("`+column+`" AS TEXT) FROM "`+table+`" WHERE "`+column+`" IS NOT NULL`)...)
	}
	if table == "model_outputs" {
		outputs, err := sessionstore.ReadModelOutputs(r.t.Context(), db.New(r.runtime.database), r.dataDir, "root-1")
		testutil.FailErr(r.t, "read the model outputs", err)
		for _, output := range outputs {
			all = append(all, output.Content)
		}
	}
	return strings.Join(all, "\n")
}

// Whatever store changes between the sweep's read and its write, the newer text
// stays and is screened.
func TestTextWrittenDuringTheSweepStaysAndIsScreened(t *testing.T) {
	r := newRecordedResults(t)
	r.leaveCopies()
	r.fillDeclaredStores()
	r.find(copiedToken, copiedFirst+"\n"+copiedSecond)

	changed := map[string]bool{}
	marked := regexp.MustCompile(copiedToken + ` in ([a-z_]+)`)
	noticing := func(text string) {
		if found := marked.FindStringSubmatch(text); found != nil && !changed[found[1]] {
			changed[found[1]] = true
			r.changeStore(found[1])
		}
	}
	screen := r.runtime.storedTextScreening(r.matcher)
	redact, blank := screen.Redact, screen.Blank
	watched := func(prepare func(context.Context, string, string) func(string) string) func(context.Context, string, string) func(string) string {
		return func(ctx context.Context, projectID, sessionID string) func(string) string {
			mask := prepare(ctx, projectID, sessionID)
			return func(text string) string {
				noticing(text)
				return mask(text)
			}
		}
	}
	screen.Redact, screen.Blank = watched(redact), watched(blank)
	testutil.FailErr(t, "install the screening", r.service.SetScreener(t.Context(), screen))
	r.service.SetRedactor(func(ctx context.Context, message wire.Message) (wire.Message, bool) {
		noticing(message.Content)
		return r.redactMessage(ctx, message)
	})

	r.service.SweepSessionTree(t.Context(), "root-1", 1)
	// A store that refuses the older text leaves the chat owed.
	r.service.SweepSettled(t.Context(), "root-1")
	r.reclaim()
	r.assertGone(copiedToken)
	for name, table := range storedtext.Declared().Tables {
		if len(table.Screened) == 0 && table.Owner == "" || noFileChange[name] {
			continue
		}
		if !changed[name] {
			t.Errorf("the sweep did not read %s, so nothing changed meanwhile", name)
		} else if !strings.Contains(r.storedBy(name), ", newer") {
			t.Errorf("%s lost the newer text: %s", name, r.storedBy(name))
		}
	}
}

// stopping is the store of a process that ends after some of its writes.
type stopping struct {
	*db.Store
	left    int
	stopped bool
}

var errStopped = errors.New("the process has stopped")

func (s *stopping) write() error {
	if s.left == 0 {
		s.stopped = true
		return errStopped
	}
	s.left--
	return nil
}

func (s *stopping) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if err := s.write(); err != nil {
		return nil, err
	}
	return s.Store.BeginTx(ctx, opts)
}

func (s *stopping) ExecContext(ctx context.Context, statement string, args ...any) (sql.Result, error) {
	if err := s.write(); err != nil {
		return nil, err
	}
	return s.Store.ExecContext(ctx, statement, args...)
}

// The process stops before each write of the sweep in turn, until one sweep
// runs to its end. The next start finishes the sweep without a new discovery,
// though the value was only in memory, and leaves no trace of it.
func TestASweepStoppedAnywhereIsFinishedByTheNextStart(t *testing.T) {
	const steps = 1000
	for writes, stopped := 0, true; stopped; writes++ {
		if writes == steps {
			t.Fatalf("the sweep still runs after %d writes", steps)
		}
		if !t.Run(fmt.Sprintf("after %d writes", writes), func(t *testing.T) {
			r := newRecordedResults(t)
			r.leaveCopies()
			r.fillDeclaredStores()
			r.find(copiedToken, copiedFirst+"\n"+copiedSecond)
			store := &stopping{Store: r.runtime.database, left: writes}
			r.startOn(store)
			r.service.SweepSessionTree(t.Context(), "root-1", 1)
			stopped = store.stopped
			record := r.recordStart()

			r.restart()
			if writes == 0 {
				// Nothing names the value yet and no text has changed.
				r.find(copiedToken, copiedFirst+"\n"+copiedSecond)
			}
			r.resume()
			r.endOpenRows()
			r.reclaim()
			r.assertGone(copiedToken, copiedFirst, copiedSecond)
			if len(r.findings()) != 0 {
				t.Error("the record outlived its sweep")
			}
			r.assertNoTrace([]byte(copiedToken), record)
		}) {
			return
		}
	}
}

// recordStart is the beginning of the kept findings, short enough to be in one
// piece in the store file.
func (r *recordedResults) recordStart() []byte {
	r.t.Helper()
	var record []byte
	err := r.runtime.database.QueryRowContext(r.t.Context(), `SELECT found FROM stored_text_screenings WHERE found IS NOT NULL`).Scan(&record)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	testutil.FailErr(r.t, "read the record", err)
	return record[:32]
}

func (r *recordedResults) endOpenRows() {
	r.t.Helper()
	for name, table := range storedtext.Declared().Tables {
		for _, rows := range table.Screened {
			if len(rows.Settled) > 0 {
				r.execute(`UPDATE "`+name+`" SET "`+rows.Settled[0]+`" = ? WHERE "`+rows.Settled[0]+`" IS NULL`, fixtureNow)
			}
		}
	}
}

// assertNoTrace reads the bytes of the store files: a row that is gone can
// still be in a page.
func (r *recordedResults) assertNoTrace(values ...[]byte) {
	r.t.Helper()
	ctx, stop := context.WithCancel(r.t.Context())
	ended := make(chan error, 1)
	go func() { ended <- db.RunWALCheckpointer(ctx, r.runtime.database, r.path) }()
	defer func() { stop(); <-ended }()
	testutil.WaitFor(r.t, "the store files to lose the values", func() bool { return !r.inStoreFiles(values...) })
}

func (r *recordedResults) inStoreFiles(values ...[]byte) bool {
	r.t.Helper()
	for _, file := range []string{r.path, r.path + "-wal"} {
		stored, err := os.ReadFile(file)
		if err != nil && !os.IsNotExist(err) {
			r.t.Fatalf("read %s: %v", file, err)
		}
		for _, value := range values {
			if len(value) > 0 && strings.Contains(string(stored), string(value)) {
				return true
			}
		}
	}
	return false
}

// rescreenOutputs is the store of command output with a plain scan.
func (r *recordedResults) rescreenOutputs(ctx context.Context, pass storedtext.Pass) (int, error) {
	recorder := invocation.NewSQLRecorder(r.store.DB())
	if present, err := recorder.HasProgramOutputs(ctx, pass.SessionID); err != nil || !present {
		return 0, err
	}
	outputs, err := invocation.NewProgramOutputRetention(ctx, recorder, blobstore.Store{
		Root: project.HostDataDir(r.dataDir, testdbseed.DefaultProjectID), Dir: tooloutput.ToolOutputSpillDir,
	}, pass.SessionID, unlimited{})
	if err != nil {
		return 0, err
	}
	if err := outputs.Restore(ctx); err != nil {
		return 0, err
	}
	return outputs.Rescreen(ctx, func(_ context.Context, output io.Reader) ([]invocation.ByteRange, error) {
		raw, err := io.ReadAll(output)
		if err != nil {
			return nil, err
		}
		var found []invocation.ByteRange
		for at, masked := range []byte(pass.Blank(string(raw))) {
			if masked != raw[at] {
				found = append(found, invocation.ByteRange{Start: int64(at), End: int64(at) + 1})
			}
		}
		return found, nil
	})
}

type unlimited struct{}

func (unlimited) ReserveSpill(context.Context, int64) (func(), error)        { return func() {}, nil }
func (unlimited) ReserveProgramState(context.Context, int64) (func(), error) { return func() {}, nil }
func (unlimited) Reserve(context.Context, int64) (func(), error)             { return func() {}, nil }
