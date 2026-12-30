package search

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/textutil"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestReadtagsErrorPathsAndInputSelection(t *testing.T) {
	t.Parallel()
	h := newHarness(t, map[string]string{
		"main.go": "package main\nfunc Hello() {}\n",
	})

	// Missing implicit tags file -> status 1 with diagnostic.
	r := h.exec("", "readtags", "-l")
	if r.result.Status != 1 || !strings.Contains(r.stderr, "cannot open tag file") {
		t.Fatalf("missing implicit tags: status=%d stderr=%q", r.result.Status, r.stderr)
	}

	// Missing explicit tags file -> status 1 with diagnostic.
	r = h.exec("", "readtags", "-t", "missing.tags", "-l")
	if r.result.Status != 1 || !strings.Contains(r.stderr, "missing.tags") {
		t.Fatalf("missing explicit tags: status=%d stderr=%q", r.result.Status, r.stderr)
	}

	// --project-tags combined with -t FILE -> rejected BEFORE opening either input.
	r = h.exec("", "readtags", "--project-tags", "-t", "nonexistent.tags", "-l")
	if r.result.Status != 1 || !strings.Contains(r.stderr, "cannot be combined") {
		t.Fatalf("conflict --project-tags + -t FILE: status=%d stderr=%q", r.result.Status, r.stderr)
	}

	// --project-tags combined with -t - -> rejected BEFORE opening either input.
	r = h.exec("foo\ta.go\t1\n", "readtags", "--project-tags", "-t", "-", "-l")
	if r.result.Status != 1 || !strings.Contains(r.stderr, "cannot be combined") {
		t.Fatalf("conflict --project-tags + -t -: status=%d stderr=%q", r.result.Status, r.stderr)
	}

	// No action specified -> status 1.
	r = h.exec("", "readtags", "--project-tags")
	if r.result.Status != 1 || !strings.Contains(r.stderr, "no action specified") {
		t.Fatalf("no action: status=%d stderr=%q", r.result.Status, r.stderr)
	}
}

func TestReadtagsProjectTagsAnswerLikeTheirWrittenFile(t *testing.T) {
	t.Parallel()
	h := newHarness(t, map[string]string{
		"pkg/alpha.go": "package pkg\n\ntype SearchSource struct{}\n\nfunc BuildIndex() {}\n",
		"pkg/beta.go":  "package pkg\n\nfunc BuildIndex() {}\n\nfunc Helper() {}\n",
	})
	cat := sourcecatalog.NewIn(t.TempDir())
	t.Cleanup(func() { _ = cat.Drain(context.Background()) })
	h.owners.Catalog = cat

	// Verify single read-only effect mode.
	mode, ok := h.owners.SelectMode(requestFor(h, "readtags", "--project-tags", "-l").Argv)
	if !ok || mode != "always" {
		t.Fatalf("SelectMode = (%q, %v), want (always, true)", mode, ok)
	}

	// -D exposes Painted Wolf Code provenance pseudo-tags.
	rPseudo := h.exec("", "readtags", "--project-tags", "-D")
	if rPseudo.err != nil || rPseudo.result.Status != 0 {
		t.Fatalf("--project-tags -D failed: status=%d err=%v stderr=%q", rPseudo.result.Status, rPseudo.err, rPseudo.stderr)
	}
	for _, want := range []string{
		"!_TAG_FILE_FORMAT\t2\t",
		"!_TAG_FILE_SORTED\t1\t",
		"!_TAG_PROGRAM_NAME\tPainted Wolf Code\t//",
		"!_TAG_PROC_CWD\t",
	} {
		if !strings.Contains(rPseudo.stdout, want) {
			t.Fatalf("--project-tags -D missing %q in:\n%s", want, rPseudo.stdout)
		}
	}

	// Materialize full generated tags (-P -ne -l) into a real tags file and verify
	// that generated queries match the materialized tags byte for byte.
	rAll := h.exec("", "readtags", "--project-tags", "-P", "-ne", "-l")
	if rAll.err != nil || rAll.result.Status != 0 {
		t.Fatalf("--project-tags -P -ne -l failed: status=%d err=%v stderr=%q", rAll.result.Status, rAll.err, rAll.stderr)
	}
	matPath := filepath.Join(h.root, "materialized.tags")
	testutil.FailErr(t, "write materialized tags", os.WriteFile(matPath, []byte(rAll.stdout), 0o644))

	queries := [][]string{
		{"-ne", "-l"},
		{"-ne", "BuildIndex"},
		{"-p", "-ne", "Search"},
		{"-i", "-ne", "helper"},
		{"-F", `(list $input ":" $line " " $name " [" $kind "]" #t)`, "-l"},
		{"-Q", `(eq? $kind "type")`, "-ne", "-l"},
		{"-S", `(*- (<> $name &name))`, "-ne", "-l"},
	}
	for _, q := range queries {
		genRun := h.exec("", append([]string{"readtags", "--project-tags"}, q...)...)
		matRun := h.exec("", append([]string{"readtags", "-t", "materialized.tags"}, q...)...)
		if genRun.err != nil || matRun.err != nil {
			t.Fatalf("query %v err: gen=%v mat=%v", q, genRun.err, matRun.err)
		}
		if genRun.stdout != matRun.stdout || genRun.result.Status != matRun.result.Status {
			t.Fatalf("generated vs materialized mismatch for %v:\ngen: %q\nmat: %q", q, genRun.stdout, matRun.stdout)
		}
	}

	// Subdirectory cwd emits paths relative to cwd.
	h.cwd = "pkg"
	rSub := h.exec("", "readtags", "--project-tags", "-ne", "Helper")
	if rSub.err != nil || rSub.result.Status != 0 {
		t.Fatalf("subdir --project-tags failed: status=%d err=%v stderr=%q", rSub.result.Status, rSub.err, rSub.stderr)
	}
	wantSub := "Helper\tbeta.go\t5;\"\tkind:function\tline:5\n"
	if rSub.stdout != wantSub {
		t.Fatalf("subdir output = %q, want %q", rSub.stdout, wantSub)
	}
}

func TestReadtagsProjectTagsOutsideAttachedCheckout(t *testing.T) {
	t.Parallel()
	h := newHarness(t, map[string]string{
		"main.go": "package main\nfunc Main() {}\n",
	})
	outsideDir := t.TempDir()
	resolvedOutside, err := filepath.EvalSymlinks(outsideDir)
	testutil.FailErr(t, "eval outside symlinks", err)
	h.tc.Source.Roots = []projectroot.RootRef{{ID: "ext", Path: resolvedOutside, External: true}}
	paths, err := projectpaths.NewProgramPaths(t.Context(), h.boundary, h.tc, resolvedOutside)
	testutil.FailErr(t, "bind outside cwd", err)

	req := requestFor(h, "readtags", "--project-tags", "-l")
	var stdout, stderr bytes.Buffer
	res, runErr := invokeSearch(h.owners, t.Context(), h.tc, paths, h.dispatch, req, commandprogram.Streams{
		Output: &stdout,
		Error:  &stderr,
	})
	if runErr != nil {
		t.Fatalf("unexpected error: %v", runErr)
	}
	if res.Status != 1 || !strings.Contains(stderr.String(), "unavailable outside an attached project checkout") {
		t.Fatalf("outside checkout: status=%d stderr=%q", res.Status, stderr.String())
	}
}

// A term that only one side has is either taught and refused, or never taught.
func TestEveryDeclaredReadtagsTermIsImplemented(t *testing.T) {
	t.Parallel()
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "language catalog", err)
	declared := map[string]bool{}
	for _, command := range catalog.Commands {
		if command.Name != "readtags" {
			continue
		}
		for _, term := range command.Expressions.Terms {
			for _, name := range term.Names {
				declared[name] = true
				// The evaluator reads & as the $ term of the second tag.
				if _, ok := rtOperators[name]; !ok && name != "&" {
					t.Errorf("%s has no implementation", name)
				}
			}
		}
	}
	for name := range rtOperators {
		if !declared[name] {
			t.Errorf("%s is implemented but not declared", name)
		}
	}
}

func TestReadtagsExprBoundsAndCancellation(t *testing.T) {
	t.Parallel()
	h := newHarness(t, map[string]string{
		"tags": "Alpha\ta.go\t10;\"\tkind:function\tline:10\nBeta\tb.go\t20;\"\tkind:variable\tline:20\n",
	})

	// 1. Nesting depth: at limit succeeds, over limit refuses.
	h.owners.overrides = map[string]int64{"readtags_expr_depth": 3}
	atDepth := h.exec("", "readtags", "-Q", `(and (or (eq? $name "Alpha")))`, "-l")
	if atDepth.err != nil || atDepth.result.Status != 0 || !strings.Contains(atDepth.stdout, "Alpha") {
		t.Fatalf("at-limit depth failed: status=%d err=%v out=%q", atDepth.result.Status, atDepth.err, atDepth.stdout)
	}
	overDepth := h.exec("", "readtags", "-Q", `(and (or (not (eq? $name "Beta"))))`, "-l")
	overDepth.refused(t, "over-limit depth", "COMMAND_LIMIT_EXCEEDED")

	// 2. Token bytes: at limit succeeds, over limit refuses.
	h.owners.overrides = map[string]int64{"readtags_expr_token_bytes": 5}
	atTok := h.exec("", "readtags", "-Q", `$name`, "-l")
	if atTok.err != nil || atTok.result.Status != 0 {
		t.Fatalf("at-limit token failed: status=%d err=%v", atTok.result.Status, atTok.err)
	}
	overTok := h.exec("", "readtags", "-Q", `$input`, "-l")
	overTok.refused(t, "over-limit token bytes", "COMMAND_LIMIT_EXCEEDED")

	// 3. AST nodes: at limit succeeds, over limit refuses.
	h.owners.overrides = map[string]int64{"readtags_expr_nodes": 4}
	atNodes := h.exec("", "readtags", "-Q", `(eq? $name "Alpha")`, "-l")
	if atNodes.err != nil || atNodes.result.Status != 0 {
		t.Fatalf("at-limit nodes failed: status=%d err=%v", atNodes.result.Status, atNodes.err)
	}
	overNodes := h.exec("", "readtags", "-Q", `(and (eq? $name "Alpha"))`, "-l")
	overNodes.refused(t, "over-limit nodes", "COMMAND_LIMIT_EXCEEDED")

	// 4. Input bytes cap: over limit refuses.
	h.owners.overrides = map[string]int64{"readtags_input_bytes": 16}
	overInput := h.exec("", "readtags", "-l")
	overInput.refused(t, "over-limit input bytes", "COMMAND_LIMIT_EXCEEDED")

	// 5. Cancellation returns ProducerInterrupted (status 130).
	h.owners.overrides = nil
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	req := requestFor(h, "readtags", "-l")
	var stdout, stderr bytes.Buffer
	res, err := invokeSearch(h.owners, cancelCtx, h.tc, mustPaths(t, h), h.dispatch, req, commandprogram.Streams{
		Output: &stdout,
		Error:  &stderr,
	})
	if err == nil || res.Terminal != toolcontract.ProducerInterrupted || res.Status != 130 {
		t.Fatalf("cancelled run: res=%+v err=%v", res, err)
	}
}

type recordingSpillStorage struct {
	mu          sync.Mutex
	inner       textutil.SpillStorage
	created     int
	removed     int
	framedBytes int64
	records     int
	failAfter   int // >0 fails Create on the Nth call
}

func (s *recordingSpillStorage) Create(ctx context.Context) (textutil.SpillRun, error) {
	s.mu.Lock()
	s.created++
	n := s.created
	fail := s.failAfter > 0 && n >= s.failAfter
	s.mu.Unlock()
	if fail {
		s.mu.Lock()
		s.created--
		s.mu.Unlock()
		return nil, errors.New("injected spill create failure")
	}
	run, err := s.inner.Create(ctx)
	if err != nil {
		return nil, err
	}
	return &recordingSpillRun{SpillRun: run, parent: s}, nil
}

type recordingSpillRun struct {
	textutil.SpillRun
	parent  *recordingSpillStorage
	removed bool
}

func (r *recordingSpillRun) WriteRecord(payload []byte) error {
	if err := r.SpillRun.WriteRecord(payload); err != nil {
		return err
	}
	r.parent.mu.Lock()
	defer r.parent.mu.Unlock()
	r.parent.framedBytes += textutil.SpilledRecordBytes(payload)
	r.parent.records++
	if bytes.Contains(payload, []byte("<&>")) {
		r.parent.literalRecords++
	}
	return nil
}

func (r *recordingSpillRun) Remove() error {
	r.parent.mu.Lock()
	if !r.removed {
		r.removed = true
		r.parent.removed++
	}
	r.parent.mu.Unlock()
	return r.SpillRun.Remove()
}

func TestReadtagsProgramMemoryAndSpillSort(t *testing.T) {
	t.Parallel()
	// Build 60 tags with duplicate keys to verify stable tie-preserving k-way spill merge.
	var buf strings.Builder
	buf.WriteString("!_TAG_FILE_FORMAT\t2\t/extended/\n!_TAG_FILE_SORTED\t0\t/unsorted/\n")
	for i := 59; i >= 0; i-- {
		key := fmt.Sprintf("key<&>%02d", i%10)
		fmt.Fprintf(&buf, "%s\tf%02d.go\t%d;\"\tkind:function\tline:%d\n", key, i, i+1, i+1)
	}
	h := newHarness(t, map[string]string{
		"tags": buf.String(),
	})

	// 1. ProgramMemory metering: verify Peak > 0 and InUse == 0 after completion.
	mem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 8 << 20, State: 8 << 20})
	testutil.FailErr(t, "new program memory", err)
	h.owners.Revisions.Memory = mem

	inMemRun := h.exec("", "readtags", "-S", `(<> $name &name)`, "-ne", "-l")
	if inMemRun.err != nil || inMemRun.result.Status != 0 {
		t.Fatalf("in-memory sort failed: status=%d err=%v stderr=%q", inMemRun.result.Status, inMemRun.err, inMemRun.stderr)
	}
	if mem.Peak().Working == 0 {
		t.Fatal("expected ProgramMemory Peak().Working > 0 during readtags execution")
	}
	if mem.InUse().Working != 0 {
		t.Fatalf("leaked ProgramMemory working bytes: %d", mem.InUse().Working)
	}

	// 2. Managed SpillStorage k-way merge sort when sort_memory_bytes is small.
	baseSpills := &textutil.Spills{}
	t.Cleanup(func() { _ = baseSpills.Close() })
	rec := &recordingSpillStorage{inner: baseSpills}
	h.owners.Spills = rec
	h.owners.overrides = map[string]int64{"sort_memory_bytes": 2048}

	spillRun := h.exec("", "readtags", "-S", `(<> $name &name)`, "-ne", "-l")
	if spillRun.err != nil || spillRun.result.Status != 0 {
		t.Fatalf("spill sort failed: status=%d err=%v stderr=%q", spillRun.result.Status, spillRun.err, spillRun.stderr)
	}
	if spillRun.stdout != inMemRun.stdout {
		t.Fatalf("spill sort output differs from in-memory stable sort:\nspill:\n%s\ninmem:\n%s", spillRun.stdout, inMemRun.stdout)
	}
	if rec.created < 2 {
		t.Fatalf("expected >= 2 spill runs, got %d", rec.created)
	}
	if rec.removed != rec.created {
		t.Fatalf("spill runs leaked: created=%d removed=%d", rec.created, rec.removed)
	}
	if mem.InUse().Working != 0 {
		t.Fatalf("leaked ProgramMemory after spill sort: %d", mem.InUse().Working)
	}

	if rec.records != 60 || !strings.Contains(spillRun.stdout, "key<&>") {
		t.Fatalf("expected all 60 spilled tag records and literal output, got %d", rec.records)
	}
	// The spill budget counts the bytes actually written, including record framing.
	required := rec.framedBytes
	h.owners.overrides["spill_bytes"] = required
	exact := h.exec("", "readtags", "-S", `(<> $name &name)`, "-ne", "-l")
	if exact.err != nil || exact.result.Status != 0 || exact.stdout != inMemRun.stdout {
		t.Fatalf("spill at %d bytes failed: status=%d err=%v stderr=%q", required, exact.result.Status, exact.err, exact.stderr)
	}
	h.owners.overrides["spill_bytes"] = required - 1
	below := h.exec("", "readtags", "-S", `(<> $name &name)`, "-ne", "-l")
	below.refused(t, "one byte below framed spill size", "COMMAND_LIMIT_EXCEEDED")
	delete(h.owners.overrides, "spill_bytes")
	if rec.created != rec.removed || mem.InUse().Working != 0 {
		t.Fatal("spill budget check leaked runs or working memory")
	}

	// 3. Spill-failure cleanup: inject failure on 2nd spill run and verify 1st run & memory are cleaned up.
	recFail := &recordingSpillStorage{inner: baseSpills, failAfter: 2}
	h.owners.Spills = recFail
	failRun := h.exec("", "readtags", "-S", `(<> $name &name)`, "-ne", "-l")
	if failRun.err == nil {
		t.Fatal("expected error from injected spill failure")
	}
	if recFail.created != 1 || recFail.removed != 1 {
		t.Fatalf("spill failure leaked runs: created=%d removed=%d", recFail.created, recFail.removed)
	}
	if mem.InUse().Working != 0 {
		t.Fatalf("leaked ProgramMemory after spill failure: %d", mem.InUse().Working)
	}

	// 4. ProgramMemory over-limit refusal on concrete input.
	tinyMem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 128, State: 1024})
	testutil.FailErr(t, "tiny program memory", err)
	h.owners.Revisions.Memory = tinyMem
	h.owners.overrides = nil
	overMem := h.exec("", "readtags", "-l")
	overMem.refused(t, "over-limit ProgramMemory", "COMMAND_LIMIT_EXCEEDED")
	if tinyMem.InUse().Working != 0 {
		t.Fatalf("leaked ProgramMemory on refusal: %d", tinyMem.InUse().Working)
	}
}

func TestReadtagsSortPreservesNonUTF8Bytes(t *testing.T) {
	var buf strings.Builder
	// Distinct invalid UTF-8 byte sequences in both tag names and extension values:
	// JSON serialization would collapse these to U+FFFD, altering sort order and output.
	suffixes := []string{"\xff", "\xfe", "\x80", "\x81", "\xc0\xaf", "\xf5\x80"}
	for i := range 48 {
		suf := suffixes[i%len(suffixes)]
		fmt.Fprintf(&buf, "sym_%s_%02d\tfile_%s.go\t/^func %02d$/;\t\"\tf\text:val_%s_%02d\n", suf, i, suf, i, suf, i)
	}
	h := newHarness(t, map[string]string{"tags": buf.String()})

	inMem := h.exec("", "readtags", "-S", `(<> $name &name)`, "-ne", "-l")
	if inMem.err != nil || inMem.result.Status != 0 {
		t.Fatalf("in-memory sort failed: status=%d err=%v stderr=%q", inMem.result.Status, inMem.err, inMem.stderr)
	}

	h.owners.overrides = map[string]int64{"sort_memory_bytes": 512}
	smallLimit := h.exec("", "readtags", "-S", `(<> $name &name)`, "-ne", "-l")
	if smallLimit.err != nil || smallLimit.result.Status != 0 {
		t.Fatalf("small-limit sort failed: status=%d err=%v stderr=%q", smallLimit.result.Status, smallLimit.err, smallLimit.stderr)
	}
	if smallLimit.stdout != inMem.stdout {
		t.Fatalf("small-limit sort altered non-UTF-8 bytes or order (len small=%d, inmem=%d)", len(smallLimit.stdout), len(inMem.stdout))
	}
	if !strings.Contains(smallLimit.stdout, "sym_\xff_") || !strings.Contains(smallLimit.stdout, "sym_\xfe_") {
		t.Fatal("raw non-UTF-8 bytes were not preserved in readtags output")
	}
}

func TestReadtagsComputedRegexScratchBounded(t *testing.T) {
	var buf strings.Builder
	const total = 10000
	for i := range total {
		fmt.Fprintf(&buf, "sym_%05d\tf.go\t1;\"\tf\n", i)
	}
	h := newHarness(t, map[string]string{"tags": buf.String()})
	mem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 8 << 20, State: 8 << 20})
	testutil.FailErr(t, "new program memory", err)
	h.owners.Revisions.Memory = mem

	res := h.exec("", "readtags", "-Q", `((string->regexp (regexp-quote $name)) $name)`, "-l")
	if res.err != nil || res.result.Status != 0 {
		t.Fatalf("computed regex filter failed: status=%d err=%v stderr=%q", res.result.Status, res.err, res.stderr)
	}
	if got := strings.Count(res.stdout, "\n"); got != total {
		t.Fatalf("matched lines = %d, want %d", got, total)
	}
	if mem.InUse().Working != 0 {
		t.Fatalf("leaked working memory: %d", mem.InUse().Working)
	}
	// Peak working memory holds the 10,000 tags plus one per-tag scratch regex,
	// never 10,000 retained compiled regexes.
	oneScratchCap := int64(total)*220 + (1 << 20)
	if mem.Peak().Working > oneScratchCap {
		t.Fatalf("Peak().Working = %d, want <= %d (regex scratch should not accumulate)", mem.Peak().Working, oneScratchCap)
	}
}

func TestReadtagsProjectTagsAboveUICaps(t *testing.T) {
	t.Parallel()
	// 55 files x 12 declarations = 660 declarations, exceeding symbolsearch.OutlineFileCap (48),
	// symbolsearch.MaxLimit (200), and projectsource.DefinitionSearchHitCap (200).
	const (
		numFiles       = 55
		declsPerFile   = 12
		wantTotalDecls = numFiles * declsPerFile
	)
	files := make(map[string]string, numFiles)
	for f := 0; f < numFiles; f++ {
		var b strings.Builder
		fmt.Fprintf(&b, "package p%02d\n\n", f)
		for d := 0; d < declsPerFile; d++ {
			fmt.Fprintf(&b, "func Decl_%02d_%02d() {}\n", f, d)
		}
		files[fmt.Sprintf("pkg/p%02d/file.go", f)] = b.String()
	}

	h := newHarness(t, files)
	cat := sourcecatalog.NewIn(t.TempDir())
	t.Cleanup(func() { _ = cat.Drain(context.Background()) })
	h.owners.Catalog = cat

	r := h.exec("", "readtags", "--project-tags", "-ne", "-l")
	if r.err != nil || r.result.Status != 0 {
		t.Fatalf("full --project-tags failed: status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
	}
	lines := strings.Split(strings.TrimSuffix(r.stdout, "\n"), "\n")
	if len(lines) != wantTotalDecls {
		t.Fatalf("got %d declarations, want all %d (no UI cap truncation)", len(lines), wantTotalDecls)
	}
	if !strings.HasPrefix(lines[0], "Decl_00_00\tpkg/p00/file.go\t3;\"\tkind:function\tline:3") {
		t.Fatalf("unexpected first line: %q", lines[0])
	}
	if !strings.HasPrefix(lines[len(lines)-1], "Decl_54_11\tpkg/p54/file.go\t14;\"\tkind:function\tline:14") {
		t.Fatalf("unexpected last line: %q", lines[len(lines)-1])
	}

	// Materialize generated project-tags and query both.
	matPath := filepath.Join(h.root, "materialized.tags")
	matHeader := "!_TAG_FILE_FORMAT\t2\t//\n!_TAG_FILE_SORTED\t1\t//\n"
	testutil.FailErr(t, "write materialized.tags", os.WriteFile(matPath, []byte(matHeader+r.stdout), 0o600))
	rPrefixProj := h.exec("", "readtags", "--project-tags", "-ne", "-p", "Decl_10_")
	rPrefixMat := h.exec("", "readtags", "-t", "materialized.tags", "-ne", "-p", "Decl_10_")
	if rPrefixProj.err != nil || rPrefixMat.err != nil || rPrefixProj.stdout != rPrefixMat.stdout {
		t.Fatalf("materialized parity mismatch: proj=(%v, %q) mat=(%v, %q)",
			rPrefixProj.err, rPrefixProj.stdout, rPrefixMat.err, rPrefixMat.stdout)
	}

	// Verify tight ProgramMemory refuses during declaration collection (RowBudget)
	// before retaining all 660 rows, and releases all working bytes cleanly.
	tightMem, memErr := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 8 << 10, State: 8 << 10})
	if memErr != nil {
		t.Fatalf("NewProgramMemory(tight project-tags): %v", memErr)
	}
	h.owners.Revisions.Memory = tightMem
	rTight := h.exec("", "readtags", "--project-tags", "-ne", "-l")
	if rTight.err == nil && rTight.result.Status == 0 {
		t.Fatalf("expected tight ProgramMemory to refuse 660 generated declarations, got status=0")
	}
	if inUse := tightMem.InUse(); inUse.Working != 0 || inUse.State != 0 {
		t.Fatalf("tight project-tags leaked ProgramMemory: inUse=%+v", inUse)
	}
}

func TestReadtagsProgramMemoryFormatterExpansionAtAndOverLimit(t *testing.T) {
	t.Parallel()
	// A 4096-byte tag name expanded 8x via nested string-append produces 32 KiB
	// plus live intermediates (16 KiB + 16 KiB) and final rendered output (32 KiB),
	// well above the ~38 KiB file-load footprint.
	longName := strings.Repeat("A", 4096)
	tagsContent := "!_TAG_FILE_FORMAT\t2\t//\n!_TAG_FILE_SORTED\t1\t//\n" +
		longName + "\ta.go\t1;\"\tkind:f\n"
	expr := `(list (string-append (string-append $name $name $name $name) (string-append $name $name $name $name)) #t)`

	// 1. Over-limit working memory (48 KiB: admits file load + AST + tag, then
	// refuses inside the expanded formatter BEFORE growing and releases all working bytes).
	hOver := newHarness(t, map[string]string{"tags": tagsContent})
	overMem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 48 << 10, State: 48 << 10})
	if err != nil {
		t.Fatalf("NewProgramMemory(over): %v", err)
	}
	hOver.owners.Revisions.Memory = overMem
	rOver := hOver.exec("", "readtags", "-t", "tags", "-F", expr, "-l")
	if rOver.err == nil && rOver.result.Status == 0 {
		t.Fatalf("expected over-limit expanded formatter to fail, got status=0 len(stdout)=%d", len(rOver.stdout))
	}
	if inUse := overMem.InUse(); inUse.Working != 0 || inUse.State != 0 {
		t.Fatalf("over-limit formatter leaked ProgramMemory: inUse=%+v", inUse)
	}

	// 2. At-limit working memory (128 KiB: admits file load + AST + tag + live
	// intermediates + final rendered output): must succeed, emit all 32768 bytes,
	// and release all working bytes.
	hAt := newHarness(t, map[string]string{"tags": tagsContent})
	atMem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 128 << 10, State: 128 << 10})
	if err != nil {
		t.Fatalf("NewProgramMemory(at): %v", err)
	}
	hAt.owners.Revisions.Memory = atMem
	rAt := hAt.exec("", "readtags", "-t", "tags", "-F", expr, "-l")
	if rAt.err != nil || rAt.result.Status != 0 {
		t.Fatalf("at-limit expanded formatter failed: status=%d err=%v stderr=%q", rAt.result.Status, rAt.err, rAt.stderr)
	}
	wantOut := strings.Repeat("A", 32768) + "\n"
	if rAt.stdout != wantOut {
		t.Fatalf("at-limit stdout len=%d, want %d", len(rAt.stdout), len(wantOut))
	}
	if inUse := atMem.InUse(); inUse.Working != 0 || inUse.State != 0 {
		t.Fatalf("at-limit formatter leaked ProgramMemory: inUse=%+v", inUse)
	}
}
