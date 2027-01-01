package sedscript

import "strings"

// Places reports how many of the texts that count finds the script writes out
// whole. searched is a regex that would run on a line with such a text in it;
// ok is false for a command that could change, cut or keep one. apart reports
// a regex that matches nothing inside or at the edge of such a text.
func (p *Program) Places(count func(text string) int, apart func(regex string) bool) (placed int, searched string, ok bool) {
	// No admitted command jumps back or keeps a line for the next one, so a
	// line holds only what the commands before this one put in it.
	inLine := false
	for _, c := range p.commands {
		for _, a := range []*address{c.first, c.second} {
			if a != nil && a.kind == addrRegex && inLine && !apart(a.source) {
				return placed, a.source, false
			}
		}
		switch c.name {
		case '{', '}', 'd', 'p', 'q', '=', 'n':
		case 'a', 'i', 'c':
			placed += count(string(c.text))
		case 's':
			if inLine && !apart(c.sub.source) {
				return placed, c.sub.source, false
			}
			here, recased := 0, false
			for _, piece := range c.sub.pieces {
				here += count(string(piece.literal))
				recased = recased || piece.kind != pieceLiteral && piece.kind != pieceGroup
			}
			if here > 0 && recased || c.sub.file != "" {
				return placed, "", false
			}
			placed += here
			inLine = inLine || here > 0
		default:
			return placed, "", false
		}
	}
	return placed, "", true
}

// PlainText reports a regex without special characters.
func PlainText(regex string) bool {
	return regex != "" && !strings.ContainsAny(regex, `\.*[]^$+?(){}|`)
}
