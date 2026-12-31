package search

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/textsearch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/native/textutil"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

const readtagsVersion = "6.2.0"

type readtagsOptions struct {
	version       bool
	helpExpr      string
	list          bool
	listPseudo    bool
	withPseudo    bool
	prefix        bool
	icase         bool
	extFields     bool
	lineNumber    bool
	escape        bool
	debug         bool
	tagFile       string
	hasTagFile    bool
	projectTags   bool
	overrideSort  bool
	sortMethod    tagSortType
	canonicalize  bool
	absoluteInput bool
	filter        *rtProgram
	sorter        *rtProgram
	formatter     *rtProgram
	names         []string
}

func (o readtagsOptions) lineStyle(escapeFile bool) tagLineStyle {
	return tagLineStyle{fields: o.extFields, line: o.lineNumber, escape: o.escape, escapeFile: escapeFile}
}

func (o readtagsOptions) expressions() bool {
	return o.filter != nil || o.sorter != nil || o.formatter != nil
}

func runReadtags(inv *invocation) error {
	inv.failure = 1
	ledger := newRTMemoryLedger(inv.ctx, inv.owners.Revisions.Memory)
	defer ledger.close()
	opts, err := parseReadtagsOptions(inv, ledger)
	if err != nil {
		return err
	}

	if opts.version {
		return inv.out.text(readtagsVersion + "\n")
	}
	if opts.helpExpr != "" {
		text, ok := inv.spec.Expressions.Help(opts.helpExpr)
		if !ok {
			return inv.usage(opts.helpExpr, "expected filter, sorter or formatter")
		}
		return inv.out.text(text)
	}

	// Reject --project-tags combined with -t (including -t -) BEFORE opening either input.
	if opts.projectTags && opts.hasTagFile {
		return inv.usage("--project-tags", "cannot be combined with -t/--tag-file")
	}

	// Reject combining -l/--list with NAME operands before opening input or printing pseudo-tags.
	if opts.list && len(opts.names) > 0 {
		return inv.usage("", "choose either an action: finding a tag or listing all")
	}

	if !opts.list && !opts.listPseudo && !opts.withPseudo && len(opts.names) == 0 {
		return inv.usage("", "no action specified: specify one of NAME, -l or -D")
	}

	var preNegotiated *commandprogram.TypedPipeSender
	if opts.projectTags && opts.list && !opts.listPseudo && !opts.withPseudo && !opts.canonicalize && !opts.absoluteInput && !opts.expressions() {
		sender, handled, pipeErr := tryReadtagsPreloadTypedPipeline(inv, opts)
		if pipeErr != nil || handled {
			return pipeErr
		}
		preNegotiated = sender
	}

	var pf *parsedTagFile
	if opts.projectTags {
		pf, err = loadProjectTags(inv, opts, ledger)
	} else {
		pf, err = loadConcreteTags(inv, opts, ledger)
	}
	if err != nil {
		if preNegotiated != nil {
			preNegotiated.Decline("load_error")
		}
		return err
	}

	if opts.overrideSort {
		pf.Sort = opts.sortMethod
	}

	// Print pseudo-tags for -D or -P.
	if opts.listPseudo || opts.withPseudo {
		for _, pt := range pf.PseudoTags {
			if err := inv.out.text(pt, "\n"); err != nil {
				return err
			}
		}
		if !opts.list && len(opts.names) == 0 {
			return nil
		}
	}

	if opts.debug && !opts.list && len(opts.names) > 0 {
		tagSource := "tags"
		if opts.projectTags {
			tagSource = "--project-tags"
		} else if opts.hasTagFile {
			tagSource = opts.tagFile
		}
		_, _ = fmt.Fprintf(inv.stderr, "%s: searching for %q in %q\n", inv.word(), opts.names[len(opts.names)-1], tagSource)
	}

	selected, err := selectAndTransformTags(pf, opts, ledger)
	if err != nil {
		if preNegotiated != nil {
			preNegotiated.Decline("select_error")
		}
		return err
	}

	// When streaming generated project tags into a private fzf pipe without
	// custom postprocessors, attempt typed field/subsequence pushdown.
	if opts.projectTags && !opts.listPseudo && !opts.withPseudo && !opts.expressions() {
		handled, pipeErr := tryReadtagsTypedPipeline(inv, opts, selected, ledger, preNegotiated)
		if pipeErr != nil || handled {
			return pipeErr
		}
	} else if preNegotiated != nil {
		preNegotiated.Decline("ineligible_options")
	}
	return emitReadtagsResults(inv, opts, ledger, selected, pf.fileEscaped())
}

// emitReadtagsResults filters, orders and prints the selected tags. Without a
// sorter every tag is printed before the next one is judged, so what precedes a
// failing tag is already out.
func emitReadtagsResults(inv *invocation, opts readtagsOptions, ledger *rtMemoryLedger, selected []tagEntry, fileEscaped bool) error {
	keep := func(tagEntry) (bool, error) { return true, nil }
	if opts.filter != nil {
		filter := newRTEvaluator(inv, opts.filter, ledger)
		keep = func(e tagEntry) (bool, error) {
			defer filter.releaseScratch()
			value, err := filter.run(&e, nil)
			return value.truthy(), err
		}
	}
	style := opts.lineStyle(fileEscaped)
	emit := func(e tagEntry) error {
		release, err := ledger.reserve(tagLineLen(e, style))
		if err != nil {
			return err
		}
		defer release()
		return inv.out.text(formatTagLine(e, style))
	}
	if opts.formatter != nil {
		formatter := newRTEvaluator(inv, opts.formatter, ledger)
		emit = func(e tagEntry) error {
			defer formatter.releaseScratch()
			value, err := formatter.run(&e, nil)
			if err != nil {
				return err
			}
			return formatter.writeFormatted(value, inv.out.text)
		}
	}

	if opts.sorter == nil {
		for _, e := range selected {
			kept, err := keep(e)
			if err == nil && kept {
				err = emit(e)
			}
			if err != nil {
				return handleReadtagsEvalErr(inv, err)
			}
		}
		return nil
	}

	kept := selected[:0]
	for _, e := range selected {
		ok, err := keep(e)
		if err != nil {
			return handleReadtagsEvalErr(inv, err)
		}
		if ok {
			kept = append(kept, e)
		}
	}
	clear(selected[len(kept):])
	selected = kept

	sorter := newRTEvaluator(inv, opts.sorter, ledger)
	err := textutil.StableSort(inv.ctx, inv.owners.Revisions.Memory, selected, func(a, b tagEntry) (int, error) {
		defer sorter.releaseScratch()
		value, err := sorter.run(&a, &b)
		if err != nil {
			return 0, err
		}
		if value.Kind != rtValInt {
			return 0, sorter.errf("unexpected-value: %s", value)
		}
		return cmp.Compare(value.Int, 0), nil
	})
	if err != nil {
		return handleReadtagsEvalErr(inv, err)
	}
	for _, e := range selected {
		if err := inv.ctx.Err(); err != nil {
			return handleReadtagsEvalErr(inv, err)
		}
		if err := emit(e); err != nil {
			return handleReadtagsEvalErr(inv, err)
		}
	}
	return nil
}

func selectAndTransformTags(pf *parsedTagFile, opts readtagsOptions, ledger *rtMemoryLedger) ([]tagEntry, error) {
	var selected []tagEntry
	addSelected := func(e tagEntry) error {
		if err := ledger.reserveHeld(tagEntryBytes(e)); err != nil {
			return err
		}
		selected = append(selected, e)
		return nil
	}
	if opts.list {
		for _, e := range pf.Tags {
			if err := addSelected(e); err != nil {
				return nil, err
			}
		}
	} else if len(opts.names) > 0 {
		query := opts.names[len(opts.names)-1]
		if err := lookupTagsByName(pf.Tags, pf.Sort, query, opts.prefix, opts.icase, addSelected); err != nil {
			return nil, err
		}
	}
	if opts.canonicalize || opts.absoluteInput {
		for i := range selected {
			selected[i].File = canonicalizeTagInput(selected[i].File, pf.ProcCwd, opts.absoluteInput)
		}
	}
	return selected, nil
}

func parseReadtagsOptions(inv *invocation, ledger *rtMemoryLedger) (readtagsOptions, error) {
	opts := readtagsOptions{
		version:       inv.flag("-v"),
		list:          inv.flag("-l"),
		listPseudo:    inv.flag("-D"),
		withPseudo:    inv.flag("-P"),
		prefix:        inv.flag("-p"),
		icase:         inv.flag("-i"),
		extFields:     inv.flag("-e"),
		lineNumber:    inv.flag("-n"),
		escape:        inv.flag("-E"),
		debug:         inv.flag("-d"),
		projectTags:   inv.flag("--project-tags"),
		canonicalize:  inv.flag("-C"),
		absoluteInput: inv.flag("-A"),
		names:         inv.argv.Operands().Values(),
	}
	if v, ok := inv.value("-H"); ok {
		opts.helpExpr = v
	}
	if v, ok := inv.value("-t"); ok {
		opts.tagFile = v
		opts.hasTagFile = true
	}

	// Expressions and sort methods are checked in the order given, repeated
	// ones too; the last of each kind counts.
	limits := readtagsLimitsFor(inv)
	for _, item := range inv.argv.Items {
		if item.Option == nil {
			continue
		}
		for _, kind := range inv.spec.Expressions.Kinds {
			if kind.Option != item.Option.Key {
				continue
			}
			program, err := compileRTProgram(inv, kind.Name, item.Option.Values[0].Value, limits, ledger)
			if err != nil {
				return opts, handleReadtagsReadErr(inv, kind.Option, err)
			}
			switch kind.Name {
			case "filter":
				opts.filter = program
			case "sorter":
				opts.sorter = program
			case "formatter":
				opts.formatter = program
			}
		}
		switch item.Option.Key {
		case "-s":
			raw := ""
			if len(item.Option.Values) > 0 {
				raw = item.Option.Values[0].Value
			}
			m, ok := parseSortMethod(raw, true)
			if !ok {
				return opts, inv.usage(raw, "invalid sort method: expected 0, 1, or 2")
			}
			opts.overrideSort = true
			opts.sortMethod = m
		case "--override-sort-detection":
			raw := ""
			if len(item.Option.Values) > 0 {
				raw = item.Option.Values[0].Value
			}
			m, ok := parseSortMethod(raw, false)
			if !ok {
				return opts, inv.usage(raw, "invalid sort method: expected unsorted, sorted, or foldcase")
			}
			opts.overrideSort = true
			opts.sortMethod = m
		}
	}
	return opts, nil
}

func parseSortMethod(raw string, allowEmpty bool) (tagSortType, bool) {
	switch raw {
	case "":
		if allowEmpty {
			return tagSorted, true
		}
		return tagUnsorted, false
	case "0", "unsorted":
		return tagUnsorted, true
	case "1", "sorted":
		return tagSorted, true
	case "2", "foldcase":
		return tagFoldSorted, true
	default:
		return tagUnsorted, false
	}
}

func readtagsLimitsFor(inv *invocation) readtagsExprLimits {
	lim := defaultReadtagsExprLimits()
	if v := inv.owners.overrides["readtags_expr_depth"]; v > 0 {
		lim.MaxDepth = int(v)
	}
	if v := inv.owners.overrides["readtags_expr_nodes"]; v > 0 {
		lim.MaxNodes = int(v)
	}
	if v := inv.owners.overrides["readtags_expr_token_bytes"]; v > 0 {
		lim.MaxTokenBytes = int(v)
	}
	if v := inv.owners.overrides["readtags_expr_string_bytes"]; v > 0 {
		lim.MaxStringBytes = int(v)
	}
	if v := inv.owners.overrides["readtags_expr_regex_bytes"]; v > 0 {
		lim.MaxRegexBytes = int(v)
	}
	return lim
}

func readtagsMaxInputBytes(inv *invocation) int64 {
	if v := inv.owners.overrides["readtags_input_bytes"]; v > 0 {
		return v
	}
	if inv.owners.ReadBytes > 0 {
		return inv.owners.ReadBytes
	}
	return defaultReadtagsMaxInputBytes
}

func handleReadtagsReadErr(inv *invocation, option string, err error) error {
	var parseErr *rtExprParseError
	if errors.As(err, &parseErr) {
		return inv.usage(option, parseErr.Error())
	}
	return handleReadtagsEvalErr(inv, err)
}

func handleReadtagsEvalErr(inv *invocation, err error) error {
	var evalErr *rtEvalError
	if errors.As(err, &evalErr) {
		_, _ = fmt.Fprintln(inv.stderr, evalErr.Error())
		inv.status = max(inv.status, inv.failure)
		return errUsage
	}
	var patErr *textsearch.PatternError
	if errors.As(err, &patErr) {
		return inv.usage("", fmt.Sprintf("invalid regular expression %q: %s", patErr.Pattern, patErr.Detail))
	}
	return err
}

func loadConcreteTags(inv *invocation, opts readtagsOptions, ledger *rtMemoryLedger) (*parsedTagFile, error) {
	maxBytes := readtagsMaxInputBytes(inv)
	tagPath := "tags"
	if opts.hasTagFile {
		tagPath = opts.tagFile
	}
	if tagPath == "-" {
		pf, err := parseTagsReader(inv.ctx, inv.input, maxBytes, ledger.reserveHeld)
		if err != nil {
			if isReadtagsOrdinaryParseErr(err) {
				inv.fail(false, "cannot parse tag file: %v: -", err)
				return nil, errUsage
			}
			return nil, err
		}
		return pf, nil
	}

	bound, err := inv.paths.Bind(inv.ctx, tagPath, false)
	if err != nil {
		if msg, ok := projectpaths.UtilityFailure(inv.tc.Effects.Out, tagPath, err); ok {
			inv.fail(false, "cannot open tag file: %s: %s", msg, tagPath)
			return nil, errUsage
		}
		return nil, err
	}

	streamed, _, err := inv.openPinnedStream(bound)
	if err != nil {
		if msg, ok := projectpaths.UtilityFailure(inv.tc.Effects.Out, tagPath, err); ok {
			inv.fail(false, "cannot open tag file: %s: %s", msg, tagPath)
			return nil, errUsage
		}
		return nil, err
	}
	defer func() { _ = streamed.Reader.Close() }()

	pf, err := parseTagsReader(inv.ctx, streamed.Reader, maxBytes, ledger.reserveHeld)
	if err != nil {
		if isReadtagsOrdinaryParseErr(err) {
			inv.fail(false, "cannot parse tag file: %v: %s", err, tagPath)
			return nil, errUsage
		}
		return nil, err
	}
	return pf, nil
}

func isReadtagsOrdinaryParseErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var memErr *toolcontract.ProgramMemoryLimitError
	if errors.As(err, &memErr) {
		return false
	}
	if toolrejection.AsToolReject(err) != nil {
		return false
	}
	return true
}

// Bind the cache key and both predicates to one immutable read scope.
// An unkeyed scope cannot certify a restricted inventory for reuse.
func resolveReadtagsAdmits(inv *invocation, rootPath string) (admits, admitsDir func(string) bool, cacheKey string, err error) {
	scope, err := inv.owners.Revisions.Boundary.CompileReadScope(inv.ctx, rootPath, inv.tc.ProfileID())
	if err != nil {
		return nil, nil, "", err
	}
	if scope.Key != "" {
		cacheKey = "credential-only|" + scope.Key
	}
	allowed := func(rel string, dir bool) bool {
		return !protectedpath.IsCredentialFile(rel) && (scope.Filter == nil || scope.Filter(rel, dir))
	}
	admits = func(rel string) bool { return allowed(rel, false) }
	admitsDir = func(rel string) bool { return allowed(rel, true) }
	return admits, admitsDir, cacheKey, nil
}

func loadProjectTags(inv *invocation, opts readtagsOptions, ledger *rtMemoryLedger) (*parsedTagFile, error) {
	cwd := inv.paths.Cwd()
	if cwd.External || cwd.Root.Path == "" || cwd.Root.External {
		inv.fail(false, "--project-tags is unavailable outside an attached project checkout")
		return nil, errUsage
	}

	root := sourcecatalog.Root{
		ID:   cwd.Root.ID,
		Path: cwd.Root.Path,
	}
	if root.ID == "" {
		root.ID = root.Path
	}
	subtree := filepath.ToSlash(strings.TrimSpace(cwd.ScopeRel))
	if subtree == "." {
		subtree = ""
	}

	// Build session-scoped unsaved draft overlay without mutating shared storage.
	drafts, err := collectSessionDeclarationDrafts(inv)
	if err != nil {
		return nil, err
	}

	admits, admitsDir, admitsCacheKey, err := resolveReadtagsAdmits(inv, root.Path)
	if err != nil {
		return nil, err
	}

	query := sourcecatalog.DeclarationQuery{
		ProjectID:      inv.tc.Identity.ProjectID,
		Root:           root,
		Scope:          sourcecatalog.FileScope{IncludeHidden: true},
		SubtreePrefix:  subtree,
		Drafts:         drafts,
		Extractor:      projectsource.DefaultDeclarationExtractor(),
		Admits:        admits,
		AdmitsDir:     admitsDir,
		Limit:         0,
		RowBudget:     ledger.reserveHeld,
	}
	_ = admitsCacheKey

	// Push down exact/prefix lookup safely to the ordered declaration index.
	// declindex uses a Unicode-lowercased fold_key, which is a sound candidate
	// superset for readtags' C-locale ASCII-toupper matching whenever targetName
	// is valid UTF-8 (selectAndTransformTags applies the exact byte-wise residual).
	// For invalid UTF-8 bytes under -i, omit pushdown so strings.ToLower cannot
	// substitute U+FFFD and drop raw byte-prefix matches.
	if !opts.list && !opts.listPseudo && len(opts.names) > 0 {
		targetName := opts.names[len(opts.names)-1]
		if !opts.icase || utf8.ValidString(targetName) {
			if opts.prefix {
				query.Prefix = targetName
			} else {
				query.Name = targetName
			}
			query.FoldCase = opts.icase
		}
	}

	var trees *sourcecatalog.TreeStores
	if inv.owners.Catalog != nil && inv.owners.Catalog.Trees != nil {
		trees = inv.owners.Catalog.Trees
	} else {
		cat := sourcecatalog.New()
		trees = cat.Trees
	}

	res, err := trees.EnumerateDeclarations(inv.ctx, query)
	if err != nil {
		return nil, err
	}
	// The declarations that are known are printed. The status says that others
	// are missing, and each line which file they belong to.
	for _, file := range res.Errors {
		if kind, summary := file.GapSummary(); kind != declindex.DeclarationFileGapNone {
			inv.fail(false, "%s", summary)
		}
	}

	cwdSlash := filepath.ToSlash(cwd.Abs)
	if !strings.HasSuffix(cwdSlash, "/") {
		cwdSlash += "/"
	}

	pf := &parsedTagFile{
		Format:  2,
		Sort:    tagSorted,
		ProcCwd: cwdSlash,
		PseudoTags: []string{
			"!_TAG_FILE_FORMAT\t2\t/extended format; --format=1 will not append ;\" to lines/",
			"!_TAG_FILE_SORTED\t1\t/0=unsorted, 1=sorted, 2=foldcase/",
			"!_TAG_PROC_CWD\t" + cwdSlash + "\t//",
			"!_TAG_PROGRAM_NAME\tPainted Wolf Code\t//",
		},
	}

	for _, row := range res.Rows {
		relFile := row.Path
		if subtree != "" && strings.HasPrefix(relFile, subtree+"/") {
			relFile = strings.TrimPrefix(relFile, subtree+"/")
		}
		entry := tagEntry{
			Name:    row.Name,
			File:    relFile,
			Address: strconv.Itoa(row.Line),
			Line:    int64(row.Line),
			Kind:    row.Kind,
		}
		if err := ledger.reserveHeld(tagEntryBytes(entry)); err != nil {
			return nil, err
		}
		pf.Tags = append(pf.Tags, entry)
	}
	return pf, nil
}

func collectSessionDeclarationDrafts(inv *invocation) (declindex.DeclarationDraftOverlay, error) {
	cwd := inv.paths.Cwd()
	documents, address, ok := sourceview.DocumentsFor(inv.tc, cwd)
	if !ok {
		return nil, nil
	}
	dirty, err := documents.DirtyDocuments(inv.ctx, inv.tc.Identity.ProjectID, inv.tc.Source.ProjectSourceBranch)
	if err != nil {
		return nil, err
	}
	if len(dirty) == 0 {
		return nil, nil
	}
	drafts := make(declindex.DeclarationDraftOverlay, len(dirty))
	for _, doc := range dirty {
		if doc.RootID != address.RootID || doc.Path == "" {
			continue
		}
		drafts[filepath.ToSlash(doc.Path)] = []byte(doc.Text)
	}
	if len(drafts) == 0 {
		return nil, nil
	}
	return drafts, nil
}
