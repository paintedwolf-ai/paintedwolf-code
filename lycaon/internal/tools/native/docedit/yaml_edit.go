package docedit

import "strings"

// block composes a YAML collection that is laid out by lines. Entries keep
// their text and move whole; the lines between them stay where they are.
func (e *editor) block(p *place, was, now *Value) (string, error) {
	pairs, err := e.plan(p, was, now)
	if err != nil {
		return "", err
	}
	col := p.start - e.lineStart(p.start)
	pieces := make([]string, now.size())
	for j := range now.size() {
		m := now.child(j)
		pieces[j], err = e.at(stepName(m, j), func() (string, error) {
			if pairs[j] == fresh {
				e.askComments(comments{}, memberComments(m), p)
				return e.yaml.entry(m, now.Kind, col)
			}
			return e.blockEntry(p, pairs[j], was.child(pairs[j]), m, col)
		})
		if err != nil {
			return "", err
		}
	}
	kept := pairs.kept()
	if len(kept) == 0 {
		return strings.Join(pieces, e.newline+e.yaml.pad(col)), nil
	}
	if !pairs.inOrder() {
		kept = sorted(kept)
	}
	return e.joinLines(p, pairs, kept, pieces, col), nil
}

// joinLines puts the pieces together with the lines that stood between the
// entries that stay.
func (e *editor) joinLines(p *place, pairs plan, kept []int, pieces []string, col int) string {
	line := e.newline + e.yaml.pad(col)
	var out strings.Builder
	if _, own := e.indentation(p.start); own || kept[0] > 0 {
		if left := e.lines(p, 0, kept[0]); left.comments() {
			_, below := left.firstLine()
			out.WriteString(strings.TrimLeft(string(below), " \r\n"))
		}
	}
	placed := 0
	for j, piece := range pieces {
		if j > 0 && (pairs[j] == fresh || placed == 0) {
			out.WriteString(line)
		} else if j > 0 {
			between := string(e.lines(p, kept[placed-1], kept[placed]))
			if strings.HasSuffix(piece, e.newline) && strings.TrimSpace(between) == "" {
				between = line
			}
			out.WriteString(between)
		}
		out.WriteString(piece)
		if pairs[j] != fresh {
			placed++
		}
	}
	last := len(p.entries) - 1
	if left := e.lines(p, kept[len(kept)-1], last); kept[len(kept)-1] < last && left.comments() {
		above, _ := left.lastLine()
		out.WriteString(string(above))
	} else if stays := kept[len(kept)-1]; stays < last && pairs[len(pairs)-1] != fresh && p.entries[last].to == len(e.text) && !strings.HasSuffix(out.String(), "\n") {
		// The last line now is one that had a break, which may be part of its value.
		out.WriteString(e.newline)
	}
	return out.String()
}

// lines is the text between two entries that stay, without the entries that
// leave between them. Comments that stand on their own stay.
func (e *editor) lines(p *place, from, to int) gap {
	if from >= to {
		return ""
	}
	between := func(i int) gap { return gap(e.text[p.entries[i].to:p.entries[i+1].head]) }
	left := between(from)
	for i := from + 1; i < to; i++ {
		next := between(i)
		switch {
		case !next.comments():
		case !left.comments():
			left = next
		default:
			above, _ := left.lastLine()
			_, below := next.firstLine()
			left = above + below
		}
	}
	return left
}

// blockEntry composes one entry that stays, with its comments.
func (e *editor) blockEntry(p *place, i int, was, now Member, col int) (string, error) {
	at := p.entries[i]
	if was.Key == now.Key && was.KeyMeta == now.KeyMeta && same(was.Value, now.Value) {
		return e.text[at.head:at.to], nil
	}
	if at.explicit {
		return "", e.unsayable("complex_key", &place{start: at.from})
	}
	before, after := memberComments(was), memberComments(now)
	e.askComments(before, after, &place{start: at.from})
	head, foot := e.text[at.head:at.from], ""
	if before.head != after.head {
		head = ""
		if after.head != "" {
			head = commentLines(after.head, e.yaml.pad(col), e.newline) + e.newline + e.yaml.pad(col)
		}
	}
	if before.foot != after.foot {
		if before.foot != "" {
			return "", e.unsayable("comment", &place{start: at.from})
		}
		foot = e.newline + e.yaml.pad(col) + commentLines(after.foot, e.yaml.pad(col), e.newline) + e.newline
	}
	marker := e.text[at.from:at.mark]
	was, now = bareMember(was), bareMember(now)
	if was.Key != now.Key || was.KeyMeta != now.KeyMeta {
		key, err := e.yaml.key(now)
		if err != nil {
			return "", err
		}
		marker = key + e.text[at.keyEnd:at.mark]
	}
	rest, err := e.behind(at, was.Value, now.Value, col, before.line != after.line, after.line)
	return head + marker + rest + foot, err
}

// behind composes what follows an entry's colon or dash: the value, and the
// comment beside it, which is replaced when the program set one.
func (e *editor) behind(at entry, was, now *Value, col int, setLine bool, line string) (string, error) {
	p := at.value
	dash := at.mark == at.keyEnd
	if p.shape == blockShape {
		beside := gap(e.text[p.propsTo:p.start])
		if p.propsTo < at.mark {
			beside = gap(e.text[at.mark:p.start])
		}
		comment, below := beside.firstLine()
		if inPlace(p, was, now) {
			body, err := e.block(p, was, now)
			if err != nil {
				return "", err
			}
			if was.Meta == now.Meta && !setLine {
				return e.text[at.mark:p.start] + body + e.text[p.end:at.to], nil
			}
			if setLine {
				comment = gap(prefixed(" ", NormalComment(line)))
			} else {
				comment = gap(prefixed(" ", strings.TrimSpace(string(comment))))
			}
			if below == "" {
				below = gap(" ")
				if props := properties(now.Meta); props != "" || comment != "" {
					below = gap(e.newline + e.yaml.pad(p.start-e.lineStart(p.start)))
				}
			}
			return prefixed(" ", properties(now.Meta)) + string(comment) + string(below) + body + e.text[p.end:at.to], nil
		}
		return e.written(now, col, dash, " ", e.beside(comment, setLine, line))
	}
	tail := e.text[max(p.end, at.mark):at.to]
	beside, owned := gap(tail).firstLine()
	if same(was, now) || p.shape == flowShape && inPlace(p, was, now) && was.Meta == now.Meta {
		value, err := e.flow(p, was, now)
		return e.text[at.mark:max(p.start, at.mark)] + value + e.beside(beside, setLine, line) + string(owned), err
	}
	space := e.text[at.mark:max(p.start, at.mark)]
	if space == "" || strings.Contains(space, "\n") {
		space = " "
	}
	if was.Text == now.Text && was.Kind == now.Kind && was.Meta.Style != now.Meta.Style && now.Kind == String {
		e.ask("style", string(rune('0'+now.Meta.Style)), p)
	}
	text, err := e.written(e.adopt(p, was, now), col, dash, space, e.beside(beside, setLine, line))
	return text + string(owned), err
}

// beside is the comment after a value: the one that stands there, or the one
// the program set.
func (e *editor) beside(there gap, set bool, line string) string {
	if set {
		return prefixed(" ", NormalComment(line))
	}
	return string(there)
}

// written lays out a new value behind its marker and puts the comment on the
// marker's line, or after a value that takes one line.
func (e *editor) written(v *Value, col int, dash bool, space, comment string) (string, error) {
	text, err := e.yaml.after(v, col, dash)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(comment) == "" {
		comment = ""
	} else if comment[0] != ' ' && comment[0] != '\t' {
		comment = " " + comment
	}
	first, rest := gap(text).firstLine()
	if rest != "" && dash && v.collection() && comment != "" && properties(v.Meta) == "" {
		return comment + e.newline + e.yaml.pad(col+2) + strings.TrimPrefix(text, " "), nil
	}
	return strings.Replace(string(first), " ", space, 1) + comment + string(rest), nil
}

// askComments records the comments a program set, to look for them in the
// written text.
func (e *editor) askComments(before, after comments, p *place) {
	if before.head != after.head {
		e.ask("head", after.head, p)
	}
	if before.line != after.line {
		e.ask("line", after.line, p)
	}
	if before.foot != after.foot {
		e.ask("foot", after.foot, p)
	}
}

// yamlRoot composes a document's own value.
func (e *editor) yamlRoot(d yamlDocument, was, now *Value) (string, error) {
	p := d.root
	above, below := e.text[d.from:min(p.start, d.to)], e.text[min(p.end, d.to):d.to]
	before, after := commentsOf(was), commentsOf(now)
	if before != after {
		e.askComments(before, after, p)
		if before.line != after.line || before.foot != after.foot && before.foot != "" {
			return "", e.unsayable("comment", p)
		}
		if before.head != after.head {
			if rest := above[:len(above)-len(yamlOwnLines(above))]; strings.TrimSpace(yamlOwnLines(above)) == "" || before.head != "" {
				above = rest + prefixedLine(commentLines(after.head, "", e.newline), e.newline+e.newline)
			}
		}
		if after.foot != "" && before.foot == "" {
			below = strings.TrimRight(below, "\r\n") + e.newline + e.newline + commentLines(after.foot, "", e.newline) + e.newline
		}
	}
	was, now = bare(was), bare(now)
	switch {
	case same(was, now):
		return above + e.text[p.start:p.end] + below, nil
	case p.shape == blockShape && inPlace(p, was, now) && was.Meta == now.Meta:
		body, err := e.block(p, was, now)
		return above + body + below, err
	case p.shape == flowShape && inPlace(p, was, now) && was.Meta == now.Meta:
		body, err := e.flow(p, was, now)
		return above + body + below, err
	}
	if p.shape == blockShape && p.propsTo > p.propsFrom {
		above = e.text[d.from:p.propsFrom]
	}
	body, err := e.yaml.root(e.adopt(p, was, now))
	started := above != "" && !strings.HasSuffix(above, "\n")
	if absent := p.start == p.end; started && (absent || now.collection()) {
		above = strings.TrimRight(above, " \t") + e.newline
	}
	if below == "" && p.start == p.end {
		below = e.newline
	}
	return above + body + below, err
}

// yamlOwnLines is the trailing run of comment and blank lines, below any
// separator or directive.
func yamlOwnLines(above string) string {
	at := 0
	for i := 0; i < len(above); {
		end := len(above)
		if n := strings.IndexByte(above[i:], '\n'); n >= 0 {
			end = i + n + 1
		}
		if line := strings.TrimSpace(above[i:end]); line != "" && line[0] != '#' {
			at = end
		}
		i = end
	}
	return above[at:]
}

// yamlStream composes the documents a program returned.
func (e *editor) yamlStream(docs []yamlDocument, was []*Value, results []Result) (string, error) {
	var out strings.Builder
	marked := yamlSeparator.MatchString(e.text[docs[0].from:docs[0].root.start])
	for k, r := range results {
		var part string
		var err error
		if r.Input < 0 || r.Input >= len(docs) {
			part, err = e.yaml.root(r.Value)
			part += e.newline
		} else {
			part, err = e.at(documentStep(k), func() (string, error) {
				return e.yamlRoot(docs[r.Input], was[r.Input], r.Value)
			})
		}
		if err != nil {
			return "", err
		}
		starts := yamlSeparator.FindStringIndex(part)
		leads := len(starts) > 0 && strings.TrimSpace(yamlDirectives(part[:starts[0]])) == ""
		switch {
		case k == 0 && r.Input > 0 && !marked && leads:
			part = strings.TrimPrefix(strings.TrimPrefix(part, "---"), e.newline)
		case k > 0 && !leads:
			part = "---" + e.newline + part
		}
		if k > 0 && !strings.HasSuffix(out.String(), "\n") {
			out.WriteString(e.newline)
		}
		out.WriteString(part)
	}
	return out.String(), nil
}

// yamlDirectives drops comments and directives, which may precede a marker.
func yamlDirectives(text string) string {
	var left []string
	for line := range strings.Lines(text) {
		if t := strings.TrimSpace(line); t != "" && t[0] != '#' && t[0] != '%' {
			left = append(left, t)
		}
	}
	return strings.Join(left, "\n")
}
