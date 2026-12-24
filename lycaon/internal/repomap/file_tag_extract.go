package repomap

import (
	"context"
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
	// UnitsTruncated reports that the unit limit left some out.
	UnitsTruncated bool
	Callables      []CallableFact
	Gaps           []EmbeddedGap
	Language       string
	Failure        *tsparse.Failure
	Skip           SkipStats
}

func definitionTags(rel, langName string, raw []gotreesitter.Tag, src []byte) []Tag {
	out := make([]Tag, 0, len(raw))
	lines := strings.Split(string(src), "\n")
	for _, t := range raw {
		if !strings.HasPrefix(t.Kind, "definition.") {
			continue
		}
		line := int(t.NameRange.StartPoint.Row) + 1
		out = append(out, Tag{
			Kind:      strings.TrimPrefix(t.Kind, "definition."),
			Name:      cleanTagName(langName, t.Name),
			File:      rel,
			Line:      line,
			Language:  langName,
			Signature: signatureLine(lines, line),
			Doc:       leadingComment(lines, line),
		})
	}
	sortTags(out)
	return out
}

func cleanTagName(langName, name string) string {
	if langName != "css" || !strings.ContainsAny(name, "\r\n") {
		return name
	}
	return strings.Join(strings.Fields(name), " ")
}

// Bounds on the text carried with a tag.
const (
	signatureRunes = 160
	docRunes       = 240
)

func boundRunes(text string, limit int) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) > limit {
		runes = runes[:limit]
	}
	return string(runes)
}

func signatureLine(lines []string, line int) string {
	if line < 1 || line > len(lines) {
		return ""
	}
	return boundRunes(lines[line-1], signatureRunes)
}

var commentMarkers = []string{"///", "//!", "//", "/**", "/*", "*/", "*", "#", "--", "\"\"\""}

// leadingComment joins the comment lines directly above a definition; a
// blank line ends it, and attributes between comment and definition are skipped.
func leadingComment(lines []string, line int) string {
	var parts []string
	for i := line - 2; i >= 0 && len(parts) < 6; i-- {
		text := strings.TrimSpace(lines[i])
		if text == "" {
			break
		}
		if strings.HasPrefix(text, "#[") || strings.HasPrefix(text, "@") {
			continue
		}
		marker := ""
		for _, m := range commentMarkers {
			if strings.HasPrefix(text, m) {
				marker = m
				break
			}
		}
		if marker == "" {
			break
		}
		parts = append([]string{strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(text, marker), "*/"))}, parts...)
	}
	return boundRunes(strings.Join(parts, " "), docRunes)
}

func definitionSpans(raw []gotreesitter.Tag) []DefinitionSpan {
	var out []DefinitionSpan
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

func tagTreeWithQuery(w *treeWalk, q *gotreesitter.Query, tree *gotreesitter.Tree) []gotreesitter.Tag {
	if q == nil || tree == nil || tree.RootNode() == nil {
		return nil
	}
	recovered := tree.RootNode().HasErrorOrMissing()
	var tags []gotreesitter.Tag
	cursor := q.Exec(tree.RootNode(), w.lang, w.src)
	for m, more := cursor.NextMatch(); more && !w.ended(); m, more = cursor.NextMatch() {
		if recovered && !recognized(m, w) {
			continue
		}
		tag := extractTagFromMatch(m, w.src)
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
	trimName(&tag)
	return tag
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

func tagSourceWithGrammarTree(ctx context.Context, rel string, src []byte, entry grammars.LangEntry, scope FactScope, retainTree bool) (FileTagOutcome, *gotreesitter.Tree) {
	parsed := defaultTaggerCache.tagWithOptions(ctx, entry, src, scope, retainTree)
	if parsed.failure != nil {
		skip := SkipStats{ParseFailed: 1}
		if parsed.failure.Incomplete() {
			skip = SkipStats{ParseIncomplete: 1}
		}
		return FileTagOutcome{Language: entry.Name, Skip: skip, Failure: parsed.failure}, nil
	}
	return parsed.facts.FileTags(rel, entry.Name, src), parsed.tree
}

// FileTags projects successful extraction into the same file-relative
// navigation result used by TagsFromBytesWithGrammar. Pass the original source bytes.
func (f TreeFacts) FileTags(rel, language string, src []byte) FileTagOutcome {
	if !f.HasTagger {
		return FileTagOutcome{Language: language, Skip: SkipStats{NoTagger: 1}}
	}
	out := FileTagOutcome{
		Tags:           definitionTags(rel, language, f.Tags, src),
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
