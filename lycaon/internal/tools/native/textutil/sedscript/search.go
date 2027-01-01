package sedscript

// Search is what the regular expressions of one stream found.
type Search struct {
	// Missed is set when the script searched and no expression matched.
	Missed bool
	// Part is set when a search saw only some of the input lines.
	Part bool
	// Reworked is set when a search saw text that the script had changed or
	// brought from the hold space.
	Reworked bool
}

// coverage is what one expression saw of the current stream.
type coverage struct {
	through       int // the lines up to here, unless gap is set
	gap, reworked bool
}

func (c *coverage) add(s *inputState) {
	c.gap = c.gap || s.first > c.through+1
	c.through = max(c.through, s.line)
	c.reworked = c.reworked || s.reworked
}

func (m *Machine) find(seen *coverage, regex Regex, subject []byte, from int) ([]int, error) {
	match, err := regex.Find(m.ctx, subject, from)
	m.matched = m.matched || match != nil
	seen.add(&m.stream)
	return match, err
}

// Search reports on the last stream, which must have been read to its end.
func (m *Machine) Search() Search {
	var s Search
	if m.matched {
		return s
	}
	for _, seen := range m.program.searches() {
		if seen.through == 0 {
			continue
		}
		s.Missed = true
		s.Reworked = s.Reworked || seen.reworked
		s.Part = s.Part || !seen.reworked && (seen.gap || seen.through < m.stream.line)
	}
	return s
}

// searches are the places where the program can apply an expression.
func (p *Program) searches() []*coverage {
	var all []*coverage
	for _, c := range p.commands {
		if c.first != nil {
			all = append(all, &c.first.seen)
		}
		if c.second != nil {
			all = append(all, &c.second.seen)
		}
		if c.sub != nil {
			all = append(all, &c.sub.seen)
		}
	}
	return all
}
