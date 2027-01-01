package facts

// Context holds what facts are projected from.
type Context struct {
	Live  bool
	Never bool
}

// Project publishes facts under their names.
func Project(c *Context) map[string]any {
	return map[string]any{
		"live_field":  c.Live,
		"never_field": c.Never,
	}
}

var (
	recorded = map[string]string{"a": "table_recorded"}
	compared = map[string]string{"a": "table_compared"}
)

// Observe records the fact that one table names, and only compares the other's.
func Observe(reason string) map[string]any {
	data := map[string]any{"same": compared[reason] == reason}
	if fact, ok := recorded[reason]; ok {
		data[fact] = true
	}
	return data
}

// Family builds a fact name from a field of a family.
func Family(name string) string { return "paintedwolf.family_" + name }
