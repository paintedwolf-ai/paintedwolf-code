package designkit

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"golang.org/x/net/html"
)

var iconByName = func() map[string]Icon {
	m := make(map[string]Icon, len(icons))
	for _, ic := range icons {
		m[ic.Name] = ic
	}
	return m
}()

// IconNames returns sorted canonical pack entry names.
func IconNames() []string {
	out := make([]string, 0, len(icons))
	for _, ic := range icons {
		out = append(out, ic.Name)
	}
	sort.Strings(out)
	return out
}

func iconSearchTerm(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.ReplaceAll(name, "_", "-")
	return strings.ReplaceAll(name, " ", "-")
}

// SuggestIcons returns matching canonical catalog names.
func SuggestIcons(guess string, n int) []string {
	guess = iconSearchTerm(guess)
	if guess == "" || n <= 0 {
		return nil
	}
	var prefix, contain []string
	for _, name := range IconNames() {
		if strings.HasPrefix(name, guess) {
			prefix = append(prefix, name)
		} else if strings.Contains(name, guess) {
			contain = append(contain, name)
		}
	}
	out := append(append([]string(nil), prefix...), contain...)
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// LookupIcon resolves a canonical catalog name.
func LookupIcon(name string) (Icon, bool) {
	ic, ok := iconByName[name]
	if !ok {
		return Icon{}, false
	}
	return ic, true
}

// IconSpriteHTML returns a hidden SVG symbol sprite for <use href="#kit-NAME"/>.
// When only is non-empty, only named catalog icons are emitted.
func IconSpriteHTML(only ...string) string {
	var list []Icon
	if len(only) == 0 {
		list = append([]Icon(nil), icons...)
	} else {
		seen := map[string]bool{}
		for _, name := range only {
			ic, ok := LookupIcon(name)
			if !ok || seen[ic.Name] {
				continue
			}
			seen[ic.Name] = true
			list = append(list, ic)
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	}
	var b strings.Builder
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" width="0" height="0" style="position:absolute;overflow:hidden" aria-hidden="true"><defs>`)
	for _, ic := range list {
		fmt.Fprintf(&b, `<symbol id="kit-%s" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">%s</symbol>`,
			ic.Name, ic.Inner)
	}
	b.WriteString(`</defs></svg>`)
	return b.String()
}

// IconsReferencedInMarkup returns kit icon names referenced via href="#kit-…" / xlink:href on <use>.
func IconsReferencedInMarkup(markup string) []string {
	var out []string
	seen := map[string]bool{}
	z := html.NewTokenizer(strings.NewReader(markup))
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken {
			continue
		}
		tag, hasAttr := z.TagName()
		if !hasAttr || string(tag) != "use" {
			continue
		}
		for hasAttr {
			var key, val []byte
			key, val, hasAttr = z.TagAttr()
			attr := string(key)
			if attr != "href" && attr != "xlink:href" {
				continue
			}
			target := strings.TrimSpace(string(val))
			if !strings.HasPrefix(target, "#kit-") {
				continue
			}
			name := target[len("#kit-"):]
			if name != "" && !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// UnknownIconRefs reports unknown #kit-* names with suggestions, or nil.
func UnknownIconRefs(markup string) *UnknownIcons {
	var unknown []string
	suggestions := []string{}
	for _, name := range IconsReferencedInMarkup(markup) {
		if _, ok := iconByName[name]; ok {
			continue
		}
		unknown = append(unknown, name)
		for _, candidate := range SuggestIcons(name, 5) {
			if !slices.Contains(suggestions, candidate) {
				suggestions = append(suggestions, candidate)
			}
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	return &UnknownIcons{Unknown: unknown, Suggestions: suggestions}
}

// UnknownIcons lists unknown kit icon tokens and suggested catalog names.
type UnknownIcons struct {
	Unknown     []string
	Suggestions []string
}
