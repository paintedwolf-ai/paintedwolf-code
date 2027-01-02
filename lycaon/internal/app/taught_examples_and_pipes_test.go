package app

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/taughtexamples"
	"github.com/lycaon/lycaon/internal/testutil"
)

func seedPlanRow(t *testing.T, a *watchApp) {
	t.Helper()
	for _, statement := range []string{
		`INSERT INTO session_progress(session_id, workflow_run_id, updated_at, document_version, next_item_seq) VALUES (?, '', '2026-01-01T00:00:00Z', 1, 2)`,
		`INSERT INTO session_progress_items(session_id, item_id, ord, state, label) VALUES (?, 'p1', 0, 'pending', 'Verify evidence')`,
	} {
		_, err := a.DB.ExecContext(t.Context(), statement, a.session.ID)
		testutil.FailErr(t, "seed plan row", err)
	}
}

func appLedger(t *testing.T, a *watchApp) (evidence.CitationRoots, evidence.Ledger) {
	t.Helper()
	ev, err := sessionstore.NewSQL(a.DB).Evidence.LoadLedger(t.Context(), a.session.ID)
	testutil.FailErr(t, "load ledger", err)
	roots := evidence.CitationRoots{
		Roots:        a.context.Source.Roots,
		ActiveRootID: a.context.Source.ActiveRootID,
		ProjectDir:   a.dir,
	}
	return roots, ev
}

func newHandlesSince(before, after evidence.Ledger) []string {
	var added []string
	for h := range after.Handles {
		if _, existed := before.Handles[h]; !existed {
			added = append(added, h)
		}
	}
	slices.Sort(added)
	return added
}

func pickHandle(handles []string, prefix string) string {
	for _, h := range handles {
		if strings.HasPrefix(h, prefix) {
			return h
		}
	}
	return ""
}

// Every declared "can_be_cited" example in taught-examples.yaml runs through a
// real engine and its minted handle is accepted when cited in a delivery.
func TestTaughtCanBeCitedExamplesGroundInDelivery(t *testing.T) {
	cat, err := taughtexamples.Load()
	testutil.FailErr(t, "load taught examples", err)
	if len(cat.Examples) == 0 {
		t.Fatal("taught-examples.yaml declared no examples")
	}

	a := newWatchApp(t)
	seedPlanRow(t, a)
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(a.dir, "src"), 0o755))
	testutil.FailErr(t, "seed sample.py", os.WriteFile(
		filepath.Join(a.dir, "src", "sample.py"),
		[]byte("line one\nline two\nline three\nline four\n"),
		0o644,
	))

	for _, ex := range cat.Examples {
		t.Run(ex.ID, func(t *testing.T) {
			switch ex.Promise {
			case taughtexamples.PromiseCanBeCited:
				_, before := appLedger(t, a)
				a.run(t, ex.Render())
				roots, after := appLedger(t, a)
				added := newHandlesSince(before, after)
				handle := pickHandle(added, "read#")
				if handle == "" {
					handle = pickHandle(added, "command#")
				}
				if handle == "" {
					t.Fatalf("%s (%q) minted no read# or command# handle; added=%v", ex.ID, ex.Render(), added)
				}
				eval := guidance.EvaluateWorkerCitations(roots, []guidance.WorkerFindingInput{{
					Evidence: handle,
					Path:     ex.Cite.Path,
					Line:     ex.Cite.Line,
					Excerpt:  ex.Cite.Excerpt,
				}}, nil, guidance.WorkerNarrativeInput{}, after)
				if eval.Code != "" {
					faults := guidance.CitationFaults(roots, []guidance.WorkerFindingInput{{
						Evidence: handle,
						Path:     ex.Cite.Path,
						Line:     ex.Cite.Line,
						Excerpt:  ex.Cite.Excerpt,
					}}, eval, after)
					t.Fatalf("%s (%q) handle=%s refused: code=%s offenders=%v faults=%v", ex.ID, ex.Render(), handle, eval.Code, eval.Offenders, faults)
				}
			default:
				t.Fatalf("taught example %q has unhandled promise %q", ex.ID, ex.Promise)
			}
		})
	}
}

// Lines passing unchanged through sed -n, head, tail, and grep pipes keep
// their file and line source mapping across unchanged, changed-before, and
// changed-after states for both shell and Python edits.
func TestPipedReadsAndOwnWritesThroughRealEngine(t *testing.T) {
	a := newWatchApp(t)
	seedPlanRow(t, a)

	type readerCase struct {
		name string
		cmd  func(file string) string
	}
	readers := []readerCase{
		{name: "cat_n", cmd: func(f string) string { return fmt.Sprintf("cat -n %s", f) }},
		{name: "cat", cmd: func(f string) string { return fmt.Sprintf("cat %s", f) }},
		{name: "grep_n", cmd: func(f string) string { return fmt.Sprintf("grep -n target %s", f) }},
		{name: "rg_n", cmd: func(f string) string { return fmt.Sprintf("rg -n target %s", f) }},
		{name: "sed_n", cmd: func(f string) string { return fmt.Sprintf("sed -n '1,4p' %s", f) }},
		{name: "head", cmd: func(f string) string { return fmt.Sprintf("head -n 4 %s", f) }},
		{name: "tail", cmd: func(f string) string { return fmt.Sprintf("tail -n 4 %s", f) }},
	}

	type filterCase struct {
		name string
		pipe string
	}
	filters := []filterCase{
		{name: "sed_n", pipe: "sed -n '2,3p'"},
		{name: "head", pipe: "head -n 3"},
		{name: "tail", pipe: "tail -n 3"},
		{name: "grep", pipe: "grep target"},
	}

	for _, r := range readers {
		for _, flt := range filters {
			// grep_n/rg_n already emit only matching lines (2 lines), so sed -n '2,3p'
			// on a 2-line stream still includes line 3 of the file (2nd match).
			t.Run(r.name+"__"+flt.name, func(t *testing.T) {
				file := fmt.Sprintf("pipe_%s_%s.txt", r.name, flt.name)
				content := "alpha\ntarget line two\ntarget line three\nomega\n"
				testutil.FailErr(t, "seed "+file, os.WriteFile(filepath.Join(a.dir, file), []byte(content), 0o644))

				for _, state := range []string{"unchanged", "changed_before_shell", "changed_before_python"} {
					excerpt := "target line three"
					switch state {
					case "changed_before_shell":
						a.run(t, fmt.Sprintf("sed -i 's/target line three/target shell three/' %s", file))
						excerpt = "target shell three"
					case "changed_before_python":
						a.python(t, fmt.Sprintf("p = %q\ntxt = open(p).read().replace('target shell three', 'target python three')\nopen(p, 'w').write(txt)\n", file))
						excerpt = "target python three"
					}
					_, before := appLedger(t, a)
					cmd := r.cmd(file) + " | " + flt.pipe
					a.run(t, cmd)
					roots, after := appLedger(t, a)
					readHandle := pickHandle(newHandlesSince(before, after), "read#")
					if readHandle == "" {
						t.Fatalf("%s (%s): %q minted no read# handle", state, cmd, cmd)
					}
					eval := guidance.EvaluateWorkerCitations(roots, []guidance.WorkerFindingInput{{
						Evidence: readHandle,
						Path:     file,
						Line:     3,
						Excerpt:  excerpt,
					}}, nil, guidance.WorkerNarrativeInput{}, after)
					if eval.Code != "" {
						t.Fatalf("%s (%s) handle=%s refused: code=%s offenders=%v", state, cmd, readHandle, eval.Code, eval.Offenders)
					}
				}

				// Changed after: editing line 3 invalidates the earlier read for a quote of the new text.
				_, beforeRead := appLedger(t, a)
				a.run(t, r.cmd(file)+" | "+flt.pipe)
				_, afterRead := appLedger(t, a)
				staleHandle := pickHandle(newHandlesSince(beforeRead, afterRead), "read#")
				if staleHandle == "" {
					t.Fatalf("expected read# before changed_after edit")
				}
				a.run(t, fmt.Sprintf("sed -i 's/target python three/target mutated after/' %s", file))
				roots, afterEdit := appLedger(t, a)
				finding := guidance.WorkerFindingInput{
					Evidence: staleHandle,
					Path:     file,
					Line:     3,
					Excerpt:  "target mutated after",
				}
				eval := guidance.EvaluateWorkerCitations(roots, []guidance.WorkerFindingInput{finding}, nil, guidance.WorkerNarrativeInput{}, afterEdit)
				if eval.Code == "" {
					t.Fatalf("changed_after: stale handle %s should be refused for new text", staleHandle)
				}
				faults := guidance.CitationFaults(roots, []guidance.WorkerFindingInput{finding}, eval, afterEdit)
				for _, list := range faults {
					for _, item := range list {
						if strings.Contains(item, "line 3 in "+staleHandle) {
							t.Fatalf("changed_after: refusal offered stale handle %s: %v", staleHandle, faults)
						}
					}
				}
			})
		}
	}

	// Own-write (heredoc) matrix: unchanged, shell edit, portable Python edit, external change.
	t.Run("heredoc_own_write_matrix", func(t *testing.T) {
		_, before := appLedger(t, a)
		a.run(t, "cat > own_doc.md <<'EOF'\n# Title\nsecond line\nEOF")
		roots, after := appLedger(t, a)
		cmdHandle := pickHandle(newHandlesSince(before, after), "command#")
		if cmdHandle == "" {
			t.Fatal("heredoc minted no command# handle")
		}
		cite := func(r evidence.CitationRoots, ev evidence.Ledger, handle string) guidance.WorkerCitationEval {
			return guidance.EvaluateWorkerCitations(r, []guidance.WorkerFindingInput{{
				Evidence: handle,
				Path:     "own_doc.md",
				Line:     1,
				Excerpt:  "# Title",
			}}, nil, guidance.WorkerNarrativeInput{}, ev)
		}
		if eval := cite(roots, after, cmdHandle); eval.Code != "" {
			t.Fatalf("unchanged heredoc refused: code=%s offenders=%v", eval.Code, eval.Offenders)
		}
		// Shell sed -i edit (exact own write): still accepted.
		a.run(t, "sed -i 's/second line/second shell/' own_doc.md")
		roots, after = appLedger(t, a)
		if eval := cite(roots, after, cmdHandle); eval.Code != "" {
			t.Fatalf("heredoc after shell sed -i refused: code=%s offenders=%v", eval.Code, eval.Offenders)
		}
		// Portable Python tool edit (exact own write): still accepted.
		a.python(t, "txt = open('own_doc.md').read().replace('second shell', 'second py')\nopen('own_doc.md', 'w').write(txt)\n")
		roots, after = appLedger(t, a)
		if eval := cite(roots, after, cmdHandle); eval.Code != "" {
			t.Fatalf("heredoc after portable python refused: code=%s offenders=%v", eval.Code, eval.Offenders)
		}
		// External change (not an exact own write): refused until read!
		testutil.FailErr(t, "external edit", os.WriteFile(filepath.Join(a.dir, "own_doc.md"), []byte("# Title\nexternal edit\n"), 0o644))
		roots, after = appLedger(t, a)
		if eval := cite(roots, after, cmdHandle); eval.Code == "" {
			t.Fatal("heredoc after external edit must be refused until read")
		}
		// Fresh piped read makes line 1 citable again.
		_, beforeFresh := appLedger(t, a)
		a.run(t, "cat -n own_doc.md | sed -n '1,1p'")
		roots, afterFresh := appLedger(t, a)
		freshRead := pickHandle(newHandlesSince(beforeFresh, afterFresh), "read#")
		if freshRead == "" {
			t.Fatal("fresh piped read minted no read# handle")
		}
		if eval := cite(roots, afterFresh, freshRead); eval.Code != "" {
			t.Fatalf("fresh read after external edit refused: code=%s offenders=%v", eval.Code, eval.Offenders)
		}
	})
}
