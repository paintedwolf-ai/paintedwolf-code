package workspace_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

type peerFacts struct{ repaired bool }

func (p *peerFacts) Load(ctx context.Context, _ []string) (relation.Snapshot, error) {
	t := map[string][][]any{"coverage": {{"", "files", int64(1), int64(1), int64(0)}}}
	id := "original"
	if p.repaired {
		id = "repaired"
		t["definitions"] = [][]any{{"now", "updated", "m.updated", "function", "m.py", int64(1), int64(1), "python"}}
		t["coverage"] = append(t["coverage"], []any{"m.py", "definitions", int64(1), int64(1), int64(0)})
	} else {
		t["definitions"] = nil
		t["coverage"] = append(t["coverage"], []any{"m.py", "definitions", int64(0), int64(0), nil})
		t["diagnostics"] = [][]any{{"parse_error", "parse", "definitions", "python", "m.py", nil, nil, nil, nil}}
	}
	return relation.Snapshot{ID: id, Tables: t}, ctx.Err()
}

// Carry negative evidence across every transfer boundary. Repairing live
// evidence cannot repair an old queue. Access depends on an indirect peer.
func TestWorkerArchivePartialLineage(t *testing.T) {
	ctx := t.Context()
	folder, dir := t.TempDir(), t.TempDir()
	owner := new(owner)
	peer := &peerFacts{}
	d := workspace.NewDirectory(folder, nil)
	defer func() {
		if err := d.Close(); err != nil || owner.held != 0 {
			t.Errorf("close %v held %d", err, owner.held)
		}
	}()
	regs := func(name string) pairedRegistry {
		r := pairedRegistry{roots(root("a", "main"), root("b", "dependency"), root("c", "copy"))}
		r.Scope.Actor = name
		r.Scope.Principal = name
		return r
	}
	parent, child := regs("owner"), regs("worker")
	open := func(r pairedRegistry, index int) (shell.Invocation, *workspace.Frame, workspace.Entry) {
		frame, err := d.Capture(ctx, r, r.Scope)
		testutil.FailErr(t, "capture", err)
		b, err := frame.StoredBroker(dir, true, func(_ context.Context, _, id string) (relation.Source, io.Closer, error) {
			if id != "b" {
				return fakeSource{}, closer(func() error { return nil }), nil
			}
			return peer, closer(func() error { return nil }), nil
		})
		testutil.FailErr(t, "lineage", err)
		e := frame.Entries()[index]
		return shell.Invocation{Args: []string{filepath.Join(dir, e.Name)}, Broker: b, Budget: owner, AdmitWrite: func(context.Context, shell.Write) error { return nil }}, frame, e
	}
	query := func(in shell.Invocation, id, sql string, status int, want string) {
		t.Helper()
		var out bytes.Buffer
		in.OperationID = id
		in.Args = []string{in.Args[0], sql}
		in.Stdout = &out
		r, err := shell.Run(ctx, in)
		if (err != nil) != (status == 1) || r.Status != status || out.String() != want || owner.held != 0 {
			t.Fatalf("%s got status=%d output=%q held=%d err=%v", id, r.Status, out.String(), owner.held, err)
		}
	}
	p, f, src := open(parent, 0)
	c, _, dst := open(child, 0)
	attach := fmt.Sprintf("ATTACH '%s' AS peer;", strings.ReplaceAll(filepath.Join(dir, f.Entries()[1].Name), "'", "''"))
	query(p, "seed", attach+"CREATE TEMP VIEW absent AS SELECT NOT EXISTS(SELECT 1 FROM peer.definitions) AS flag; CREATE TEMP TABLE flags AS SELECT flag FROM absent; CREATE TABLE queue AS SELECT flag FROM flags; SELECT flag FROM queue", 3, "1\n")
	hand := func(a, b shell.Invocation, from, to workspace.Entry, table, name, source, target string, input, output int64) {
		t.Helper()
		b.OperationID = source + "-" + target
		r, err := workspace.Handoff(ctx, a, b, workspace.Assignment{ID: "task", Project: "project", SourceSession: source, DestinationSession: target, From: from.Key, To: to.Key, Input: input, Output: output, Table: table, As: name, Guard: func(ctx context.Context, fn func() error) error { return fn() }, Admit: func(context.Context) (func(), error) { return func() {}, nil }})
		if err != nil || r.Status != 3 || len(r.Commits) != 1 || !r.Commits[0].Partial || owner.held != 0 {
			t.Fatalf("handoff %s %+v %v", name, r, err)
		}
	}
	hand(p, c, src, dst, "queue", "todos", "owner", "worker", 1, 0)
	query(c, "worker", "CREATE TABLE notes AS SELECT flag,'reviewed' AS note FROM todos", 3, "")
	hand(c, p, dst, src, "notes", "adopted", "worker", "owner", 2, 1)
	moved, _, other := open(parent, 2)
	transfer := func(e workspace.Entry, req workspace.ArchiveRequest) workspace.ArchiveReview {
		t.Helper()
		preview, err := f.Archive(ctx, e, owner, req)
		if err != nil || !preview.Partial || len(preview.Image) != 0 {
			t.Fatalf("inspect %s %+v %v", req.Action, preview, err)
		}
		req.Mode = "apply"
		req.Digest = preview.Digest
		out, err := f.Archive(ctx, e, owner, req)
		if err != nil || !out.Partial {
			t.Fatalf("apply %s partial=%v %v", req.Action, out.Partial, err)
		}
		payload := bytes.Clone(out.Image)
		out.Close()
		out.Image = payload
		return out
	}
	export := workspace.ArchiveRequest{Action: "export", Table: "adopted", Mode: "inspect", OperationID: "export", Generation: 2}
	image := transfer(src, export).Image
	transfer(other, workspace.ArchiveRequest{Action: "import", Mode: "inspect", Image: image, OperationID: "save"})
	peer.repaired = true
	query(p, "repair", attach+"SELECT name FROM peer.definitions", 0, "updated\n")
	const read = "SELECT flag,note FROM adopted"
	query(moved, "historical", read, 3, "1|reviewed\n")
	if err := d.Close(); err != nil {
		testutil.FailErr(t, "close", err)
	}
	d = workspace.NewDirectory(folder, nil)
	moved, _, _ = open(parent, 2)
	query(moved, "restart", read, 3, "1|reviewed\n")
	parent.Roots[1].Visible = false
	query(moved, "hidden", read, 1, "")
	parent.Roots[1].Visible = true
	moved, _, _ = open(parent, 2)
	query(moved, "restored", read, 3, "1|reviewed\n")
	parent.Roots[1] = root("replacement", "dependency")
	parent.Generation++
	moved, f, other = open(parent, 2)
	query(moved, "retired", read, 1, "")
	export.Generation = 1
	if v, err := f.Archive(ctx, other, owner, export); err == nil || len(v.Image) != 0 || v.Digest != "" {
		t.Fatal("retired lineage exported")
	}
}
