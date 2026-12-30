// Package densource holds the invariants over Den source and user-read copy that
// name host vocabulary: they name only what the host defines, and never what
// Den must learn from a structured fact.
package densource

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/paintedwolf-ai/snib"
	"gopkg.in/yaml.v3"
)

const surfaceCatalog = "lycaon/config/" + string(config.CoordinatorSurface)

const (
	settingsNavModel = "lycaon-den/src/settings/settings-nav-model.ts"
	approvalsCopy    = "lycaon-den/src/settings/security/approvals-settings-copy.ts"
)

// Family is the den-source rule table.
var Family = invariants.Family{Name: "den-source", Invariants: []invariants.Invariant{
	{Name: "den-names-no-closeout-surface", Claim: "Den names no surface that the catalog declares as delivering a report; the host marks such text as provisional.", Anchors: []invariants.Anchor{invariants.Dir("lycaon-den/src"), invariants.File(surfaceCatalog)}, Check: denNamesNoCloseoutSurface},
	{Name: "settings-pointers-name-real-sections", Claim: "User-facing settings references name sections and tabs declared in the navigation model.", Anchors: []invariants.Anchor{invariants.File(settingsNavModel), invariants.File(approvalsCopy)}, Check: settingsPointersNameRealSections},
}}

func denNamesNoCloseoutSurface(r *invariants.Run) {
	var rows map[string]surfacecatalog.Surface
	r.Must(yaml.Unmarshal(r.Bytes(surfaceCatalog), &rows))
	var closeout []string
	for id, row := range rows {
		if row.Exit == surfacecatalog.ExitReport {
			closeout = append(closeout, id)
		}
	}
	r.Expect(len(closeout), "surfaces that deliver a report")
	files := r.Tree("lycaon-den/src", ".ts", ".tsx")
	checked := 0
	for _, f := range files {
		if strings.Contains(f.Rel, ".test.") || strings.Contains(f.Rel, ".spec.") {
			continue
		}
		checked++
		text := f.Text()
		for _, id := range closeout {
			for _, quote := range []string{"'", "\"", "`"} {
				if at := strings.Index(text, quote+id+quote); at >= 0 {
					r.ReportInput(invariants.TextSite("lycaon-den/src/"+f.Rel, text, at, id), invariants.ID{Call: "check", Finding: "violation", Key: id}, "Den names %s instead of using provisional_hidden", id)
				}
			}
		}
	}
	r.Expect(checked, "Den production sources")
}

var (
	navLabel      = regexp.MustCompile(`label:\s*"([^"]+)"`)
	navLabelConst = regexp.MustCompile(`(?m)^export const [A-Z_]+_LABEL\s*=\s*"([^"]+)"`)
)

var (
	tabList     = regexp.MustCompile(`(?s)export const ([A-Z])([A-Z]+)_SETTINGS_TABS\b.*?\n\];`)
	approvalTab = regexp.MustCompile(`(?m)^\s+tab(?:[A-Z]\w*)?:\s*"([^"]+)"`)
)

// settingsTabs returns the tab labels of each section that has tabs.
func settingsTabs(r *invariants.Run) map[string][]string {
	labels := func(re *regexp.Regexp, text string) []string {
		var out []string
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			out = append(out, m[1])
		}
		return out
	}
	out := map[string][]string{}
	for _, m := range tabList.FindAllStringSubmatch(r.Text(settingsNavModel), -1) {
		out[m[1]+strings.ToLower(m[2])] = labels(navLabel, m[0])
	}
	r.Expect(len(out), "settings sections with tabs")
	out["Approvals"] = labels(approvalTab, r.Text(approvalsCopy))
	r.Expect(len(out["Approvals"]), "approval tabs")
	return out
}

const (
	pointerLead = "Settings → "
	pointerSep  = " → "
)

// A "Settings → Section → Tab" pointer in stock packs or docs names a real
// navigation section, and a real tab where the section has tabs.
func settingsPointersNameRealSections(r *invariants.Run) {
	nav := r.Text(settingsNavModel)
	var sections []string
	for _, re := range []*regexp.Regexp{navLabel, navLabelConst} {
		for _, m := range re.FindAllStringSubmatch(nav, -1) {
			if !slices.Contains(sections, m[1]) {
				sections = append(sections, m[1])
			}
		}
	}
	if len(sections) < 10 {
		r.Fatalf("parsed only %d labels from %s", len(sections), settingsNavModel)
	}
	slices.Sort(sections)
	tabsOf := settingsTabs(r)
	for _, dir := range []string{"lycaon/config/packs", "docs"} {
		for _, f := range r.Tree(dir, ".yaml", ".yml", ".md") {
			for _, p := range pointers(f.Text(), sections, tabsOf) {
				where := dir + "/" + f.Rel
				switch tabs, checked := tabsOf[p.section]; {
				case !slices.Contains(sections, p.section):
					r.ReportInput(snib.InputSite{File: where, Line: p.line, Key: pointerLead + p.section}, invariants.ID{Call: "check", Finding: "violation", Key: pointerLead + p.section}, "%s: \"Settings → %s\" names no section; sections: %s", where, p.section, strings.Join(sections, ", "))
				case checked && p.tab != "" && !slices.Contains(tabs, p.tab):
					r.ReportInput(snib.InputSite{File: where, Line: p.line, Key: p.section + pointerSep + p.tab}, invariants.ID{Call: "check", Finding: "violation", Key: p.section + pointerSep + p.tab}, "%s: \"Settings → %s → %s\" names no tab under %s; tabs: %s", where, p.section, p.tab, p.section, strings.Join(tabs, ", "))
				}
			}
		}
	}
}

type pointer struct {
	section, tab string
	line         int
}

// pointers finds the Settings pointers in copy. Emphasis and quoting are how
// a doc writes a name, not part of it.
func pointers(text string, sections []string, tabsOf map[string][]string) []pointer {
	text = strings.NewReplacer("**", "", "*", "", "`", "", "\"", "", "“", "", "”", "").Replace(text)
	var out []pointer
	for idx := 0; ; {
		hit := strings.Index(text[idx:], pointerLead)
		if hit < 0 {
			return out
		}
		at := idx + hit
		idx = at + len(pointerLead)
		// A chain rooted in an external settings surface is not Den's.
		if strings.HasSuffix(text[:at], "System ") || strings.HasSuffix(text[:at], pointerSep) {
			continue
		}
		line := 1 + strings.Count(text[:at], "\n")
		rest := text[idx:]
		section, ok := longestPrefix(rest, sections)
		if !ok {
			out = append(out, pointer{line: line, section: firstWords(rest)})
			continue
		}
		p := pointer{line: line, section: section}
		if tabs, checked := tabsOf[section]; checked {
			if tail, ok := strings.CutPrefix(rest[len(section):], pointerSep); ok {
				if tab, found := longestPrefix(tail, tabs); found {
					p.tab = tab
				} else {
					p.tab = firstWords(tail)
				}
			}
		}
		out = append(out, p)
	}
}

// longestPrefix prefers "Security scanners" over a shorter label that is its
// prefix.
func longestPrefix(s string, candidates []string) (string, bool) {
	best := ""
	for _, c := range candidates {
		if len(c) > len(best) && strings.HasPrefix(s, c) {
			next, _ := utf8.DecodeRuneInString(s[len(c):])
			if !unicode.IsLetter(next) && !unicode.IsDigit(next) && next != '_' {
				best = c
			}
		}
	}
	return best, best != ""
}

// firstWords bounds what follows an arrow to a name, not the paragraph.
func firstWords(s string) string {
	if cut := strings.IndexAny(s, ".,;:\n()"); cut >= 0 {
		s = s[:cut]
	}
	fields := strings.Fields(s)
	return strings.Join(fields[:min(len(fields), 4)], " ")
}
