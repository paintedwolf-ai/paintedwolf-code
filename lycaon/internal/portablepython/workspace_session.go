package portablepython

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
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
)

type workspaceSession struct {
	access                 Databases
	cancel                 context.CancelFunc
	failed                 bool
	ctx                    context.Context
	latch                  *pythonruntime.StopLatch
	observer               pythonruntime.OperationObserver
	reader                 *shell.Reader
	copyState              *shell.CopyState
	connectionID, cursorID string
	cursor                 *shell.Cursor
	usage                  WorkspaceUsage
	partialCursor          *shell.Cursor
}

// newWorkspaceSession answers a run's requests from d. A view it cannot serve
// is refused request by request, as one with a Fault is.
func newWorkspaceSession(ctx context.Context, d Databases, latch *pythonruntime.StopLatch, observer pythonruntime.OperationObserver) *workspaceSession {
	if d.Fault == nil && !d.frozen() {
		d.Fault = errWorkspace
	}
	if d.Fault != nil {
		d.Validate = context.Context.Err
		d.Order, d.Roots = nil, nil
	}
	d.Roots = maps.Clone(d.Roots)
	d.Order = slices.Clone(d.Order)
	ctx, cancel := context.WithCancel(ctx)
	latch.RegisterSealer(cancel)
	cs := d.CopyState
	if cs == nil {
		cs = shell.NewCopyState()
	}
	return &workspaceSession{access: d, cancel: cancel, ctx: ctx, latch: latch, observer: observer, copyState: cs}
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
	return s.alive() && s.access.Validate(s.ctx) == nil
}
func workspaceID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *workspaceSession) closeReader() error {
	if s.reader == nil {
		return nil
	}
	err := s.reader.Close()
	s.settle(err)
	s.reader = nil
	s.cursor = nil
	s.cursorID = ""
	s.connectionID = ""
	return err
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
		err = errWorkspace
	default:
		if validateErr := s.access.Validate(s.ctx); validateErr != nil {
			// Root or authority revocation ends any open cursor immediately so no
			// buffered rows can drain, while returning the typed host refusal code.
			s.failed = true
			revoked = true
			_ = s.closeReader()
			err = validateErr
		} else if s.access.Fault != nil {
			err = s.access.Fault
		} else if err == nil {
			reply, guard, err = s.handle(req)
			if err == nil && guard != nil {
				if err = guard.Guard(func() error { return nil }); err != nil {
					s.settle(err)
					_ = s.closeReader()
				}
			}
			if err == nil {
				s.noteIncomplete(&reply, guard)
			}
			if err == nil {
				if validateErr := s.access.Validate(s.ctx); validateErr != nil {
					s.failed = true
					revoked = true
					_ = s.closeReader()
					reply = workspaceReply{}
					guard = nil
					err = validateErr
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
		code, reason := s.access.Refusal(err)
		if errors.Is(err, shell.ErrPartial) {
			s.usage.Partial++
			code, reason = "", "partial"
		}
		var limit *hardening.Limit
		if shell.Kind(err) == shell.BudgetExceeded && errors.As(err, &limit) {
			reason = pythoncatalog.DatabaseLimit(int64(limit.Time/time.Second), limit.Instructions)
		}
		reply = workspaceReply{Error: reason, Code: code}
		guard = nil
	}
	data, err := json.Marshal(reply)
	if err != nil || len(data) > workspaceResponse || len(data) > workspaceTotal-s.usage.Bytes {
		s.usage.Refused++
		_ = s.closeReader()
		return []byte(`{"error":"limit"}`), nil, true
	}
	s.observer.RecordOutcome(s.ctx, "workspace", pythonruntime.OperationOutcome{
		Succeeded: reply.Error == "", BytesTransferred: int64(len(data)), HostWorkCharged: 1 + uint64(len(data)/1024+len(reply.Rows)),
	})
	if !s.alive() {
		s.failed = true
		return nil, nil, false
	}
	if !revoked && !isError && !s.valid() {
		s.failed = true
		_ = s.closeReader()
		return nil, nil, false
	}
	s.usage.Bytes += len(data)
	return data, guard, isError
}

// noteIncomplete tells the program that its cursor read an incomplete record
// source, and counts each such cursor once whether or not the program looks.
func (s *workspaceSession) noteIncomplete(reply *workspaceReply, c *shell.Cursor) {
	if c == nil || !c.Incomplete() {
		return
	}
	reply.Incomplete = true
	if s.partialCursor != c {
		s.partialCursor = c
		s.usage.Partial++
	}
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
		if s.reader != nil {
			return out, nil, errWorkspace
		}
		r, err := shell.OpenReader(s.ctx, shell.Invocation{Args: []string{q.Root}, Broker: guestBroker{s.access.Broker, s.access}, Budget: s.access.Budget, CopyState: s.copyState})
		if err != nil {
			return out, nil, err
		}
		s.reader = r
		s.connectionID = workspaceID()
		out.Connection = s.connectionID
		return out, nil, nil
	}
	if s.reader == nil || s.connectionID != q.Connection {
		return out, nil, errWorkspace
	}
	if q.Action == "execute" || q.Action == "rollback" {
		s.usage.Statements++
		if s.cursor != nil || s.usage.Statements > shell.MaxStatements {
			return out, nil, errWorkspace
		}
	}
	switch q.Action {
	case "rollback":
		return out, nil, s.reader.Rollback()
	case "close":
		return out, nil, s.closeReader()
	case "execute":
		p, err := q.parameters()
		if err != nil {
			return out, nil, err
		}
		c, err := s.reader.Execute(q.SQL, p)
		if err != nil {
			return out, nil, err
		}
		if len(c.Columns) == 0 {
			closeErr := c.Close()
			return out, c, closeErr
		}
		s.cursorID = workspaceID()
		s.cursor = c
		out.Cursor = s.cursorID
		out.Columns = c.Columns
		return out, c, nil
	}
	c := s.cursor
	if c == nil || s.cursorID != q.Cursor {
		return out, nil, errWorkspace
	}
	switch q.Action {
	case "close_cursor":
		s.cursor = nil
		closeErr := c.Close()
		return out, c, closeErr
	case "fetch":
		if q.Count < 1 || q.Count > 32 {
			return out, nil, errWorkspace
		}
		size := 0
		for len(out.Rows) < q.Count && size < workspaceResponse/8 {
			row, err := c.Next()
			if err != nil || row == nil {
				s.cursor = nil
				out.Done = true
				return out, c, err
			}
			values := make([]wireValue, len(row))
			for i, v := range row {
				enc, err := workspaceValue(v)
				if err != nil {
					_ = c.Close()
					s.cursor = nil
					return out, nil, err
				}
				values[i] = enc
				size += len(enc.Data)*6 + 32
				if size > workspaceResponse {
					_ = c.Close()
					s.cursor = nil
					return out, nil, errWorkspace
				}
			}
			out.Rows = append(out.Rows, values)
			s.usage.Rows++
		}
		return out, c, nil
	}
	return out, nil, errWorkspace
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
