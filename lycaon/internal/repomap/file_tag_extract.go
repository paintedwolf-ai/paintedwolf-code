package repomap

import (
	"cmp"
	"strings"

	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
)

// FileTagOutcome contains definitions or analysis failures for one source file.
type FileTagOutcome struct {
	Tags        []Tag
	Definitions []DefinitionSpan
	Language    string
	Failure     *tsparse.Failure
	Skip        SkipStats
	// FaultLine and Health are those of TreeFacts, for the file with its scripts.
	FaultLine int
	Health    syntaxhealth.Report
}

func definitionTags(rel, langName string, raw []gotreesitter.Tag, text *lineTexts) []Tag {
	out := make([]Tag, 0, len(raw))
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
			Signature: text.signature(line),
			Doc:       text.doc(line),
		})
	}
	return out
}

func cleanTagName(langName, name string) string {
	if langName != "css" || !strings.ContainsAny(name, "\r\n") {
		return name
	}
	return strings.Join(strings.Fields(name), " ")
}

// definitionSpans keeps the spans inside a text of size bytes: a corrected one
// can be a line end longer.
func definitionSpans(raw []gotreesitter.Tag, size int) []DefinitionSpan {
	out := make([]DefinitionSpan, 0, len(raw))
	for _, tag := range raw {
		if !strings.HasPrefix(tag.Kind, "definition.") {
			continue
		}
		out = append(out, DefinitionSpan{
			Kind:      strings.TrimPrefix(tag.Kind, "definition."),
			Name:      tag.Name,
			StartByte: int(tag.Range.StartByte),
			EndByte:   min(int(tag.Range.EndByte), size),
			StartRow:  int(tag.Range.StartPoint.Row),
			StartCol:  int(tag.Range.StartPoint.Column),
			EndRow:    int(tag.Range.EndPoint.Row),
			EndCol:    int(tag.Range.EndPoint.Column),
		})
	}
	return out
}

// tagTreeWithQuery also returns the line of the first declaration whose name the
// parser made up, since the text has none, and 0 without one.
func tagTreeWithQuery(w *treeWalk, q *gotreesitter.Query, tree *gotreesitter.Tree) (tags []gotreesitter.Tag, unnamed int) {
	if q == nil || tree == nil || tree.RootNode() == nil {
		return nil, 0
	}
	recovered := tree.RootNode().HasErrorOrMissing()
	add := func(m gotreesitter.QueryMatch) {
		switch tag := extractTagFromMatch(m, w.src); {
		case tag.Kind == "":
		case tag.Name == "":
			unnamed = cmp.Or(unnamed, int(tag.Range.StartPoint.Row)+1)
		default:
			tags = append(tags, tag)
		}
	}
	var unsure []gotreesitter.QueryMatch
	cursor := q.Exec(tree.RootNode(), w.lang, w.src)
	for m, more := cursor.NextMatch(); more && !w.ended(); m, more = cursor.NextMatch() {
		if !recovered {
			add(m)
			continue
		}
		unsure = append(unsure, m)
		if definition, name := definitionAndName(m); definition != nil {
			w.addName(definition, name)
		}
	}
	for _, m := range unsure {
		if w.ended() {
			break
		}
		if recognized(m, w) {
			add(m)
		}
	}
	return tags, unnamed
}

func extractTagFromMatch(m gotreesitter.QueryMatch, source []byte) gotreesitter.Tag {
	var tag gotreesitter.Tag
	named := false
	for _, c := range m.Captures {
		switch {
		case c.Name == "name":
			named = true
			tag.Name = c.Node.Text(source)
			tag.NameRange = c.Node.Range()
		case strings.HasPrefix(c.Name, "definition.") || strings.HasPrefix(c.Name, "reference."):
			tag.Kind = c.Name
			tag.Range = c.Node.Range()
		}
	}
	if tag.Kind != "" && !named {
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

// FileTags projects successful extraction into the file-relative result of
// DocumentTags. Pass the original source bytes.
func (f TreeFacts) FileTags(rel, language string, src []byte) FileTagOutcome {
	return f.fileTags(rel, language, newLineTexts(src))
}

func (f TreeFacts) fileTags(rel, language string, text *lineTexts) FileTagOutcome {
	if !f.HasTagger {
		return FileTagOutcome{Language: language, Skip: SkipStats{NoTagger: 1}}
	}
	out := FileTagOutcome{
		Tags:        definitionTags(rel, language, f.Tags, text),
		Definitions: f.Definitions,
		Language:    language,
		FaultLine:   f.FaultLine,
		Health:      f.Health,
	}
	sortTags(out.Tags)
	if len(out.Tags) == 0 {
		out.Skip.NoTags = 1
	}
	return out
}
