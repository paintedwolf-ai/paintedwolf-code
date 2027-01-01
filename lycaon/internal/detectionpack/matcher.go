package detectionpack

import (
	"cmp"
	"log/slog"
	"slices"
	"sync"
)

// Matcher holds an immutable snapshot of the catalog for matching.
type Matcher struct {
	entries []matcherEntry
	// credentialStoreRules supplies write-deny paths at every severity.
	credentialStoreRules []Rule
	skipped              sync.Map // rule id → struct{} — panic once, skip thereafter
}

type matcherEntry struct {
	packID string
	rule   Rule
	order  int // rule file order within its pack (stable tie-break)
}

// NewMatcher builds a matcher over the catalog snapshot. Nil catalog is fine.
func NewMatcher(cat *Catalog) *Matcher {
	m := &Matcher{}
	if cat == nil {
		return m
	}
	for _, p := range cat.Packs {
		if !p.Enabled {
			continue
		}
		for i, r := range p.Rules {
			if !r.Supported {
				continue
			}
			if p.ID == CredentialStorePackID {
				m.credentialStoreRules = append(m.credentialStoreRules, r)
			}
			// Minting rules contribute provenance at every severity.
			switch r.Level {
			case LevelMedium, LevelHigh, LevelCritical:
			default:
				if !EffectFromTags(r.Tags).MintsCredential {
					continue
				}
			}
			m.entries = append(m.entries, matcherEntry{
				packID: p.ID,
				rule:   r,
				order:  i,
			})
		}
	}
	return m
}

// Match uses the device-enabled catalog for tool-execution rules.
func (m *Matcher) Match(ev Event) (Match, bool) {
	return m.match(SourceToolExec, func(r Rule) bool { return r.Matches(ev) })
}

// MatchAll returns every matching rule, most severe first.
func (m *Matcher) MatchAll(ev Event) []Match {
	return m.matches(SourceToolExec, func(r Rule) bool { return r.Matches(ev) })
}

// matchesRule reports whether the rule of an earlier match holds for ev.
func (m *Matcher) matchesRule(hit Match, ev Event) bool {
	for _, e := range m.entries {
		if e.packID == hit.PackID && e.rule.ID == hit.RuleID {
			return m.safeMatch(e, func(r Rule) bool { return r.Matches(ev) })
		}
	}
	return false
}

// Mediated egress has no project directory and uses device rules.
func (m *Matcher) MatchEgress(ev EgressEvent) (Match, bool) {
	return m.match(SourceEgressObserved, func(r Rule) bool { return r.MatchesEgress(ev) })
}

// MatchMint finds credential issuance independently of higher-severity matches.
func (m *Matcher) MatchMint(ev Event) (Match, bool) {
	if m == nil {
		return Match{}, false
	}
	for _, e := range m.entries {
		if e.rule.Source != SourceToolExec {
			continue
		}
		if _, skip := m.skipped.Load(e.rule.ID); skip {
			continue
		}
		effect := EffectFromTags(e.rule.Tags)
		if !effect.MintsCredential || !m.safeMatch(e, func(r Rule) bool { return r.Matches(ev) }) {
			continue
		}
		return Match{
			PackID: e.packID, RuleID: e.rule.ID, RuleTitle: e.rule.Title,
			Level: e.rule.Level, MintsCredential: true, Tagged: effect.Tagged,
		}, true
	}
	return Match{}, false
}

// A rule panic disables matching and records a process-lifetime warning.
func (m *Matcher) safeMatch(e matcherEntry, eval func(Rule) bool) (matched bool) {
	defer func() {
		if rec := recover(); rec != nil {
			slog.Warn("detectionpack: rule panicked; skipping",
				"rule_id", e.rule.ID, "pack_id", e.packID, "recover", rec)
			m.skipped.Store(e.rule.ID, struct{}{})
			recordSkippedRulePanic(e.packID, e.rule.ID, rec)
			matched = false
		}
	}()
	return eval(e.rule)
}

func (m *Matcher) match(src LogSource, eval func(Rule) bool) (Match, bool) {
	hits := m.matches(src, eval)
	if len(hits) == 0 {
		return Match{}, false
	}
	return hits[0], true
}

func (m *Matcher) matches(src LogSource, eval func(Rule) bool) []Match {
	if m == nil {
		return nil
	}
	var matched []matcherEntry
	for _, e := range m.entries {
		if e.rule.Source != src {
			continue
		}
		if _, skip := m.skipped.Load(e.rule.ID); skip {
			continue
		}
		if m.safeMatch(e, eval) {
			matched = append(matched, e)
		}
	}
	slices.SortStableFunc(matched, bySeverity)
	hits := make([]Match, 0, len(matched))
	for _, e := range matched {
		hits = append(hits, e.match())
	}
	return hits
}

func (e matcherEntry) match() Match {
	effect := EffectFromTags(e.rule.Tags)
	return Match{
		PackID:        e.packID,
		RuleID:        e.rule.ID,
		RuleTitle:     e.rule.Title,
		Level:         e.rule.Level,
		External:      effect.External,
		Local:         effect.Local,
		Unrecoverable: effect.Unrecoverable,

		MintsCredential: effect.MintsCredential,
		Tagged:          effect.Tagged,
	}
}

func levelRank(l Level) int {
	switch l {
	case LevelCritical:
		return 3
	case LevelHigh:
		return 2
	case LevelMedium:
		return 1
	default:
		return 0
	}
}

// Equal-severity matches prefer lower pack IDs, then earlier file order.
func bySeverity(a, b matcherEntry) int {
	return cmp.Or(
		cmp.Compare(levelRank(b.rule.Level), levelRank(a.rule.Level)),
		cmp.Compare(a.packID, b.packID),
		cmp.Compare(a.order, b.order),
	)
}
