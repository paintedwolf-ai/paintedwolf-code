package secretcap

// ReferenceEchoes rewrites echoed secret values, plain and in every serialized
// spelling secretmatch.EncodedForms lists, back to their secret references. What
// base64 makes of a value among other bytes, such as in a Basic credential, is
// masked, and so is a line that stands apart from the rest of its value.
func (r *Resolution) ReferenceEchoes(text string) string {
	if r == nil || len(r.values) == 0 || text == "" {
		return text
	}
	return r.echoes().rewrite(text)
}

// echoes finds every value of this invocation, and the texts that this call
// made from one.
func (r *Resolution) echoes() *echoSet {
	set := new(echoSet)
	for _, key := range r.echoBindings() {
		set.add(key)
		for _, noted := range r.spellings[key.id] {
			set.note(key.id, noted)
		}
	}
	set.ready()
	return set
}

// ReferenceEchoesIn applies ReferenceEchoes to every string in structured data.
func (r *Resolution) ReferenceEchoesIn(value any) any {
	if r == nil || len(r.values) == 0 {
		return value
	}
	return r.echoes().rewriteIn(value)
}

func (s *echoSet) rewriteIn(value any) any {
	switch v := value.(type) {
	case string:
		return s.rewrite(v)
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, child := range v {
			out[key] = s.rewriteIn(child)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = s.rewriteIn(child)
		}
		return out
	case []string:
		out := make([]string, len(v))
		for i, child := range v {
			out[i] = s.rewrite(child)
		}
		return out
	default:
		return v
	}
}
