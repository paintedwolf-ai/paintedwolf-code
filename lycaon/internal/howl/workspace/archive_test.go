package workspace_test

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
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
