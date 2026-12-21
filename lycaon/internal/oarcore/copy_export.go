package oarcore

// RenderCopy substitutes bindings from an untyped fact map; an absent fact
// renders as the empty string.
func RenderCopy(source string, facts map[string]any) string {
	return renderCopy(source, func(name string) value {
		if raw, ok := facts[name]; ok {
			return raw
		}
		return ""
	})
}

// RenderCopyWithBindings substitutes bindings from an untyped fact map and
// returns the binding names actually interpolated in taken branches.
func RenderCopyWithBindings(source string, facts map[string]any) (string, []string) {
	var emitted []string
	rendered := renderCopyTracked(source, func(name string) value {
		if raw, ok := facts[name]; ok {
			return raw
		}
		return ""
	}, func(name string) {
		emitted = append(emitted, name)
	})
	return rendered, emitted
}
