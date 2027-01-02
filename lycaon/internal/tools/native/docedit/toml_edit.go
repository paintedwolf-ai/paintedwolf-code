package docedit

import (
	"cmp"
	"slices"
	"strings"
)

// change replaces a range of the text; an empty range inserts whole lines.
type change struct {
	from, to int
	text     string
	// opens is the table whose first own lines these are; nil for any other.
	opens tomlPath
	// header marks an insertion that begins with a table header. A line of the
	// table before it, inserted at the same place, comes first.
	header bool
}

// place orders changes by where they stand.
func (c change) place(other change) int {
	switch {
	case c.from != other.from || c.header == other.header:
		return cmp.Compare(c.from, other.from)
	case c.header:
		return 1
	default:
		return -1
	}
}

// tomlEditor collects the changes to a TOML document. Tables are found by the
// statements that name them, which may stand anywhere in the file.
type tomlEditor struct {
	edit    *editor
	doc     *tomlDocument
	write   tomlWriter
	changes []change
}

func (e *editor) tomlText(doc *tomlDocument, write tomlWriter, was, now *Value) (string, error) {
	if now.Kind != Mapping {
		return "", &Unrepresentable{Detail: "a TOML document must be a table"}
	}
	t := &tomlEditor{edit: e, doc: doc, write: write}
	if commentsOf(was) != commentsOf(now) {
		return "", &Unsayable{Kind: "comment", Line: 1}
	}
	if err := t.table(nil, was, now); err != nil {
		return "", err
	}
	return t.apply(t.changes, 0, len(t.edit.text)), nil
}

// apply returns the range with its changes made. Lines inserted inside a range
// that leaves come after it.
func (t *tomlEditor) apply(changes []change, from, to int) string {
	slices.SortStableFunc(changes, change.place)
	var out strings.Builder
	at := from
	for i := 0; i < len(changes); i++ {
		c := changes[i]
		out.WriteString(t.edit.text[at:max(c.from, at)])
		at = max(at, c.to)
		var added strings.Builder
		added.WriteString(c.text)
		for i+1 < len(changes) && changes[i+1].from < at {
			i++
			at = max(at, changes[i].to)
			added.WriteString(changes[i].text)
		}
		text := added.String()
		if c.to == c.from && text != "" && out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") && c.from == len(t.edit.text) {
			out.WriteString(t.edit.newline)
		}
		out.WriteString(text)
	}
	out.WriteString(t.edit.text[at:to])
	return out.String()
}

func (t *tomlEditor) replace(from, to int, text string) {
	t.changes = append(t.changes, change{from: from, to: to, text: text})
}

// exact is the statement that states path itself, or -1.
func (t *tomlEditor) exact(path tomlPath, header bool) int {
	return slices.IndexFunc(t.doc.statements, func(s tomlStatement) bool {
		return s.header == header && slices.Equal(s.path, path)
	})
}

// below lists the statements at or under path.
func (t *tomlEditor) below(path tomlPath) []int {
	var list []int
	for i, s := range t.doc.statements {
		if s.path.under(path) {
			list = append(list, i)
		}
	}
	return list
}

func (t *tomlEditor) unsayableAt(kind string, path tomlPath) error {
	line := 0
	if list := t.below(path); len(list) > 0 {
		line = t.edit.line(t.doc.statements[list[0]].from)
	}
	return &Unsayable{Kind: kind, Line: line}
}

// table edits the members of a table that statements spell out.
func (t *tomlEditor) table(path tomlPath, was, now *Value) error {
	pairs := planMembers(was, now)
	stays := make([]bool, len(was.Members))
	for _, i := range pairs.kept() {
		stays[i] = true
	}
	for i, m := range was.Members {
		if !stays[i] {
			t.remove(path.with(m.Key))
		}
	}
	if err := t.reorder(path, was, now, pairs); err != nil {
		return err
	}
	for j, m := range now.Members {
		_, err := t.edit.at(m.Key, func() (string, error) {
			if pairs[j] == fresh {
				t.edit.askComments(comments{}, memberComments(m), &place{})
				return "", t.add(path, m)
			}
			return "", t.member(path, was.Members[pairs[j]], m)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (t *tomlEditor) member(path tomlPath, was, now Member) error {
	at := path.with(was.Key)
	if was.Key != now.Key {
		t.rename(at, now.Key)
	}
	if same(was.Value, now.Value) {
		return nil
	}
	if i := t.exact(at, false); i >= 0 {
		return t.assign(i, was.Value, now.Value)
	}
	switch {
	case was.Value.Kind == Mapping && now.Value.Kind == Mapping && (now.Value.size() > 0 || t.exact(at, true) >= 0):
		if err := t.headerComments(at, was.Value, now.Value); err != nil {
			return err
		}
		return t.table(at, was.Value, now.Value)
	case was.Value.Kind == Sequence && tables(now.Value):
		return t.elements(at, was.Value, now.Value)
	}
	t.remove(at)
	return t.add(path, now)
}

// assign changes the value a key states on its own line.
func (t *tomlEditor) assign(i int, was, now *Value) error {
	s := t.doc.statements[i]
	if s.value.shape == opaqueShape && now.Kind == was.Kind {
		return t.edit.unsayable("dotted_key", s.value)
	}
	value, err := t.edit.flow(s.value, bare(was), bare(now))
	if err != nil {
		return err
	}
	if !same(bare(was), bare(now)) {
		t.replace(s.value.start, s.value.end, value)
	}
	t.stateComments(s, s.value.end, was, now)
	return nil
}

func (t *tomlEditor) headerComments(path tomlPath, was, now *Value) error {
	if commentsOf(was) == commentsOf(now) {
		return nil
	}
	i := t.exact(path, true)
	if i < 0 {
		return t.unsayableAt("comment", path)
	}
	s := t.doc.statements[i]
	end := s.keys[len(s.keys)-1].to
	end += strings.LastIndexByte(t.edit.text[end:t.edit.lineEnd(end)]+"#", ']') + 1
	if comment := strings.IndexByte(t.edit.text[s.from:s.to], '#'); comment >= 0 && s.from+comment > s.keys[len(s.keys)-1].to {
		end = s.from + strings.LastIndexByte(t.edit.text[s.from:s.from+comment], ']') + 1
	}
	t.stateComments(s, end, was, now)
	return nil
}

// stateComments writes the comments a program set on a statement that ends at
// end.
func (t *tomlEditor) stateComments(s tomlStatement, end int, was, now *Value) {
	before, after := commentsOf(was), commentsOf(now)
	t.edit.askComments(before, after, &place{start: s.from})
	if before.head != after.head {
		lead, _ := t.edit.indentation(s.from)
		text := ""
		if after.head != "" {
			text = commentLines(after.head, lead, t.edit.newline) + t.edit.newline + lead
		}
		t.replace(s.head, s.from, text)
	}
	if before.line != after.line {
		t.replace(end, s.to, prefixed(" ", NormalComment(after.line)))
	}
}

// rename writes a new key wherever a statement states the old one.
func (t *tomlEditor) rename(path tomlPath, key string) {
	for _, i := range t.below(path) {
		for _, k := range t.doc.statements[i].keys {
			if k.step == len(path)-1 {
				t.replace(k.from, k.to, tomlKey(key))
			}
		}
	}
}

// reorder moves single-line members of a table among their own lines. Tables
// have no order in TOML, but a request to move them is not dropped silently.
func (t *tomlEditor) reorder(path tomlPath, was, now *Value, pairs plan) error {
	var lines, others []int
	for _, i := range pairs.kept() {
		k := t.exact(path.with(was.Members[i].Key), false)
		if k >= 0 && slices.Equal(t.doc.statements[k].section, path) && len(t.doc.statements[k].keys) == 1 {
			lines = append(lines, k)
		} else {
			others = append(others, i)
		}
	}
	if !slices.IsSorted(others) {
		return t.unsayableAt("key_order", path)
	}
	if slices.IsSorted(lines) {
		return nil
	}
	if !same(&Value{Kind: Mapping, Members: sortedMembers(was)}, &Value{Kind: Mapping, Members: sortedMembers(now)}) {
		return t.unsayableAt("key_order", path)
	}
	for n, slot := range sorted(lines) {
		s, from := t.doc.statements[slot], t.doc.statements[lines[n]]
		t.replace(s.head, s.to, t.edit.text[from.head:from.to])
	}
	return nil
}

func sortedMembers(v *Value) []Member {
	members := slices.Clone(v.Members)
	slices.SortFunc(members, func(a, b Member) int { return cmp.Compare(a.Key, b.Key) })
	return members
}

// remove deletes the statements at and under path, with the comment lines
// above them. A table also takes the empty lines after it along.
func (t *tomlEditor) remove(path tomlPath) {
	list := t.below(path)
	for n := 0; n < len(list); {
		first := n
		hasHeader := t.doc.statements[list[n]].header
		for n++; n < len(list) && list[n] == list[n-1]+1; n++ {
			hasHeader = hasHeader || t.doc.statements[list[n]].header
		}
		head := t.doc.statements[list[first]].head
		from, to := t.edit.lineStart(head), t.edit.nextLine(t.doc.statements[list[n-1]].to)
		if hasHeader {
			rest := t.edit.text[to:]
			blank := len(rest) - len(strings.TrimLeft(rest, " \t\r\n"))
			if blank == len(rest) {
				to = len(t.edit.text)
				kept := strings.TrimRight(t.edit.text[:from], " \t\r\n")
				from = min(from, t.edit.nextLine(len(kept)))
			} else {
				to = t.edit.lineStart(to + blank)
			}
		}
		t.replace(from, to, "")
	}
}

// add states a new member of the table at path.
func (t *tomlEditor) add(path tomlPath, m Member) error {
	list := t.below(path)
	header := t.exact(path, true)
	keys := append(path.keys(), m.Key)
	dotted := -1
	for _, i := range list {
		if s := t.doc.statements[i]; !s.header && len(s.section) < len(path) {
			dotted = i
		}
	}
	if header < 0 && dotted >= 0 {
		s := t.doc.statements[dotted]
		lead, _ := t.edit.indentation(s.from)
		relative := keys[len(s.section.keys()):]
		text, err := t.write.line(tomlDotted(relative), lead, m.Value)
		t.insert(t.edit.nextLine(s.to), text)
		return err
	}
	if m.Value.Kind == Mapping || tables(m.Value) {
		text, err := t.sections(keys, m.Value)
		end := len(t.edit.text)
		if len(path) > 0 {
			end = t.edit.nextLine(t.doc.statements[list[len(list)-1]].to)
		}
		if len(t.doc.statements) == 0 && strings.TrimSpace(t.edit.text) == "" {
			text = strings.TrimPrefix(text, t.edit.newline)
		}
		t.insertSection(end, text)
		return err
	}
	return t.addLine(path, m, header, list)
}

func (t *tomlEditor) sections(keys []string, v *Value) (string, error) {
	if v.Kind == Mapping {
		return t.write.section(keys, v, false)
	}
	var out strings.Builder
	for _, item := range v.Items {
		text, err := t.write.section(keys, item, true)
		if err != nil {
			return "", err
		}
		out.WriteString(text)
	}
	return out.String(), nil
}

func (t *tomlEditor) insert(at int, text string) { t.replace(at, at, text) }

// insertSection inserts text that begins with a table header.
func (t *tomlEditor) insertSection(at int, text string) {
	t.changes = append(t.changes, change{from: at, to: at, text: text, header: true})
}

// addLine states a new single-line member after the table's other lines.
func (t *tomlEditor) addLine(path tomlPath, m Member, header int, list []int) error {
	last := header
	for i, s := range t.doc.statements {
		if !s.header && slices.Equal(s.section, path) {
			last = i
		}
	}
	lead := ""
	if last >= 0 && last != header {
		lead, _ = t.edit.indentation(t.doc.statements[last].from)
	}
	text, err := t.write.line(tomlKey(m.Key), lead, m.Value)
	if err != nil {
		return err
	}
	switch {
	case last >= 0:
		t.insert(t.edit.nextLine(t.doc.statements[last].to), text)
	case len(list) == 0:
		t.insert(len(t.edit.text), text)
	default:
		t.open(path, t.edit.lineStart(t.doc.statements[list[0]].head), text)
	}
	return nil
}

// open states a line of a table that has none yet, above the tables below it.
// The next lines of the same table follow the first one.
func (t *tomlEditor) open(path tomlPath, at int, line string) {
	for i := range t.changes {
		c := &t.changes[i]
		if c.opens != nil && slices.Equal(c.opens, path) {
			c.text = strings.TrimSuffix(c.text, t.edit.newline) + line + t.edit.newline
			return
		}
	}
	if len(path) > 0 {
		line = "[" + tomlDotted(path.keys()) + "]" + t.edit.newline + line
	}
	t.changes = append(t.changes, change{from: at, to: at, text: line + t.edit.newline, opens: append(tomlPath{}, path...), header: len(path) > 0})
}

// elements edits an array of tables.
func (t *tomlEditor) elements(path tomlPath, was, now *Value) error {
	region := func(i int) (from, to int) {
		list := t.below(path.with(indexStep(i)))
		return t.edit.lineStart(t.doc.statements[list[0]].head), t.edit.nextLine(t.doc.statements[list[len(list)-1]].to)
	}
	pairs, ok := planElements(was, now, func(i int) string {
		from, to := region(i)
		return t.edit.text[from:to]
	})
	if !ok {
		return t.unsayableAt(ambiguous, path)
	}
	kept := pairs.kept()
	if !pairs.inOrder() || slices.Contains(pairs[:len(pairs)-len(trailingFresh(pairs, make([]string, len(pairs))))], fresh) {
		return t.arrange(path, was, now, pairs, region)
	}
	for i := range was.Items {
		if !slices.Contains(kept, i) {
			t.remove(path.with(indexStep(i)))
		}
	}
	for j, item := range now.Items {
		if pairs[j] != fresh {
			if err := t.element(path, pairs[j], was, item, j); err != nil {
				return err
			}
			continue
		}
		text, err := t.write.section(path.keys(), item, true)
		if err != nil {
			return err
		}
		list := t.below(path)
		t.insertSection(t.edit.nextLine(t.doc.statements[list[len(list)-1]].to), text)
	}
	return nil
}

func (t *tomlEditor) element(path tomlPath, i int, was, item *Value, j int) error {
	_, err := t.edit.at(stepName(Member{}, j), func() (string, error) {
		at := path.with(indexStep(i))
		if err := t.headerComments(at, was.Items[i], item); err != nil {
			return "", err
		}
		return "", t.table(at, was.Items[i], item)
	})
	return err
}

// arrange rewrites the order of an array of tables that stands in one run.
func (t *tomlEditor) arrange(path tomlPath, was, now *Value, pairs plan, region func(int) (int, int)) error {
	list := t.below(path)
	if list[len(list)-1]-list[0] != len(list)-1 {
		return t.unsayableAt("key_order", path)
	}
	outer := t.changes
	var out strings.Builder
	for j, item := range now.Items {
		if pairs[j] == fresh {
			text, err := t.write.section(path.keys(), item, true)
			if err != nil {
				return err
			}
			if j == 0 {
				text = strings.TrimPrefix(text, t.edit.newline)
			}
			out.WriteString(text)
			continue
		}
		t.changes = nil
		if err := t.element(path, pairs[j], was, item, j); err != nil {
			return err
		}
		if j > 0 {
			out.WriteString(t.edit.newline)
		}
		from, to := region(pairs[j])
		text := t.apply(t.changes, from, to)
		if !strings.HasSuffix(text, "\n") {
			text += t.edit.newline
		}
		out.WriteString(text)
	}
	t.changes = outer
	from, _ := region(0)
	_, to := region(len(was.Items) - 1)
	t.replace(from, to, out.String())
	return nil
}
