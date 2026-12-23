package repomap

import (
	"context"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// FileTagOutcome contains definitions or analysis failures for one source file.
type FileTagOutcome struct {
	Tags        []Tag
	Definitions []DefinitionSpan
	Calls       []CallReference
	Units       []StructuralUnit
	// UnitsTruncated reports that Units stops at its bound; other facts are whole.
	UnitsTruncated bool
	Callables      []CallableFact
	Gaps           []EmbeddedGap
	Language       string
	Failure        *tsparse.Failure
	Skip           SkipStats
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

func tagTreeWithQuery(q *gotreesitter.Query, tree *gotreesitter.Tree) []gotreesitter.Tag {
	if q == nil || tree == nil || tree.RootNode() == nil {
		return nil
	}
	matches := q.Execute(tree)
	if len(matches) == 0 {
		return nil
	}
	source := tree.Source()
	tags := make([]gotreesitter.Tag, 0, len(matches))
	for _, m := range matches {
		tag := extractTagFromMatch(m, source)
		if tag.Kind != "" {
			tags = append(tags, tag)
		}
	}
	return tags
}

func extractTagFromMatch(m gotreesitter.QueryMatch, source []byte) gotreesitter.Tag {
	var tag gotreesitter.Tag
	for _, c := range m.Captures {
		switch {
		case c.Name == "name":
			tag.Name = c.Node.Text(source)
			tag.NameRange = c.Node.Range()
		case strings.HasPrefix(c.Name, "definition.") || strings.HasPrefix(c.Name, "reference."):
			tag.Kind = c.Name
			tag.Range = c.Node.Range()
		}
	}
	if tag.Kind != "" && tag.Name == "" {
		tag.Name = string(source[tag.Range.StartByte:tag.Range.EndByte])
		tag.NameRange = tag.Range
	}
	return tag
}

func tagSourceWithGrammarTree(ctx context.Context, rel string, src []byte, entry grammars.LangEntry, scope FactScope, retainTree bool) (FileTagOutcome, *gotreesitter.Tree) {
	parsed := defaultTaggerCache.tagWithOptions(ctx, entry, src, scope, retainTree)
	if parsed.failure != nil {
		skip := SkipStats{ParseFailed: 1}
		if parsed.failure.Incomplete() {
			skip = SkipStats{ParseIncomplete: 1}
		}
		return FileTagOutcome{Language: entry.Name, Skip: skip, Failure: parsed.failure}, nil
	}
	return parsed.facts.FileTags(rel, entry.Name), parsed.tree
}

// FileTags projects successful extraction into the same file-relative
// navigation result used by TagsFromBytesWithGrammar.
func (f TreeFacts) FileTags(rel, language string) FileTagOutcome {
	if !f.HasTagger {
		return FileTagOutcome{Language: language, Skip: SkipStats{NoTagger: 1}}
	}
	out := FileTagOutcome{
		Tags:           definitionTags(rel, language, f.Tags),
		Definitions:    f.Definitions,
		Calls:          f.Calls,
		Units:          f.Units,
		UnitsTruncated: f.UnitsTruncated,
		Callables:      f.Callables,
		Gaps:           f.Gaps,
		Language:       language,
	}
	if len(out.Tags) == 0 {
		out.Skip.NoTags = 1
	}
	return out
}
