package command

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func (r *programRun) scratchRelPath(normPath string) (string, bool) {
	if r == nil {
		return "", false
	}
	trimmed := strings.TrimSpace(normPath)
	if trimmed == "" {
		return "", false
	}
	for _, prefix := range []string{"@scratch/", "$scratch/"} {
		if strings.HasPrefix(trimmed, prefix) {
			dest, err := scratch.NormalizeDestination(strings.TrimPrefix(trimmed, prefix))
			if err != nil {
				return "", false
			}
			return dest.RelPath, true
		}
	}
	scratchDir := strings.TrimSpace(r.tc.Host.SessionScratchDir)
	if scratchDir == "" {
		return "", false
	}
	cleanScratch := filepath.Clean(fspath.CanonicalPath(scratchDir))
	cleanPath := filepath.Clean(fspath.CanonicalPath(trimmed))
	rel, err := filepath.Rel(cleanScratch, cleanPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	dest, err := scratch.NormalizeDestination(filepath.ToSlash(rel))
	if err != nil {
		return "", false
	}
	return dest.RelPath, true
}

func scratchCustodyMarkers(assessment scratchexport.CustodyAssessment) []string {
	if !assessment.Found && !assessment.PendingIntent {
		return nil
	}
	isExternal := assessment.ExternalUntrusted ||
		assessment.Custody == scratchexport.CustodyExternal ||
		assessment.Custody == scratchexport.CustodyMixed ||
		assessment.PendingIntent
	if !isExternal {
		return nil
	}
	var out []string
	out = appendUniqueProvenanceStrings(out, assessment.SourceURLs...)
	if len(out) == 0 {
		sourceTool := strings.TrimSpace(assessment.Record.SourceTool)
		if sourceTool == "" {
			sourceTool = "unknown"
		}
		custody := string(assessment.Custody)
		if custody == "" {
			custody = string(scratchexport.CustodyExternal)
		}
		out = append(out, fmt.Sprintf("scratch-export:%s:%s", sourceTool, custody))
	}
	return out
}

func (r *programRun) inspectScratchCustody(rel string) (scratchexport.CustodyAssessment, bool, error) {
	if r == nil || r.tc.Host.ScratchExport == nil {
		return scratchexport.CustodyAssessment{}, false, nil
	}
	scratchDir := strings.TrimSpace(r.tc.Host.SessionScratchDir)
	metaDir := strings.TrimSpace(r.tc.Host.SessionScratchExportMetaDir)
	sessionID := strings.TrimSpace(r.tc.Identity.SessionID)
	if scratchDir == "" || metaDir == "" || sessionID == "" {
		return scratchexport.CustodyAssessment{}, false, nil
	}
	assessment, err := r.tc.Host.ScratchExport.Inspect(metaDir, scratchDir, sessionID, rel, true)
	if err != nil {
		return scratchexport.CustodyAssessment{}, false, err
	}
	return assessment, true, nil
}

func (r *programRun) lookupCustodyURLs(ctx context.Context, normPaths []string) ([]string, error) {
	var urls []string
	var storeQueryPaths []string
	r.provenance.mu.Lock()
	for _, p := range normPaths {
		if p == "" {
			continue
		}
		if inProg, ok := r.provenance.custodyFiles[p]; ok && len(inProg) > 0 {
			urls = appendUniqueProvenanceStrings(urls, inProg...)
		} else if !r.provenance.clearedFiles[p] {
			urls = appendUniqueProvenanceStrings(urls, r.treeCustodyLocked(p)...)
		}
		if r.provenance.clearedFiles == nil || !r.provenance.clearedFiles[p] {
			storeQueryPaths = appendUniqueProvenanceStrings(storeQueryPaths, p)
		}
	}
	r.provenance.mu.Unlock()

	for _, p := range storeQueryPaths {
		rel, ok := r.scratchRelPath(p)
		if !ok {
			continue
		}
		assessment, checked, err := r.inspectScratchCustody(rel)
		if err != nil {
			return nil, err
		}
		if checked {
			urls = appendUniqueProvenanceStrings(urls, scratchCustodyMarkers(assessment)...)
		}
	}

	store := r.custody
	if store == nil || len(storeQueryPaths) == 0 {
		return urls, nil
	}
	projDir := r.projectDir()
	sessionIDs := []string{r.tc.Identity.SessionID}
	if chatID := r.tc.ChatSessionID(); chatID != "" && chatID != r.tc.Identity.SessionID {
		sessionIDs = append(sessionIDs, chatID)
	}
	for _, sid := range sessionIDs {
		if sid == "" {
			continue
		}
		found, err := store.ExternalCustodyURLsForPaths(ctx, sid, projDir, storeQueryPaths)
		if err != nil {
			return nil, err
		}
		urls = appendUniqueProvenanceStrings(urls, found...)
	}
	return urls, nil
}

type nativeFileCustody struct {
	custody         string
	sources         []string
	destinations    []string
	urls            []string
	scratchSrc      *scratchexport.CustodyAssessment
	scratchDestRels []string
}

func (r *programRun) prepareNativeFileCustody(ctx context.Context, name string, targets []commandprogram.PathTarget) (nativeFileCustody, error) {
	if r == nil || len(targets) == 0 {
		return nativeFileCustody{}, nil
	}
	spec, _ := r.catalogCommand(name)
	plan := nativeFileCustody{custody: spec.Custody}
	switch spec.Custody {
	case toolcontract.FileCustodyRemove:
		for _, target := range targets {
			plan.sources = append(plan.sources, r.normalizeProvenancePath("", target.Path))
		}
	case toolcontract.FileCustodyCopy, toolcontract.FileCustodyMove:
		for _, target := range targets {
			path := r.normalizeProvenancePath("", target.Path)
			if path == "" {
				continue
			}
			if target.Write {
				plan.destinations = appendUniqueProvenanceStrings(plan.destinations, path)
			} else {
				plan.sources = appendUniqueProvenanceStrings(plan.sources, path)
			}
		}
		if len(plan.destinations) == 0 && len(targets) >= 2 {
			if last := r.normalizeProvenancePath("", targets[len(targets)-1].Path); last != "" {
				plan.destinations = []string{last}
				plan.sources = nil
				for _, target := range targets[:len(targets)-1] {
					plan.sources = appendUniqueProvenanceStrings(plan.sources, r.normalizeProvenancePath("", target.Path))
				}
			}
		}
		urls, err := r.lookupCustodyURLs(ctx, plan.sources)
		if err != nil {
			return nativeFileCustody{}, err
		}
		plan.urls = urls
		if len(plan.sources) == 1 {
			if srcRel, ok := r.scratchRelPath(plan.sources[0]); ok {
				assessment, checked, inspectErr := r.inspectScratchCustody(srcRel)
				if inspectErr != nil {
					return nativeFileCustody{}, inspectErr
				}
				if checked && assessment.Found {
					copied := assessment
					plan.scratchSrc = &copied
					for _, dst := range plan.destinations {
						if destRel, ok := r.scratchRelPath(dst); ok {
							plan.scratchDestRels = appendUniqueProvenanceStrings(plan.scratchDestRels, destRel)
						}
					}
				}
			}
		}
	}
	return plan, nil
}

func (p nativeFileCustody) apply(run *programRun) {
	if p.custody == toolcontract.FileCustodyRemove || p.custody == toolcontract.FileCustodyMove {
		for _, source := range p.sources {
			if !slices.Contains(p.destinations, source) {
				run.clearCustodyFile(source)
			}
		}
	}
	for _, destination := range p.destinations {
		if len(p.urls) > 0 {
			run.addCustodyFile(destination, p.urls)
		} else {
			run.clearCustodyFile(destination)
		}
	}
	if p.scratchSrc != nil && len(p.scratchDestRels) > 0 && run != nil && run.tc.Host.ScratchExport != nil {
		scratchDir := strings.TrimSpace(run.tc.Host.SessionScratchDir)
		metaDir := strings.TrimSpace(run.tc.Host.SessionScratchExportMetaDir)
		if scratchDir != "" && metaDir != "" {
			exactCopy := p.custody == toolcontract.FileCustodyCopy && !p.scratchSrc.Mutated && !p.scratchSrc.PendingIntent
			for _, destRel := range p.scratchDestRels {
				if _, err := run.tc.Host.ScratchExport.RecordDerivedCopy(metaDir, scratchDir, p.scratchSrc.Record, destRel, exactCopy); err != nil {
					run.recordCustodyError(err)
				}
			}
		}
	}
}

func (r *programRun) invokeWithFileCustody(ctx context.Context, action string, targets []commandprogram.PathTarget, invoke func() (toolcontract.ProducerResult, error)) (toolcontract.ProducerResult, error) {
	plan, err := r.prepareNativeFileCustody(ctx, action, targets)
	if err != nil {
		result := ownerFailure(err)
		result.EffectCertainty = toolcontract.EffectNone
		return result, err
	}
	result, err := invoke()
	if err == nil && result.Status == 0 {
		plan.apply(r)
	}
	return result, err
}
