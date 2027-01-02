package tooloutput

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func TestFitWireJSONPreservesFactsWithinBudget(t *testing.T) {
	for _, count := range []int{1, 2, 80, 120} {
		files := make([]any, count)
		for i := range files {
			files[i] = map[string]any{"path": "source.go", "diff": strings.Repeat("+line\n", 2000)}
		}
		raw, err := json.Marshal(map[string]any{"available": true, "files": files, "files_total": 900, "files_truncated": true, "next_offset": 80, "base_oid": "abc", "wire_spill_path": "tool-output/full.txt"})
		testutil.FailErr(t, "marshal fixture", err)
		out, changed := FitWireJSON("[git#1]\n"+string(raw), 1800)
		if !changed || len(out) > 1800 {
			t.Fatalf("count %d: changed=%v bytes=%d", count, changed, len(out))
		}
		prefix, body, _, ok := hostmarker.SplitToolJSONBody(out)
		if !ok || !strings.Contains(prefix, "[git#1]") {
			t.Fatal("lost JSON envelope")
		}
		var got map[string]any
		testutil.FailErr(t, "decode residue", json.Unmarshal([]byte(body), &got))
		if got["available"] != true || got["files_total"] != float64(900) || got["next_offset"] != float64(80) || got["base_oid"] != "abc" || got["wire_spill_path"] != "tool-output/full.txt" {
			t.Fatalf("lost facts: %v", got)
		}
	}
}

// startAndEndOf reports that shown is text, or its start and end around one
// mark. Where not even the mark fits, only the start is shown.
func startAndEndOf(text, shown string) bool {
	head, tail, cut := strings.Cut(shown, runeclamp.Marker)
	return shown == text || strings.HasPrefix(text, head) && strings.HasSuffix(text, tail) && (cut || len(shown) < len(runeclamp.Marker))
}

// A result over its limit uses the room it has, whatever texts it holds: every
// text that is cut gets the same share, no shorter text is cut, and the marks
// say what was cut.
func TestFitWireJSONSharesTheRoomAmongTexts(t *testing.T) {
	plain := func(n int) string { return strings.Repeat("output line\n", n/12+1)[:n] }
	wide := func(n int) string { return strings.Repeat("界é", n/5) }
	mixes := map[string][]string{
		"one":              {plain(60000)},
		"short beside":     {plain(70000), "warning: one line"},
		"two long":         {plain(70000), plain(50000)},
		"wide characters":  {wide(60000), plain(900), plain(40000)},
		"quotes":           {strings.Repeat("\"", 50000), plain(50000)},
		"many of any size": {plain(100), plain(700), plain(1500), plain(6000), wide(9000), plain(20000), plain(80000)},
	}
	for name, texts := range mixes {
		rows := make([]any, len(texts))
		for i, text := range texts {
			rows[i] = map[string]any{"id": i, "text": text}
		}
		raw, err := literaljson.Marshal(map[string]any{"state": "completed", "wire_spill_path": "tool-output/whole.txt", "rows": rows})
		testutil.FailErr(t, "marshal mix", err)
		for _, limit := range []int{8192, 16384, 32768, 65536, len(raw) - 1} {
			out, changed := FitWireJSON(string(raw), limit)
			if changed != (len(raw) > limit) || len(out) > limit || !utf8.ValidString(out) {
				t.Fatalf("%s at %d: changed=%v bytes=%d", name, limit, changed, len(out))
			}
			if !changed {
				continue
			}
			for _, fitted := range []string{out, refit(t, out, limit-512)} {
				var got struct {
					State string
					Path  string `json:"wire_spill_path"`
					Rows  []struct {
						ID        int
						Text      string
						Truncated bool `json:"text_truncated"`
						Bytes     int  `json:"text_bytes"`
					}
				}
				testutil.FailErr(t, "decode", json.Unmarshal([]byte(fitted), &got))
				if got.State != "completed" || got.Path != "tool-output/whole.txt" || len(got.Rows) != len(texts) {
					t.Fatalf("%s at %d lost facts: %d rows, path %q", name, limit, len(got.Rows), got.Path)
				}
				cut, least, most := 0, len(raw), 0
				for _, row := range got.Rows {
					text := texts[row.ID]
					if !startAndEndOf(text, row.Text) || row.Truncated != (row.Text != text) || row.Truncated && row.Bytes != len(text) {
						t.Fatalf("%s at %d: text %d of %d bytes shows %d, truncated %v of %d", name, limit, row.ID, len(text), len(row.Text), row.Truncated, row.Bytes)
					}
					if row.Truncated {
						cut, least, most = cut+1, min(least, len(row.Text)), max(most, len(row.Text))
					}
				}
				// A cut ends at a character, so shares differ by a few bytes.
				if cut > 0 && most-least > 2*utf8.UTFMax {
					t.Fatalf("%s at %d: shares run from %d to %d bytes", name, limit, least, most)
				}
				for _, row := range got.Rows {
					if row.Truncated && row.Bytes < least {
						t.Fatalf("%s at %d cut a text of %d bytes below the share of %d", name, limit, row.Bytes, least)
					}
				}
				if left := limit - len(fitted); fitted == out && (cut == 0 || left > 64*cut) {
					t.Fatalf("%s at %d leaves %d bytes with %d texts cut", name, limit, left, cut)
				}
			}
		}
	}
}

func refit(t *testing.T, content string, limit int) string {
	t.Helper()
	out, changed := FitWireJSON(content, limit)
	if changed != (len(content) > limit) || len(out) > limit {
		t.Fatalf("second fit: changed=%v bytes=%d limit=%d", changed, len(out), limit)
	}
	return out
}

// A list loses rows only when not even one more at each end would fit.
func TestFitWireJSONKeepsTheRowsThatFit(t *testing.T) {
	rows := make([]any, 400)
	for i := range rows {
		rows[i] = map[string]any{"path": fmt.Sprintf("folder/file-%03d.txt", i)}
	}
	raw, err := literaljson.Marshal(map[string]any{"rows": rows})
	testutil.FailErr(t, "marshal rows", err)
	rowBytes := len(`{"path":"folder/file-000.txt"},`)
	for _, limit := range []int{1000, 4000, 12000} {
		out, changed := FitWireJSON(string(raw), limit)
		var got struct {
			Rows  []struct{ Path string }
			Total int `json:"rows_total"`
			Shown int `json:"rows_shown"`
		}
		testutil.FailErr(t, "decode rows", json.Unmarshal([]byte(out), &got))
		if left := limit - len(out); !changed || left < 0 || left >= 2*rowBytes+2 {
			t.Fatalf("limit %d leaves %d bytes", limit, left)
		}
		if got.Total != len(rows) || got.Shown != len(got.Rows) || got.Rows[len(got.Rows)-1].Path != "folder/file-399.txt" {
			t.Fatalf("limit %d: %d rows shown as %d of %d", limit, len(got.Rows), got.Shown, got.Total)
		}
	}
}

// A text that its producer already cut has a size that only the producer knows.
func TestFitWireJSONStatesNoSizeItDoesNotKnow(t *testing.T) {
	for given, want := range map[string]any{`"stdout_truncated":true,`: nil, `"stdout_truncated":true,"stdout_bytes":90000,`: float64(90000), "": float64(20000)} {
		out, changed := FitWireJSON(`{`+given+`"stdout":"`+strings.Repeat("x", 20000)+`"}`, 4000)
		var got map[string]any
		testutil.FailErr(t, "decode", json.Unmarshal([]byte(out), &got))
		if !changed || got["stdout_truncated"] != true || got["stdout_bytes"] != want {
			t.Fatalf("given %q: size %v, want %v", given, got["stdout_bytes"], want)
		}
	}
}

// At every budget a worker's history names its worker and results in full, or
// is not fitted at all; only message text is cut.
func TestFitWireJSONKeepsWorkerNamesOrRefuses(t *testing.T) {
	worker, overlay, text := strings.Repeat("worker-", 12)+"end", strings.Repeat("overlay-", 10)+"end", strings.Repeat("m", 3000)
	raw, err := json.Marshal(map[string]any{
		"worker": worker, "rounds": []any{map[string]any{"round": 1, "overlay_id": overlay}},
		"messages": []any{map[string]any{"seq": 1, "from": "worker", "text": text}},
	})
	testutil.FailErr(t, "marshal history", err)
	var cut, refused bool
	for budget := len(raw) - 1; budget > 0; budget -= 20 {
		out, changed := FitWireJSON(string(raw), budget)
		if !changed {
			refused = true
			if out != string(raw) {
				t.Fatalf("budget %d: refused fitting changed the content", budget)
			}
			continue
		}
		var got struct {
			Worker string
			Rounds []struct {
				Overlay string `json:"overlay_id"`
			}
			Messages []struct{ From, Text string }
		}
		testutil.FailErr(t, "decode history", json.Unmarshal([]byte(out), &got))
		if got.Worker != worker || (len(got.Rounds) == 1 && got.Rounds[0].Overlay != overlay) {
			t.Fatalf("budget %d cut a name: %s", budget, out)
		}
		if len(got.Messages) == 1 {
			cut = cut || got.Messages[0].Text != text
			if got.Messages[0].From != "worker" || !startAndEndOf(text, got.Messages[0].Text) {
				t.Fatalf("budget %d changed a message: %s", budget, out)
			}
		}
	}
	if !cut || !refused {
		t.Fatalf("message text cut=%v, fitting refused=%v, want both", cut, refused)
	}
}

func TestFitWireJSONBoundsCommitPathsAndKeepsExactNumbers(t *testing.T) {
	paths := make([]string, 300)
	for i := range paths {
		paths[i] = strings.Repeat("nested/", 30) + "source.go"
	}
	raw, err := json.Marshal(map[string]any{"hash": "commit-id", "uncommitted_paths": paths, "uncommitted_count": 300})
	testutil.FailErr(t, "marshal receipt", err)
	out, changed := FitWireJSON(string(raw), 1200)
	if !changed || len(out) > 1200 || !strings.Contains(out, `"hash":"commit-id"`) || !strings.Contains(out, `"uncommitted_count":300`) {
		t.Fatalf("receipt projection: %s", out)
	}
	exact := `{"sequence":9007199254740993,"stdout":"` + strings.Repeat("x", 10000) + `"}`
	out, changed = FitWireJSON(InjectWireSpillPath(exact, ToolOutputSpillRelPath(exact)), 1000)
	if !changed || !strings.Contains(out, "9007199254740993") {
		t.Fatal("rounded exact numeric fact")
	}
}

func TestWireBudgetRetainsNestedSpillReferences(t *testing.T) {
	nested := ToolOutputSpillRelPath("original hunks")
	original := ToolOutputSpillRelPath("original page")
	newest := ToolOutputSpillRelPath("new page")
	content := `{"wire_spill_path":"` + original + `","files":[{"path":"a","diff_spill_path":"` + nested + `","diff":"` + strings.Repeat("x", 10000) + `"}]}`
	out, changed := FitWireJSON(InjectWireSpillPath(content, newest), 1200)
	if !changed {
		t.Fatal("did not compact")
	}
	refs := SpillPaths(out)
	if len(refs) != 3 {
		t.Fatalf("lost retained references: %v", refs)
	}
}

func TestWireSpillAcceptsAlreadyFittingStructuredResidue(t *testing.T) {
	dir := t.TempDir()
	for _, sequence := range []int64{9007199254740993, -9007199254740993} {
		body, err := json.Marshal(map[string]any{"available": true, "sequence": sequence})
		testutil.FailErr(t, "marshal body", err)
		content := "{" + strings.Repeat(" ", 2000) + string(body[1:])
		out := WireSpillToolOutput(t.Context(), dir, Screened(content), 1000, 0)
		if !out.RejectCode.IsZero() || out.SpillPath == "" || !out.Truncated || len(out.Preview) > 1000 {
			t.Fatalf("fitting residue not delivered: %+v", out)
		}
		for _, item := range []struct{ body, path string }{
			{out.Preview, out.SpillPath},
			{readSpill(t, dir, out.SpillPath), ""},
		} {
			var decoded struct {
				Available bool
				Sequence  int64
				Path      string `json:"wire_spill_path"`
			}
			testutil.FailErr(t, "decode residue", json.Unmarshal([]byte(item.body), &decoded))
			if !decoded.Available || decoded.Sequence != sequence || decoded.Path != item.path {
				t.Fatalf("wire or retained facts changed: %+v", decoded)
			}
		}
	}
}

func TestFitWireJSONPreservesSmallBodiesAndLiteralMarkup(t *testing.T) {
	for _, content := range []string{`{"entries":[{"name":"a"}]}`, `[{"path":"a"}]`, "opaque text"} {
		out, changed := FitWireJSON(content, 100)
		if changed || out != content {
			t.Fatalf("changed an already fitting body: %s", out)
		}
	}
	content := `{"entries":[{"name":"Vec<u8>","note":"a & b","diff":"` + strings.Repeat("x", 10000) + `"}]}`
	out, changed := FitWireJSON(content, 2000)
	if !changed || !strings.Contains(out, "Vec<u8>") || !strings.Contains(out, "a & b") {
		t.Fatalf("lost literal markup: %s", out)
	}
}

func TestFitWireJSONPrefersSmallerWindowWithNonEmptyText(t *testing.T) {
	files := make([]any, 20)
	for i := range files {
		files[i] = map[string]any{"path": "source.go", "diff": strings.Repeat("+observed hunk line\n", 50)}
	}
	raw, err := json.Marshal(map[string]any{"available": true, "files": files, "files_total": 20})
	testutil.FailErr(t, "marshal fixture", err)
	out, changed := FitWireJSON(string(raw), 2500)
	if !changed || len(out) > 2500 {
		t.Fatalf("projection failed: changed=%v len=%d", changed, len(out))
	}
	var got map[string]any
	testutil.FailErr(t, "unmarshal", json.Unmarshal([]byte(out), &got))
	retainedFiles, _ := got["files"].([]any)
	if len(retainedFiles) == 0 {
		t.Fatal("dropped all files")
	}
	firstFile, _ := retainedFiles[0].(map[string]any)
	diffStr, _ := firstFile["diff"].(string)
	if diffStr == "" {
		t.Fatal("first file diff was wiped to empty string when a smaller window with text fit")
	}
}

// deepTree is a snapshot-like tree whose every node has fanout children.
func deepTree(depth, fanout int) map[string]any {
	node := map[string]any{"role": "div", "name": "node"}
	if depth == 0 {
		return node
	}
	children := make([]any, fanout)
	for i := range children {
		children[i] = deepTree(depth-1, fanout)
	}
	node["children"] = children
	return node
}

func TestFitWireJSONGivesUpDeepTreesBeforeTopLevelResults(t *testing.T) {
	actions := make([]any, 3)
	for i := range actions {
		actions[i] = map[string]any{"ok": true, "effect": map[string]any{"dom_changes": i}}
	}
	raw, err := json.Marshal(map[string]any{
		"action_results": actions,
		"snapshot":       map[string]any{"tree": deepTree(6, 4)},
	})
	testutil.FailErr(t, "marshal fixture", err)
	out, changed := FitWireJSON(string(raw), 3000)
	if !changed || len(out) > 3000 {
		t.Fatalf("projection failed: changed=%v len=%d", changed, len(out))
	}
	var got map[string]any
	testutil.FailErr(t, "unmarshal", json.Unmarshal([]byte(out), &got))
	if kept, _ := got["action_results"].([]any); len(kept) != 3 {
		t.Fatalf("action results = %v; the tree must give way first", got["action_results"])
	}
}
