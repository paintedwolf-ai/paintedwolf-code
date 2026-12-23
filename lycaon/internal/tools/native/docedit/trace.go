package docedit

// Trace states a plain result in the terms of its source. A program over
// plain values never sees comments, styles, anchors or merged keys; what it
// left alone keeps them. source is the document's value, given what the
// program saw of it and result what it returned.
func Trace(source, given, result *Value) (*Value, error) {
	if same(given, result) {
		return source, nil
	}
	switch {
	case source.Kind == Alias:
		return result, nil
	case source.Kind == Mapping && result.Kind == Mapping:
		return traceMembers(source, given, result)
	case source.Kind == Sequence && result.Kind == Sequence:
		return traceItems(source, given, result)
	}
	out := *result
	out.Origin = source.Origin
	out.Meta = source.Meta
	out.Meta.Tag = customTag(source.Meta.Tag)
	if source.Kind != result.Kind || result.collection() {
		out.Meta.Style = AnyStyle
	}
	if source.collection() != result.collection() {
		out.Meta.Tag = ""
	}
	if source.Kind == Time && dateText.MatchString(result.Text) {
		out.Kind = Time
	}
	return &out, nil
}

// merges reports whether a member is a YAML merge, which states other
// members instead of one of its own.
func (m Member) merges() bool { return m.Key == "<<" && m.KeyKind != String }

func traceMembers(source, given, result *Value) (*Value, error) {
	out := &Value{Kind: Mapping, Meta: source.Meta, Origin: source.Origin}
	own := make(map[string]int, len(source.Members))
	for i, m := range source.Members {
		if !m.merges() {
			own[m.Key] = i
		}
	}
	after := make(map[int]int, len(source.Members))
	for _, m := range result.Members {
		seen, known := given.Member(m.Key)
		i, stated := own[m.Key]
		switch {
		case stated && known:
			child, err := Trace(source.Members[i].Value, seen, m.Value)
			if err != nil {
				return nil, err
			}
			next := source.Members[i]
			next.Value = child
			out.Members = append(out.Members, next)
			after[i] = len(out.Members)
		case !known || !same(seen, m.Value):
			out.Members = append(out.Members, m)
		}
	}
	for i, m := range source.Members {
		if !m.merges() {
			continue
		}
		at := 0
		for before := i - 1; before >= 0 && at == 0; before-- {
			at = after[before]
		}
		out.Members = append(out.Members[:at:at], append([]Member{m}, out.Members[at:]...)...)
		for k, position := range after {
			if position > at {
				after[k] = position + 1
			}
		}
		after[i] = at + 1
	}
	return out, nil
}

func traceItems(source, given, result *Value) (*Value, error) {
	pairs, ok := planItems(given, result, func(i, j int) bool { return same(source.Items[i], source.Items[j]) })
	if !ok {
		return nil, &Unsayable{Kind: ambiguous}
	}
	out := &Value{Kind: Sequence, Meta: source.Meta, Origin: source.Origin}
	for j, item := range result.Items {
		if pairs[j] != fresh {
			traced, err := Trace(source.Items[pairs[j]], given.Items[pairs[j]], item)
			if err != nil {
				return nil, err
			}
			item = traced
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

// WriteYAML writes a value as a YAML document with the comments, styles and
// anchors it holds.
func WriteYAML(v *Value) (string, error) {
	w := &yamlWriter{newline: "\n", unit: 2, indented: true}
	body, err := w.root(v)
	if err != nil {
		return "", err
	}
	return prefixedLine(v.Meta.Head, "\n") + body + prefixed("\n", v.Meta.Foot) + "\n", nil
}

// Find returns the first node, from the top, whose plain value is result.
func Find(source, result *Value, plain func(*Value) (*Value, error)) *Value {
	if seen, err := plain(source); err == nil && same(seen, result) {
		return source
	}
	for i := range source.size() {
		if found := Find(source.child(i).Value, result, plain); found != nil {
			return found
		}
	}
	return nil
}
