package gotreesitter

// One token is elected for all live versions, so they stay at the same byte.
// Versions in different lex modes can read the same bytes as different
// symbols: in C++ ">" is an operator to one and ends a template list to
// another. tree-sitter reads once per version, and a version that is given
// the other symbol can have an action for it that leads to a dead end.

// recordLexedInStates notes the state each version had when tok was read, or
// clears the note when every version reads in the same mode.
func (p *Parser) recordLexedInStates(stacks []glrStack, tok Token) {
	differ := p.hasOrdinarySurface(tok) && p.lexModesDiffer(stacks)
	for i := range stacks {
		stacks[i].lexedInState = 0
		if differ && !stacks[i].dead {
			stacks[i].lexedInState = stacks[i].top().state + 1
		}
	}
}

func (p *Parser) lexModesDiffer(stacks []glrStack) bool {
	if len(stacks) < 2 {
		return false
	}
	modes := p.language.LexModes
	first := -1
	for i := range stacks {
		if stacks[i].dead {
			continue
		}
		state := int(stacks[i].top().state)
		if state >= len(modes) {
			return false
		}
		if first < 0 {
			first = state
			continue
		}
		if modes[state].LexState != modes[first].LexState ||
			modes[state].AfterWhitespaceLexState != modes[first].AfterWhitespaceLexState {
			return true
		}
	}
	return false
}

func (p *Parser) hasOrdinarySurface(tok Token) bool {
	return p.language != nil && tok.Symbol != 0 && tok.Symbol != errorSymbol &&
		!tok.Missing && !tok.NoLookahead && !tok.ExternalScannerToken && tok.StartByte < tok.EndByte
}

// ownReadingOfSharedToken returns the symbol that s reads in the bytes of tok,
// when it differs from tok and s can act on it.
func (p *Parser) ownReadingOfSharedToken(s *glrStack, tok Token, ts TokenSource) (Token, bool) {
	if s.lexedInState == 0 || !p.hasOrdinarySurface(tok) {
		return Token{}, false
	}
	source := underlyingDFATokenSource(ts)
	if source == nil || source.lexer == nil {
		return Token{}, false
	}
	own := source.readingInState(s.lexedInState-1, tok)
	if own.Symbol == tok.Symbol || !p.hasOrdinarySurface(own) ||
		own.StartByte != tok.StartByte || own.EndByte != tok.EndByte ||
		!p.stateHasActionForSymbol(s.top().state, own.Symbol) {
		return Token{}, false
	}
	mergeTokenLookaheadFrontier(&own, tok)
	return own, true
}

// errorVersionCannotRead reports whether s, a version in the error state, finds
// no token where the other versions read tok. C pauses it, so that it ends when
// another version goes on. An external scanner could read more than the lexer.
func (p *Parser) errorVersionCannotRead(s *glrStack, tok Token, ts TokenSource) bool {
	if s.lexedInState == 0 || !p.hasOrdinarySurface(tok) || p.language.ExternalScanner != nil {
		return false
	}
	source := underlyingDFATokenSource(ts)
	if source == nil || source.lexer == nil {
		return false
	}
	own := source.readingInState(s.lexedInState-1, tok)
	return own.Symbol == errorSymbol || own.StartByte != tok.StartByte
}

// stackToken keeps the shared token while one version is dispatched on its own
// reading of the same bytes. A version can change its reading more than once.
type stackToken struct {
	shared Token
	active bool
}

func (t *stackToken) give(tok *Token, own Token) {
	if !t.active {
		t.shared, t.active = *tok, true
	}
	*tok = own
}

func (t *stackToken) restore(tok *Token) {
	if t.active {
		*tok, t.active = t.shared, false
	}
}
