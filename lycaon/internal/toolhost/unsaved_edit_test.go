package toolhost

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

const (
	writtenText = "alpha\nkeep\n"
	writtenDiff = "--- a/doc.txt\n+++ b/doc.txt\n@@ -1,2 +1,2 @@\n-alpha\n+beta\n keep\n"
)

// textWrite changes the text of one open file. Its directory also holds new.txt.
type textWrite struct {
	program string
	file    string
	text    string
	arrange func(t *testing.T, dir string)
}

// textWrites holds one program for each command that writes text at a path it is given.
var textWrites = map[string]textWrite{
	">":            {program: `cat new.txt > doc.txt`},
	">>":           {program: `cat new.txt >> doc.txt`},
	"code-rewrite": {program: `code-rewrite --path doc.go --pattern 'wrap($A)' --rewrite 'unwrap($A)'`, file: "doc.go", text: "package main\n\nfunc run() string { return wrap(\"alpha\") }\n"},
	"cp":           {program: `cp new.txt doc.txt`},
	"edit":         {program: `edit --path doc.txt --old-string alpha --new-string beta`},
	"git apply": {program: `git apply change.diff`, arrange: func(t *testing.T, dir string) {
		t.Helper()
		gittest.Init(t, dir)
	}},
	"gunzip":        {program: `cp new.txt unpacked; gzip unpacked; mv unpacked.gz doc.txt.gz; gunzip -f doc.txt.gz`},
	"iconv":         {program: `iconv -f UTF-8 -t UTF-8 -o doc.txt new.txt`},
	"jq-edit":       {program: `jq-edit --path doc.json --query '.a = "beta"'`, file: "doc.json", text: "{\"a\": \"alpha\"}\n"},
	"ln":            {program: `ln -f new.txt doc.txt`},
	"mv":            {program: `mv new.txt doc.txt`},
	"patch":         {program: `patch doc.txt change.diff`},
	"replace-lines": {program: `replace-lines --path doc.txt --start 1 --end 1 --content beta`},
	"sed":           {program: `sed -i s/alpha/beta/ doc.txt`},
	"sort":          {program: `sort -r -o doc.txt doc.txt`},
	"tar":           {program: `mkdir packed; cp new.txt packed/doc.txt; tar -cf packed.tar -C packed doc.txt; tar -xf packed.tar`},
	"tee":           {program: `cat new.txt | tee doc.txt`},
	"uniq":          {program: `uniq new.txt doc.txt`},
	"unzip":         {program: `mkdir packed; cp new.txt packed/doc.txt; cd packed; zip -q ../packed.zip doc.txt; cd ..; unzip -o -q packed.zip`},
	"yq":            {program: `yq -i '.a = "beta"' doc.yaml`, file: "doc.yaml", text: "a: alpha\n"},
}

// writesNoText names the commands whose effect is not text at a path they are given. curl needs a
// server, and Git forms and pytest change files through processes, which work on the disk alone.
var writesNoText = []string{"chmod", "chown", "curl", "find", "gzip", "mkdir", "mktemp", "pytest", "rm", "rmdir", "touch", "zip"}

func writingCommands(t *testing.T) []string {
	t.Helper()
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load command catalog", err)
	names := []string{">", ">>"}
	for _, command := range catalog.Commands {
		if (command.Family == "git" && command.Name != "git apply") || slices.Contains(writesNoText, command.Name) {
			continue
		}
		if slices.ContainsFunc(command.Effects, func(e toolcontract.EffectRequirement) bool { return slices.Contains(e.Requires, "write") }) {
			names = append(names, command.Name)
		}
	}
	return names
}

// Exit 0 from a command that writes text means the disk holds that text, whatever state the open
// document is in. A chain stops at an edit only the document holds.
func TestAWriteSucceedsOnlyWhenTheDiskHoldsIt(t *testing.T) {
	f := newComposedProgramFixture(t)
	docs := newStubEditorDocs()
	f.Configure = func(tc *tools.ToolContext) { tc.Source.EditorDocuments = docs }
	states := []struct {
		name  string
		disk  string
		holds bool
		cause error
	}{
		{name: "saved"},
		{name: "unsaved", disk: "typed over\n"},
		{name: "changed outside", disk: "changed outside\n", holds: true},
		{name: "save fails", holds: true, cause: errors.New("the file cannot be written")},
	}
	for _, name := range writingCommands(t) {
		write, ok := textWrites[name]
		if !ok {
			t.Errorf("%s writes files and has no case here", name)
			continue
		}
		file, text := write.file, write.text
		if file == "" {
			file, text = "doc.txt", writtenText
		}
		written := ""
		for _, state := range states {
			t.Run(name+" "+state.name, func(t *testing.T) {
				rel := strings.NewReplacer(" ", "-", ">", "to").Replace(name + "/" + state.name)
				dir := filepath.Join(f.Dir, rel)
				testutil.FailErr(t, "create directory", os.MkdirAll(dir, 0o755))
				path, disk := filepath.Join(dir, file), text
				if state.disk != "" {
					disk = state.disk
				}
				for at, content := range map[string]string{path: disk, filepath.Join(dir, "new.txt"): "beta\nnew\n", filepath.Join(dir, "change.diff"): writtenDiff} {
					testutil.FailErr(t, "write "+at, os.WriteFile(at, []byte(content), 0o644))
				}
				if write.arrange != nil {
					write.arrange(t, dir)
				}
				id := "doc-" + rel
				docs.addOpen("r1", rel+"/"+file, path, id, text)
				doc := docs.docs["r1/"+rel+"/"+file]
				doc.Dirty = disk != text
				doc.BaseSHA256 = textfile.SHA256([]byte(disk))
				if state.holds {
					docs.unsaved[id] = state.cause
				}
				read := callComposedProgram(t, f, "cat "+rel+"/"+file)
				if read.Status != 0 || read.Stdout != text {
					t.Fatalf("read = %+v", read)
				}
				got := callComposedProgram(t, f, "cd "+rel+" && { "+write.program+"; } && printf finished")
				raw, err := os.ReadFile(path)
				testutil.FailErr(t, "read disk", err)
				if state.name == "saved" {
					if written = string(raw); got.Status != 0 || got.Refusal != nil || written == text {
						t.Fatalf("%s wrote %q: %+v refusal %+v", write.program, written, got, got.Refusal)
					}
				}
				if got.Status == 0 && got.Refusal == nil {
					if string(raw) != written {
						t.Fatalf("exit 0 with %q on disk, want %q", raw, written)
					}
					return
				}
				if !state.holds {
					t.Fatalf("a document that saves refused the write: %+v refusal %+v", got, got.Refusal)
				}
				if strings.Contains(got.Stdout, "finished") || string(raw) != disk {
					t.Fatalf("stopped with stdout %q and disk %q, want disk %q", got.Stdout, raw, disk)
				}
				if got.Refusal == nil || got.Refusal.Code != "COMMAND_PUBLICATION_PENDING" || got.CompletedEffects == 0 {
					t.Fatalf("stopped = %+v refusal %+v", got, got.Refusal)
				}
				if outside := got.Refusal.Details["file_changed_outside"]; outside != (state.cause == nil) {
					t.Fatalf("file_changed_outside = %v in %+v", outside, got.Refusal.Details)
				}
			})
		}
	}
}
