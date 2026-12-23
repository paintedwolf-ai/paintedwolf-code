package repomap

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// FileTagOutcome contains definitions or analysis failures for one source file.
type FileTagOutcome struct {
	Tags           []Tag
	Definitions    []DefinitionSpan
	Calls          []CallReference
	Units          []StructuralUnit
	UnitsTruncated bool
	Callables      []CallableFact
	Language       string
	Failure        *tsparse.Failure
	// EmbeddedFailure reports that a block in another language, such as a
	// page's script, was not analyzed. The facts of the file around it hold;
	// those of the block are missing.
	EmbeddedFailure *tsparse.Failure
	Skip            SkipStats
}

func definitionTags(rel, langName string, raw []gotreesitter.Tag) []Tag {
	out := make([]Tag, 0, len(raw))
	for _, t := range raw {
		if !strings.HasPrefix(t.Kind, "definition.") {
			continue
		}
		line := int(t.NameRange.StartPoint.Row) + 1
		out = append(out, Tag{
			Kind:     strings.TrimPrefix(t.Kind, "definition."),
			Name:     cleanTagName(langName, t.Name),
			File:     rel,
			Line:     line,
			Language: langName,
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Line < out[j].Line })
	return out
}

func cleanTagName(langName, name string) string {
	if langName != "css" || !strings.ContainsAny(name, "\r\n") {
		return name
	}
	return strings.Join(strings.Fields(name), " ")
}

func definitionSpans(raw []gotreesitter.Tag) []DefinitionSpan {
	out := make([]DefinitionSpan, 0, len(raw))
	for _, tag := range raw {
		if !strings.HasPrefix(tag.Kind, "definition.") {
			continue
		}
		startByte := int(tag.Range.StartByte)
		endByte := int(tag.Range.EndByte)
		startRow := int(tag.Range.StartPoint.Row)
		endRow := int(tag.Range.EndPoint.Row)
		endCol := int(tag.Range.EndPoint.Column)
		firstLine, lastLine := InclusiveLineSpan(startByte, endByte, startRow, endRow, endCol)
		nameLine := int(tag.NameRange.StartPoint.Row) + 1
		if tag.NameRange.EndByte <= tag.NameRange.StartByte {
			nameLine = firstLine
		}
		out = append(out, DefinitionSpan{
			Kind:      strings.TrimPrefix(tag.Kind, "definition."),
			Name:      tag.Name,
			StartByte: startByte,
			EndByte:   endByte,
			StartRow:  startRow,
			StartCol:  int(tag.Range.StartPoint.Column),
			EndRow:    endRow,
			EndCol:    endCol,
			NameLine:  nameLine,
			FirstLine: firstLine,
			LastLine:  lastLine,
		})
	}
	return out
}

// tagWithRecover returns only complete bounded parses and runs optional
// single-parse CST extraction before releasing the tree.
func tagWithRecover(
	query *gotreesitter.Query,
	parse func() (*gotreesitter.Tree, error),
	inspect func(tree *gotreesitter.Tree, raw []gotreesitter.Tag),
) (tags []gotreesitter.Tag, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			tags, err = nil, &tsparse.Failure{Reason: "panic", Cause: fmt.Errorf("tag extraction panic: %v", recovered)}
		}
	}()
	tree, err := parse()
	if err != nil {
		return nil, err
	}
	defer tree.Release()
	raw := queryTags(query, tree)
	if inspect != nil {
		inspect(tree, raw)
	}
	return raw, nil
}

// queryTags reads the tags of a parsed tree. It holds no node once it returns:
// the tree's memory goes back to the parser. A declaration that several patterns
// match is what the first of them says.
func queryTags(query *gotreesitter.Query, tree *gotreesitter.Tree) []gotreesitter.Tag {
	if tree.RootNode() == nil {
		return nil
	}
	source := tree.Source()
	var tags []gotreesitter.Tag
	type declaration struct{ node, name gotreesitter.Range }
	type kept struct{ tag, pattern int }
	declared := make(map[declaration]kept)
	for _, match := range query.Execute(tree) {
		var tag gotreesitter.Tag
		for _, capture := range match.Captures {
			switch {
			case capture.Name == "name":
				tag.Name, tag.NameRange = capture.Node.Text(source), capture.Node.Range()
			case strings.HasPrefix(capture.Name, "definition."), strings.HasPrefix(capture.Name, "reference."):
				tag.Kind, tag.Range = capture.Name, capture.Node.Range()
			}
		}
		if tag.Kind == "" {
			continue
		}
		if tag.Name == "" {
			tag.Name, tag.NameRange = string(source[tag.Range.StartByte:tag.Range.EndByte]), tag.Range
		}
		trimName(&tag)
		if strings.HasPrefix(tag.Kind, "definition.") {
			key := declaration{node: tag.Range, name: tag.NameRange}
			if earlier, ok := declared[key]; ok {
				if match.PatternIndex < earlier.pattern {
					tags[earlier.tag] = tag
					declared[key] = kept{tag: earlier.tag, pattern: match.PatternIndex}
				}
				continue
			}
			declared[key] = kept{tag: len(tags), pattern: match.PatternIndex}
		}
		tags = append(tags, tag)
	}
	return tags
}

// trimName drops the blank a grammar may include before a name.
func trimName(tag *gotreesitter.Tag) {
	if tag.Name = strings.TrimLeft(tag.Name, " \t"); tag.Name == "" {
		return
	}
	if at := tag.NameRange.EndByte - uint32(len(tag.Name)); at > tag.NameRange.StartByte { //nolint:gosec // a name is shorter than its file
		tag.NameRange.StartPoint.Column += at - tag.NameRange.StartByte
		tag.NameRange.StartByte = at
	}
}

func tagSourceWithGrammar(ctx context.Context, rel string, src []byte, entry grammars.LangEntry, cache *taggerCache) FileTagOutcome {
	parsed := cache.tag(ctx, entry, src)
	if parsed.noTagger {
		return FileTagOutcome{
			Language: entry.Name,
			Skip:     SkipStats{NoTagger: 1},
		}
	}
	if parsed.failure != nil {
		skip := SkipStats{ParseFailed: 1}
		if parsed.failure.Incomplete() {
			skip = SkipStats{ParseIncomplete: 1}
		}
		return FileTagOutcome{Language: entry.Name, Skip: skip, Failure: parsed.failure}
	}
	defs := definitionSpans(parsed.tags)
	tags := definitionTags(rel, entry.Name, parsed.tags)
	if len(tags) == 0 {
		return FileTagOutcome{
			Calls:           parsed.calls,
			Units:           parsed.units,
			UnitsTruncated:  parsed.unitsTruncated,
			Callables:       parsed.callables,
			EmbeddedFailure: parsed.embedded,
			Language:        entry.Name,
			Skip:            SkipStats{NoTags: 1},
		}
	}
	return FileTagOutcome{
		Tags:            tags,
		Definitions:     defs,
		Calls:           parsed.calls,
		Units:           parsed.units,
		UnitsTruncated:  parsed.unitsTruncated,
		Callables:       parsed.callables,
		EmbeddedFailure: parsed.embedded,
		Language:        entry.Name,
	}
}
