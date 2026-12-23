package command

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/optionalwork"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// recordSourceNavReadDelivery captures typed read and area observations
// from one confirmed mapped command source delivery on an attached root.
func recordSourceNavReadDelivery(ctx context.Context, run *programRun, pin toolcontract.SourcePin, captured []byte, obs evidence.DeliveredSourceObservation) {
	if run == nil || run.tc.Host.SourceNavDisabled || run.tc.Effects.Out == nil || len(captured) == 0 || len(captured) > sourcenav.MaxRevisionBytes {
		return
	}
	if !strings.HasPrefix(pin.SourceID, "disk:") || strings.TrimSpace(pin.SHA256) == "" {
		return
	}
	location, ok := run.tc.ResolveSourceCapture(pin.SourceID)
	if !ok {
		return
	}
	absPath := filepath.Join(location.Disk.Root, location.Disk.Rel)
	root, rel, inside := run.tc.SourceLocation(absPath)
	if !inside || rel == "" {
		return
	}
	fact := obs.Record().SourceDelivery
	if fact.StartLine < 1 || fact.EndLine < fact.StartLine {
		return
	}
	viewID := strings.TrimSpace(string(run.tc.Source.ProjectRootBranches[root.ID]))
	if viewID == "" {
		viewID = strings.TrimSpace(string(run.tc.Source.ProjectSourceBranch))
	}
	if viewID == "" {
		viewID = "primary"
	}

	nav := &run.tc.Effects.Out.Facts.SourceNav
	if nav.InvocationID == "" {
		nav.InvocationID = firstNonEmptyStr(strings.TrimSpace(run.tc.Invocation.ID), strings.TrimSpace(run.tc.Identity.ToolCallID))
	}

	firstLine, lastLine, clipped := sourcenav.CompleteDeliveredLineInterval(captured, fact.SourceStartByte, fact.SourceEndByte)
	if clipped {
		nav.Reads = append(nav.Reads, guidance.SourceNavReadWindow{
			RootID: root.ID, ViewID: viewID, Path: rel, Revision: pin.SHA256,
			FirstLine: fact.StartLine, LastLine: fact.EndLine, Clipped: true,
		})
		return
	}
	dirRel := filepath.ToSlash(filepath.Dir(filepath.FromSlash(rel)))
	// Bind directory listing strictly to the captured view's root; never mix
	// live workspace disk metadata into a non-primary overlay view.
	viewRoot := filepath.Clean(location.Disk.Root)
	allowDiskMetadata := viewRoot != "" && (viewID == "primary" || viewRoot != filepath.Clean(root.Path))
	record := areaReadInput{
		rootID:            root.ID,
		viewRoot:          viewRoot,
		viewID:            viewID,
		dirRel:            dirRel,
		fileRel:           rel,
		revision:          pin.SHA256,
		firstLine:         firstLine,
		lastLine:          lastLine,
		captured:          captured,
		allowDiskMetadata: allowDiskMetadata,
		allowRead:         run.tc.NameAuthority(ctx),
	}
	recordObservedRead(ctx, nav, record, true)
}

type areaReadInput struct {
	rootID            string
	viewRoot          string
	viewID            string
	dirRel            string
	fileRel           string
	revision          string
	firstLine         int
	lastLine          int
	captured          []byte
	allowDiskMetadata bool
	allowRead         func(ctx context.Context, absPath string, dir bool) bool
}

// recordObservedRead records the lines a call delivered from one revision. The
// span is a fact of the delivery and is kept even when the source cannot be
// parsed; the parse adds what a note about a partial read names.
func recordObservedRead(ctx context.Context, nav *guidance.SourceNavObservation, in areaReadInput, window bool) {
	if window {
		source, parsed := deliveredParse(ctx, nav, in, parseSourceNavUnits)
		nav.Reads = append(nav.Reads, guidance.SourceNavReadWindow{
			RootID: in.rootID, ViewID: in.viewID, Path: in.fileRel, Revision: in.revision,
			FirstLine: in.firstLine, LastLine: in.lastLine, SourceBytes: source, ParsedUnits: parsed,
		})
	}
	nav.AreaReads = append(nav.AreaReads, guidance.SourceNavAreaRead{
		RootID: in.rootID, ViewID: in.viewID, Dir: in.dirRel, Path: in.fileRel, Revision: in.revision,
		FirstLine: in.firstLine, LastLine: in.lastLine, ObservedLines: in.lastLine - in.firstLine + 1,
		Generated: sourcenav.DetectGeneratedSource(filekind.LanguageForPath(in.fileRel), in.captured) == sourcenav.GeneratedDeclared,
		Directory: directoryListing(ctx, in),
	})
}

type parseUnits func(context.Context, areaReadInput) *guidance.SourceNavParsedUnits

// deliveredParse returns the parse of a delivered revision, made once for each
// invocation. An invocation parses a bounded amount of source, so what a
// command's notes can say depends on what it read and not on how fast.
func deliveredParse(ctx context.Context, nav *guidance.SourceNavObservation, in areaReadInput, parse parseUnits) ([]byte, *guidance.SourceNavParsedUnits) {
	if source, parsed, ok := nav.LookupReadCache(in.rootID, in.viewID, in.fileRel, in.revision); ok {
		return source, parsed
	}
	if nav.ParsedBytes()+len(in.captured) > sourcenav.MaxInvocationParseBytes {
		return nil, nil
	}
	// The caller releases its capture when it leaves.
	in.captured = bytes.Clone(in.captured)
	parsed, _ := optionalwork.Do(ctx, "source_nav.delivered_parse", func() *guidance.SourceNavParsedUnits {
		return parse(ctx, in)
	})
	if ctx.Err() != nil {
		return nil, nil
	}
	source := in.captured
	if parsed == nil {
		source = nil
	}
	nav.StoreReadCache(in.rootID, in.viewID, in.fileRel, in.revision, len(in.captured), source, parsed)
	return source, parsed
}

// parseSourceNavUnits parses one delivered revision. The result is bound to that
// revision and serves every window of it that the invocation delivered.
func parseSourceNavUnits(ctx context.Context, in areaReadInput) *guidance.SourceNavParsedUnits {
	out := repomap.TagsFromBytes(ctx, in.fileRel, in.captured)
	if out.Failure != nil || ctx.Err() != nil {
		return nil
	}
	lang := strings.ToLower(strings.TrimSpace(out.Language))
	if lang == "" || out.Skip.NoGrammar > 0 {
		return nil
	}
	units := make([]guidance.SourceNavStructuralUnit, len(out.Units))
	for i, u := range out.Units {
		units[i] = guidance.SourceNavStructuralUnit{
			Kind:      u.Kind,
			Name:      u.Name,
			NameLine:  u.NameLine,
			FirstLine: u.FirstLine,
			LastLine:  u.LastLine,
			StartByte: u.StartByte,
			EndByte:   u.EndByte,
			Named:     u.Named,
		}
	}
	return &guidance.SourceNavParsedUnits{
		RootID:         in.rootID,
		ViewID:         in.viewID,
		Path:           in.fileRel,
		Revision:       in.revision,
		Language:       lang,
		Units:          units,
		UnitsTruncated: out.UnitsTruncated,
	}
}

// ObservedAreaReadInput describes one authorized, revision-verified workspace
// read that delivered its lines to a program and not to the model.
type ObservedAreaReadInput struct {
	RootID, ViewRoot, ViewID, FileRel, Revision string
	FirstLine, LastLine                         int
	Captured                                    []byte
	AllowDiskMetadata                           bool
	AllowRead                                   func(ctx context.Context, absPath string, dir bool) bool
}

// RecordObservedAreaRead records such a read, for instance one by a Python
// guest, as a command's read is recorded but without a read window.
func RecordObservedAreaRead(ctx context.Context, nav *guidance.SourceNavObservation, in ObservedAreaReadInput) {
	if nav == nil || in.FirstLine < 1 || in.LastLine < in.FirstLine || len(in.Captured) == 0 {
		return
	}
	recordObservedRead(ctx, nav, areaReadInput{
		rootID: in.RootID, viewRoot: filepath.Clean(in.ViewRoot), viewID: in.ViewID,
		dirRel:  filepath.ToSlash(filepath.Dir(filepath.FromSlash(in.FileRel))),
		fileRel: in.FileRel, revision: in.Revision,
		firstLine: in.FirstLine, lastLine: in.LastLine, captured: in.Captured,
		allowDiskMetadata: in.AllowDiskMetadata, allowRead: in.AllowRead,
	}, false)
}
