package workspace_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestArchiveAuthorityAndRecovery(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	external := filepath.Join(t.TempDir(), "review.db")
	r := roots(root("a", "source"), root("b", "destination"))
	budget := new(owner)
	var d *workspace.Directory
	var f *workspace.Frame
	var source, dest workspace.Entry
	reopen := func() {
		t.Helper()
		if d != nil {
			if err := d.Close(); err != nil || budget.held != 0 {
				t.Fatal(err, budget.held)
			}
		}
		d = workspace.NewDirectory(dir, func() error { return os.Mkdir(dir, 0700) })
		var err error
		f, err = d.Capture(ctx, r, r.Scope)
		testutil.FailErr(t, "capture", err)
		source, dest = f.Entries()[0], f.Entries()[1]
	}
	reopen()
	query := func(e workspace.Entry, id, q string) string {
		t.Helper()
		in, err := f.ReviewOperand(e, budget, true)
		testutil.FailErr(t, "review operand", err)
		in.OperationID = id
		in.AdmitWrite = func(context.Context, shell.Write) error { return nil }
		in.Args = append(in.Args, q)
		var buf bytes.Buffer
		in.Stdout = &buf
		if _, err = shell.Run(ctx, in); err != nil {
			t.Fatal(q, err)
		}
		return buf.String()
	}
	query(source, "seed", "BEGIN;CREATE TABLE tasks(i INTEGER PRIMARY KEY,value BLOB);INSERT INTO tasks VALUES (42,x'0001ff');CREATE TABLE secret AS SELECT 'omitted' AS v;COMMIT")
	transfer := func(e workspace.Entry, req workspace.ArchiveRequest, ok bool) workspace.ArchiveReview {
		t.Helper()
		got, err := f.Archive(ctx, e, budget, req)
		if len(got.Image) > 0 {
			if budget.held != shell.ImageBytes {
				t.Fatal("image not held", budget.held)
			}
			image := bytes.Clone(got.Image)
			got.Close()
			got.Image = image
		}
		if (err == nil) != ok || budget.held != 0 || (!ok && (got.Digest != "" || len(got.Image) != 0)) {
			t.Fatalf("%s %s: %v held=%d", req.Action, req.Mode, err, budget.held)
		}
		return got
	}
	export := workspace.ArchiveRequest{Action: "export", Mode: "inspect", OperationID: "first", Table: "tasks", Generation: 1}
	budget.held = 256 << 20
	if got, err := f.Archive(ctx, source, budget, export); err == nil || len(got.Image) > 0 || budget.held != 256<<20 {
		t.Fatal("unbudgeted export", err, budget.held)
	}
	budget.held = 0
	preview := transfer(source, export, true)
	if len(preview.Image) > 0 || len(preview.Tables) != 1 || preview.Tables[0] != "tasks" {
		t.Fatal("unapproved export")
	}
	export.Mode, export.Digest = "apply", preview.Digest
	image := transfer(source, export, true).Image
	if err := os.WriteFile(external, image, 0600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(external)+"?mode=ro")
	testutil.FailErr(t, "open", err)
	for _, e := range f.Entries() {
		if bytes.Contains(image, []byte(e.Key)) {
			t.Fatal("the file names a database of this chat")
		}
	}
	// It is an ordinary database for others, as exported and once copied.
	copied := filepath.Join(t.TempDir(), "copied.db")
	if _, err := db.Exec("VACUUM INTO ?", copied); err != nil {
		testutil.FailErr(t, "copy the exported file", err)
	}
	for _, file := range []string{external, copied} {
		opened, err := sql.Open("sqlite", "file:"+filepath.ToSlash(file)+"?mode=ro")
		testutil.FailErr(t, "open", err)
		var health string
		var objects int
		err = opened.QueryRow("SELECT (SELECT group_concat(integrity_check) FROM pragma_integrity_check),(SELECT count(*) FROM sqlite_schema)").Scan(&health, &objects)
		if err != nil || health != "ok" || objects != 1 {
			t.Fatal(file, health, objects, err)
		}
		testutil.FailErr(t, "close", opened.Close())
	}
	var value string
	var hidden int
	err = db.QueryRow("SELECT hex(value),(SELECT count(*) FROM sqlite_schema WHERE name='secret') FROM tasks WHERE i=42").Scan(&value, &hidden)
	if err != nil || hidden != 0 || value != "0001FF" {
		t.Fatal(err, value, hidden)
	}
	if err = db.Close(); err != nil {
		testutil.FailErr(t, "close", err)
	}
	data, err := os.ReadFile(external)
	testutil.FailErr(t, "read file", err)
	load := workspace.ArchiveRequest{Action: "import", Mode: "inspect", OperationID: "copy", Image: data}
	r.Scope.Actor = "other"
	reopen()
	transfer(dest, load, false)
	r.Scope.Actor = "reviewer"
	reopen()
	data[0] ^= 1
	transfer(dest, load, false)
	data[0] ^= 1
	load.Image = data[:len(data)-1]
	transfer(dest, load, false)
	load.Image = data
	preview = transfer(dest, load, true)
	load.Mode, load.Digest = "apply", preview.Digest
	r.Roots[0].Visible = false
	transfer(dest, load, false)
	r.Roots[0].Visible = true
	if transfer(dest, load, true).Generation != 1 {
		t.Fatal("copy generation")
	}
	reopen()
	load.Mode, load.Image = "check", nil
	if transfer(dest, load, true).Generation != 1 {
		t.Fatal("receipt generation")
	}
	if query(dest, "read", "SELECT i,hex(value) FROM tasks") != "42|0001FF\n" {
		t.Fatal("round trip")
	}
	query(dest, "drop", "DROP TABLE tasks")
	restore := workspace.ArchiveRequest{Action: "restore", Mode: "inspect", OperationID: "recover", Generation: 2}
	preview = transfer(dest, restore, true)
	restore.Mode, restore.Digest = "apply", preview.Digest
	r.Roots[0].Visible = false
	transfer(dest, restore, false)
	r.Roots[0].Visible = true
	if transfer(dest, restore, true).Generation != 3 || query(dest, "recovered", "SELECT i,hex(value) FROM tasks") != "42|0001FF\n" {
		t.Fatal("recovery")
	}
	if err = d.Close(); err != nil {
		testutil.FailErr(t, "close", err)
	}
	if err = os.RemoveAll(dir); err != nil {
		testutil.FailErr(t, "remove all", err)
	}
	d = nil
	reopen()
	load.Mode, load.Image, load.Digest = "inspect", data, ""
	transfer(dest, load, false)
	if _, err = os.Stat(external); err != nil {
		testutil.FailErr(t, "stat", err)
	}
	if err = d.Close(); err != nil {
		testutil.FailErr(t, "close", err)
	}
}

// Every file a chat exported can come back, however many there are and whether
// or not they were exported at the same time.
func TestEveryExportStaysImportable(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	d := workspace.NewDirectory(dir, func() error { return os.Mkdir(dir, 0700) })
	t.Cleanup(func() { testutil.FailErr(t, "close", d.Close()) })
	r := roots(root("a", "first"), root("b", "second"))
	f, err := d.Capture(ctx, r, r.Scope)
	testutil.FailErr(t, "capture", err)
	export := func(e workspace.Entry, id string) ([]byte, error) {
		req := workspace.ArchiveRequest{Action: "export", Mode: "inspect", OperationID: id, Table: "tasks", Generation: 1}
		preview, err := f.Archive(ctx, e, new(owner), req)
		if err != nil {
			return nil, err
		}
		req.Mode, req.Digest = "apply", preview.Digest
		out, err := f.Archive(ctx, e, new(owner), req)
		defer out.Close()
		return bytes.Clone(out.Image), err
	}
	importable := func(e workspace.Entry, image []byte) {
		t.Helper()
		_, err := f.Archive(ctx, e, new(owner), workspace.ArchiveRequest{Action: "import", Mode: "inspect", OperationID: "back", Generation: 1, Image: image})
		testutil.FailErr(t, "import", err)
	}
	for _, e := range f.Entries()[:2] {
		in, err := f.ReviewOperand(e, new(owner), true)
		testutil.FailErr(t, "operand", err)
		in.OperationID = "seed" + e.Key
		in.AdmitWrite = func(context.Context, shell.Write) error { return nil }
		in.Args = append(in.Args, "CREATE TABLE tasks AS SELECT 1 AS n")
		_, err = shell.Run(ctx, in)
		testutil.FailErr(t, "seed", err)
	}
	images, failures := make([][]byte, 2), make([]error, 2)
	var wg sync.WaitGroup
	for i, e := range f.Entries()[:2] {
		wg.Go(func() { images[i], failures[i] = export(e, "together") })
	}
	wg.Wait()
	testutil.FailErr(t, "exports", errors.Join(failures...))
	size := func() int64 {
		info, err := os.Stat(filepath.Join(dir, "bindings.sqlite"))
		testutil.FailErr(t, "ledger", err)
		return info.Size()
	}
	before := size()
	for i := range 40 {
		_, err := export(f.Entries()[0], fmt.Sprint(i))
		testutil.FailErr(t, "export", err)
	}
	if after := size(); after != before {
		t.Fatalf("exports grew the ledger from %d to %d bytes", before, after)
	}
	importable(f.Entries()[1], images[0])
	importable(f.Entries()[0], images[1])
}
