package api

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// TextField locates one string that MapText visits.
type TextField struct {
	// Path is the dotted wire path: struct fields by JSON name, list items by
	// index, map values by their screened key, and map keys as <index>.key in
	// sorted key order.
	Path string `json:"path"`
	// Label is the screened map key that holds the value, or "" outside a map.
	Label string `json:"label"`
}

// TextScreen decides every string MapText reaches.
type TextScreen interface {
	// Text returns the replacement for one value.
	Text(field TextField, value string) string
	// Whole reports whether a value that must stay byte-exact is dropped.
	Whole(path string, values []string) bool
}

// ObjectScreen is an optional TextScreen step applied to each decoded JSON
// object before its strings are visited.
type ObjectScreen interface {
	Object(path string, value map[string]any) map[string]any
}

// screenedWhole marks a type whose text must stay byte-exact; a screen keeps
// it or drops it.
type screenedWhole interface{ screenedWhole() }

// Reasoning replays byte-for-byte to the provider that produced it.
func (ModelReasoning) screenedWhole() {}

var (
	screenedWholeType = reflect.TypeFor[screenedWhole]()
	sourceContextType = reflect.TypeFor[SourceContext]()
	jsonObjectType    = reflect.TypeFor[map[string]any]()
)

// MapText returns value with every reachable string passed through screen:
// exported fields, list items, map keys and values, and dynamic values. Byte
// strings are binary, not text; a type whose bytes are text declares itself
// screened whole. The input is never modified; parts the screen leaves
// unchanged are shared.
func MapText[T any](value T, path string, screen TextScreen) T {
	w := textWalker{screen: screen}
	out, changed := w.value(reflect.ValueOf(&value).Elem(), path, "")
	if !changed {
		return value
	}
	return out.Interface().(T)
}

type textWalker struct {
	screen TextScreen
	// inObject is set while walking an object the ObjectScreen already saw.
	inObject bool
}

func joinTextPath(base, name string) string {
	if base == "" {
		return name
	}
	return base + "." + name
}

func textIndex(base string, i int) string { return joinTextPath(base, strconv.Itoa(i)) }

// value returns the screened value and whether it differs from v.
func (w *textWalker) value(v reflect.Value, path, label string) (reflect.Value, bool) {
	switch v.Kind() {
	case reflect.String:
		return w.text(v, path, label)
	case reflect.Pointer:
		return w.pointer(v, path, label)
	case reflect.Interface:
		if v.IsNil() {
			return v, false
		}
		inner, changed := w.value(v.Elem(), path, label)
		if !changed {
			return v, false
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(inner)
		return out, true
	case reflect.Struct:
		return w.structValue(v, path)
	case reflect.Slice:
		if v.IsNil() || v.Type().Elem().Kind() == reflect.Uint8 {
			return v, false
		}
		return w.list(v, path, label)
	case reflect.Array:
		return w.list(v, path, label)
	case reflect.Map:
		return w.mapValue(v, path)
	default:
		return v, false
	}
}

func (w *textWalker) text(v reflect.Value, path, label string) (reflect.Value, bool) {
	s := v.String()
	if s == "" {
		return v, false
	}
	screened := w.screen.Text(TextField{Path: path, Label: label}, s)
	if screened == s {
		return v, false
	}
	out := reflect.New(v.Type()).Elem()
	out.SetString(screened)
	return out, true
}

func (w *textWalker) pointer(v reflect.Value, path, label string) (reflect.Value, bool) {
	if v.IsNil() {
		return v, false
	}
	if v.Type().Implements(screenedWholeType) {
		if w.screen.Whole(path, wholeValues(v.Elem())) {
			return reflect.Zero(v.Type()), true
		}
		return v, false
	}
	inner, changed := w.value(v.Elem(), path, label)
	if !changed {
		return v, false
	}
	out := reflect.New(v.Type().Elem())
	out.Elem().Set(inner)
	return out, true
}

func (w *textWalker) structValue(v reflect.Value, path string) (reflect.Value, bool) {
	t := v.Type()
	if t.Implements(screenedWholeType) {
		if w.screen.Whole(path, wholeValues(v)) {
			return reflect.Zero(t), true
		}
		return v, false
	}
	var out reflect.Value
	for i := range t.NumField() {
		field := t.Field(i)
		if !field.IsExported() {
			continue
		}
		screened, changed := w.value(v.Field(i), joinTextPath(path, textFieldName(field)), "")
		if !changed {
			continue
		}
		if !out.IsValid() {
			out = reflect.New(t).Elem()
			out.Set(v)
		}
		out.Field(i).Set(screened)
	}
	if !out.IsValid() {
		return v, false
	}
	if t == sourceContextType {
		screened := out.Interface().(SourceContext)
		screened.keepUnscreenedLocations(v.Interface().(SourceContext))
		out.Set(reflect.ValueOf(screened))
	}
	return out, true
}

// keepUnscreenedLocations drops each location a screen rewrote: a rewritten
// location no longer names a place to open.
func (c *SourceContext) keepUnscreenedLocations(source SourceContext) {
	kept := make([]NavigationTarget, 0, len(c.Locations))
	for i, location := range c.Locations {
		if !reflect.DeepEqual(location, source.Locations[i]) {
			c.Truncated = true
			continue
		}
		kept = append(kept, location)
	}
	if len(kept) != len(c.Locations) {
		c.Locations = kept
	}
}

func (w *textWalker) list(v reflect.Value, path, label string) (reflect.Value, bool) {
	var out reflect.Value
	for i := range v.Len() {
		screened, changed := w.value(v.Index(i), textIndex(path, i), label)
		if !changed {
			continue
		}
		if !out.IsValid() {
			out = copyList(v)
		}
		out.Index(i).Set(screened)
	}
	if !out.IsValid() {
		return v, false
	}
	return out, true
}

func copyList(v reflect.Value) reflect.Value {
	if v.Kind() == reflect.Array {
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		return out
	}
	out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
	reflect.Copy(out, v)
	return out
}

func (w *textWalker) mapValue(v reflect.Value, path string) (reflect.Value, bool) {
	if v.IsNil() || v.Type().Key().Kind() != reflect.String {
		return v, false
	}
	source := v
	objectChanged := false
	if objects, ok := w.screen.(ObjectScreen); ok && !w.inObject && v.Type() == jsonObjectType {
		screened := objects.Object(path, v.Interface().(map[string]any))
		objectChanged = !reflect.DeepEqual(screened, v.Interface())
		v = reflect.ValueOf(screened)
		w.inObject = true
		defer func() { w.inObject = false }()
	}
	keys := v.MapKeys()
	slices.SortFunc(keys, func(a, b reflect.Value) int { return strings.Compare(a.String(), b.String()) })
	type entry struct{ key, value reflect.Value }
	entries := make([]entry, 0, len(keys))
	taken := make(map[string]bool, len(keys))
	changed := objectChanged
	for i, key := range keys {
		safeKey, keyChanged := w.value(key, joinTextPath(textIndex(path, i), "key"), "")
		name := uniqueTextKey(taken, safeKey.String())
		if name != safeKey.String() {
			safeKey = reflect.New(key.Type()).Elem()
			safeKey.SetString(name)
			keyChanged = true
		}
		taken[name] = true
		screened, valueChanged := w.value(v.MapIndex(key), joinTextPath(path, name), name)
		changed = changed || keyChanged || valueChanged
		entries = append(entries, entry{key: safeKey, value: screened})
	}
	if !changed {
		return source, false
	}
	out := reflect.MakeMapWithSize(v.Type(), len(entries))
	for _, e := range entries {
		out.SetMapIndex(e.key, e.value)
	}
	return out, true
}

// uniqueTextKey keeps two keys that screen to the same text apart.
func uniqueTextKey(taken map[string]bool, key string) string {
	if !taken[key] {
		return key
	}
	for i := 2; ; i++ {
		candidate := key + "#" + strconv.Itoa(i)
		if !taken[candidate] {
			return candidate
		}
	}
}

// wholeValues lists every string and byte string under v.
func wholeValues(v reflect.Value) []string {
	var out []string
	var walk func(reflect.Value)
	walk = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.String:
			out = append(out, v.String())
		case reflect.Pointer, reflect.Interface:
			if !v.IsNil() {
				walk(v.Elem())
			}
		case reflect.Struct:
			for i := range v.NumField() {
				if v.Type().Field(i).IsExported() {
					walk(v.Field(i))
				}
			}
		case reflect.Slice, reflect.Array:
			if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
				out = append(out, string(v.Bytes()))
				return
			}
			for i := range v.Len() {
				walk(v.Index(i))
			}
		case reflect.Map:
			iter := v.MapRange()
			for iter.Next() {
				walk(iter.Key())
				walk(iter.Value())
			}
		default:
		}
	}
	walk(v)
	return out
}

// textFieldName is a field's JSON name; a field kept off the wire is named by
// its Go name in snake case.
func textFieldName(field reflect.StructField) string {
	name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
	if name != "" && name != "-" {
		return name
	}
	var b strings.Builder
	runes := []rune(field.Name)
	for i, r := range runes {
		if i > 0 && unicode.IsUpper(r) && (unicode.IsLower(runes[i-1]) || i+1 < len(runes) && unicode.IsLower(runes[i+1])) {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}
