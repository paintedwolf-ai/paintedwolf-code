package resultrelations_test

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/resultrelations"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// previewed is what a preview says of one result.
type previewed struct {
	handle    string
	lands     bool
	files     []string
	conflicts []string
	// unparsed are the files that merge to text that does not parse.
	unparsed []string
}

// preview asks for results landing together, each with those it builds on.
func (h *host) preview(t *testing.T, handles ...string) (id string, results []previewed) {
	t.Helper()
	rows, gaps, err := h.readers(coordinator).ResultPreview(t.Context(), recordrelations.Request{Equal: map[string]any{
		"overlay_ids": `["` + strings.Join(handles, `","`) + `"]`,
	}})
	if err != nil || len(gaps) != 0 {
		t.Fatalf("preview %v: %v, missing %+v", handles, err, gaps)
	}
	for _, row := range rows {
		if id != "" && id != row.PreviewId {
			t.Fatalf("one preview has the names %s and %s", id, row.PreviewId)
		}
		id = row.PreviewId
		if int(row.Position) > len(results) {
			results = append(results, previewed{handle: row.OverlayId, lands: row.Lands == 1})
		}
		at := &results[row.Position-1]
		if at.handle != row.OverlayId || at.lands != (row.Lands == 1) {
			t.Fatalf("position %d is %+v and %+v", row.Position, *at, row)
		}
		at.files = append(at.files, row.Path)
		switch row.Status {
		case resultrelations.StatusConflict:
			at.conflicts = append(at.conflicts, row.Path)
		case resultrelations.StatusInvalidSyntax:
			at.unparsed = append(at.unparsed, row.Path)
		}
	}
	return id, results
}

// stage has a new worker, stacked on base when it is given, change files.
func (h *host) stage(t *testing.T, name string, base *hired, files map[string]string) *hired {
	t.Helper()
	w := h.hire(t, name)
	h.start(t, w, base)
	for file, body := range files {
		write(t, h.edit(t, w, "root-a", file), body)
	}
	h.finish(t, w)
	return w
}

func sameResults(a, b []previewed) bool {
	return slices.EqualFunc(a, b, func(a, b previewed) bool {
		return a.handle == b.handle && a.lands == b.lands && slices.Equal(a.files, b.files) && slices.Equal(a.conflicts, b.conflicts) && slices.Equal(a.unparsed, b.unparsed)
	})
}

// A preview names the results a landing brings, in the order they land, and
// landing them that way does what it said.
func TestAPreviewIsWhatLandingTheResultsDoes(t *testing.T) {
	h := newHost(t)
	shared := filepath.Join(h.roots["root-a"], "shared.txt")
	write(t, shared, "one\nkept\ntwo\nkept\nthree\n")
	a := h.stage(t, "a", nil, map[string]string{"a.txt": "a\n", "shared.txt": "one by a\nkept\ntwo\nkept\nthree\n"})
	b := h.stage(t, "b", a, map[string]string{"b.txt": "b\n"})
	c := h.stage(t, "c", b, map[string]string{"c.txt": "c\n", "shared.txt": "one by a\nkept\ntwo by c\nkept\nthree\n"})
	side := h.stage(t, "side", a, map[string]string{"side.txt": "side\n"})
	apart := h.stage(t, "apart", nil, map[string]string{"apart.txt": "apart\n", "shared.txt": "one\nkept\ntwo\nkept\nthree by apart\n"})
	rival := h.stage(t, "rival", nil, map[string]string{"rival.txt": "rival\n", "shared.txt": "one\nkept\ntwo\nkept\nthree by rival\n"})
	name := func(w *hired) string { return h.handle(t, w) }

	if _, one := h.preview(t, name(b)); !sameResults(one, []previewed{
		{handle: name(a), lands: true, files: []string{"a.txt", "shared.txt"}}, {handle: name(b), lands: true, files: []string{"b.txt"}},
	}) {
		t.Fatalf("a stacked result lands as %+v", one)
	}
	first, all := h.preview(t, name(side), name(c), name(apart), name(rival))
	if again, same := h.preview(t, name(rival), name(apart), name(c), name(side)); again != first || !sameResults(all, same) {
		t.Fatalf("the order they are asked in decides: %+v and %+v", all, same)
	}
	if len(all) != 6 {
		t.Fatalf("a, b, c, side, apart and rival land as %+v", all)
	}
	jobs := map[string]bool{}
	for i, result := range all {
		if jobs[result.handle] {
			t.Fatalf("%s lands twice in %+v", result.handle, all)
		}
		jobs[result.handle] = true
		if _, left := h.preview(t, result.handle); len(left) != 1 || left[0].lands != result.lands {
			t.Fatalf("with %d landed, %s is previewed as %+v, and before as %+v", i, result.handle, left, result)
		}
		err := h.land(t, result.handle)
		if (err == nil) != result.lands {
			t.Fatalf("%+v ended with %v", result, err)
		}
	}
	body, err := os.ReadFile(shared)
	testutil.FailErr(t, "read shared file", err)
	if last := all[len(all)-1]; last.lands || !slices.Equal(last.conflicts, []string{"shared.txt"}) || len(last.files) != 2 {
		t.Fatalf("two results give one line another text, and the last of them reads %+v", last)
	}
	if !strings.HasPrefix(string(body), "one by a\nkept\ntwo by c\nkept\nthree by ") {
		t.Fatalf("the results left %q", body)
	}
}

// Two results that parse alone can merge without a conflict to text that does
// not. The order, the preview and the landing then say the same.
func TestResultsThatDoNotParseTogetherDoNotLandTogether(t *testing.T) {
	h := newHost(t)
	body := func(first, second, third, fourth string) string {
		return "package f\n\nfunc f() {\n" + first + "\tone()\n" + second + "\ttwo()\n" + third + "\tthree()\n" + fourth + "\tfour()\n}\n"
	}
	file := filepath.Join(h.roots["root-a"], "f.go")
	write(t, file, body("", "", "", ""))
	call := h.handle(t, h.stage(t, "call", nil, map[string]string{"f.go": body("\tg(func() {\n", "", "\t})\n", "")}))
	branch := h.handle(t, h.stage(t, "branch", nil, map[string]string{"f.go": body("", "\tif x {\n", "", "\t}\n")}))

	order := h.order(t)
	for one, other := range map[string]string{call: branch, branch: call} {
		if row := order[one]; row.Promotable != 1 || text(row.OrderKind) != string(api.WorkerPromoteOrderCleanIfFirst) || !strings.Contains(text(row.BlockedBy), other) {
			t.Errorf("%s lands only before %s, and reads %s, blocked by %s", one, other, text(row.OrderKind), text(row.BlockedBy))
		}
	}
	broken := h.handle(t, h.stage(t, "broken", nil, map[string]string{"f.go": body("\tif {{\n", "", "", "")}))
	if row := h.order(t)[broken]; row.Promotable != 0 || text(row.Reason) != string(overlayplan.NeedsValidSyntax) {
		t.Errorf("text that does not parse reads %+v", row)
	}
	_, results := h.preview(t, call, branch, broken)
	landing := 0
	for _, result := range results {
		if result.lands {
			landing++
		}
		if result.lands && result.handle == broken {
			t.Errorf("text that does not parse lands: %+v", result)
		}
		if !result.lands && (len(result.conflicts) != 0 || !slices.Equal(result.unparsed, []string{"f.go"})) {
			t.Errorf("a result that does not parse is previewed as %+v", result)
		}
		if err := h.land(t, result.handle); (err == nil) != result.lands {
			t.Errorf("%+v ended with %v", result, err)
		}
	}
	if len(results) != 3 || landing != 1 {
		t.Errorf("the three land as %+v", results)
	}
}

// A result that changes no file still has a row, or the preview would leave it out unsaid.
func TestAPreviewNamesAResultThatOnlyAddsAFolder(t *testing.T) {
	h := newHost(t)
	w := h.hire(t, "folder")
	h.start(t, w, nil)
	testutil.FailErr(t, "add a folder", os.Mkdir(h.edit(t, w, "root-a", "empty"), 0o755))
	h.finish(t, w)
	name := h.handle(t, w)
	if _, results := h.preview(t, name); !sameResults(results, []previewed{{handle: name, lands: true, files: []string{"empty"}}}) {
		t.Fatalf("a new folder is previewed as %+v", results)
	}
}

func TestAPreviewIsNamedAfterWhatItRead(t *testing.T) {
	h := newHost(t)
	a := h.handle(t, h.stage(t, "a", nil, map[string]string{"main.go": "package a\n"}))
	before, _ := h.preview(t, a)
	write(t, filepath.Join(h.roots["root-a"], "gone.go"), "package elsewhere\n")
	if after, _ := h.preview(t, a); after != before {
		t.Errorf("an edit of a file the result leaves alone changes its preview")
	}
	write(t, filepath.Join(h.roots["root-a"], "main.go"), "package project\n")
	if after, results := h.preview(t, a); after == before || results[0].lands {
		t.Errorf("an edit of the file the result changes leaves its preview at %+v", results)
	}
}

func TestAPreviewThatCannotBeMadeSaysWhy(t *testing.T) {
	h := newHost(t)
	a := h.stage(t, "a", nil, map[string]string{"a.txt": "a\n"})
	b := h.handle(t, h.stage(t, "b", a, map[string]string{"b.txt": "b\n"}))
	base := h.handle(t, a)
	many := []string{b}
	for i := range 7 {
		many = append(many, h.handle(t, h.stage(t, fmt.Sprintf("m%d", i), nil, map[string]string{fmt.Sprintf("m%d.txt", i): "m\n"})))
	}
	landed := h.handle(t, h.stage(t, "landed", nil, map[string]string{"landed.txt": "landed\n"}))
	testutil.FailErr(t, "land", h.land(t, landed))

	list := func(handles ...string) string { return `["` + strings.Join(handles, `","`) + `"]` }
	for name, c := range map[string]struct {
		session, asked string
		expand         any
		reason         promotionstate.ComposeReason
		code           policycode.Code
		data           map[string]any
	}{
		"a base left out":        {coordinator, b, int64(0), promotionstate.ComposeBaseMissing, policycode.OverlayPreviewBaseMissing, map[string]any{"overlay_id": base}},
		"a landed result":        {coordinator, list(b, landed), nil, promotionstate.ComposeIneligible, policycode.OverlayPreviewUnavailable, map[string]any{"overlay_id": landed}},
		"no result of this chat": {coordinator, list("nobody.1"), nil, promotionstate.ComposeIneligible, policycode.OverlayPreviewUnavailable, map[string]any{"overlay_id": "nobody.1"}},
		"nine with the base":     {coordinator, list(many...), nil, promotionstate.ComposeTooMany, policycode.OverlayPreviewTooLarge, map[string]any{"count": 9, "limit": 8}},
		"asked by a worker":      {a.session, base, nil, promotionstate.ComposeNotCoordinator, policycode.OverlayPreviewUnavailable, map[string]any{}},
	} {
		request := map[string]any{"overlay_ids": c.asked}
		if c.expand != nil {
			request["expand_lineage"] = c.expand
		}
		rows, _, err := h.readers(c.session).ResultPreview(t.Context(), recordrelations.Request{Equal: request})
		var refused *resultrelations.PreviewRefusedError
		if !errors.As(err, &refused) || len(rows) != 0 {
			t.Errorf("%s: %+v, %v", name, rows, err)
			continue
		}
		c.data["reason"] = string(c.reason)
		if refused.RejectCode() != c.code || !maps.Equal(refused.RejectData(), c.data) {
			t.Errorf("%s is refused as %s with %+v", name, refused.RejectCode(), refused.RejectData())
		}
	}
	rows, _, err := h.readers(coordinator).ResultPreview(t.Context(), recordrelations.Request{Equal: map[string]any{"overlay_ids": list(b, base), "expand_lineage": int64(0)}})
	if err != nil || len(rows) != 2 {
		t.Errorf("with the base named too: %+v, %v", rows, err)
	}
}
