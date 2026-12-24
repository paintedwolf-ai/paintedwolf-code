package search

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

type dirtyOverlayDocs struct {
	*draftTestDocuments
	dirty []tools.EditorDocumentPath
}

func (d *dirtyOverlayDocs) DirtyDocuments(_ context.Context, _ string, _ sourcebranch.ID) ([]tools.EditorDocumentPath, error) {
	return d.dirty, nil
}

func TestReadtagsProjectTagsCaseResidualColdWarmAndOverlay(t *testing.T) {
	h := newHarness(t, map[string]string{
		"main.go": "package main\nfunc Café() {}\nfunc café() {}\nfunc CafÉ() {}\nfunc Éclair() {}\nfunc éclair() {}\n",
	})
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)
	cat := sourcecatalog.New()
	t.Cleanup(func() { _ = cat.Drain(context.Background()) })
	h.owners.Catalog = cat

	// Verify generated pseudo-tags are in sorted order (!TAG_PROC_CWD before !_TAG_PROGRAM_NAME).
	rPseudo := h.exec("", "readtags", "--project-tags", "-D")
	if rPseudo.err != nil || rPseudo.result.Status != 0 {
		t.Fatalf("--project-tags -D failed: status=%d err=%v stderr=%q", rPseudo.result.Status, rPseudo.err, rPseudo.stderr)
	}
	cwdIdx := strings.Index(rPseudo.stdout, "!_TAG_PROC_CWD\t")
	progIdx := strings.Index(rPseudo.stdout, "!_TAG_PROGRAM_NAME\t")
	if cwdIdx < 0 || progIdx < 0 || cwdIdx >= progIdx {
		t.Fatalf("generated pseudo-tags not sorted (!TAG_PROC_CWD before !_TAG_PROGRAM_NAME):\n%s", rPseudo.stdout)
	}

	// Materialize generated tags to query both.
	rAll := h.exec("", "readtags", "--project-tags", "-P", "-ne", "-l")
	if rAll.err != nil || rAll.result.Status != 0 {
		t.Fatalf("materialize --project-tags failed: status=%d err=%v stderr=%q", rAll.result.Status, rAll.err, rAll.stderr)
	}
	matPath := filepath.Join(h.root, "materialized.tags")
	testutil.FailErr(t, "write materialized tags", os.WriteFile(matPath, []byte(rAll.stdout), 0o600))

	checkQueries := func(stage string, matFile string) {
		t.Helper()
		qs := [][]string{
			{"-i", "-ne", "caf\xc3\xa9"},
			{"-i", "-ne", "Caf\xc3\x89"},
			{"-i", "-ne", "\xc3\xa9clair"},
			{"-i", "-p", "-ne", "\xc3\xa9"},
			// Truncated invalid UTF-8 prefix must still match Éclair (\xc3\x89...) and éclair (\xc3\xa9...).
			{"-i", "-p", "-ne", "\xc3"},
		}
		for _, q := range qs {
			gen := h.exec("", append([]string{"readtags", "--project-tags"}, q...)...)
			mat := h.exec("", append([]string{"readtags", "-t", matFile}, q...)...)
			if gen.err != nil || mat.err != nil {
				t.Fatalf("%s %v err: gen=%v mat=%v", stage, q, gen.err, mat.err)
			}
			if gen.stdout != mat.stdout || gen.result.Status != mat.result.Status {
				t.Fatalf("%s %v mismatch:\ngen=%q (rc=%d)\nmat=%q (rc=%d)", stage, q, gen.stdout, gen.result.Status, mat.stdout, mat.result.Status)
			}
		}
	}

	// Cold / first query pass, then warm indexed pass.
	checkQueries("cold", "materialized.tags")
	checkQueries("warm", "materialized.tags")

	// Session draft overlay with additional accented declarations.
	h.tc.Source.EditorDocuments = &dirtyOverlayDocs{
		draftTestDocuments: &draftTestDocuments{},
		dirty: []tools.EditorDocumentPath{{
			RootID: h.tc.Source.ActiveRootID,
			Path:   "main.go",
			Text:   "package main\nfunc Café() {}\nfunc café() {}\nfunc CafÉ() {}\nfunc Éclair() {}\nfunc éclair() {}\nfunc CafÉDraft() {}\n",
		}},
	}
	rOverlayAll := h.exec("", "readtags", "--project-tags", "-P", "-ne", "-l")
	if rOverlayAll.err != nil || rOverlayAll.result.Status != 0 {
		t.Fatalf("materialize overlay --project-tags failed: status=%d err=%v stderr=%q", rOverlayAll.result.Status, rOverlayAll.err, rOverlayAll.stderr)
	}
	matOverlayPath := filepath.Join(h.root, "materialized-overlay.tags")
	testutil.FailErr(t, "write materialized overlay tags", os.WriteFile(matOverlayPath, []byte(rOverlayAll.stdout), 0o600))
	checkQueries("overlay", "materialized-overlay.tags")
}

// Case folding covers ASCII bytes only, also beside bytes that are no text.
func TestReadtagsFoldsCaseInInvalidUTF8(t *testing.T) {
	h := newHarness(t, map[string]string{
		"unsorted.tags": "!_TAG_FILE_SORTED\t0\t//\n\xc3\x89clair\te.go\t1\n\xfffoo\tx1.go\t8\n\xffFoo\tx2.go\t9\n",
		"sorted.tags":   "!_TAG_FILE_SORTED\t1\t//\n\xc3\x89clair\te.go\t1\n\xffFoo\tx2.go\t9\n\xfffoo\tx1.go\t8\n",
		"folded.tags":   "!_TAG_FILE_SORTED\t2\t//\n\xc3\x89clair\te.go\t1\n\xfffoo\tx1.go\t8\n\xffFoo\tx2.go\t9\n",
	})
	lower, upper := "\xfffoo\tx1.go\t8\n", "\xffFoo\tx2.go\t9\n"
	for file, want := range map[string]string{"unsorted.tags": lower + upper, "sorted.tags": upper + lower, "folded.tags": lower + upper} {
		for _, query := range [][]string{{"-i", "\xffFOO"}, {"-i", "-p", "\xffF"}} {
			r := h.exec("", append([]string{"readtags", "-t", file}, query...)...)
			if r.err != nil || r.result.Status != 0 || r.stdout != want {
				t.Errorf("%s %q: status=%d err=%v stdout=%q, want %q", file, query, r.result.Status, r.err, r.stdout, want)
			}
		}
	}
}
