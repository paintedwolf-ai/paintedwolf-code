package sessionadmin

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Uploads and downloads share one bounded transport account. SQLite has its
// own shared working account. Neither limit multiplies by concurrent requests.
var archiveWire, archiveSQLite sharedBudget

// sharedBudget opens one database budget on first use and keeps the result.
type sharedBudget struct {
	once   sync.Once
	budget projectpaths.DatabaseBudget
	err    error
}

func (b *sharedBudget) open() (projectpaths.DatabaseBudget, error) {
	b.once.Do(func() { b.budget, b.err = databaseBudget() })
	return b.budget, b.err
}

// The wire bound is the base64 length of the largest transfer image.
var _ [wire.DatabaseArchiveRequestImageMaxLength]struct{} = [(shell.ImageBytes + 2) / 3 * 4]struct{}{}

func (s *Lifecycle) HandleReviewSessionDatabaseArchive(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sess, profile, ok := s.databaseChat(w, r)
	if !ok {
		return
	}
	deny := func() { s.responses.InvalidField(w, "digest", "database transfer unavailable or changed") }
	var req wire.DatabaseArchiveRequest
	// Losing the view of a database settles nothing about a commit made in it.
	fail := func(err error) {
		switch {
		case s.databaseFailure(w, r, err):
		case req.Mode == "check" && !errors.Is(err, workspace.ErrNoReceipt):
			s.accessChanged(w)
		default:
			deny()
		}
	}
	ctx := sandbox.WithSessionID(r.Context(), sess.ID)
	maxWire := int64(base64.StdEncoding.EncodedLen(shell.ImageBytes)) + 4096
	n := r.ContentLength
	if n < 0 || n > maxWire {
		n = maxWire
	}
	wireBudget, err := archiveWire.open()
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	// JSON decoder growth, decoded strings and base64 bytes. Retain the
	// request charge until the last use of its operation and review identity.
	release, err := wireBudget.Reserve(ctx, sess.ID, 5*n+8192)
	if err != nil {
		fail(err)
		return
	}
	defer release()
	if err := httpio.DecodeJSONLimit(w, r, &req, n); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	if sess.Mode == wire.SessionModeAsk {
		fail(workspace.ErrUnavailable)
		return
	}
	if uuid.Validate(req.OperationID) != nil || len(req.RootID) > 256 || utf8.RuneCountInString(req.Table) > wire.DatabaseArchiveRequestTableMaxLength || len(req.Digest) > wire.DatabaseArchiveRequestDigestMaxLength || len(req.Image) > wire.DatabaseArchiveRequestImageMaxLength {
		deny()
		return
	}
	// An export saves nothing, so nothing about it is ever unsettled.
	switch {
	case req.Mode == "check":
		if !s.beginDatabaseCheck(w, sess.ID, req.OperationID) {
			return
		}
	case req.Mode == "apply" && req.Action != "export":
		end, ok := s.beginDatabaseChange(w, sess.ID, req.OperationID)
		if !ok {
			return
		}
		defer end()
	}
	data, err := base64.StdEncoding.Strict().DecodeString(req.Image)
	if err != nil || len(data) > shell.ImageBytes {
		deny()
		return
	}
	budget, err := archiveSQLite.open()
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	f, err := s.Sessions.Workspace.DatabaseFrame(ctx, sess, profile)
	if err != nil {
		fail(err)
		return
	}
	var entry workspace.Entry
	names := map[string]string{}
	for _, e := range f.Entries() {
		names[e.Key] = e.Name
		if e.RootID() == req.RootID {
			entry = e
		}
	}
	if entry.Key == "" {
		fail(workspace.ErrUnavailable)
		return
	}
	// Reserve the response before any publication. Export bodies carry
	// no file. Retire their decoder before charging the maximum download.
	responseBytes := int64(1 << 20)
	if req.Action == "export" && req.Mode == "apply" {
		if req.Image != "" {
			deny()
			return
		}
		release()
		responseBytes += 5 * int64(base64.StdEncoding.EncodedLen(shell.ImageBytes))
	}
	deliver, err := wireBudget.Reserve(ctx, sess.ID, responseBytes)
	if err != nil {
		fail(err)
		return
	}
	defer deliver()
	result, err := f.Archive(ctx, entry, budget, workspace.ArchiveRequest{
		Mode: string(req.Mode), Action: string(req.Action), Generation: req.Generation, Table: req.Table,
		OperationID: req.OperationID, Digest: req.Digest, Image: data,
	})
	if err != nil {
		fail(err)
		return
	}
	defer result.Close()
	out := wire.DatabaseArchiveResult{Generation: result.Generation, SourceGeneration: result.SourceGeneration, Digest: result.Digest, Tables: result.Tables, Partial: result.Partial}
	for _, count := range result.PriorRows {
		out.ReplacedRows += count
	}
	for _, src := range result.Sources {
		label := names[src.Root]
		if label == "" {
			deny()
			return
		}
		out.Sources = append(out.Sources, fmt.Sprintf("%s · %s · %.16s", label, src.Relation, src.Snapshot))
	}
	slices.Sort(out.Sources)
	out.Sources = slices.Compact(out.Sources)
	out.Image = base64.StdEncoding.EncodeToString(result.Image)
	keys := result.Roots
	if len(keys) == 0 {
		keys = []string{entry.Key}
	}
	if err := f.Guard(ctx, keys, ctx.Err); err != nil {
		fail(result.Settle(err))
		return
	}
	httpio.WriteJSON(&archiveDelivery{ResponseWriter: w, ctx: ctx, f: f, keys: keys}, http.StatusOK, out)
}

// A revocation while writing a large response must interrupt the file.
// Never hold project locks while waiting on a browser connection.
type archiveDelivery struct {
	http.ResponseWriter
	ctx  context.Context
	f    *workspace.Frame
	keys []string
}

func (d *archiveDelivery) Write(data []byte) (int, error) {
	written := 0
	var page [32 << 10]byte
	for len(data) > 0 {
		n := min(len(data), len(page))
		if err := d.f.Guard(d.ctx, d.keys, func() error { copy(page[:n], data[:n]); return d.ctx.Err() }); err != nil {
			return written, err
		}
		sent, err := d.ResponseWriter.Write(page[:n])
		written += sent
		if err != nil {
			return written, err
		}
		if sent != n {
			return written, workspace.ErrUnavailable
		}
		data = data[n:]
	}
	return written, nil
}
