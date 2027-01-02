package portablepython

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

const maxWorkspaceConnections = 16

type workspaceConnection struct {
	root     string
	reader   *shell.Reader
	cursor   *workspaceCursor
	cursorID string
	// partial is the last cursor counted as incomplete.
	partial *shell.Cursor
	many    *shell.ManyStmt
	// unstaged is why a writable database opened for reading only.
	unstaged error
	// directCommits is true only for connections whose commits are not decided
	// by later settlement (session records).
	directCommits bool
}

// refusal gives a refused write its real cause: a database that had no room
// for this program's changes is at a limit, not read-only.
func (c *workspaceConnection) refusal(err error) error {
	if c.unstaged != nil && shell.Kind(err) == shell.ReadOnly {
		return c.unstaged
	}
	return err
}

// refused undoes the transaction a statement opened when it was refused before
// it ran. sqlite3 begins only once a statement compiles, so nothing may leave
// that transaction, or the locks that come with it, behind.
func (c *workspaceConnection) refused(wasOpen bool, err error) error {
	if !wasOpen && c.reader.InTransaction() && shell.Kind(err) != shell.Execution {
		if undo := c.reader.Rollback(); undo != nil {
			err = errors.Join(err, undo)
		}
	}
	return c.refusal(err)
}

type workspaceSession struct {
	access      Databases
	cancel      context.CancelFunc
	failed      bool
	ctx         context.Context
	latch       *pythonruntime.StopLatch
	observer    pythonruntime.OperationObserver
	connections map[string]*workspaceConnection
	copyState   *shell.CopyState
	usage       WorkspaceUsage
	// stages holds at most one staged image per root for the invocation.
	stages map[string]shell.Staging
	// used names every root this program opened. Its reads and writes rest on
	// all of them, so each must stay authorized until settlement.
	used            map[string]bool
	discardedWrites int
	unlisted        []shell.UnlistedValue
	refusals        databaseRefusalCollector
	confirmed       int
	// records is the call that every connection writes records through.
	records *shell.RecordRequests
}

// databaseRefusalCollector deduplicates database refusals by rendered text as
// they occur during a run, preserving first-seen order and occurrence counts
// while bounding retained text to the run's inline output budget.
type databaseRefusalCollector struct {
	budget        int
	bytes         int
	entries       []DatabaseRefusal
	byText        map[string]int
	omitted       int
	omittedHashes map[[16]byte]struct{}
	uncertain     int
}

func (c *databaseRefusalCollector) record(ref DatabaseRefusal) {
	if ref.Text == "" {
		return
	}
	if ref.Uncertain {
		c.uncertain++
	}
	if idx, ok := c.byText[ref.Text]; ok {
		c.entries[idx].Count++
		return
	}
	limit := c.budget
	if limit <= 0 {
		limit = DefaultInlineBudgetBytes
	}
	if len(c.entries) > 0 && c.bytes+len(ref.Text) > limit {
		sum := sha256.Sum256([]byte(ref.Text))
		var key [16]byte
		copy(key[:], sum[:16])
		if _, seen := c.omittedHashes[key]; !seen {
			if c.omittedHashes == nil {
				c.omittedHashes = make(map[[16]byte]struct{})
			}
			c.omittedHashes[key] = struct{}{}
			c.omitted++
		}
		return
	}
	if c.byText == nil {
		c.byText = make(map[string]int)
	}
	c.byText[ref.Text] = len(c.entries)
	c.entries = append(c.entries, DatabaseRefusal{
		Code:      ref.Code,
		Text:      ref.Text,
		Count:     1,
		Uncertain: ref.Uncertain,
	})
	c.bytes += len(ref.Text)
}

func (c *databaseRefusalCollector) snapshot() (entries []DatabaseRefusal, omitted, uncertain int) {
	return slices.Clone(c.entries), c.omitted, c.uncertain
}

// newWorkspaceSession answers a run's requests from d. A view it cannot serve
// is refused request by request, as one with a Fault is.
func newWorkspaceSession(ctx context.Context, d Databases, latch *pythonruntime.StopLatch, observer pythonruntime.OperationObserver) *workspaceSession {
	if d.Fault == nil && !d.frozen() {
		d.Fault = errWorkspace
	}
	if d.Fault != nil {
		d.Validate = func(ctx context.Context, _ ...string) error { return ctx.Err() }
		d.Order, d.Roots = nil, nil
	}
	d.Roots = maps.Clone(d.Roots)
	d.Order = slices.Clone(d.Order)
	ctx, cancel := context.WithCancel(ctx)
	latch.RegisterSealer(cancel)
	d.Writable = maps.Clone(d.Writable)
	cs := d.CopyState
	if cs == nil {
		cs = shell.NewCopyState()
	}
	return &workspaceSession{records: d.RecordRequests.Begin(d.ToolCallID), access: d, cancel: cancel, ctx: ctx, latch: latch, observer: observer, connections: map[string]*workspaceConnection{}, copyState: cs, stages: map[string]shell.Staging{}, used: map[string]bool{}, refusals: databaseRefusalCollector{budget: d.RefusalBudgetBytes}}
}

// frozen reports whether d is a complete view of uniquely named databases.
func (d Databases) frozen() bool {
	if !workspace.NamespaceName(d.Namespace) || d.Budget == nil || d.Validate == nil || d.Broker == nil || len(d.Order) == 0 || len(d.Order) != len(d.Roots) || len(d.Order) > 512 {
		return false
	}
	for i, v := range d.Order {
		if !strings.HasSuffix(v, ".db") || strings.ContainsAny(v, "/\\\x00") || len(v) > 256 || d.Roots[v] == "" {
			return false
		}
		// Names resolve without regard to case, so each must stay distinct that way.
		for _, earlier := range d.Order[:i] {
			if workspace.Name(earlier).Matches(v) {
				return false
			}
		}
	}
	return true
}

// settle records what a check of a database says about the run. A revoked
// database ends it, because its files may rest on what it read. A database
// that could not be checked was not revoked, so only its own requests fail.
func (s *workspaceSession) settle(err error) {
	if kind := shell.Kind(err); err != nil && kind != shell.Unreadable && kind != shell.Busy {
		s.failed = true
	}
}
func (s *workspaceSession) alive() bool {
	return s.ctx.Err() == nil && !s.latch.Stopped()
}
func (s *workspaceSession) valid() bool {
	return s.alive() && s.validate(s.ctx) == nil
}

func (s *workspaceSession) validate(ctx context.Context) error {
	return s.access.Validate(ctx, slices.Sorted(maps.Keys(s.used))...)
}
func workspaceID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *workspaceSession) closeConnection(id string) error {
	conn := s.connections[id]
	if conn == nil {
		return nil
	}
	delete(s.connections, id)
	s.discardedWrites += conn.reader.UncommittedWrites()
	if conn.directCommits {
		s.confirmed += conn.reader.Result().Confirmed()
	}
	err := conn.reader.Close()
	s.unlisted = append(s.unlisted, conn.reader.UnlistedValues()...)
	s.settle(err)
	conn.clearCursor()
	if conn.many != nil {
		conn.many.Close()
		conn.many = nil
	}
	return err
}

func (s *workspaceSession) closeConnections() error {
	var errs []error
	for id := range s.connections {
		errs = append(errs, s.closeConnection(id))
	}
	return errors.Join(errs...)
}

func (s *workspaceSession) exchange(b []byte) ([]byte, *shell.Cursor, bool) {
	s.usage.Requests++
	s.observer.RecordOutcome(s.ctx, "workspace", pythonruntime.OperationOutcome{HostWorkCharged: 1 + uint64(len(b)/1024)})
	if !s.alive() {
		s.failed = true
		return nil, nil, false
	}
	req, err := parseWorkspaceFrame(b)
	var reply workspaceReply
	var guard *shell.Cursor
	revoked := false
	switch {
	case s.usage.Requests > 32768:
		err = errWorkspaceLimit
	default:
		if validateErr := s.validate(s.ctx); validateErr != nil {
			// Root or authority revocation ends any open cursor immediately so no
			// buffered rows can drain, while returning the typed host refusal code.
			revoked = true
			err = s.revoke(validateErr)
		} else if s.access.Fault != nil {
			err = s.access.Fault
		} else if err == nil {
			reply, guard, err = s.handle(req)
			if err == nil && guard != nil {
				if err = guard.Guard(func() error { return nil }); err != nil {
					s.settle(err)
					_ = s.closeConnections()
				}
			}
			if err == nil {
				s.noteIncomplete(&reply, s.connections[req.Connection], guard)
				if validateErr := s.validate(s.ctx); validateErr != nil {
					revoked = true
					err = s.revoke(validateErr)
				}
			}
		} else {
			err = errWorkspace
		}
	}
	isError := false
	if err != nil {
		isError = true
		s.usage.Refused++
		var code, reason string
		conn := s.connections[req.Connection]
		if errors.Is(err, shell.ErrPartial) {
			s.usage.Partial++
			code, reason = "", "partial"
		} else if s.access.RefusalDetail != nil {
			var result shell.Result
			rootName := s.access.name(req.Root)
			if conn != nil {
				result = conn.reader.Result()
				rootName = conn.root
			}
			result.Status = 1
			ref := s.access.RefusalDetail(s.ctx, rootName, result, err)
			code, reason = ref.Code, ref.Text
			if ref.Reject != nil {
				s.refusals.record(ref)
			}
		} else if s.access.Refusal != nil {
			code, reason = s.access.Refusal(err)
		} else {
			reason = string(shell.Kind(err))
		}
		if s.access.RefusalDetail == nil {
			var limit *hardening.Limit
			if shell.Kind(err) == shell.BudgetExceeded && errors.As(err, &limit) && limit.Bound == "" {
				reason = pythoncatalog.DatabaseLimit(int64(limit.Time/time.Second), limit.Instructions)
			}
		}
		reply = workspaceReply{Error: reason, Code: code, ErrorClass: errorClass(err)}
		if conn != nil {
			inTx := conn.reader.InTransaction()
			reply.InTransaction = &inTx
		}
		guard = nil
	}
	data, fits := reply.encode(s.replyLimit())
	if !fits {
		if !isError {
			s.usage.Refused++
		}
		refusal, _ := workspaceReply{Error: s.replyLimitText(), ErrorClass: "limit"}.encode(workspaceResponse)
		_ = s.closeConnections()
		return refusal, nil, true
	}
	s.observer.RecordOutcome(s.ctx, "workspace", pythonruntime.OperationOutcome{
		Succeeded: reply.Error == "", BytesTransferred: int64(len(data)), HostWorkCharged: 1 + uint64(len(data)/1024+reply.page.count), //nolint:gosec // Counts are not negative.
	})
	if !s.alive() {
		s.failed = true
		return nil, nil, false
	}
	if !revoked && !isError && !s.valid() {
		s.failed = true
		_ = s.closeConnections()
		return nil, nil, false
	}
	s.usage.Bytes += len(data)
	s.usage.Rows += reply.page.count
	return data, guard, isError
}

// revoke ends the session's connections because of cause.
func (s *workspaceSession) revoke(cause error) error {
	s.failed = true
	_ = s.closeConnections()
	return cause
}

// limitReply answers when no ordinary reply can be sent.
const limitReply = `{"error":"limit","error_class":"limit"}`

// errorClass names the guest exception class of a refused request, or none
// for the general one.
func errorClass(err error) string {
	switch kind := shell.Kind(err); {
	case errors.Is(err, shell.ErrPartial):
		return "partial"
	case shell.IsConstraint(err):
		return "integrity"
	case kind == shell.ReadOnly || kind == shell.RecordsReadOnly:
		return "read_only"
	case kind == shell.BudgetExceeded:
		return "limit"
	case kind == shell.Unsupported:
		return "unsupported"
	}
	return ""
}

// noteIncomplete tells the program that its cursor read an incomplete record
// source, and counts each such cursor once whether or not the program looks.
func (s *workspaceSession) noteIncomplete(reply *workspaceReply, conn *workspaceConnection, c *shell.Cursor) {
	if conn == nil || c == nil || !c.Incomplete() {
		return
	}
	reply.Incomplete = true
	reply.IncompleteReasons = recordrelations.DistinctReasons(c.Coverage())
	if conn.partial != c {
		conn.partial = c
		s.usage.Partial++
	}
}

// refuseOversized answers a request too large to read.
func (s *workspaceSession) refuseOversized() []byte {
	s.usage.Requests++
	s.usage.Refused++
	s.observer.RecordOutcome(s.ctx, "workspace", pythonruntime.OperationOutcome{HostWorkCharged: 1 + uint64(workspaceRequest/1024)})
	return []byte(limitReply)
}

func (s *workspaceSession) handle(q workspaceRequestFrame) (workspaceReply, *shell.Cursor, error) {
	var out workspaceReply
	switch q.Action {
	case "list":
		// The namespace lists the authorized names, as the command's ls does.
		isDir, _, inNS := s.access.ResolveNamespacePath(q.Root)
		if !inNS || !isDir {
			return out, nil, errWorkspace
		}
		out.Names = slices.Clone(s.access.Order)
		return out, nil, nil
	case "stat":
		// Resolve namespace and entry names with the single exact namespace
		// boundary resolver, matching sqlite3 and command stat.
		isDir, entry, inNS := s.access.ResolveNamespacePath(q.Root)
		if !inNS {
			return out, nil, nil
		}
		if isDir {
			out.Kind = "dir"
			return out, nil, nil
		}
		if entry != "" {
			out.Kind = "file"
			return out, nil, nil
		}
		return out, nil, nil
	case "protected":
		_, _, inNS := s.access.ResolveNamespacePath(q.Root)
		if !inNS || !slices.Contains(protectedOperations, q.Operation) {
			return out, nil, errWorkspace
		}
		s.latch.Trigger(pythonruntime.TerminalStop{Code: policycode.PythonDatabaseProtected, Reason: q.Operation})
		return out, nil, errWorkspace
	}
	if q.Action == "connect" {
		out, err := s.connect(q)
		return out, nil, err
	}
	conn := s.connections[q.Connection]
	if conn == nil {
		return out, nil, errWorkspace
	}
	if q.Action == "execute" || q.Action == "executemany" || q.Action == "many_open" || q.Action == "rollback" || q.Action == "commit" || q.Action == "begin" {
		s.usage.Statements++
		if s.usage.Statements > shell.MaxStatements {
			return out, nil, errWorkspaceLimit
		}
		if conn.cursor != nil || conn.many != nil {
			return out, nil, errWorkspace
		}
	}
	switch q.Action {
	case "many_open", "many_step", "many_close":
		return s.handleMany(conn, q)
	case "begin":
		err := conn.reader.Begin(q.Isolation)
		inTx := conn.reader.InTransaction()
		out.InTransaction = &inTx
		return out, nil, err
	case "rollback":
		err := conn.reader.Rollback()
		inTx := conn.reader.InTransaction()
		out.InTransaction = &inTx
		return out, nil, err
	case "commit":
		err := conn.reader.Commit()
		inTx := conn.reader.InTransaction()
		out.InTransaction = &inTx
		return out, nil, err
	case "close":
		return out, nil, s.closeConnection(q.Connection)
	case "executemany":
		paramSets, err := q.rowParameters()
		if err != nil {
			return out, nil, err
		}
		wasOpen := conn.reader.InTransaction()
		if q.Begin {
			if err := conn.reader.BeginImplicitMode(q.SQL, q.Isolation); err != nil {
				return out, nil, conn.refusal(err)
			}
		}
		n, err := conn.reader.ExecuteMany(q.SQL, paramSets)
		if err != nil {
			return out, nil, conn.refused(wasOpen, err)
		}
		inTx := conn.reader.InTransaction()
		out.RowCount = &n
		out.InTransaction = &inTx
		return out, nil, nil
	case "execute":
		p, err := q.parameters()
		if err != nil {
			return out, nil, err
		}
		wasOpen := conn.reader.InTransaction()
		if q.Begin {
			if err := conn.reader.BeginImplicitMode(q.SQL, q.Isolation); err != nil {
				return out, nil, conn.refusal(err)
			}
		}
		c, err := conn.reader.Execute(q.SQL, p)
		if err != nil {
			return out, nil, conn.refused(wasOpen, err)
		}
		rc, lrid := c.RowCount, c.LastRowID
		out.RowCount = &rc
		out.LastRowID = &lrid
		out.Columns = c.Columns
		if !c.HasRows {
			closeErr := c.Close()
			inTx := conn.reader.InTransaction()
			out.InTransaction = &inTx
			return out, c, closeErr
		}
		conn.cursorID = workspaceID()
		conn.cursor = &workspaceCursor{Cursor: c}
		out.Cursor = conn.cursorID
		inTx := conn.reader.InTransaction()
		out.InTransaction = &inTx
		return out, c, nil
	}
	return s.handleCursor(conn, q)
}

// connect opens a connection to one file of the namespace.
func (s *workspaceSession) connect(q workspaceRequestFrame) (workspaceReply, error) {
	var out workspaceReply
	if len(s.connections) >= maxWorkspaceConnections {
		return out, errWorkspaceLimit
	}
	rootName := s.access.name(q.Root)
	in := shell.Invocation{
		Args:        []string{q.Root},
		Broker:      guestBroker{Broker: s.access.Broker, access: s.access, stages: s.stages, used: s.used},
		Budget:      s.access.Budget,
		CopyState:   s.copyState,
		OperationID: s.access.OperationID,
	}
	open := shell.OpenReader
	var unstaged error
	directCommits := false
	if s.access.Writable[rootName] {
		b, err := s.staged(q.Root)
		switch {
		case err == nil:
			in.Broker, open = b, shell.OpenStaged
		case shell.Kind(err) == shell.BudgetExceeded:
			unstaged = err
		default:
			return out, err
		}
	} else {
		// A staged change is saved only if the whole run succeeds, so it
		// never shares a transaction with a record change.
		in.Records = s.records
		if s.access.writesRecords(rootName) {
			directCommits = true
			open = func(ctx context.Context, in shell.Invocation) (*shell.Reader, error) {
				return shell.OpenSession(ctx, in, false)
			}
		}
	}
	r, err := open(s.ctx, in)
	if err != nil {
		return out, err
	}
	id := workspaceID()
	s.connections[id] = &workspaceConnection{root: rootName, reader: r, unstaged: unstaged, directCommits: directCommits}
	out.Connection = id
	inTx := r.InTransaction()
	out.InTransaction = &inTx
	return out, nil
}

// handleCursor answers a request about the open cursor of a connection.
func (s *workspaceSession) handleCursor(conn *workspaceConnection, q workspaceRequestFrame) (workspaceReply, *shell.Cursor, error) {
	var out workspaceReply
	c := conn.cursor
	if c == nil || conn.cursorID != q.Cursor {
		return out, nil, errWorkspace
	}
	switch q.Action {
	case "close_cursor":
		conn.clearCursor()
		closeErr := c.Close()
		inTx := conn.reader.InTransaction()
		out.InTransaction = &inTx
		return out, c.Cursor, closeErr
	case "fetch":
		if q.Count < 1 || q.Count > pythonruntime.WorkspaceFetchLimit {
			return out, nil, errWorkspace
		}
		reply, err := s.fetch(conn, q.Count)
		if err != nil {
			conn.clearCursor()
			_ = c.Close()
		}
		return reply, c.Cursor, err
	}
	return out, nil, errWorkspace
}

// replyLimitText names the limit that replyLimit applies now.
func (s *workspaceSession) replyLimitText() string {
	if s.replyLimit() < workspaceResponse {
		return pythoncatalog.DatabaseReplyLimit(workspaceTotal, true)
	}
	return pythoncatalog.DatabaseReplyLimit(workspaceResponse, false)
}

func (s *workspaceSession) handleMany(conn *workspaceConnection, q workspaceRequestFrame) (workspaceReply, *shell.Cursor, error) {
	var out workspaceReply
	switch q.Action {
	case "many_open":
		m, err := conn.reader.OpenMany(q.SQL)
		if err != nil {
			return out, nil, conn.refusal(err)
		}
		if q.Begin {
			if err := conn.reader.BeginImplicitMode(q.SQL, q.Isolation); err != nil {
				m.Close()
				return out, nil, err
			}
		}
		conn.many = m
		inTx := conn.reader.InTransaction()
		out.InTransaction = &inTx
		return out, nil, nil
	case "many_step":
		if conn.many == nil || conn.cursor != nil {
			return out, nil, errWorkspace
		}
		p, err := q.parameters()
		if err != nil {
			return out, nil, err
		}
		n, err := conn.many.Step(p)
		if err != nil {
			return out, nil, conn.refusal(err)
		}
		inTx := conn.reader.InTransaction()
		out.RowCount = &n
		out.InTransaction = &inTx
		return out, nil, nil
	case "many_close":
		if conn.many == nil {
			return out, nil, errWorkspace
		}
		conn.many.Close()
		conn.many = nil
		inTx := conn.reader.InTransaction()
		out.InTransaction = &inTx
		return out, nil, nil
	}
	return out, nil, errWorkspace
}

// staged returns the invocation's staged image of a writable root, created
// at the first connect so TEMP and transactions stay on one connection.
func (s *workspaceSession) staged(public string) (guestBroker, error) {
	b := guestBroker{Broker: s.access.Broker, access: s.access, stages: s.stages, used: s.used, operand: s.access.operand(public)}
	if b.operand == "" {
		return b, errWorkspace
	}
	if st := s.stages[b.operand]; st != nil {
		b.stage = st
		return b, nil
	}
	stager, ok := s.access.Broker.(shell.Stager)
	if !ok {
		return b, errWorkspace
	}
	st, err := stager.Stage(s.ctx, b.operand)
	if err != nil {
		return b, err
	}
	s.stages[b.operand] = st
	b.stage = st
	return b, nil
}

// WorkspaceAvailable reports importer support. The caller separately verifies
// that the visible roots are eligible and no project import takes precedence.
func (s *Service) WorkspaceAvailable() bool {
	if s == nil || s.runtimeManifest == nil {
		return false
	}
	r, ok := s.runtime.(*pythonruntime.NativeEngineRuntime)
	return ok && r.WorkspaceAvailable()
}

// Mirror the verified bootstrap's project path. Never import project code to
// decide eligibility. A denied lookup suppresses the extension only.
func workspaceImportFree(ctx context.Context, inv pythonruntime.Invocation) bool {
	if inv.Workspace == nil || inv.Mode == pythonruntime.ModeCLI {
		return false
	}
	dir := path.Clean(inv.CWD)
	if inv.Mode == pythonruntime.ModeScript {
		script := inv.Script
		if !path.IsAbs(script) {
			script = path.Join(dir, script)
		}
		dir = path.Dir(script)
	}
	// The view answers only for attached folders, so a directory outside them
	// fails every lookup below with something other than ENOENT.
	if !path.IsAbs(dir) {
		return false
	}
	for _, name := range pythonruntime.WorkspaceImportCandidates() {
		if _, errno := inv.Workspace.Lstat(ctx, path.Join(dir, name)); errno != pythonruntime.ErrnoENOENT {
			return false
		}
	}
	return ctx.Err() == nil
}
