package search

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

func replaceFixture(t *testing.T) (*project.Project, string) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"a.go":  "package a\n\nconst Name = \"old\"\nfunc Hello() {}\n",
		"b.go":  "package b\n\nconst Name = \"old\"\n",
		"c.txt": "nope\n",
	}
	for rel, body := range files {
		abs := filepath.Join(dir, rel)
		testutil.FailErr(t, "write "+rel, os.WriteFile(abs, []byte(body), 0o644))
	}
	p, err := projecttest.CreateWithRoot(context.Background(), projecttest.NewRegistry(t), dir)
	testutil.FailErr(t, "create project", err)
	return p, dir
}

type testReplaceStore struct {
	project *project.Project
}

func (s testReplaceStore) ReadReplaceContent(rootID, path string) (ReplaceContentRead, error) {
	read, err := projectsource.ReadProjectSource(s.project, projectsource.SourceReadRequest{
		Path: path, RootID: rootID,
	})
	if err != nil {
		return ReplaceContentRead{}, err
	}
	return ReplaceContentRead{
		Content: read.Content, SHA256: read.SHA256, Encoding: read.Encoding,
		Truncated: read.OverLimit || read.Binary,
	}, nil
}

func TestPreviewReplaceHunksAndSHA(t *testing.T) {
	p, dir := replaceFixture(t)
	rootID := p.Roots[0].ID
	prev, err := settledReplacePreview(context.Background(), ReplacePreviewRequest{
		Query:       TextExpr{Text: "old"},
		Replacement: "new",
		Roots:       []CodeRoot{{ProjectID: p.ID, RootID: rootID, Path: dir}},
	})
	testutil.FailErr(t, "preview", err)
	if prev.Truncated {
		t.Fatal("small fixture should not truncate")
	}
	if len(prev.Files) != 2 {
		t.Fatalf("files = %d, want 2", len(prev.Files))
	}
	for _, f := range prev.Files {
		if f.SHA256 == "" || len(f.Hunks) == 0 {
			t.Fatalf("bad file %+v", f)
		}
		for _, h := range f.Hunks {
			if h.Line < 1 || h.Before == "" || h.After == "" {
				t.Fatalf("bad hunk %+v", h)
			}
			if !strings.Contains(h.After, "new") {
				t.Fatalf("after missing replacement: %q", h.After)
			}
		}
	}
}

func TestPreviewReplaceDecodesSelfIdentifyingEncodings(t *testing.T) {
	for _, encoding := range testutil.SelfIdentifyingTextEncodings() {
		t.Run(encoding, func(t *testing.T) {
			dir := t.TempDir()
			raw := testutil.EncodeTextFixture(t, "before old after\n", encoding)
			testutil.FailErr(t, "write fixture", os.WriteFile(filepath.Join(dir, "document.txt"), raw, 0o644))
			preview, err := settledReplacePreview(context.Background(), ReplacePreviewRequest{
				Query: TextExpr{Text: "old"}, Replacement: "new",
				Roots: []CodeRoot{{ProjectID: "p1", RootID: "r1", Path: dir}},
			})
			testutil.FailErr(t, "preview", err)
			if len(preview.Files) != 1 || preview.Files[0].SHA256 != textfile.SHA256(raw) ||
				len(preview.Files[0].Hunks) != 1 || preview.Files[0].Hunks[0].After != "before new after" {
				t.Fatalf("preview = %+v", preview)
			}
		})
	}
}

func TestPlanReplaceSHAMismatchSkipsOtherPlans(t *testing.T) {
	p, dir := replaceFixture(t)
	rootID := p.Roots[0].ID
	prev, err := settledReplacePreview(context.Background(), ReplacePreviewRequest{
		Query:       TextExpr{Text: "old"},
		Replacement: "new",
		Roots:       []CodeRoot{{ProjectID: p.ID, RootID: rootID, Path: dir}},
	})
	testutil.FailErr(t, "preview", err)

	var aFile, bFile *ReplaceFilePreview
	for i := range prev.Files {
		switch prev.Files[i].Path {
		case "a.go":
			aFile = &prev.Files[i]
		case "b.go":
			bFile = &prev.Files[i]
		}
	}
	if aFile == nil || bFile == nil {
		t.Fatalf("missing files: %+v", prev.Files)
	}

	// Corrupt a.go on disk so its sha no longer matches.
	testutil.FailErr(t, "touch a.go", os.WriteFile(filepath.Join(dir, "a.go"), []byte("changed\n"), 0o644))

	indexes := make([]int, len(bFile.Hunks))
	for i := range bFile.Hunks {
		indexes[i] = i
	}
	result, err := PlanReplace(ReplacePlanRequest{
		Query:       TextExpr{Text: "old"},
		Replacement: "new",
		Store:       testReplaceStore{project: p},
		Files: []ReplaceApplyFile{
			{RootID: rootID, Path: "a.go", SHA256: aFile.SHA256, HunkIndexes: []int{0}},
			{RootID: rootID, Path: "b.go", SHA256: bFile.SHA256, HunkIndexes: indexes},
		},
	})
	testutil.FailErr(t, "plan", err)
	var aOut, bOut *ReplaceFileOutcome
	for i := range result.Files {
		switch result.Files[i].Path {
		case "a.go":
			aOut = &result.Files[i]
		case "b.go":
			bOut = &result.Files[i]
		}
	}
	if aOut == nil || !aOut.Skipped || aOut.Reason != "source_write_conflict" {
		t.Fatalf("a.go outcome = %+v", aOut)
	}
	if bOut == nil || !bOut.Applied {
		t.Fatalf("b.go outcome = %+v", bOut)
	}
	if len(result.Writes) != 1 || result.Writes[0].Path != "b.go" || !strings.Contains(result.Writes[0].Content, "new") {
		t.Fatalf("writes = %+v", result.Writes)
	}
}

func TestPlanReplaceKeptHunkSubset(t *testing.T) {
	p, dir := replaceFixture(t)
	rootID := p.Roots[0].ID
	testutil.FailErr(t, "rewrite a.go", os.WriteFile(filepath.Join(dir, "a.go"), []byte("one\ntwo\none\n"), 0o644))
	prev, err := settledReplacePreview(context.Background(), ReplacePreviewRequest{
		Query:       TextExpr{Text: "one"},
		Replacement: "ONE",
		Roots:       []CodeRoot{{ProjectID: p.ID, RootID: rootID, Path: dir}},
	})
	testutil.FailErr(t, "preview", err)
	var a *ReplaceFilePreview
	for i := range prev.Files {
		if prev.Files[i].Path == "a.go" {
			a = &prev.Files[i]
		}
	}
	if a == nil || len(a.Hunks) != 2 {
		t.Fatalf("want 2 hunks, got %+v", a)
	}
	result, err := PlanReplace(ReplacePlanRequest{
		Query:       TextExpr{Text: "one"},
		Replacement: "ONE",
		Store:       testReplaceStore{project: p},
		Files: []ReplaceApplyFile{
			{RootID: rootID, Path: "a.go", SHA256: a.SHA256, HunkIndexes: []int{0}},
		},
	})
	testutil.FailErr(t, "plan", err)
	if !result.Files[0].Applied || result.Files[0].Matches != 1 {
		t.Fatalf("outcome = %+v", result.Files[0])
	}
	if len(result.Writes) != 1 || result.Writes[0].Content != "ONE\ntwo\none\n" {
		t.Fatalf("writes = %+v", result.Writes)
	}
}

func TestPlanReplacePreservesSelfIdentifyingEncodings(t *testing.T) {
	for _, encoding := range testutil.SelfIdentifyingTextEncodings() {
		t.Run(encoding, func(t *testing.T) {
			p, dir := replaceFixture(t)
			rootID := p.Roots[0].ID
			disk := testutil.EncodeTextFixture(t, "old\n", encoding)
			path := filepath.Join(dir, "wide.txt")
			testutil.FailErr(t, "write fixture", os.WriteFile(path, disk, 0o644))

			read, err := projectsource.ReadProjectSource(p, projectsource.SourceReadRequest{Path: "wide.txt", RootID: rootID})
			testutil.FailErr(t, "read fixture", err)
			result, err := PlanReplace(ReplacePlanRequest{
				Query:       TextExpr{Text: "old"},
				Replacement: "new",
				Store:       testReplaceStore{project: p},
				Files: []ReplaceApplyFile{{
					RootID: rootID, Path: "wide.txt", SHA256: read.SHA256, HunkIndexes: []int{0},
				}},
			})
			testutil.FailErr(t, "plan replace", err)
			if len(result.Files) != 1 || !result.Files[0].Applied {
				t.Fatalf("replace result = %+v", result)
			}
			want := testutil.EncodeTextFixture(t, "new\n", encoding)
			if len(result.Writes) != 1 || !bytes.Equal(result.Writes[0].Before, disk) ||
				!bytes.Equal(result.Writes[0].After, want) || result.Writes[0].AfterSHA256 != textfile.SHA256(want) {
				t.Fatalf("planned write = %+v", result.Writes)
			}
		})
	}
}

func TestPreviewReplaceRegexCapture(t *testing.T) {
	p, dir := replaceFixture(t)
	rootID := p.Roots[0].ID
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "a.go"), []byte("v1\nv2\n"), 0o644))
	prev, err := settledReplacePreview(context.Background(), ReplacePreviewRequest{
		Query:       TextExpr{Text: `v(\d+)`},
		Replacement: "V$1",
		Flags:       MatchFlags{Regex: true},
		Roots:       []CodeRoot{{ProjectID: p.ID, RootID: rootID, Path: dir}},
	})
	testutil.FailErr(t, "preview", err)
	var a *ReplaceFilePreview
	for i := range prev.Files {
		if prev.Files[i].Path == "a.go" {
			a = &prev.Files[i]
		}
	}
	if a == nil || len(a.Hunks) < 1 {
		t.Fatalf("hunks = %+v", a)
	}
	if a.Hunks[0].After != "V1" {
		t.Fatalf("after = %q", a.Hunks[0].After)
	}
}

func TestPreviewReplaceMultiLineLiteral(t *testing.T) {
	p, dir := replaceFixture(t)
	rootID := p.Roots[0].ID
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "a.go"), []byte("alpha\nbeta\ngamma\n"), 0o644))
	prev, err := settledReplacePreview(context.Background(), ReplacePreviewRequest{
		Query:       TextExpr{Text: "alpha\nbeta"},
		Replacement: "one",
		Flags:       MatchFlags{CaseSensitive: true},
		Roots:       []CodeRoot{{ProjectID: p.ID, RootID: rootID, Path: dir}},
	})
	testutil.FailErr(t, "preview", err)
	var a *ReplaceFilePreview
	for i := range prev.Files {
		if prev.Files[i].Path == "a.go" {
			a = &prev.Files[i]
		}
	}
	if a == nil || len(a.Hunks) != 1 {
		t.Fatalf("hunks = %+v", a)
	}
	h := a.Hunks[0]
	if h.Line != 1 || h.EndLine != 2 || h.Before != "alpha\nbeta" || h.After != "one" {
		t.Fatalf("hunk = %+v", h)
	}
	result, err := PlanReplace(ReplacePlanRequest{
		Query:       TextExpr{Text: "alpha\nbeta"},
		Replacement: "one",
		Flags:       MatchFlags{CaseSensitive: true},
		Store:       testReplaceStore{project: p},
		Files: []ReplaceApplyFile{
			{RootID: rootID, Path: "a.go", SHA256: a.SHA256, HunkIndexes: []int{0}},
		},
	})
	testutil.FailErr(t, "plan", err)
	if !result.Files[0].Applied || len(result.Writes) != 1 || result.Writes[0].Content != "one\ngamma\n" {
		t.Fatalf("result = %+v", result)
	}
}

func TestPreviewReplaceMultiLineRegex(t *testing.T) {
	p, dir := replaceFixture(t)
	rootID := p.Roots[0].ID
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "a.go"), []byte("keep\nstart\nmid\nend\nkeep\n"), 0o644))
	prev, err := settledReplacePreview(context.Background(), ReplacePreviewRequest{
		Query:       TextExpr{Text: `(?s)start.*end`},
		Replacement: "gone",
		Flags:       MatchFlags{Regex: true},
		Roots:       []CodeRoot{{ProjectID: p.ID, RootID: rootID, Path: dir}},
	})
	testutil.FailErr(t, "preview", err)
	var a *ReplaceFilePreview
	for i := range prev.Files {
		if prev.Files[i].Path == "a.go" {
			a = &prev.Files[i]
		}
	}
	if a == nil || len(a.Hunks) != 1 {
		t.Fatalf("hunks = %+v", a)
	}
	h := a.Hunks[0]
	if h.Line != 2 || h.EndLine != 4 || h.After != "gone" || h.Before != "start\nmid\nend" {
		t.Fatalf("hunk = %+v", h)
	}
}

func TestPreviewReplaceLineAnchorsStayPerLine(t *testing.T) {
	p, dir := replaceFixture(t)
	rootID := p.Roots[0].ID
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "a.go"), []byte("top\nfoo mid\nfoo end\n"), 0o644))
	prev, err := settledReplacePreview(context.Background(), ReplacePreviewRequest{
		Query:       TextExpr{Text: `^foo`},
		Replacement: "bar",
		Flags:       MatchFlags{Regex: true},
		Roots:       []CodeRoot{{ProjectID: p.ID, RootID: rootID, Path: dir}},
	})
	testutil.FailErr(t, "preview", err)
	var a *ReplaceFilePreview
	for i := range prev.Files {
		if prev.Files[i].Path == "a.go" {
			a = &prev.Files[i]
		}
	}
	if a == nil || len(a.Hunks) != 2 {
		t.Fatalf("want line-anchored matches on both lines, got %+v", a)
	}
	if a.Hunks[0].Line != 2 || a.Hunks[1].Line != 3 {
		t.Fatalf("hunk lines = %+v", a.Hunks)
	}
}

func TestPreviewReplaceContextClassification(t *testing.T) {
	p, dir := replaceFixture(t)
	rootID := p.Roots[0].ID
	src := "package a\n\n// old comment\nconst S = \"old text\"\nvar old = 1\n"
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "a.go"), []byte(src), 0o644))
	prev, err := settledReplacePreview(context.Background(), ReplacePreviewRequest{
		Query:       TextExpr{Text: "old"},
		Replacement: "new",
		Flags:       MatchFlags{CaseSensitive: true, WholeWord: true},
		Roots:       []CodeRoot{{ProjectID: p.ID, RootID: rootID, Path: dir}},
	})
	testutil.FailErr(t, "preview", err)
	var a *ReplaceFilePreview
	for i := range prev.Files {
		if prev.Files[i].Path == "a.go" {
			a = &prev.Files[i]
		}
	}
	if a == nil || len(a.Hunks) != 3 {
		t.Fatalf("hunks = %+v", a)
	}
	wantContexts := []api.SearchReplaceHunkContext{
		api.SearchReplaceContextCommentOrString,
		api.SearchReplaceContextCommentOrString,
		api.SearchReplaceContextCode,
	}
	for i, h := range a.Hunks {
		if h.Context != wantContexts[i] {
			t.Fatalf("hunk %d (line %d) context = %q, want %q", i, h.Line, h.Context, wantContexts[i])
		}
	}
}

type stubReplaceStore map[string]struct {
	read ReplaceContentRead
	err  error
}

func (s stubReplaceStore) ReadReplaceContent(_, path string) (ReplaceContentRead, error) {
	entry := s[path]
	return entry.read, entry.err
}

func TestPlanReplaceSkipReasons(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	store := stubReplaceStore{
		"binary.txt":       {read: ReplaceContentRead{Binary: true, SHA256: sha}},
		"truncated.txt":    {read: ReplaceContentRead{Truncated: true, SHA256: sha}},
		"missing-sha.txt":  {read: ReplaceContentRead{Content: "old", Encoding: textfile.UTF8}},
		"no-hunks.txt":     {read: ReplaceContentRead{Content: "old", SHA256: sha, Encoding: textfile.UTF8}},
		"utf16.txt":        {read: ReplaceContentRead{Content: "old", SHA256: sha, Encoding: textfile.UTF16LE}},
		"nul-before.txt":   {read: ReplaceContentRead{Content: "old\x00", SHA256: sha, Encoding: textfile.UTF8}},
		"bad-encoding.txt": {read: ReplaceContentRead{Content: "old", SHA256: sha, Encoding: "bogus-enc"}},
		"oversize-pre.txt": {read: ReplaceContentRead{Content: "old" + strings.Repeat("a", replaceReadMaxBytes), SHA256: sha, Encoding: textfile.UTF8}},
		"err-conflict.go":  {err: ErrReplaceWriteConflict},
		"err-large.go":     {err: ErrReplaceTooLarge},
		"err-binary.go":    {err: ErrReplaceBinary},
		"err-missing.go":   {err: ErrReplaceNotFound},
		"err-denied.go":    {err: ErrReplacePathDenied},
		"err-io.go":        {err: errors.New("disk offline")},
	}
	cases := []struct {
		name        string
		file        ReplaceApplyFile
		replacement string
		want        api.SearchReplaceSkipReason
	}{
		{"binary read", ReplaceApplyFile{RootID: "r1", Path: "binary.txt", SHA256: sha, HunkIndexes: []int{0}}, "new", api.SearchReplaceSkipBinary},
		{"truncated read", ReplaceApplyFile{RootID: "r1", Path: "truncated.txt", SHA256: sha, HunkIndexes: []int{0}}, "new", api.SearchReplaceSkipTooLarge},
		{"absent read sha fails closed", ReplaceApplyFile{RootID: "r1", Path: "missing-sha.txt", SHA256: sha, HunkIndexes: []int{0}}, "new", api.SearchReplaceSkipWriteConflict},
		{"no hunks selected", ReplaceApplyFile{RootID: "r1", Path: "no-hunks.txt", SHA256: sha, HunkIndexes: []int{99}}, "new", api.SearchReplaceSkipNoHunksSelected},
		{"before binary content", ReplaceApplyFile{RootID: "r1", Path: "nul-before.txt", SHA256: sha, HunkIndexes: []int{0}}, "new", api.SearchReplaceSkipBinary},
		{"before unsupported encoding", ReplaceApplyFile{RootID: "r1", Path: "bad-encoding.txt", SHA256: sha, HunkIndexes: []int{0}}, "new", api.SearchReplaceSkipWriteFailed},
		{"before oversize utf-8", ReplaceApplyFile{RootID: "r1", Path: "oversize-pre.txt", SHA256: sha, HunkIndexes: []int{0}}, "new", api.SearchReplaceSkipTooLarge},
		{"after oversize utf-8 text", ReplaceApplyFile{RootID: "r1", Path: "no-hunks.txt", SHA256: sha, HunkIndexes: []int{0}}, strings.Repeat("x", replaceReadMaxBytes+1), api.SearchReplaceSkipTooLarge},
		{"after oversize utf-16 raw bytes", ReplaceApplyFile{RootID: "r1", Path: "utf16.txt", SHA256: sha, HunkIndexes: []int{0}}, strings.Repeat("x", replaceReadMaxBytes/2+1), api.SearchReplaceSkipTooLarge},
		{"after binary replacement", ReplaceApplyFile{RootID: "r1", Path: "no-hunks.txt", SHA256: sha, HunkIndexes: []int{0}}, "new\x00", api.SearchReplaceSkipBinary},
		{"store write conflict", ReplaceApplyFile{RootID: "r1", Path: "err-conflict.go", SHA256: sha, HunkIndexes: []int{0}}, "new", api.SearchReplaceSkipWriteConflict},
		{"store too large", ReplaceApplyFile{RootID: "r1", Path: "err-large.go", SHA256: sha, HunkIndexes: []int{0}}, "new", api.SearchReplaceSkipTooLarge},
		{"store binary", ReplaceApplyFile{RootID: "r1", Path: "err-binary.go", SHA256: sha, HunkIndexes: []int{0}}, "new", api.SearchReplaceSkipBinary},
		{"store not found", ReplaceApplyFile{RootID: "r1", Path: "err-missing.go", SHA256: sha, HunkIndexes: []int{0}}, "new", api.SearchReplaceSkipNotFound},
		{"store path denied", ReplaceApplyFile{RootID: "r1", Path: "err-denied.go", SHA256: sha, HunkIndexes: []int{0}}, "new", api.SearchReplaceSkipPathDenied},
		{"store unexpected error", ReplaceApplyFile{RootID: "r1", Path: "err-io.go", SHA256: sha, HunkIndexes: []int{0}}, "new", api.SearchReplaceSkipWriteFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := PlanReplace(ReplacePlanRequest{
				Query:       TextExpr{Text: "old"},
				Replacement: tc.replacement,
				Store:       store,
				Files:       []ReplaceApplyFile{tc.file},
			})
			testutil.FailErr(t, "plan replace", err)
			if len(res.Files) != 1 || !res.Files[0].Skipped || res.Files[0].Reason != tc.want || len(res.Writes) != 0 {
				t.Fatalf("outcome = %+v (writes=%d), want skipped with reason %q", res.Files, len(res.Writes), tc.want)
			}
		})
	}
}
