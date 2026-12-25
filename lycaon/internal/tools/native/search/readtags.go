package search

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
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
)

const readtagsVersion = "6.2.0"

type readtagsOptions struct {
	help          bool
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
	filterExpr    string
	sorterExpr    string
	formatterExpr string
	names         []string
}

func runReadtags(inv *invocation) error {
	inv.failure = 1
	opts, err := parseReadtagsOptions(inv)
	if err != nil {
		return err
	}

	if opts.help {
		return inv.out.text(readtagsHelpText(inv.word()))
	}
	if opts.version {
		return inv.out.text(readtagsVersion + "\n")
	}
	if opts.helpExpr != "" {
		text, ok := readtagsExprHelpText(opts.helpExpr)
		if !ok {
			return inv.usage(opts.helpExpr, "unknown postprocessor: expected filter, sorter, or formatter")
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

	ledger := newRTMemoryLedger(inv.ctx, inv.owners.Revisions.Memory)
	defer ledger.close()

	limits := readtagsLimitsFor(inv)
	filterAST, sorterAST, formatterAST, err := compileReadtagsASTs(inv, opts, limits, ledger)
	if err != nil {
		return err
	}

	var preNegotiated *commandprogram.TypedPipeSender
	if opts.projectTags && opts.list && !opts.listPseudo && !opts.withPseudo && !opts.canonicalize && !opts.absoluteInput && filterAST == nil && sorterAST == nil && formatterAST == nil {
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
			if err := inv.out.text(pt.RawPseudo, "\n"); err != nil {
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
	if opts.projectTags && !opts.listPseudo && !opts.withPseudo && filterAST == nil && sorterAST == nil && formatterAST == nil {
		handled, pipeErr := tryReadtagsTypedPipeline(inv, opts, selected, ledger, preNegotiated)
		if pipeErr != nil || handled {
			return pipeErr
		}
	} else if preNegotiated != nil {
		preNegotiated.Decline("ineligible_options")
	}
	return emitReadtagsResults(inv, opts, limits, ledger, selected, pf.fileEscaped(), filterAST, sorterAST, formatterAST)
}

func emitReadtagsResults(
	inv *invocation,
	opts readtagsOptions,
	limits readtagsExprLimits,
	ledger *rtMemoryLedger,
	selected []tagEntry,
	fileEscaped bool,
	filterAST, sorterAST, formatterAST *rtExpr,
) error {
	var engine textsearch.POSIXEngine
	if filterAST != nil || sorterAST != nil || formatterAST != nil {
		engine = textsearch.POSIXEngine{Limits: inv.owners.regex}
	}

	// Apply -Q filter expression.
	if filterAST != nil {
		var filterErr error
		selected, filterErr = filterReadtagsEntries(inv, selected, filterAST, limits, engine, ledger)
		if filterErr != nil {
			return filterErr
		}
	}

	var fmtEval *rtEvaluator
	if formatterAST != nil {
		fmtEval = newRTEvaluator(inv.ctx, rtModeFormatter, limits, engine, inv.stderr, ledger)
		defer fmtEval.releaseScratch()
	}
	emitEntry := func(e tagEntry) error {
		if fmtEval != nil {
			defer fmtEval.releaseScratch()
			val, evalErr := fmtEval.eval(formatterAST, &e, nil)
			if evalErr != nil {
				return handleReadtagsEvalErr(inv, evalErr)
			}
			rendered, relOut, renderErr := renderFormatterValMetered(ledger, val)
			if renderErr != nil {
				return handleReadtagsEvalErr(inv, renderErr)
			}
			defer relOut()
			return inv.out.text(rendered)
		}
		relLine, memErr := ledger.reserve(estimateTagLineBytes(e, opts.extFields, opts.lineNumber, opts.escape))
		if memErr != nil {
			return memErr
		}
		defer relLine()
		line := formatTagLine(e, opts.extFields, opts.lineNumber, opts.escape, fileEscaped)
		return inv.out.text(line)
	}

	// Apply -S sorter expression using ProgramMemory-metered in-memory or spill-backed stable merge sort.
	if sorterAST != nil && len(selected) > 1 {
		ev := newRTEvaluator(inv.ctx, rtModeSorter, limits, engine, inv.stderr, ledger)
		defer ev.releaseScratch()
		sortErr := sortAndEmitTags(inv, ledger, selected, func(a, b tagEntry) (int, error) {
			defer ev.releaseScratch()
			val, evalErr := ev.eval(sorterAST, &a, &b)
			if evalErr != nil {
				return 0, evalErr
			}
			if val.Kind != rtValInt {
				return 0, ev.errf("integer-required: sorter")
			}
			switch {
			case val.Int < 0:
				return -1, nil
			case val.Int > 0:
				return 1, nil
			default:
				return 0, nil
			}
		}, emitEntry)
		if sortErr != nil {
			return handleReadtagsEvalErr(inv, sortErr)
		}
		return nil
	}

	for _, e := range selected {
		if err := emitEntry(e); err != nil {
			return err
		}
	}
	return nil
}

func filterReadtagsEntries(inv *invocation, selected []tagEntry, filterAST *rtExpr, limits readtagsExprLimits, engine textsearch.POSIXEngine, ledger *rtMemoryLedger) ([]tagEntry, error) {
	ev := newRTEvaluator(inv.ctx, rtModeFilter, limits, engine, inv.stderr, ledger)
	defer ev.releaseScratch()
	filtered := selected[:0]
	for i := range selected {
		val, evalErr := ev.eval(filterAST, &selected[i], nil)
		ev.releaseScratch()
		if evalErr != nil {
			return nil, handleReadtagsEvalErr(inv, evalErr)
		}
		if val.truthy() {
			filtered = append(filtered, selected[i])
		}
	}
	return filtered, nil
}

func compileReadtagsASTs(inv *invocation, opts readtagsOptions, limits readtagsExprLimits, ledger *rtMemoryLedger) (*rtExpr, *rtExpr, *rtExpr, error) {
	var (
		filterAST    *rtExpr
		sorterAST    *rtExpr
		formatterAST *rtExpr
		err          error
	)
	if opts.filterExpr != "" {
		filterAST, err = parseReadtagsExpr(opts.filterExpr, limits, ledger)
		if err != nil {
			return nil, nil, nil, handleReadtagsExprErr(inv, "filter", opts.filterExpr, err)
		}
		emitPrintXExpr(filterAST, inv.stderr)
	}
	if opts.sorterExpr != "" {
		sorterAST, err = parseReadtagsExpr(opts.sorterExpr, limits, ledger)
		if err != nil {
			return nil, nil, nil, handleReadtagsExprErr(inv, "sorter", opts.sorterExpr, err)
		}
		emitPrintXExpr(sorterAST, inv.stderr)
	}
	if opts.formatterExpr != "" {
		formatterAST, err = parseReadtagsExpr(opts.formatterExpr, limits, ledger)
		if err != nil {
			return nil, nil, nil, handleReadtagsExprErr(inv, "formatter", opts.formatterExpr, err)
		}
		emitPrintXExpr(formatterAST, inv.stderr)
	}
	return filterAST, sorterAST, formatterAST, nil
}

// emitPrintXExpr prints every (printX EXPR) form once before evaluation,
// matching Universal Ctags readtags' compile-time printX macro.
func emitPrintXExpr(expr *rtExpr, stderr io.Writer) {
	if expr == nil || expr.Kind != rtExprList || len(expr.List) == 0 {
		return
	}
	if expr.List[0].Kind == rtExprSymbol && expr.List[0].Str == "printX" && len(expr.List) == 2 {
		if stderr != nil {
			_, _ = fmt.Fprintln(stderr, formatRTExpr(expr.List[1]))
		}
		emitPrintXExpr(expr.List[1], stderr)
		return
	}
	for _, child := range expr.List {
		emitPrintXExpr(child, stderr)
	}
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

func parseReadtagsOptions(inv *invocation) (readtagsOptions, error) {
	opts := readtagsOptions{
		help:          inv.argv.Help || inv.flag("-h"),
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
	if v, ok := inv.value("-Q"); ok {
		opts.filterExpr = v
	}
	if v, ok := inv.value("-S"); ok {
		opts.sorterExpr = v
	}
	if v, ok := inv.value("-F"); ok {
		opts.formatterExpr = v
	}

	// Handle -s[0|1|2] and --override-sort-detection METHOD in argv order.
	for _, item := range inv.argv.Items {
		if item.Option == nil {
			continue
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
	if v := inv.owners.overrides["readtags_expr_work"]; v > 0 {
		lim.MaxEvalSteps = v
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

func handleReadtagsExprErr(inv *invocation, kind, rawExpr string, err error) error {
	var parseErr *rtExprParseError
	if errors.As(err, &parseErr) {
		_, _ = fmt.Fprintf(inv.stderr, "Failed to read the expression for %s: %s\nReason: READ-ERROR\n", kind, rawExpr)
		inv.status = 1
		return errUsage
	}
	return err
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
		inv.fail(false, "invalid regular expression %q: %s", patErr.Pattern, patErr.Detail)
		return errUsage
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
		if msg, ok := ordinary(err); ok {
			inv.fail(false, "cannot open tag file: %s: %s", msg, tagPath)
			return nil, errUsage
		}
		return nil, err
	}

	streamed, _, err := inv.openPinnedStream(bound)
	if err != nil {
		if msg, ok := ordinary(err); ok {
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
		Admits:         admits,
		AdmitsDir:      admitsDir,
		AdmitsCacheKey: admitsCacheKey,
		Limit:          0,
		RowBudget:      ledger.reserveHeld,
	}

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
		if file.State == declindex.DeclarationStatePartial {
			inv.fail(false, "%s: declarations can be missing: %s", file.Path, file.Error)
			continue
		}
		inv.fail(false, "%s: no declarations: %s", file.Path, file.Error)
	}

	cwdSlash := filepath.ToSlash(cwd.Abs)
	if !strings.HasSuffix(cwdSlash, "/") {
		cwdSlash += "/"
	}

	pf := &parsedTagFile{
		Format:  2,
		Sort:    tagSorted,
		ProcCwd: cwdSlash,
		PseudoTags: []tagEntry{
			parsePseudoTagLine("!_TAG_FILE_FORMAT\t2\t/extended format; --format=1 will not append ;\" to lines/"),
			parsePseudoTagLine("!_TAG_FILE_SORTED\t1\t/0=unsorted, 1=sorted, 2=foldcase/"),
			parsePseudoTagLine("!_TAG_PROC_CWD\t" + cwdSlash + "\t//"),
			parsePseudoTagLine("!_TAG_PROGRAM_NAME\tPainted Wolf Code\t//"),
		},
	}

	for _, row := range res.Rows {
		relFile := row.Path
		if subtree != "" && strings.HasPrefix(relFile, subtree+"/") {
			relFile = strings.TrimPrefix(relFile, subtree+"/")
		}
		entry := tagEntry{
			Name:              row.Name,
			File:              relFile,
			AddressLine:       int64(row.Line),
			HasNumericAddress: true,
			Kind:              row.Kind,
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

// stableSortTags performs a stable merge sort that propagates comparator errors.
func stableSortTags(items []tagEntry, cmp func(a, b tagEntry) (int, error)) ([]tagEntry, error) {
	n := len(items)
	if n <= 1 {
		return items, nil
	}
	src := make([]tagEntry, n)
	copy(src, items)
	dst := make([]tagEntry, n)

	for width := 1; width < n; width *= 2 {
		for left := 0; left < n; left += 2 * width {
			mid := min(left+width, n)
			right := min(left+2*width, n)
			i, j, k := left, mid, left
			for i < mid && j < right {
				c, err := cmp(src[i], src[j])
				if err != nil {
					return nil, err
				}
				if c <= 0 {
					dst[k] = src[i]
					i++
				} else {
					dst[k] = src[j]
					j++
				}
				k++
			}
			for i < mid {
				dst[k] = src[i]
				i++
				k++
			}
			for j < right {
				dst[k] = src[j]
				j++
				k++
			}
		}
		src, dst = dst, src
	}
	return src, nil
}

func readtagsHelpText(prog string) string {
	return fmt.Sprintf(`Find tag file entries matching specified names.

Usage: 
    %s -h | --help
        Print this help message.
    %s -H POSTPROCESSOR | --help-expression POSTPROCESSOR
        Print available terms that can be used in POSTPROCESSOR expression.
        POSTPROCESSOR: filter sorter formatter
    %s -v | --version
        Print the version identifier.
    %s [OPTIONS] ACTION
        Do the specified action.
Actions:
    -l | --list
        List regular tags.
    [-] NAME...
        List regular tags matching NAME(s).
        "-" indicates arguments after this as NAME(s) even if they start with -.
    -D | --list-pseudo-tags
        List pseudo tags.
Options:
    -d | --debug
        Turn on debugging output.
    -E | --escape-output
        Escape characters like tabs in output as described in tags(5).
    -e | --extension-fields
        Include extension fields in output.
    -i | --icase-match
        Perform case-insensitive matching in the NAME action.
    -n | --line-number
        Also include the line number field when -e option is given.
    -p | --prefix-match
        Perform prefix matching in the NAME action.
    -P | --with-pseudo-tags
        List pseudo tags as if -D option is specified but continues processing without exiting.
    -t TAGFILE | --tag-file TAGFILE
        Use specified tag file (default: "tags").
        "-" indicates taking tag file data from standard input.
    --project-tags
        Query generated declarations from the bound checkout inventory instead of a tag file.
        Cannot be combined with -t/--tag-file.
        Generated schema: sorted by name, path, line, kind, ordinal; positive decimal ex address;
        kind:<longname> and line:<N> extension fields; !_TAG_PROGRAM_NAME=Painted Wolf Code.
    -s[0|1|2] | --override-sort-detection METHOD
        Override sort detection of tag file.
        METHOD: unsorted|sorted|foldcase
    -C | --canonicalize-input
        Reduct '..' and '.' in input fields.
    -A | --absolute-input
        Do the same as -C but use absolute path form
    -F EXP | --formatter EXP
        Format the tags listed by ACTION with EXP when printing.
    -Q EXP | --filter EXP
        Filter the tags listed by ACTION with EXP before printing.
    -S EXP | --sorter EXP
        Sort the tags listed by ACTION with EXP before printing.
Examples:
    readtags -ne -l | fzf -d '\t' -n 1 -f 'srchsrc'
    readtags -ne -l | fzf -d '\t' -n 1 --accept-nth 2 -f 'srchsrc'
    readtags -F '(list $input ":" $line #t)' - SearchSource
    readtags --project-tags -p -ne - Name
`, prog, prog, prog, prog)
}

func readtagsExprHelpText(postprocessor string) (string, bool) {
	common := `     #/PATTERN/: (#/patter/ <string>) -> <boolean>; regular expression matching
               : (#/patter/ <string> <integer>) -> <string>|""; extact a group matching to the pattern
               : (#/patter/ <string> <integer> <any:default>) -> <string>|default; ...returning DEFAULT in case of no match
    #/PATTERN/i: (#/patter/i <string>) -> <boolean>; in case insensitive way
               : (#/patter/i <string> <integer>) -> <string>|""; extact a group matching to the pattern
               : (#/patter/i <string> <integer> <any:default>) -> <string>|default; ...returning DEFAULT in case of no match
          null?: (null? <any>) -> <boolean>
          begin: (begin <any:0> ... <any:n>) -> <any:n>
         begin0: (begin0 <any:0> ... <any:n>) -> <any:0>
            and: (and <any> ...) -> <boolean>
             or: (or <any> ...) -> <boolean>
             if: (if <any:cond> <any:true> <any:false>) -> <any:true>|<any:false>
           cond: (cond (<any:cond0> ... <any:expr0>) ... (<any:condN> ... <any:exprN>)) -> <any:exprI>|false
            not: (not <any>) -> <boolean>
            eq?: (eq? <any> <any>) -> <boolean>
              <: (< <integer> <integer>) -> <boolean>
              >: (> <integer> <integer>) -> <boolean>
             <=: (<= <integer> <integer>) -> <boolean>
             >=: (>= <integer> <integer>) -> <boolean>
        prefix?: (prefix? <string:target> <string:prefix>) -> <boolean>
        suffix?: (suffix? <string:target> <string:suffix>) -> <boolean>
        substr?: (substr? <string:target> <string:substr>) -> <boolean>
         member: (member <any> <list>) -> #f|<list>
       downcase: (downcase <string>|<list>) -> <string>|<list>
         upcase: (upcase <string>|<list>) -> <string>|<list>
             tr: (tr <string:target> <string:c0c1>) -> <string>
         length: (length <string>) -> <integer>
              +: (+ <integer> <integer>) -> <integer>
              -: (- <integer> <integer>) -> <integer>
         concat: (concat <string> ...) -> <string>; an alias for string-append
  string-append: (string-append <string> ...) -> <string>
 string->regexp: ((string->regexp <string:pattern>) <string:target>) -> <boolean>
   regexp-quote: (regexp-quote <string>) -> <string>
          print: (print OBJ) -> OBJ
         printX: (printX EXPR) -> EXPR; do the same as ` + "`print'" + ` but this works before evaluating
           true: -> #t
          false: -> #f
            nil: -> ()
              $: ($ <string:field>) -> <string>|#f
               : ($ <string:field> <any:default>) -> <string>|<any:default>
          $name: -> <string>
         $input: -> <string>; input file name
       $pattern: -> #f|<string>
          $line: -> #f|<integer>
        $access: -> #f|<string>
           $end: -> #f|<integer>
        $extras: -> #f|<string>
          $file: -> <boolean>; whether the scope is limited in the file or not.
      $inherits: -> <list>
$implementation: -> #f|<string>
           $nth: -> #f|<integer>
          $kind: -> #f|<string>
      $language: -> #f|<string>
         $scope: -> #f|<string>; $scope-kind:$scope-name
    $scope-kind: -> #f|<string>
    $scope-name: -> #f|<string>
     $signature: -> #f|<string>
       $typeref: -> #f|<string>
  $typeref-kind: -> #f|<string>
  $typeref-name: -> #f|<string>
         $roles: -> <list>
         $xpath: -> #f|<string>
`
	switch postprocessor {
	case "filter":
		return "Filter expression: \n" + common, true
	case "sorter":
		sorterExtra := `             <>: (<> <any:a> <any:b>) -> -1|0|1; compare a b. The types of a and b must be the same.
             *-: (*- <interger:n>) -> -<integer:n>; filp the result of comparison.
           <or>: (<or> <any> ...) -> -1|0|1; evaluate arguments left to right till one of them returns -1 or 1.
              &: (& <string:field>) -> <string>|#f
               : (& <string:field> <any:default>) -> <string>|<any:default>
          &name: -> <string>
         &input: -> <string>
       &pattern: -> #f|<string>
          &line: -> #f|<integer>
        &access: -> #f|<string>
           &end: -> #f|<integer>
        &extras: -> #f|<string>
          &file: -> <boolean>; whether the scope is limited in the file or not.
      &inherits: -> <list>
&implementation: -> #f|<string>
          &kind: -> #f|<string>
      &language: -> #f|<string>
           &nth: -> #f|<integer>
         &scope: -> #f|<string>; $scope-kind:$scope-name
    &scope-kind: -> #f|<string>
    &scope-name: -> #f|<string>
     &signature: -> #f|<string>
       &typeref: -> #f|<string>
  &typeref-kind: -> #f|<string>
  &typeref-name: -> #f|<string>
         &roles: -> <list>
         &xpath: -> #f|<string>
`
		return "Sorter expression: \n" + common + sorterExtra, true
	case "formatter":
		formatterExtra := "           list: (list <any> ...) -> (<any> ...)\n"
		return "Formatter expression: \n" + common + formatterExtra, true
	default:
		return "", false
	}
}
