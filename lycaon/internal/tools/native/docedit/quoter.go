package docedit

import (
	"cmp"
	"strings"
)

// Quoter is the one spelling of a text that later readers have to find in the
// file, a quoted string on one line. For any other text it is "".
type Quoter func(text string) (string, error)

// spell keeps the format's own spelling of a text unless that hides it.
func (q Quoter) spell(text, own string) (string, error) {
	if q == nil || strings.Contains(own, text) {
		return own, nil
	}
	quoted, err := q(text)
	if err != nil {
		return "", &Unrepresentable{Detail: err.Error()}
	}
	return cmp.Or(quoted, own), nil
}

// keys refuses a new key that only an escaped spelling could state.
func (q Quoter) keys(v *Value) error {
	if q == nil {
		return nil
	}
	for i := range v.size() {
		m := v.child(i)
		if escaped, err := q.escapes(m.Key); err != nil || escaped {
			return &Unsayable{Kind: "key"}
		}
		if err := q.keys(m.Value); err != nil {
			return err
		}
	}
	return nil
}

// escapes reports whether a text is recognizable only in the quoter's spelling.
func (q Quoter) escapes(text string) (bool, error) {
	if q == nil {
		return false, nil
	}
	quoted, err := q(text)
	if err != nil {
		return false, &Unrepresentable{Detail: err.Error()}
	}
	return quoted != "" && quoted != `"`+text+`"`, nil
}

// restated is was without the texts that moved and that the quoter spells, so
// that the editor writes them again and does not carry their old spelling along.
func (q Quoter) restated(was []*Value, results []Result) ([]*Value, error) {
	if q == nil {
		return was, nil
	}
	m := moves{quote: q, stays: map[int]bool{}, leaves: map[int]bool{}}
	for _, r := range results {
		var from *Value
		if r.Input >= 0 && r.Input < len(was) {
			from = was[r.Input]
		}
		if err := m.compare(from, r.Value); err != nil {
			return nil, err
		}
	}
	out := make([]*Value, len(was))
	for i, v := range was {
		var err error
		if out[i], err = blanked(v, func(v *Value) (bool, error) { return m.leaves[v.Origin] && !m.stays[v.Origin], nil }); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// moves sorts the origins of a result's texts by whether they stand where they
// stood in the source.
type moves struct {
	quote         Quoter
	stays, leaves map[int]bool
}

func (m moves) stay(v *Value) {
	m.stays[v.Origin] = true
	for i := range v.size() {
		m.stay(v.child(i).Value)
	}
}

// compare walks a result beside the value at its place in the source, or nil.
func (m moves) compare(was, now *Value) error {
	switch {
	case was != nil && same(was, now):
		m.stay(now)
		return nil
	case now.Kind == String && now.Origin != 0:
		if was != nil && was.Kind == now.Kind && was.Text == now.Text {
			m.stays[now.Origin] = true
			return nil
		}
		escaped, err := m.quote.escapes(now.Text)
		m.leaves[now.Origin] = m.leaves[now.Origin] || escaped
		return err
	case !now.collection():
		return nil
	}
	if was == nil || was.Kind != now.Kind {
		was = &Value{Kind: now.Kind}
	}
	elements := map[uint64]bool{}
	for _, item := range was.Items {
		elements[fingerprint(item)] = true
	}
	for i := range now.size() {
		child := now.child(i)
		if now.Kind == Sequence && elements[fingerprint(child.Value)] {
			m.stay(child.Value)
			continue
		}
		var from *Value
		if now.Kind == Mapping {
			from, _ = was.Member(child.Key)
		} else if i < len(was.Items) {
			from = was.Items[i]
		}
		if err := m.compare(from, child.Value); err != nil {
			return err
		}
	}
	return nil
}

// blanked copies a value with the picked texts emptied.
func blanked(v *Value, pick func(*Value) (bool, error)) (*Value, error) {
	if v.Kind == String {
		picked, err := pick(v)
		if err != nil || !picked {
			return v, err
		}
		out := *v
		out.Text = ""
		return &out, nil
	}
	if !v.collection() {
		return v, nil
	}
	out := *v
	out.Items, out.Members = append([]*Value(nil), v.Items...), append([]Member(nil), v.Members...)
	for i := range v.size() {
		child, err := blanked(v.child(i).Value, pick)
		if err != nil {
			return nil, err
		}
		if v.Kind == Mapping {
			out.Members[i].Value = child
		} else {
			out.Items[i] = child
		}
	}
	return &out, nil
}
