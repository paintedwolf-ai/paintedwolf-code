package search

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strings"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
)

// extractFzfPushdownSpec derives conservative, provably necessary ASCII
// pushdown predicates solely from the canonical compiled fzf HostMatcher
// pattern and resolved field options. Any term or field option whose necessity
// cannot be proven is left for the matcher.
func extractFzfPushdownSpec(opts *fzf.HostOptions, matcher *fzf.HostMatcher, recordMax int64, onPlan func(commandprogram.TypedPipePlan)) commandprogram.TypedPipeConsumerSpec {
	delim := byte('\n')
	if opts != nil && opts.ReadZero {
		delim = 0
	}
	spec := commandprogram.TypedPipeConsumerSpec{
		Consumer:       "fzf",
		Delimiter:      delim,
		RecordMaxBytes: recordMax,
		PlanSink:       onPlan,
	}
	if opts != nil {
		spec.Tail = opts.Tail
		spec.Ansi = opts.Ansi
	}
	// Decline raw-record pruning whenever display transformation (--with-nth),
	// --tail, --ansi, or --header-lines is active: --with-nth can reorder,
	// repeat, or synthesize text absent from raw records.
	if opts == nil || opts.Options == nil || matcher == nil || opts.Tail > 0 || opts.Ansi || opts.HeaderLines > 0 || opts.Options.WithNth != nil {
		return spec
	}
	spec.RequiresOriginalIndex = opts.Options.AcceptNth != nil

	terms := matcher.NecessaryTerms()
	if len(terms) == 0 {
		return spec
	}

	field1Only := matcher.IsFirstFieldOnlyWithDefaultOrTabDelimiter()
	bestSubseq := ""
	bestCaseInsensitive := true
	bestField1Subseq := ""
	bestField1SubseqCI := true
	bestExactPrefix := ""
	bestExactPrefixCI := true
	bestExactSubstr := ""
	bestExactSubstrCI := true

	for _, term := range terms {
		if term.Text == "" || !isASCIIString(term.Text) {
			continue
		}
		ci := !term.CaseSensitive
		norm := term.Text
		if ci {
			norm = strings.ToLower(norm)
		}
		if len(norm) > len(bestSubseq) {
			bestSubseq = norm
			bestCaseInsensitive = ci
		}
		// fzf's tokenizer attaches trailing delimiter whitespace to field 1,
		// whereas tag names omit the separator; skip field-1 narrowing when a
		// term contains ASCII whitespace.
		if !field1Only || containsASCIIWhitespace(norm) {
			continue
		}
		if len(norm) > len(bestField1Subseq) {
			bestField1Subseq = norm
			bestField1SubseqCI = ci
		}
		switch term.Kind {
		case fzf.HostTermPrefix, fzf.HostTermEqual:
			if len(norm) > len(bestExactPrefix) {
				bestExactPrefix = norm
				bestExactPrefixCI = ci
			}
			if len(norm) > len(bestExactSubstr) {
				bestExactSubstr = norm
				bestExactSubstrCI = ci
			}
		case fzf.HostTermExact, fzf.HostTermExactBoundary, fzf.HostTermSuffix:
			if len(norm) > len(bestExactSubstr) {
				bestExactSubstr = norm
				bestExactSubstrCI = ci
			}
		case fzf.HostTermFuzzy:
			// Fuzzy terms only prove subsequence necessity, never contiguous substring or prefix.
		}
	}

	spec.RequiredSubseq = bestSubseq
	spec.CaseInsensitive = bestCaseInsensitive
	if field1Only {
		if bestField1Subseq != "" {
			spec.RequiredSubseq = bestField1Subseq
			spec.Field1Required = bestField1Subseq
			spec.CaseInsensitive = bestField1SubseqCI
		}
		spec.ExactField1Prefix = bestExactPrefix
		spec.PrefixCaseInsensitive = bestExactPrefixCI
		spec.ExactField1Substr = bestExactSubstr
		spec.SubstrCaseInsensitive = bestExactSubstrCI
	}
	return spec
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func containsASCIIWhitespace(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' {
			return true
		}
	}
	return false
}

// asciiSubseqMatch reports whether needle appears as an ordered subsequence in
// haystack. Any haystack containing non-ASCII bytes (>= 0x80) is unconditionally
// preserved in the residual set so upstream fzf handles Unicode normalization
// and diacritic folding (e.g. "café.go" matching "cafe") with zero false negatives.
func asciiSubseqMatch(haystack, needle string, caseInsensitive bool) bool {
	if needle == "" {
		return true
	}
	for i := 0; i < len(haystack); i++ {
		if haystack[i] >= 0x80 {
			return true
		}
	}
	ni := 0
	for hi := 0; hi < len(haystack); hi++ {
		hc := haystack[hi]
		if caseInsensitive && hc >= 'A' && hc <= 'Z' {
			hc += 'a' - 'A'
		}
		if hc == needle[ni] {
			ni++
			if ni == len(needle) {
				return true
			}
		}
	}
	return false
}

// tryRgFilesTypedPipeline negotiates an indexed rg --files -> fzf pipeline over
// a private BytePipe. Returns (true, err) if typed execution ran, or (false, nil)
// to run ordinary rg --files.
func (r *grepRun) tryRgFilesTypedPipeline(dirEntry entry) (bool, error) {
	if r.inv.owners.PlanMode == PlanModeForceOff || r.stopped {
		return false, nil
	}
	prod, ok := r.inv.rawOutput.(commandprogram.TypedPipeProducer)
	if !ok {
		return false, nil
	}
	delim := byte('\n')
	if r.nullNames {
		delim = 0
	}
	sender, ok := prod.NegotiateTypedProducer(r.inv.ctx, commandprogram.TypedPipeProducerSpec{
		Producer:  "rg_files",
		Delimiter: delim,
	})
	if !ok {
		return false, nil
	}

	cons := sender.Consumer
	if cons.Consumer != "fzf" || cons.Delimiter != delim || cons.Tail > 0 || cons.Ansi {
		sender.Decline("consumer_options_incompatible")
		return false, nil
	}
	if cons.RequiredSubseq == "" {
		sender.Decline("no_selective_subsequence")
		return false, nil
	}

	catID, catPath, catRel, ok := resolveCatalogScope(r.walker, dirEntry)
	if !ok {
		sender.Decline("catalog_scope_unavailable")
		return false, nil
	}
	query := buildRgCandidateQuery(rgCandidatePlanSpec{
		dirDisplay: dirEntry.display,
		catRel:     catRel,
		hidden:     r.selection.hidden,
		follow:     r.follow,
		globs:      r.selection.globs,
		typeNames:  r.inv.values("-t"),
		pageSize:   r.inv.owners.indexedPageSize,
	})
	it, status, err := r.inv.owners.Catalog.Trees.OpenPathCandidates(
		r.inv.ctx,
		r.inv.tc.Identity.ProjectID,
		sourcecatalog.Root{ID: catID, Path: catPath},
		0,
		query,
	)
	if err != nil {
		sender.Decline("catalog_open_error")
		return false, nil
	}
	defer func() { _ = it.Close() }()

	frontiers := it.Frontier()
	if r.selection.hidden {
		frontiers = appendRootVCSFrontier(frontiers, catPath, catRel)
	}
	if status.State != sourcecatalog.StateReady || it.Proof().Retired || len(frontiers) > 0 {
		sender.Decline("catalog_not_complete")
		return false, nil
	}

	logicalCount, measured, err := it.SubtreeEntryCount(r.inv.ctx)
	if err != nil || !measured {
		sender.Decline("subtree_count_unmeasured")
		return false, nil
	}
	if r.walker.wouldExceedLogical(logicalCount) {
		sender.Decline("traversal_limit_crossing")
		return false, nil
	}

	filter, err := r.walker.filter(dirEntry.bound)
	if err != nil {
		sender.Decline("filter_error")
		return false, nil
	}

	candLedger := newRTMemoryLedger(r.inv.ctx, r.inv.owners.Revisions.Memory)
	defer candLedger.close()

	candidates, plan, declineWhy := r.collectRgTypedCandidates(it, dirEntry, catPath, catRel, delim, filter, cons, candLedger)
	if declineWhy != "" {
		sender.Decline(declineWhy)
		return false, nil
	}
	// Recheck catalog/watcher coverage right before accepting so newly
	// invalidated coverage falls back to ordinary traversal.
	if it.Proof().Retired {
		sender.Decline("coverage_invalidated_before_accept")
		return false, nil
	}
	if r.inv.owners.PlanMode == PlanModeAuto {
		cov := repochange.Coverage(catPath)
		if !cov.Complete || cov.Faulted {
			sender.Decline("coverage_invalidated_before_accept")
			return false, nil
		}
	}
	if acceptErr := sender.Accept(plan); acceptErr != nil {
		return false, nil
	}
	if r.inv.owners.OnPipelinePlan != nil {
		r.inv.owners.OnPipelinePlan(plan)
	}

	var sendErr error
	for _, rec := range candidates {
		if err := sender.Send(r.inv.ctx, rec); err != nil {
			sendErr = err
			break
		}
	}
	sender.Close(sendErr)
	if sendErr != nil {
		return true, sendErr
	}
	if logicalCount > 0 {
		if err := r.walker.chargeLogical(logicalCount); err != nil {
			return true, err
		}
	}
	r.walker.work.indexedPlans++
	stats := it.Stats()
	r.walker.work.indexedRows += stats.QueryRowsExamined
	r.walker.work.indexedCandidates += stats.QueryRowsReturned
	r.walker.work.indexedFrontiers += stats.FrontierScopes
	if plan.TotalLogicalRecords == 0 {
		r.inv.status = 1
	}
	return true, nil
}

func (r *grepRun) collectRgTypedCandidates(
	it *sourcecatalog.PathCandidateIterator,
	dirEntry entry,
	catPath, catRel string,
	delim byte,
	filter func(string, bool) bool,
	cons commandprogram.TypedPipeConsumerSpec,
	candLedger *rtMemoryLedger,
) ([]commandprogram.TypedPipeRecord, commandprogram.TypedPipePlan, string) {
	dirAdmit := map[string]bool{}
	admitAncestors := func(targetRel string) (bool, error) {
		sub := relUnderRoot(catRel, targetRel)
		if sub == "" {
			return true, nil
		}
		parts := strings.Split(sub, "/")
		if len(parts) <= 1 {
			return true, nil
		}
		curRel := catRel
		curDisp := dirEntry.display
		for _, seg := range parts[:len(parts)-1] {
			curRel = joinCatalogRel(curRel, seg)
			curDisp = joinDisplay(curDisp, seg)
			if cached, seen := dirAdmit[curRel]; seen {
				if !cached {
					return false, nil
				}
				continue
			}
			if isRecoveryExcluded(catPath, curRel) || (filter != nil && !filter(curRel, true)) {
				dirAdmit[curRel] = false
				return false, nil
			}
			ancEntry := syntheticEntry(dirEntry, curRel, curDisp, seg, fs.ModeDir|0o755, false)
			admitted, admErr := r.selection.admit(ancEntry)
			if admErr != nil {
				return false, admErr
			}
			dirAdmit[curRel] = admitted
			if !admitted {
				return false, nil
			}
		}
		return true, nil
	}

	var logicalBytes, logicalRecords, materializedBytes int64
	var candidates []commandprogram.TypedPipeRecord
	streamLimit := r.inv.owners.streamBytes()
	hasPruning := !r.selection.hidden || (r.selection.unrestricted == 0 && !r.selection.noIgnore) ||
		len(r.selection.excludeDirs) > 0 || len(r.selection.includeDirs) > 0 ||
		len(r.selection.globs) > 0 || len(r.selection.types) > 0 ||
		len(r.selection.notTypes) > 0 || len(r.selection.rules) > 0 || filter != nil

	for {
		if r.inv.ctx.Err() != nil {
			return nil, commandprogram.TypedPipePlan{}, "canceled"
		}
		page, pageErr := it.NextPage(r.inv.ctx)
		if pageErr != nil {
			return nil, commandprogram.TypedPipePlan{}, "catalog_page_error"
		}
		if len(page) == 0 {
			break
		}
		for _, cand := range page {
			if cand.Path == catRel || (cand.Kind != sourcecatalog.EntryKindRegular && cand.Kind != sourcecatalog.EntryKindUnknown) {
				continue
			}
			if (cand.AgentMetadata || strings.Contains(cand.Path, settingsoverlay.DirName())) && isRecoveryExcluded(catPath, cand.Path) {
				continue
			}
			sub := relUnderRoot(catRel, cand.Path)
			if sub == "" {
				continue
			}
			disp := joinDisplay(dirEntry.display, sub)
			if delim == '\n' && strings.ContainsRune(disp, '\n') {
				return nil, commandprogram.TypedPipePlan{}, "lf_filename_in_lf_mode"
			}
			if hasPruning {
				ancOK, admErr := admitAncestors(cand.Path)
				if admErr != nil {
					return nil, commandprogram.TypedPipePlan{}, "ancestor_admit_error"
				}
				if !ancOK {
					continue
				}
			}
			fileEntry, ok, declineWhy := r.resolveRgTypedCandidateEntry(dirEntry, catRel, cand, disp, filter)
			if declineWhy != "" {
				return nil, commandprogram.TypedPipePlan{}, declineWhy
			}
			if !ok {
				continue
			}
			if hasPruning {
				admitted, admErr := r.selection.admit(fileEntry)
				if admErr != nil {
					return nil, commandprogram.TypedPipePlan{}, "entry_admit_error"
				}
				if !admitted {
					continue
				}
			}
			if cons.RecordMaxBytes > 0 && int64(len(disp)) > cons.RecordMaxBytes {
				return nil, commandprogram.TypedPipePlan{}, "record_bytes_crossing"
			}
			recLen := int64(len(disp)) + 1
			logicalBytes += recLen
			if streamLimit > 0 && logicalBytes > streamLimit {
				return nil, commandprogram.TypedPipePlan{}, "stream_bytes_crossing"
			}
			idx := int32(logicalRecords)
			logicalRecords++
			if asciiSubseqMatch(disp, cons.RequiredSubseq, cons.CaseInsensitive) {
				if memErr := candLedger.reserveHeld(int64(len(disp)) + 32); memErr != nil {
					return nil, commandprogram.TypedPipePlan{}, "memory_limit_crossing"
				}
				candidates = append(candidates, commandprogram.TypedPipeRecord{
					Raw:   []byte(disp),
					Index: idx,
				})
				materializedBytes += recLen
			}
		}
	}

	return candidates, commandprogram.TypedPipePlan{
		Mode:                "indexed_rg_fzf",
		Reason:              "warm_catalog_subseq_pushdown",
		LogicalBytes:        logicalBytes,
		MaterializedBytes:   materializedBytes,
		TotalLogicalRecords: logicalRecords,
		CandidateRecords:    int64(len(candidates)),
	}, ""
}

func (r *grepRun) resolveRgTypedCandidateEntry(
	dirEntry entry,
	catRel string,
	cand sourcecatalog.PathCandidate,
	disp string,
	filter func(string, bool) bool,
) (entry, bool, string) {
	if cand.Kind == sourcecatalog.EntryKindRegular {
		if filter != nil && !filter(cand.Path, false) {
			return entry{}, false, ""
		}
		return syntheticEntry(dirEntry, cand.Path, disp, filepath.Base(cand.Path), 0o644, false), true, ""
	}
	if !entryMayBeRead(filter, cand.Path) {
		return entry{}, false, ""
	}
	bound, st, bindErr := r.inv.paths.BindEntry(r.inv.ctx, disp)
	if bindErr != nil {
		if errors.Is(bindErr, fs.ErrNotExist) {
			return entry{}, false, ""
		}
		return entry{}, false, "entry_bind_error"
	}
	if !st.Mode.IsRegular() || st.Mode&fs.ModeSymlink != 0 {
		return entry{}, false, ""
	}
	if filter != nil && !filter(bound.Resolved.ScopeRel, false) {
		return entry{}, false, ""
	}
	return entry{
		display: disp,
		name:    filepath.Base(cand.Path),
		bound:   bound,
		stat:    st,
		depth:   relDepth(catRel, cand.Path),
		start:   dirEntry.start,
	}, true, ""
}

// tryReadtagsPreloadTypedPipeline negotiates with a private downstream fzf
// BEFORE loading all project declarations, using a warm SQLite aggregate
// summary + B-tree prefix index lookup when fzf supplies an ASCII field-1
// prefix (e.g. `readtags --project-tags -l -e -n | fzf --nth=1 -f '^Prefix'`).
// Returns (sender, false, nil) if negotiation succeeded but preload pushdown
// declined, allowing tryReadtagsTypedPipeline to reuse sender after load.
func tryReadtagsPreloadTypedPipeline(
	inv *invocation,
	opts readtagsOptions,
) (*commandprogram.TypedPipeSender, bool, error) {
	if inv.owners.PlanMode == PlanModeForceOff || inv.owners.Catalog == nil || inv.owners.Catalog.Trees == nil {
		return nil, false, nil
	}
	prod, ok := inv.rawOutput.(commandprogram.TypedPipeProducer)
	if !ok {
		return nil, false, nil
	}
	sender, ok := prod.NegotiateTypedProducer(inv.ctx, commandprogram.TypedPipeProducerSpec{
		Producer:  "readtags_project_tags",
		Delimiter: '\n',
	})
	if !ok {
		return nil, false, nil
	}

	cons := sender.Consumer
	if cons.Consumer != "fzf" || cons.Delimiter != '\n' || cons.Tail > 0 || cons.Ansi {
		sender.Decline("consumer_options_incompatible")
		return nil, false, nil
	}
	if cons.ExactField1Prefix == "" || cons.RequiresOriginalIndex {
		return sender, false, nil
	}

	cwd := inv.paths.Cwd()
	if cwd.External || cwd.Root.Path == "" || cwd.Root.External {
		sender.Decline("outside_attached_checkout")
		return nil, false, nil
	}
	subtree := filepath.ToSlash(strings.TrimSpace(cwd.ScopeRel))
	if subtree != "" && subtree != "." {
		return sender, false, nil
	}
	drafts, err := collectSessionDeclarationDrafts(inv)
	if err != nil || len(drafts) > 0 {
		return sender, false, nil
	}
	admits, admitsDir, admitsCacheKey, scopeErr := resolveReadtagsAdmits(inv, cwd.Root.Path)
	if scopeErr != nil {
		return sender, false, nil
	}

	root := sourcecatalog.Root{ID: cwd.Root.ID, Path: cwd.Root.Path}
	if root.ID == "" {
		root.ID = root.Path
	}

	// Dedicated speculative ledger so all speculative prefix reservations are
	// guaranteed to release before ordinary fallback.
	specLedger := newRTMemoryLedger(inv.ctx, inv.owners.Revisions.Memory)
	defer specLedger.close()

	prefixQuery := sourcecatalog.DeclarationQuery{
		ProjectID:      inv.tc.Identity.ProjectID,
		Root:           root,
		Scope:          sourcecatalog.FileScope{IncludeHidden: true},
		Extractor:      projectsource.DefaultDeclarationExtractor(),
		Prefix:         cons.ExactField1Prefix,
		FoldCase:       cons.PrefixCaseInsensitive,
		Admits:         admits,
		AdmitsDir:      admitsDir,
		AdmitsCacheKey: admitsCacheKey,
		RowBudget:      specLedger.reserveHeld,
	}
	snap, warmOK, err := inv.owners.Catalog.Trees.QueryWarmDeclarationsWithSummary(inv.ctx, prefixQuery, opts.extFields, opts.lineNumber)
	if err != nil || !warmOK {
		return sender, false, nil
	}
	defer snap.Close()

	streamLimit := inv.owners.streamBytes()
	if streamLimit > 0 && snap.LogicalBytes > streamLimit {
		sender.Decline("stream_bytes_crossing")
		return nil, false, nil
	}
	if cons.RecordMaxBytes > 0 && snap.MaxRecordBytes > cons.RecordMaxBytes {
		sender.Decline("record_bytes_crossing")
		return nil, false, nil
	}

	candidates := make([]commandprogram.TypedPipeRecord, 0, len(snap.Rows))
	var materializedBytes int64
	for i, row := range snap.Rows {
		if inv.ctx.Err() != nil {
			sender.Decline("canceled")
			return nil, false, nil
		}
		if !matchesReadtagsField1(row.Name, cons) {
			continue
		}
		entry := tagEntry{
			Name:              row.Name,
			File:              row.Path,
			AddressLine:       int64(row.Line),
			HasNumericAddress: true,
			Kind:              row.Kind,
		}
		recLen := exactTagLineLen(entry, opts.extFields, opts.lineNumber, opts.escape)
		if memErr := specLedger.reserveHeld(recLen + 32); memErr != nil {
			sender.Decline("memory_limit_crossing")
			return nil, false, nil
		}
		line := formatTagLine(entry, opts.extFields, opts.lineNumber, opts.escape, false)
		raw := strings.TrimSuffix(line, "\n")
		candidates = append(candidates, commandprogram.TypedPipeRecord{
			Raw:   []byte(raw),
			Index: int32(i),
		})
		materializedBytes += int64(len(line))
	}

	if hook := inv.owners.OnBeforePreloadAccept; hook != nil {
		hook()
	}
	if !snap.Revalidate(inv.ctx) {
		sender.Decline("snapshot_invalidated_before_accept")
		return nil, false, nil
	}

	plan := commandprogram.TypedPipePlan{
		Mode:                "indexed_readtags_fzf",
		Reason:              "warm_declarations_index_prefix_pushdown",
		LogicalBytes:        snap.LogicalBytes,
		MaterializedBytes:   materializedBytes,
		TotalLogicalRecords: snap.TotalRows,
		CandidateRecords:    int64(len(candidates)),
	}
	if acceptErr := sender.Accept(plan); acceptErr != nil {
		return nil, false, nil
	}
	if inv.owners.OnPipelinePlan != nil {
		inv.owners.OnPipelinePlan(plan)
	}

	var sendErr error
	for _, rec := range candidates {
		if err := sender.Send(inv.ctx, rec); err != nil {
			sendErr = err
			break
		}
	}
	sender.Close(sendErr)
	return nil, true, sendErr
}

// tryReadtagsTypedPipeline negotiates a generated readtags --project-tags -> fzf
// pipeline with field-1 / subsequence pushdown and exact logical byte accounting.
func tryReadtagsTypedPipeline(inv *invocation, opts readtagsOptions, selected []tagEntry, ledger *rtMemoryLedger, existing *commandprogram.TypedPipeSender) (bool, error) {
	if inv.owners.PlanMode == PlanModeForceOff {
		if existing != nil {
			existing.Decline("plan_force_off")
		}
		return false, nil
	}
	sender := existing
	if sender == nil {
		prod, ok := inv.rawOutput.(commandprogram.TypedPipeProducer)
		if !ok {
			return false, nil
		}
		var negOK bool
		sender, negOK = prod.NegotiateTypedProducer(inv.ctx, commandprogram.TypedPipeProducerSpec{
			Producer:  "readtags_project_tags",
			Delimiter: '\n',
		})
		if !negOK {
			return false, nil
		}
	}

	cons := sender.Consumer
	if cons.Consumer != "fzf" || cons.Delimiter != '\n' || cons.Tail > 0 || cons.Ansi {
		sender.Decline("consumer_options_incompatible")
		return false, nil
	}
	if cons.Field1Required == "" && cons.ExactField1Prefix == "" && cons.ExactField1Substr == "" && cons.RequiredSubseq == "" {
		sender.Decline("no_selective_pushdown")
		return false, nil
	}

	candLedger := newRTMemoryLedger(inv.ctx, inv.owners.Revisions.Memory)
	defer candLedger.close()

	var logicalBytes, materializedBytes int64
	var candidates []commandprogram.TypedPipeRecord
	streamLimit := inv.owners.streamBytes()
	field1Only := cons.Field1Required != "" || cons.ExactField1Prefix != "" || cons.ExactField1Substr != ""

	for i, e := range selected {
		if inv.ctx.Err() != nil {
			sender.Decline("canceled")
			return false, nil
		}
		if field1Only {
			recLen := exactTagLineLen(e, opts.extFields, opts.lineNumber, opts.escape)
			logicalBytes += recLen
			if streamLimit > 0 && logicalBytes > streamLimit {
				sender.Decline("stream_bytes_crossing")
				return false, nil
			}
			if cons.RecordMaxBytes > 0 && recLen-1 > cons.RecordMaxBytes {
				sender.Decline("record_bytes_crossing")
				return false, nil
			}
			if !matchesReadtagsField1(e.Name, cons) {
				continue
			}
			if memErr := candLedger.reserveHeld(recLen + 32); memErr != nil {
				sender.Decline("memory_limit_crossing")
				return false, nil
			}
			line := formatTagLine(e, opts.extFields, opts.lineNumber, opts.escape, false)
			raw := strings.TrimSuffix(line, "\n")
			candidates = append(candidates, commandprogram.TypedPipeRecord{
				Raw:   []byte(raw),
				Index: int32(i),
			})
			materializedBytes += int64(len(line))
			continue
		}

		relLine, memErr := ledger.reserve(estimateTagLineBytes(e, opts.extFields, opts.lineNumber, opts.escape))
		if memErr != nil {
			sender.Decline("memory_limit_crossing")
			return false, nil
		}
		line := formatTagLine(e, opts.extFields, opts.lineNumber, opts.escape, false)
		relLine()

		recLen := int64(len(line))
		logicalBytes += recLen
		if streamLimit > 0 && logicalBytes > streamLimit {
			sender.Decline("stream_bytes_crossing")
			return false, nil
		}

		raw := strings.TrimSuffix(line, "\n")
		if cons.RecordMaxBytes > 0 && int64(len(raw)) > cons.RecordMaxBytes {
			sender.Decline("record_bytes_crossing")
			return false, nil
		}
		if asciiSubseqMatch(raw, cons.RequiredSubseq, cons.CaseInsensitive) {
			if memErr := candLedger.reserveHeld(int64(len(raw)) + 32); memErr != nil {
				sender.Decline("memory_limit_crossing")
				return false, nil
			}
			candidates = append(candidates, commandprogram.TypedPipeRecord{
				Raw:   []byte(raw),
				Index: int32(i),
			})
			materializedBytes += recLen
		}
	}

	reason := "generated_tags_subseq_pushdown"
	if field1Only {
		reason = "generated_tags_field1_pushdown"
	}
	plan := commandprogram.TypedPipePlan{
		Mode:                "indexed_readtags_fzf",
		Reason:              reason,
		LogicalBytes:        logicalBytes,
		MaterializedBytes:   materializedBytes,
		TotalLogicalRecords: int64(len(selected)),
		CandidateRecords:    int64(len(candidates)),
	}
	if acceptErr := sender.Accept(plan); acceptErr != nil {
		return false, nil
	}
	if inv.owners.OnPipelinePlan != nil {
		inv.owners.OnPipelinePlan(plan)
	}

	var sendErr error
	for _, rec := range candidates {
		if err := sender.Send(inv.ctx, rec); err != nil {
			sendErr = err
			break
		}
	}
	sender.Close(sendErr)
	return true, sendErr
}

func matchesReadtagsField1(name string, cons commandprogram.TypedPipeConsumerSpec) bool {
	// Preserve non-ASCII names and leading-whitespace names for fzf's own
	// Unicode normalization and AWK tokenization.
	if len(name) > 0 && name[0] <= ' ' {
		return true
	}
	for i := 0; i < len(name); i++ {
		if name[i] >= 0x80 {
			return true
		}
	}
	if cons.ExactField1Prefix != "" && !hasASCIIPrefix(name, cons.ExactField1Prefix, cons.PrefixCaseInsensitive) {
		return false
	}
	if cons.ExactField1Substr != "" && !containsASCIISubstr(name, cons.ExactField1Substr, cons.SubstrCaseInsensitive) {
		return false
	}
	if cons.Field1Required != "" && !asciiSubseqMatch(name, cons.Field1Required, cons.CaseInsensitive) {
		return false
	}
	return true
}

func hasASCIIPrefix(s, prefix string, caseInsensitive bool) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		c := s[i]
		if caseInsensitive && c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != prefix[i] {
			return false
		}
	}
	return true
}

func containsASCIISubstr(s, substr string, caseInsensitive bool) bool {
	n := len(substr)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	if !caseInsensitive {
		return strings.Contains(s, substr)
	}
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		match := true
		for j := 0; j < n; j++ {
			c := s[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != substr[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func exactTagLineLen(e tagEntry, extFields, lineNumber, escape bool) int64 {
	var n int64
	if escape {
		n += int64(escapedTagValueLen(e.Name))
		n += int64(len(e.File))
	} else {
		n += int64(len(e.Name)) + int64(len(e.File))
	}
	n += 2 // two '\t'
	if e.HasNumericAddress {
		n += int64(decimalIntLen(e.AddressLine))
	} else {
		n += int64(len(e.AddressPattern))
	}
	if extFields {
		n += 2 // ;"
		if e.Kind != "" {
			n += 6 // \tkind:
			if escape {
				n += int64(escapedTagValueLen(e.Kind))
			} else {
				n += int64(len(e.Kind))
			}
		}
		if e.FileScope {
			n += 6 // \tfile:
		}
		if lineNumber && e.AddressLine > 0 {
			n += 6 + int64(decimalIntLen(e.AddressLine)) // \tline:<digits>
		}
		for _, f := range e.Fields {
			n += 2 + int64(len(f.Key)) // \t<key>:
			if escape {
				n += int64(escapedTagValueLen(f.Value))
			} else {
				n += int64(len(f.Value))
			}
		}
	}
	n++ // '\n'
	return n
}

func escapedTagValueLen(s string) int {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c == '\\' || c < 0x20 || c == 0x7f {
			return len(escapeTagValue(s))
		}
	}
	return len(s)
}

func decimalIntLen(v int64) int {
	if v == 0 {
		return 1
	}
	n := 0
	if v < 0 {
		n = 1
		v = -v
	}
	for v > 0 {
		n++
		v /= 10
	}
	return n
}
