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
// returns the bindings and exact byte spans actually interpolated in taken
// branches.
func RenderCopyWithBindings(source string, facts map[string]any) (string, []EmittedBinding) {
	var emitted []EmittedBinding
	rendered := renderCopyTracked(source, func(name string) value {
		if raw, ok := facts[name]; ok {
			return raw
		}
		return ""
	}, func(b EmittedBinding) {
		emitted = append(emitted, b)
	})
	return rendered, emitted
}
