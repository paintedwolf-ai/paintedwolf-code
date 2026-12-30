package repomap

import (
	"context"
	"slices"
	"strings"

	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// Document is a parsed file with the scripts in it. Its reader releases it.
type Document struct {
	Tree *gotreesitter.Tree
	// Definitions are the document's own, without those of its scripts.
	Definitions []DefinitionSpan
	FaultLine   int
	Health      syntaxhealth.Report
	// Scripts are in source order.
	Scripts []Script
}

// Script is one script in a page or component.
type Script struct {
	Region EmbeddedRegion
	// Document counts places from the start of the script. It is nil when the
	// script is not read: its language is not supported, or the file has more
	// than MaxEmbeddedRegions and reading ends here.
	Document *Document
}

// Release ends the use of every tree of the document.
func (d *Document) Release() {
	if d == nil {
		return
	}
	for _, script := range d.Scripts {
		script.Document.Release()
	}
	if d.Tree != nil {
		d.Tree.Release()
	}
}

// DocumentTags returns the definitions of a file of up to MaxAnalysisBytes,
// with those of the scripts in it, each read once with its own grammar. Markdown
// and a file without a grammar or a query have no document.
func DocumentTags(ctx context.Context, relHint string, src []byte, entry *grammars.LangEntry) (out FileTagOutcome, doc *Document) {
	if entry == nil {
		return FileTagOutcome{Skip: SkipStats{NoGrammar: 1}}, nil
	}
	if len(src) > tsparse.MaxAnalysisBytes {
		return FileTagOutcome{Skip: SkipStats{Oversized: 1}}, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			doc.Release()
			out, doc = failedTags(entry.Name, analysisPanic(entry.Name, len(src), recovered)), nil
		}
	}()
	parsed := defaultTaggerCache.tagWithOptions(ctx, *entry, src, true)
	if parsed.failure != nil {
		return failedTags(entry.Name, parsed.failure), nil
	}
	if parsed.tree == nil {
		return parsed.facts.FileTags(relHint, entry.Name, src), nil
	}
	doc = &Document{Tree: parsed.tree, Definitions: parsed.facts.Definitions, FaultLine: parsed.facts.FaultLine, Health: parsed.facts.Health}
	out = parsed.facts.FileTags(relHint, entry.Name, src)
	regions := EmbeddedRegions(ctx, entry.Name, parsed.tree, src)
	if len(regions) == 0 {
		return out, doc
	}
	lines := strings.Split(string(src), "\n")
	out.Definitions = slices.Clone(out.Definitions)
	readable := 0
	for _, region := range regions {
		if region.Language != "" {
			readable++
		}
		if region.Handler && readable <= MaxEmbeddedRegions {
			continue // A handler declares nothing.
		}
		script := Script{Region: region}
		if grammar := grammars.DetectLanguageByName(region.Language); region.Language != "" && grammar != nil && readable <= MaxEmbeddedRegions {
			read := defaultTaggerCache.tagWithOptions(ctx, *grammar, src[region.Start:region.End], true)
			if read.failure != nil {
				doc.Release()
				return failedTags(entry.Name, read.failure), nil
			}
			script.Document = &Document{Tree: read.tree, Definitions: read.facts.Definitions, FaultLine: read.facts.FaultLine, Health: read.facts.Health}
			if read.facts.FaultLine > 0 {
				out.FaultLine = earliest(out.FaultLine, region.Row+read.facts.FaultLine)
			}
			tags := region.fileTags(read.facts.Tags)
			out.Tags = append(out.Tags, definitionTags(relHint, grammar.Name, tags, lines)...)
			out.Definitions = append(out.Definitions, definitionSpans(tags)...)
		} else {
			out.FaultLine = earliest(out.FaultLine, region.Row+1)
		}
		doc.Scripts = append(doc.Scripts, script)
	}
	if failure := tsparse.CancellationFailure(ctx, entry.Name, len(src)); failure != nil {
		doc.Release()
		return failedTags(entry.Name, failure), nil
	}
	sortTags(out.Tags)
	out.Skip.NoTags = 0
	if len(out.Tags) == 0 {
		out.Skip.NoTags = 1
	}
	return out, doc
}

// fileTags moves tags of the region's own text to their place in the file.
func (r EmbeddedRegion) fileTags(tags []gotreesitter.Tag) []gotreesitter.Tag {
	out := make([]gotreesitter.Tag, 0, len(tags))
	for _, tag := range tags {
		tag.Range, tag.NameRange = r.fileRange(tag.Range), r.fileRange(tag.NameRange)
		out = append(out, tag)
	}
	return out
}

func (r EmbeddedRegion) fileRange(at gotreesitter.Range) gotreesitter.Range {
	at.StartByte += uint32(r.Start) //nolint:gosec // a region lies inside its file
	at.EndByte += uint32(r.Start)   //nolint:gosec // a region lies inside its file
	for _, point := range []*gotreesitter.Point{&at.StartPoint, &at.EndPoint} {
		if point.Row == 0 {
			point.Column += uint32(r.Column) //nolint:gosec // a region lies inside its file
		}
		point.Row += uint32(r.Row) //nolint:gosec // a region lies inside its file
	}
	return at
}
