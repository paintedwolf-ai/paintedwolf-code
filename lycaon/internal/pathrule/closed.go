package pathrule

import "slices"

// Closed decides many places against the rules that hold for one call. A nil
// Closed keeps nothing closed.
type Closed struct {
	rules []closedRule
}

type closedRule struct {
	Rule
	compiled Compiled
}

// Close compiles rules, those that deny first.
func Close(rules []Rule) *Closed {
	if len(rules) == 0 {
		return nil
	}
	closed := &Closed{}
	for _, asks := range []bool{false, true} {
		for _, rule := range rules {
			if compiled, err := rule.Compile(); err == nil && rule.Asks == asks {
				closed.rules = append(closed.rules, closedRule{Rule: rule, compiled: compiled})
			}
		}
	}
	return closed
}

// At returns the rule that keeps the absolute path closed for access: one that
// denies, else one that asks.
func (c *Closed) At(path string, access Access) (Rule, bool) {
	if c == nil {
		return Rule{}, false
	}
	places := PlacesOf(path)
	for _, rule := range c.rules {
		if slices.ContainsFunc(places, func(place string) bool { return rule.compiled.Holds(place, access) }) {
			return rule.Rule, true
		}
	}
	return Rule{}, false
}

// Below reports whether a rule can cover something inside the folder.
func (c *Closed) Below(folder string) bool {
	if c == nil {
		return false
	}
	places := PlacesOf(folder)
	return slices.ContainsFunc(c.rules, func(rule closedRule) bool {
		return slices.ContainsFunc(places, func(place string) bool { return rule.compiled.At(place).Open() })
	})
}

// AsksWhole reports that a rule asks about the folder as a whole, because it
// covers the folder or whatever is put in it, and that nobody has opened it.
func (c *Closed) AsksWhole(folder string) bool {
	if c == nil || folder == "" {
		return false
	}
	places := PlacesOf(folder)
	return slices.ContainsFunc(c.rules, func(rule closedRule) bool {
		return rule.Asks && slices.ContainsFunc(places, func(place string) bool {
			return rule.compiled.coversFolder(place) && !rule.compiled.OpenedBelow(place, Write)
		})
	})
}

// Open returns c after the person's approval of access to path, with everything
// below it.
func (c *Closed) Open(path string, access Access) *Closed {
	return c.opened(path, access, Rule.Open)
}

// OpenEntry is Open for the path alone.
func (c *Closed) OpenEntry(path string, access Access) *Closed {
	return c.opened(path, access, Rule.OpenEntry)
}

func (c *Closed) opened(path string, access Access, open func(Rule, string, Access) Rule) *Closed {
	if c == nil {
		return nil
	}
	places := PlacesOf(path)
	rules := make([]Rule, len(c.rules))
	for i, rule := range c.rules {
		rules[i] = rule.Rule
		for _, place := range places {
			rules[i] = open(rules[i], place, access)
		}
	}
	return Close(rules)
}
