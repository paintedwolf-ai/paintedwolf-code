package repomap

import (
	"context"
	"slices"

	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// DocumentTags is the one reading of a file of up to tsparse.MaxAnalysisBytes:
// its definitions with those of the scripts in it, whether its syntax is whole,
// and where a part of it could not be read. Each script is read once, with its
// own grammar, and all of it counts in one budget. A script that cannot be read
// is such a part. Markdown is read by its renderer.
func DocumentTags(ctx context.Context, relHint string, src []byte, entry *grammars.LangEntry) FileTagOutcome {
	if entry == nil {
		return FileTagOutcome{Skip: SkipStats{NoGrammar: 1}}
	}
	if len(src) > tsparse.MaxAnalysisBytes {
		return FileTagOutcome{Language: entry.Name, Skip: SkipStats{Oversized: 1}}
	}
	ctx, stop, err := startBudget(ctx, *entry)
	if err != nil {
		return failedTags(entry.Name, parseFailure(err, entry.Name, len(src)))
	}
	defer stop()
	parsed := defaultTaggerCache.tag(ctx, *entry, src)
	if parsed.failure != nil {
		return failedTags(entry.Name, parsed.failure)
	}
	text := newLineTexts(src)
	out := parsed.facts.fileTags(relHint, entry.Name, text)
	if len(parsed.regions) == 0 {
		return out
	}
	for i, region := range parsed.regions {
		grammar := grammars.DetectLanguageByName(region.Language)
		if region.Language == "" || grammar == nil || i >= MaxEmbeddedRegions {
			out.FaultLine = earliest(out.FaultLine, region.Row+1)
			continue
		}
		script := defaultTaggerCache.tag(ctx, *grammar, src[region.Start:region.End])
		if script.failure != nil {
			if !script.failure.Final() {
				return failedTags(entry.Name, script.failure)
			}
			out.FaultLine = earliest(out.FaultLine, region.Row+1)
			continue
		}
		tags := region.inFile(script.facts.Tags)
		out.Tags = append(out.Tags, definitionTags(relHint, grammar.Name, tags, text)...)
		out.Definitions = append(out.Definitions, definitionSpans(tags, len(src))...)
		if line := script.facts.FaultLine; line > 0 {
			out.FaultLine = earliest(out.FaultLine, region.Row+line)
		}
		out.Health = region.addHealth(out.Health, script.facts.Health)
	}
	sortTags(out.Tags)
	out.Skip.NoTags = 0
	if len(out.Tags) == 0 {
		out.Skip.NoTags = 1
	}
	return out
}

func failedTags(language string, failure *tsparse.Failure) FileTagOutcome {
	skip := SkipStats{ParseFailed: 1}
	if failure.Incomplete() {
		skip = SkipStats{ParseIncomplete: 1}
	}
	return FileTagOutcome{Language: language, Skip: skip, Failure: failure}
}

// inFile moves tags of the region's own text to their place in the file.
func (r EmbeddedRegion) inFile(tags []gotreesitter.Tag) []gotreesitter.Tag {
	out := slices.Clone(tags)
	for i := range out {
		out[i].Range, out[i].NameRange = r.fileRange(out[i].Range), r.fileRange(out[i].NameRange)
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

// addHealth judges a file with a script in it: a broken script breaks the file.
func (r EmbeddedRegion) addHealth(file, script syntaxhealth.Report) syntaxhealth.Report {
	if script.Status != syntaxhealth.StatusBroken {
		return file
	}
	file.Status = syntaxhealth.StatusBroken
	file.Burden.SpanBytes += script.Burden.SpanBytes
	file.Burden.Faults += script.Burden.Faults
	file.DiagnosticsTruncated = file.DiagnosticsTruncated || script.DiagnosticsTruncated
	for _, d := range script.Diagnostics {
		if d.Row == 1 {
			d.Col += r.Column
		}
		if d.EndRow == 1 {
			d.EndCol += r.Column
		}
		d.Row, d.EndRow = d.Row+r.Row, d.EndRow+r.Row
		d.StartByte, d.EndByte = d.StartByte+r.Start, d.EndByte+r.Start
		file.Diagnostics = append(file.Diagnostics, d)
	}
	return file
}
