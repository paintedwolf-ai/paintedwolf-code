package toolhost

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/turnreadertest"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/internal/workermessaging"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// readSubject is the relation one generated statement reads.
type readSubject struct {
	relation, content string
	identity          []string
}

func (s readSubject) columns(prefix string) string {
	out := ""
	for _, id := range s.identity {
		out += prefix + id + ", "
	}
	return out
}

// readShape is one statement form. category is what the statement recognizer
// calls it; the empty category is a form that carries whole rows.
type readShape struct {
	name, category string
	// where takes the prefix that names the read reference.
	sql func(s readSubject, where func(prefix string) string) string
}

func readShapes() []readShape {
	shape := func(category, name, format string) readShape {
		return readShape{name, category, func(s readSubject, where func(string) string) string {
			return strings.NewReplacer("{ids}", s.columns(""), "{a.ids}", s.columns("a."), "{id}", s.identity[0],
				"{body}", s.content, "{rel}", s.relation, "{where}", where(""), "{a.where}", where("a.")).Replace(format)
		}}
	}
	return []readShape{
		shape("", "plain", "SELECT {ids}{body} FROM {rel} WHERE {where}"),
		shape("", "ordered", "SELECT {ids}{body} FROM {rel} WHERE {where} ORDER BY {id} DESC LIMIT 50"),
		shape("", "kept side of an outer join", "SELECT {a.ids}a.{body} FROM {rel} a LEFT JOIN (SELECT 1 AS x) b ON b.x = 2 WHERE {a.where}"),
		shape("", "row repeated by a join", "SELECT {a.ids}a.{body} FROM {rel} a JOIN json_each('[1,2]') j WHERE {a.where}"),
		shape(shell.UncreditedAggregated, "count", "SELECT count(*) FROM {rel} WHERE {where}"),
		shape(shell.UncreditedAggregated, "aggregate body", "SELECT {ids}max({body}) FROM {rel} WHERE {where}"),
		shape(shell.UncreditedAggregated, "group", "SELECT {ids}{body} FROM {rel} WHERE {where} GROUP BY {ids}{body}"),
		shape(shell.UncreditedAggregated, "distinct", "SELECT DISTINCT {ids}{body} FROM {rel} WHERE {where}"),
		shape(shell.UncreditedAggregated, "window", "SELECT {ids}{body}, row_number() OVER () FROM {rel} WHERE {where}"),
		shape(shell.UncreditedAggregated, "compound", "SELECT {ids}{body} FROM {rel} WHERE {where} UNION ALL SELECT {ids}{body} FROM {rel} WHERE {where}"),
		shape(shell.UncreditedTransformed, "part of the body", "SELECT {ids}substr({body}, 1, 4) FROM {rel} WHERE {where}"),
		shape(shell.UncreditedTransformed, "computed body", "SELECT {ids}{body} || '' FROM {rel} WHERE {where}"),
		shape(shell.UncreditedTransformed, "no body", "SELECT {ids}length({body}) FROM {rel} WHERE {where}"),
		shape(shell.UncreditedNotIdentified, "computed identity", "SELECT {id} || '' AS {id}, {body} FROM {rel} WHERE {where}"),
		shape(shell.UncreditedNotIdentified, "identity of another reference", "SELECT {a.ids}b.{body} FROM {rel} a JOIN {rel} b WHERE {a.where}"),
		shape(shell.UncreditedNotIdentified, "optional side of an outer join", "SELECT {a.ids}a.{body} FROM (SELECT 1 AS x) b LEFT JOIN {rel} a ON {a.where}"),
		{"part of the identity", shell.UncreditedNotIdentified, func(s readSubject, where func(string) string) string {
			kept := s
			kept.identity = s.identity[1:]
			return "SELECT " + kept.columns("") + s.content + " FROM " + s.relation + " WHERE " + where("")
		}},
	}
}

// readStage is what follows the statement in the pipeline. A stage that keeps
// no row provenance carries no rows, however much of them it prints.
type readStage struct {
	pipe string
	rows bool
}

var readStages = []readStage{
	{"", true}, {"", true}, {"", true}, {" | head -n 200", true}, {" | head -n 1", true}, {" | tail -n 1", true}, {" | grep first", true},
	{" | sed -n '1,3p'", true}, {" | cat", false}, {" | wc -l", false}, {" > read.txt", false},
}

type sentMessage struct {
	ref                    workerrecords.MessageRef
	body, opening, closing string
	secret                 bool
}

func (m sentMessage) row() string {
	return fmt.Sprintf("%s|%d|%s\n", m.ref.WorkerID, m.ref.Seq, m.body)
}

func (m sentMessage) prefix() string { return fmt.Sprintf("%s|%d|", m.ref.WorkerID, m.ref.Seq) }

const screenedMessageText = "sk-live-worker-message-value-1234567890"

// messageReadWorld is one coordinator session with its workers, its command
// runtime and the model of what its answered requests carried.
type messageReadWorld struct {
	*programtest.Fixture
	t        *testing.T
	rng      *rand.Rand
	records  *workerrecords.Store
	delivery *workermessaging.Delivery
	engine   *assembly.AssemblyEngine
	coord    workerrecords.Actor
	workers  []workerrecords.Actor
	ids      []string
	children map[string]string
	sent     []*sentMessage
	history  []api.Message
	// carries holds what each command result still in the history carries.
	carries []carriedReads
	// shortened are messages whose result lost text before a request was
	// answered; withheld counts those that no other text of the request carried.
	shortened []workerrecords.MessageRef
	withheld  int
	// notice is what screening puts in place of the screened text.
	notice  string
	out     *tools.ToolInvocationOut
	request int

	reads  map[workerrecords.MessageRef]workerrecords.ReadSource
	blocks map[workerrecords.MessageRef]bool
}

type carriedReads struct{ whole, screened []workerrecords.MessageRef }

func newMessageReadWorld(t *testing.T, seed uint64) *messageReadWorld {
	t.Helper()
	anchors, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchors", err)
	anchor.SetDefaultRegistry(anchors)
	t.Cleanup(func() { anchor.SetDefaultRegistry(nil) })
	w := &messageReadWorld{t: t, rng: rand.New(rand.NewPCG(seed, 29)), reads: map[workerrecords.MessageRef]workerrecords.ReadSource{}, blocks: map[workerrecords.MessageRef]bool{}, children: map[string]string{}}
	w.Fixture = wireRecordsSQLiteFixture(t, &recordrelations.Readers{
		WorkerRounds: func(context.Context, recordrelations.Request) ([]recordrelations.WorkerRoundsRow, []recordrelations.Incomplete, error) {
			var rows []recordrelations.WorkerRoundsRow
			for _, m := range w.sent {
				rows = append(rows, recordrelations.WorkerRoundsRow{WorkerId: m.ref.WorkerID, Round: new(int64(1)), Seq: &m.ref.Seq, FromActor: new("worker"), Text: &m.body, ReadState: new(api.WorkerMessageReadStateUnread), CreatedAt: "2026-12-20T00:00:00Z"})
			}
			return rows, nil, nil
		},
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.MessagesRow{{MessageId: "m1", Ord: 1, Role: "assistant", CreatedAt: "2026-12-20T00:00:00Z", SourceSeq: 1, Body: "first line"}}, nil, nil
		},
	})
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{Name: "token", Secret: screenedMessageText, RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle, Source: secretmatch.SourceRememberedMatch, NonDisclosable: true}}
	})
	w.Runtime.Projector = captureprojection.New(matcher, nil)
	configure := w.Configure
	w.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		w.out = &tools.ToolInvocationOut{}
		tc.Effects.Out = w.out
		tc.Host.ModelContextWindow = 16000
		tc.Host.ChildWorkerSessions = w.children
	}

	w.records = workerrecords.New(w.Database)
	w.delivery = &workermessaging.Delivery{Records: w.records}
	w.Runtime.UnreadMessages = w.delivery.Unread
	w.coord = workerrecords.Actor{SessionID: w.Session, Role: workerrecords.RoleCoordinator, PrincipalID: w.Session}
	for _, name := range []string{"alpha", "beta"} {
		child := "child-" + name
		testdbseed.InsertChildSession(t, w.Database, child, w.Session)
		made, err := w.records.CreateWorker(t.Context(), w.coord, workerrecords.Op{ID: "create-" + name}, workerrecords.WorkerSpec{Name: name, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: child})
		testutil.FailErr(t, "create "+name, err)
		job := "job-" + name
		_, err = w.Database.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
			VALUES (?, ?, ?, ?, 'implementer', 'running', 'work', 'work', '2026-12-20T00:00:00Z')`, job, testdbseed.DefaultProjectID, w.Session, child)
		testutil.FailErr(t, "insert "+job, err)
		_, err = w.records.AdmitRound(t.Context(), w.coord, workerrecords.Op{ID: "admit-" + job}, made.WorkerID, workerrecords.RoundSpec{JobID: job, ExecutionTarget: "local"})
		testutil.FailErr(t, "admit "+job, err)
		w.workers = append(w.workers, workerrecords.Actor{SessionID: child, Role: workerrecords.RoleWorker, PrincipalID: child})
		w.ids = append(w.ids, made.WorkerID)
		w.children[made.WorkerID] = child
	}
	testutil.FailErr(t, "write screened text", os.WriteFile(filepath.Join(w.Dir, "screened.txt"), []byte(screenedMessageText), 0o600))
	out, _ := runRecordsCommand(t, w.Fixture, "cat screened.txt")
	if w.notice = out.Stdout; w.notice == "" || strings.Contains(w.notice, screenedMessageText) {
		t.Fatalf("screening printed %q", w.notice)
	}
	w.restart()
	return w
}

// restart replaces the engine, which drops whatever no answer had committed.
func (w *messageReadWorld) restart() {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		w.t.Fatal("caller unavailable")
	}
	templates := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: filepath.Join(filepath.Dir(file), "..", "..")})
	w.engine = &assembly.AssemblyEngine{}
	w.engine.SetDeps(assembly.AssemblyDeps{
		Prompts: templates, Injects: prompts.NewInjectRenderer(templates), TurnReader: turnreadertest.Fixture{}.TurnReader,
		Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		Deliveries: assembly.Deliveries{Messages: w.delivery},
	})
}

func (w *messageReadWorld) send() {
	w.t.Helper()
	i, n := w.rng.IntN(len(w.ids)), len(w.sent)
	m := &sentMessage{opening: fmt.Sprintf("first %d open\n", n), closing: fmt.Sprintf(" close %d.", n)}
	m.body = m.opening
	switch w.rng.IntN(6) {
	case 0, 1:
		m.body += "middle\nlast"
	case 2:
		m.body += strings.Repeat("wide ", 1200)
	case 3:
		m.body += strings.Repeat("a long line of a long message\n", 250)
	case 4:
		m.secret = true
		m.body += screenedMessageText
	case 5:
		m.opening = fmt.Sprintf("first %d open", n)
		m.body = m.opening
	}
	m.body += m.closing
	w.sendBody(i, m)
}
func (w *messageReadWorld) sendBody(i int, m *sentMessage) {
	n := len(w.sent)
	message, err := w.records.AppendMessage(w.t.Context(), w.workers[i], workerrecords.Op{ID: fmt.Sprintf("send-%d", n)}, w.ids[i], workerrecords.MessageSpec{Body: m.body})
	testutil.FailErr(w.t, "send", err)
	m.ref = workerrecords.MessageRef{WorkerID: w.ids[i], Seq: message.Seq}
	w.sent = append(w.sent, m)
}

// run executes one command and appends its result to the history, with what
// it carries judged from the delivered text alone.
func (w *messageReadWorld) run(script string, wholeRows bool, selected []*sentMessage) string {
	w.t.Helper()
	raw, err := w.Call(w.t, w.t.Context(), script)
	testutil.FailErr(w.t, script, err)
	var out command.ProgramOutcome
	testutil.FailErr(w.t, "decode "+script, json.Unmarshal([]byte(raw), &out))
	receipt := w.out.CommandProgram
	// grep exits 1 when no line matches.
	if out.Status > 1 || out.Refusal != nil || receipt == nil {
		w.t.Fatalf("%s: outcome=%+v receipt=%v", script, out, receipt)
	}
	callID := fmt.Sprintf("read-%d", len(w.history))
	result := &api.ToolResult{Tool: "command", ToolCallID: callID, Content: raw, CommandProgram: receipt,
		Invocation: &api.InvocationReceipt{ID: receipt.ParentReceiptID, Tool: "command", ToolCallID: callID, Invoked: new(true), Status: api.InvocationStatusCompleted}}
	w.history = append(w.history,
		api.Message{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: callID, Name: "command", Args: map[string]any{"command": script}}}},
		api.Message{Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Content: raw, ToolResult: result})

	var carried carriedReads
	var want, got []string
	reads := map[workerrecords.MessageRef]api.CommandMessageRead{}
	if receipt.MessageReads != nil {
		for _, read := range receipt.MessageReads.Messages {
			reads[workerrecords.MessageRef{WorkerID: read.WorkerID, Seq: read.Seq}] = read
			if read.State != toolcontract.MessageReadIncomplete {
				got = append(got, fmt.Sprintf("%s/%d %s", read.WorkerID, read.Seq, read.State))
			}
		}
	}
	readCommand := ""
	for _, m := range selected {
		if _, read := w.reads[m.ref]; read || !wholeRows {
			continue
		}
		shown := strings.Contains(out.Stdout, m.prefix()+m.body)
		switch {
		case m.secret && (strings.Contains(out.Stdout, m.opening+w.notice) || strings.Contains(out.Stdout, w.notice+m.closing)):
			carried.screened = append(carried.screened, m.ref)
			want = append(want, fmt.Sprintf("%s/%d %s", m.ref.WorkerID, m.ref.Seq, toolcontract.MessageReadBlocked))
		case shown:
			carried.whole = append(carried.whole, m.ref)
			want = append(want, fmt.Sprintf("%s/%d %s", m.ref.WorkerID, m.ref.Seq, toolcontract.MessageReadComplete))
		case strings.Contains(out.Stdout, m.prefix()):
			read := reads[m.ref]
			if read.State != toolcontract.MessageReadIncomplete {
				w.t.Fatalf("%s: message %v was cut and its fact is %+v", script, m.ref, read)
			}
			if (read.ReadCommand != "") != (len(m.row()) <= command.CommandOutputBudget(16000)) {
				w.t.Fatalf("%s: a row of %d bytes offers %q", script, len(m.row()), read.ReadCommand)
			}
			readCommand = read.ReadCommand
		}
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, slices.Compact(want)) {
		w.t.Fatalf("%s: receipt states %q, delivered text carries %q", script, got, want)
	}
	w.carries = append(w.carries, carried)
	return readCommand
}

func (w *messageReadWorld) query(shapes []readShape) {
	w.t.Helper()
	shape, stage := shapes[w.rng.IntN(len(shapes))], readStages[w.rng.IntN(len(readStages))]
	if w.rng.IntN(2) == 0 {
		shape = shapes[w.rng.IntN(4)]
	}
	selected, where := w.sent, func(string) string { return "1" }
	if len(w.sent) > 0 && w.rng.IntN(3) > 0 {
		m := w.sent[w.rng.IntN(len(w.sent))]
		selected = []*sentMessage{m}
		where = func(prefix string) string {
			return prefix + "worker_id = '" + m.ref.WorkerID + "' AND " + prefix + "seq = " + strconv.FormatInt(m.ref.Seq, 10)
		}
	}
	rel, _ := recordrelations.Lookup("worker_rounds")
	subject := readSubject{relation: "worker_rounds", content: rel.ReadColumns.Content[0], identity: rel.ReadColumns.Identity}
	pipe := strings.ReplaceAll(stage.pipe, "read.txt", fmt.Sprintf("read-%d.txt", len(w.history)))
	next := w.run(`sqlite3 -readonly "$db/records.db" "`+shape.sql(subject, where)+`"`+pipe, shape.category == "" && stage.rows, selected)
	if next != "" && w.rng.IntN(2) == 0 {
		w.run(next, true, w.sent)
	}
}

// cut shortens one earlier result the way a later request does.
func (w *messageReadWorld) cut() {
	if len(w.carries) == 0 {
		return
	}
	i := w.rng.IntN(len(w.carries))
	if w.rng.IntN(2) == 0 {
		i = len(w.carries) - 1
	}
	message := &w.history[2*i+1]
	if w.rng.IntN(2) == 0 {
		message.Content = "This result was removed to make room."
	} else {
		var fields map[string]any
		if json.Unmarshal([]byte(message.Content), &fields) != nil {
			return
		}
		stdout, _ := fields["stdout"].(string)
		if stdout == "" {
			return
		}
		fields["stdout"] = stdout[:len(stdout)-1]
		shorter, err := json.Marshal(fields)
		testutil.FailErr(w.t, "shorten result", err)
		message.Content = string(shorter)
		w.shortened = append(w.shortened, w.carries[i].whole...)
	}
	w.carries[i] = carriedReads{}
}

func messageReadWrites() (n int64) {
	for _, written := range workcount.Snapshot()["worker_message_reads"] {
		n += written
	}
	return n
}

// ask assembles one request and, when it is answered, commits it and updates
// the model from the text the request held.
func (w *messageReadWorld) ask(answered bool) {
	w.t.Helper()
	w.request++
	sess := &api.Session{ID: w.Session, ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild, AgentType: "coordinator", WorkspacePath: w.Dir}
	w.engine.BeginPromptTurn(w.Session)
	built, err := w.engine.BuildCompletionMessages(w.t.Context(), sess, append([]api.Message{{Role: api.MessageRoleUser, Content: "continue"}}, w.history...), nil)
	testutil.FailErr(w.t, "assemble request", err)
	w.agree("after assembly")
	if !answered {
		return
	}
	before := messageReadWrites()
	testutil.FailErr(w.t, "commit answer", w.engine.CommitTurnContext(w.t.Context(), w.Session, fmt.Sprintf("answer-%d", w.request), built))
	read, was := messageReadWrites()-before, len(w.reads)
	for _, m := range w.sent {
		if _, done := w.reads[m.ref]; done || w.blocks[m.ref] {
			continue
		}
		for _, message := range built {
			if message.Origin == api.MessageOriginHost && strings.Contains(message.Content, m.body) {
				w.reads[m.ref] = workerrecords.ReadSourcePresented
			}
		}
	}
	for _, carried := range w.carries {
		for _, ref := range carried.whole {
			if _, done := w.reads[ref]; !done {
				w.reads[ref] = workerrecords.ReadSourceQuery
			}
		}
	}
	for _, carried := range w.carries {
		for _, ref := range carried.screened {
			if _, done := w.reads[ref]; !done {
				w.blocks[ref] = true
			}
		}
	}
	for _, ref := range w.shortened {
		if _, done := w.reads[ref]; !done && !w.blocks[ref] {
			w.withheld++
		}
	}
	w.shortened = nil
	if read != int64(len(w.reads)-was) {
		w.t.Fatalf("request %d wrote %d read rows, want %d", w.request, read, len(w.reads)-was)
	}
	w.agree("after the answer")
}

// agree compares the store with the model, message by message.
func (w *messageReadWorld) agree(when string) {
	w.t.Helper()
	reads, blocks := map[workerrecords.MessageRef]workerrecords.ReadSource{}, map[workerrecords.MessageRef]bool{}
	for _, id := range w.ids {
		stored, err := w.records.Messages.Reads(w.t.Context(), w.coord, id, w.Session)
		testutil.FailErr(w.t, "stored reads", err)
		for seq, read := range stored {
			reads[workerrecords.MessageRef{WorkerID: id, Seq: seq}] = read.Source
		}
		screened, err := w.records.Messages.Blocks(w.t.Context(), w.coord, id, w.Session)
		testutil.FailErr(w.t, "stored blocks", err)
		for seq := range screened {
			blocks[workerrecords.MessageRef{WorkerID: id, Seq: seq}] = true
		}
	}
	if !maps.Equal(reads, w.reads) || !maps.Equal(blocks, w.blocks) {
		w.t.Fatalf("%s, request %d:\nstored reads %v blocks %v\n  want reads %v blocks %v", when, w.request, reads, blocks, w.reads, w.blocks)
	}
}

func TestScreeningOnlyBlocksMessagesWhoseContentWasScreened(t *testing.T) {
	for _, order := range []string{"ASC", "DESC"} {
		w := newMessageReadWorld(t, 0)
		for i, body := range []string{"ordinary", screenedMessageText, "also ordinary"} {
			m := &sentMessage{opening: fmt.Sprintf("before %d ", i), closing: fmt.Sprintf(" after %d", i), secret: i == 1}
			if i == 2 && order == "ASC" || i == 0 && order == "DESC" {
				body += "\nlast"
			}
			m.body = m.opening + body + m.closing
			w.sendBody(0, m)
		}
		query := `sqlite3 -readonly "$db/records.db" "SELECT worker_id,seq,text,'sk-live-worker-' || 'message-value-1234567890' FROM worker_rounds ORDER BY seq ` + order + `"`
		if retry := w.run(query+" | head -n 3", true, w.sent); retry == "" || len(w.carries[0].whole) != 1 || len(w.carries[0].screened) != 1 {
			t.Fatalf("mixed cut delivery %+v retry %q", w.carries, retry)
		}
		w.ask(false)
		w.run(query, true, w.sent)
		if len(w.carries[1].whole) != 2 || len(w.carries[1].screened) != 1 {
			t.Fatalf("mixed delivery %+v", w.carries)
		}
		w.ask(true)
	}
}

// A message is read by query exactly when its whole body reached the
// coordinator in an answered request, over generated statement forms,
// pipelines, cuts, screened text, failed requests, engine stops and results
// that later requests shorten or drop.
func TestAMessageIsReadOnlyWhenItsWholeBodyReachedAnAnsweredRequest(t *testing.T) {
	shapes := readShapes()
	queried, blocked, withheld := 0, 0, 0
	for seed := range uint64(6) {
		w := newMessageReadWorld(t, seed)
		// More than one request presents, so a query can be the only carrier.
		for range 24 {
			w.send()
		}
		for range 45 {
			switch w.rng.IntN(13) {
			case 0, 1, 2, 3:
				w.send()
			case 4, 5, 6, 7:
				w.query(shapes)
			case 8, 9:
				w.cut()
			case 10:
				w.ask(false)
			case 11:
				w.ask(false)
				w.restart()
			default:
				w.ask(true)
			}
			w.agree("after a step")
		}
		w.ask(true)
		for _, source := range w.reads {
			if source == workerrecords.ReadSourceQuery {
				queried++
			}
		}
		blocked += len(w.blocks)
		withheld += w.withheld
	}
	if queried == 0 || blocked == 0 || withheld == 0 {
		t.Fatalf("the sequences read %d messages by query, blocked %d and withheld %d with a shortened result", queried, blocked, withheld)
	}
}

// Every statement form is what the recognizer says it is, for a relation it
// reports on, and the forms cover each of its categories.
func TestReadShapesCoverTheStatementRecognizersCategories(t *testing.T) {
	w := newMessageReadWorld(t, 0)
	seen := map[string]bool{}
	for _, shape := range readShapes() {
		sql := shape.sql(readSubject{relation: "messages", content: "body", identity: []string{"message_id"}}, func(string) string { return "1" })
		_, delivered := runRecordsCommand(t, w.Fixture, `sqlite3 -readonly "$db/records.db" "`+sql+`"`)
		var reasons []string
		for _, read := range w.out.RecordDeliveries.Uncredited {
			reasons = append(reasons, read.Reason)
		}
		if shape.category == "" && (len(delivered) == 0 || len(reasons) != 0) || shape.category != "" && (len(delivered) != 0 || !slices.Equal(reasons, []string{shape.category})) {
			t.Errorf("%s: recognizer says %q with %d deliveries, want %q", shape.name, reasons, len(delivered), shape.category)
		}
		seen[shape.category] = true
	}
	for _, category := range []string{"", shell.UncreditedAggregated, shell.UncreditedTransformed, shell.UncreditedNotIdentified} {
		if !seen[category] {
			t.Errorf("no statement form for category %q", category)
		}
	}
}
