package sqlshape

import (
	"fmt"
	"slices"
	"strings"
)

// ParseFull parses a statement outside the strict grammar as far as is needed to
// know where its columns and its rows come from, and which functions it calls. It
// does not show when a comparison with the time changes its answer.
func ParseFull(tokens []Token) (*QueryAST, error) {
	return parseStatement(&parser{tokens: tokens, full: true})
}

// NamedQuery is one query of a WITH clause.
type NamedQuery struct {
	Name    string
	Columns []string
	Query   *QueryAST
}

// PartsExpr is an expression whose value depends only on its parts. Form tells it
// from another expression over the same parts.
type PartsExpr struct {
	Form  string
	Parts []Expr
}

func (PartsExpr) exprNode() {}

// SubqueryExpr is a query inside an expression.
type SubqueryExpr struct {
	Query *QueryAST
	// Set says that all of its rows count, as in IN and EXISTS. Otherwise it is one
	// value, and SQLite takes the first row.
	Set bool
}

func (SubqueryExpr) exprNode() {}

// Window is what stands after OVER or in a WINDOW clause.
type Window struct {
	Base      string // the named window that it extends
	Partition []Expr
	OrderBy   []OrderItem
	Rows      bool // the frame is counted in rows
}

func (p *parser) peekKW(words ...string) bool {
	tok := p.peek()
	return tok.Kind == TokIdent && slices.Contains(words, tok.Upper)
}

func (p *parser) startsQuery(at int) bool {
	return at < len(p.tokens) && slices.Contains([]string{"SELECT", "WITH", "VALUES"}, p.tokens[at].Upper)
}

func (p *parser) expect(s string) error {
	if !p.matchPunct(s) && !p.matchKW(s) {
		return fmt.Errorf("expected %s, got %q", s, p.peek().Raw)
	}
	return nil
}

func (p *parser) name() (string, error) {
	tok := p.next()
	if tok.Kind != TokIdent && tok.Kind != TokQuotedIdent {
		return "", fmt.Errorf("expected a name, got %q", tok.Raw)
	}
	return tok.Value, nil
}

func (p *parser) nameList() (names []string, err error) {
	for {
		name, err := p.name()
		if err != nil {
			return nil, err
		}
		names = append(names, name)
		if !p.matchPunct(",") {
			return names, p.expect(")")
		}
	}
}

func (p *parser) parseWith() (queries []NamedQuery, err error) {
	if !p.matchKW("WITH") {
		return nil, nil
	}
	p.matchKW("RECURSIVE")
	for {
		var named NamedQuery
		if named.Name, err = p.name(); err != nil {
			return nil, err
		}
		if p.matchPunct("(") {
			if named.Columns, err = p.nameList(); err != nil {
				return nil, err
			}
		}
		if err = p.expect("AS"); err != nil {
			return nil, err
		}
		p.matchKW("NOT")
		p.matchKW("MATERIALIZED")
		if err = p.expect("("); err != nil {
			return nil, err
		}
		if named.Query, err = p.parseInnerQuery(); err != nil {
			return nil, err
		}
		queries = append(queries, named)
		if !p.matchPunct(",") {
			return queries, nil
		}
	}
}

// parseInnerQuery reads a query and the parenthesis that closes it.
func (p *parser) parseInnerQuery() (*QueryAST, error) {
	query, err := p.parseQuery()
	if err != nil {
		return nil, err
	}
	return query, p.expect(")")
}

func (p *parser) parseValues() (*SelectBranch, error) {
	b := SelectBranch{values: true}
	for {
		if err := p.expect("("); err != nil {
			return nil, err
		}
		row, err := p.parseExprList()
		if err != nil {
			return nil, err
		}
		if err = p.expect(")"); err != nil {
			return nil, err
		}
		b.Columns = append(b.Columns, SelectItem{Expr: PartsExpr{Parts: row}})
		if !p.matchPunct(",") {
			return &b, nil
		}
	}
}

func (p *parser) parseExprList() (list []Expr, err error) {
	for {
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		list = append(list, e)
		if !p.matchPunct(",") {
			return list, nil
		}
	}
}

// parseFullJoin reads one more table of a FROM. A join that is neither INNER nor
// LEFT makes no columns equal.
func (p *parser) parseFullJoin(b *SelectBranch) (join JoinClause, found bool, err error) {
	start := p.pos
	natural := p.matchKW("NATURAL")
	switch {
	case p.matchPunct(","):
		join.Kind = "INNER"
	case p.matchKW("LEFT"):
		join.Kind = "LEFT"
	case p.matchKW("RIGHT"), p.matchKW("FULL"):
		join.Kind = "FULL"
	default:
		join.Kind = "INNER"
		if !p.matchKW("INNER") {
			p.matchKW("CROSS")
		}
	}
	p.matchKW("OUTER")
	if p.tokens[max(p.pos-1, 0)].Raw != "," && !p.matchKW("JOIN") {
		if p.pos != start {
			return join, false, fmt.Errorf("expected JOIN, got %q", p.peek().Raw)
		}
		return join, false, nil
	}
	if join.Table, err = p.parseTableRef(); err != nil {
		return join, false, err
	}
	switch {
	case natural:
	case p.matchKW("ON"):
		join.On, err = p.parseExpr()
	case p.matchKW("USING"):
		if err = p.expect("("); err != nil {
			return join, false, err
		}
		var names []string
		names, err = p.nameList()
		// With more tables on the left it is not known here which one is meant.
		if len(b.Joins) == 0 {
			for _, name := range names {
				eq := BinaryExpr{Op: "=", Left: ColumnRef{Table: b.From.EffectiveName(), Column: name}, Right: ColumnRef{Table: join.Table.EffectiveName(), Column: name}}
				join.On = joinedBy("AND", join.On, eq)
			}
		}
	}
	return join, true, err
}

func joinedBy(op string, left, right Expr) Expr {
	if left == nil {
		return right
	}
	return BinaryExpr{Op: op, Left: left, Right: right}
}

func (p *parser) parseWindowClause(b *SelectBranch) error {
	if !p.matchKW("WINDOW") {
		return nil
	}
	b.Windows = map[string]*Window{}
	for {
		name, err := p.name()
		if err != nil {
			return err
		}
		if err = p.expect("AS"); err != nil {
			return err
		}
		if b.Windows[strings.ToLower(name)], err = p.parseWindow(); err != nil {
			return err
		}
		if !p.matchPunct(",") {
			return nil
		}
	}
}

func (p *parser) parseWindow() (w *Window, err error) {
	w = &Window{}
	if !p.matchPunct("(") {
		w.Base, err = p.name()
		return w, err
	}
	if p.peek().Raw != ")" && !p.peekKW("PARTITION", "ORDER", "ROWS", "RANGE", "GROUPS") {
		if w.Base, err = p.name(); err != nil {
			return nil, err
		}
	}
	if p.matchKW("PARTITION") {
		if err = p.expect("BY"); err != nil {
			return nil, err
		}
		if w.Partition, err = p.parseExprList(); err != nil {
			return nil, err
		}
	}
	if p.matchKW("ORDER") {
		if err = p.expect("BY"); err != nil {
			return nil, err
		}
		if w.OrderBy, err = p.parseOrderList(); err != nil {
			return nil, err
		}
	}
	w.Rows = p.peekKW("ROWS")
	for depth := 0; ; {
		tok := p.next()
		switch {
		case tok.Kind == TokEOF:
			return nil, fmt.Errorf("a window does not end")
		case tok.Raw == "(":
			depth++
		case tok.Raw == ")" && depth == 0:
			return w, nil
		case tok.Raw == ")":
			depth--
		}
	}
}

// parseFullExpr reads an expression without the precedence of its operators. Only
// equalities joined by AND keep their structure, for the ON of a join.
func (p *parser) parseFullExpr() (Expr, error) {
	var conjuncts Expr
	joined, form, operands := true, "", []Expr(nil)
	set := false // IN stands before the next operand
	all := PartsExpr{}
	between := false
	finish := func() {
		var part Expr = PartsExpr{Form: form, Parts: operands}
		if form == "" {
			part = operands[0]
		} else if form == " =" && len(operands) == 2 {
			part = BinaryExpr{Op: "=", Left: operands[0], Right: operands[1]}
		}
		conjuncts = joinedBy("AND", conjuncts, part)
		all.Parts = append(all.Parts, operands...)
		all.Form += form
		form, operands = "", nil
	}
	for {
		for p.peek().Kind == TokOp || p.peekKW("NOT") {
			form += " " + p.next().prefix()
		}
		operand, err := p.parseFullOperand()
		if err != nil {
			return nil, err
		}
		if sub, ok := operand.(SubqueryExpr); ok && set {
			sub.Set = true
			operand = sub
		}
		set = false
		operands = append(operands, operand)
		more := false
		for !more {
			tok := p.peek()
			switch {
			case tok.Kind == TokOp:
				p.pos++
				op := tok.Raw
				if op == "==" {
					op = "="
				}
				form, more = form+" "+op, true
			case tok.Kind != TokIdent:
				finish()
				if joined {
					return conjuncts, nil
				}
				return all, nil
			case tok.Upper == "AND" && !between:
				p.pos++
				finish()
				all.Form += " AND"
				more = true
			case slices.Contains([]string{"AND", "OR", "LIKE", "GLOB", "MATCH", "REGEXP", "BETWEEN", "ESCAPE", "IN"}, tok.Upper):
				p.pos++
				between = tok.Upper == "BETWEEN"
				joined = joined && tok.Upper != "OR"
				form, more = form+" "+tok.Upper, true
				if tok.Upper == "IN" {
					if p.peek().Raw != "(" {
						return nil, fmt.Errorf("expected '(' after IN, got %q", p.peek().Raw)
					}
					set = p.startsQuery(p.pos + 1)
				}
			case tok.Upper == "IS":
				p.pos++
				form, more = form+" IS", true
				if p.matchKW("NOT") {
					form += " NOT"
				}
				if p.matchKW("DISTINCT") {
					form += " DISTINCT"
					if err := p.expect("FROM"); err != nil {
						return nil, err
					}
				}
			case tok.Upper == "NOT":
				p.pos++
				form += " NOT"
				if p.matchKW("NULL") {
					form += " NULL"
				}
			case tok.Upper == "ISNULL" || tok.Upper == "NOTNULL":
				p.pos++
				form += " " + tok.Upper
			case tok.Upper == "COLLATE":
				p.pos++
				name, err := p.name()
				if err != nil {
					return nil, err
				}
				form += " COLLATE " + strings.ToLower(name)
			default:
				finish()
				if joined {
					return conjuncts, nil
				}
				return all, nil
			}
		}
	}
}

// prefix writes an operator that stands before its operand.
func (t Token) prefix() string { return "prefix " + t.Upper }

func (p *parser) parseFullOperand() (Expr, error) {
	tok := p.peek()
	switch {
	case tok.Raw == "(":
		p.pos++
		if p.startsQuery(p.pos) {
			query, err := p.parseInnerQuery()
			return SubqueryExpr{Query: query}, err
		}
		if p.matchPunct(")") {
			return PartsExpr{Form: "()"}, nil
		}
		list, err := p.parseExprList()
		if err != nil {
			return nil, err
		}
		if len(list) == 1 {
			return list[0], p.expect(")")
		}
		return PartsExpr{Form: "()", Parts: list}, p.expect(")")
	case tok.Kind != TokIdent && tok.Kind != TokQuotedIdent:
		return p.parsePrimary()
	case p.matchKW("EXISTS"):
		if err := p.expect("("); err != nil {
			return nil, err
		}
		query, err := p.parseInnerQuery()
		return PartsExpr{Form: "exists", Parts: []Expr{SubqueryExpr{Query: query, Set: true}}}, err
	case p.matchKW("CASE"):
		return p.parseCase()
	case p.peekKW("CAST"):
		return p.parseCast()
	case isClauseKeyword(tok.Upper):
		return nil, fmt.Errorf("unexpected %q in an expression", tok.Raw)
	}
	if p.pos+1 < len(p.tokens) && p.tokens[p.pos+1].Raw == "(" {
		p.pos += 2
		return p.parseFullCall(tok.Value)
	}
	e, err := p.parsePrimary()
	c, ok := e.(ColumnRef)
	if err != nil || !ok {
		return e, err
	}
	if p.matchPunct(".") {
		c.Table = c.Column
		if c.Column, err = p.name(); err != nil {
			return nil, err
		}
	}
	return ColumnRef{Table: strings.ToLower(c.Table), Column: strings.ToLower(c.Column)}, nil
}

func (p *parser) parseCase() (Expr, error) {
	out := PartsExpr{Form: "case"}
	for {
		if p.matchKW("END") {
			return out, nil
		}
		if p.peekKW("WHEN", "THEN", "ELSE") {
			out.Form += " " + p.next().Upper
		}
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		out.Parts = append(out.Parts, e)
		if !p.peekKW("WHEN", "THEN", "ELSE", "END") {
			return nil, fmt.Errorf("unexpected %q in CASE", p.peek().Raw)
		}
	}
}

func (p *parser) parseCast() (Expr, error) {
	p.pos++
	if err := p.expect("("); err != nil {
		return nil, err
	}
	e, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if err = p.expect("AS"); err != nil {
		return nil, err
	}
	out := PartsExpr{Form: "cast", Parts: []Expr{e}}
	for p.peek().Kind == TokIdent || p.peek().Kind == TokQuotedIdent {
		out.Form += " " + strings.ToLower(p.next().Value)
	}
	return out, p.expect(")")
}

func (p *parser) parseFullCall(name string) (Expr, error) {
	fn := FuncCallExpr{Name: strings.ToLower(name)}
	var err error
	switch {
	case p.matchPunct(")"):
	case p.peek().Raw == "*":
		p.pos++
		fn.Star = true
		err = p.expect(")")
	default:
		fn.Distinct = p.matchKW("DISTINCT")
		if fn.Args, err = p.parseExprList(); err != nil {
			return nil, err
		}
		if p.matchKW("ORDER") {
			if err = p.expect("BY"); err != nil {
				return nil, err
			}
			if fn.OrderBy, err = p.parseOrderList(); err != nil {
				return nil, err
			}
		}
		err = p.expect(")")
	}
	if err != nil {
		return nil, err
	}
	if p.peekKW("FILTER") && p.pos+1 < len(p.tokens) && p.tokens[p.pos+1].Raw == "(" {
		p.pos += 2
		if err = p.expect("WHERE"); err != nil {
			return nil, err
		}
		if fn.Filter, err = p.parseExpr(); err != nil {
			return nil, err
		}
		if err = p.expect(")"); err != nil {
			return nil, err
		}
	}
	if p.matchKW("OVER") {
		fn.Over, err = p.parseWindow()
	}
	return fn, err
}

// groupTerm places one term of a GROUP BY: a column, the result column at a
// position, or an expression.
func (b *SelectBranch) groupTerm(e Expr) {
	if c, ok := e.(ColumnRef); ok {
		b.GroupBy = append(b.GroupBy, c)
		return
	}
	if n, ok := e.(LiteralExpr); ok && n.Value.Type == ParamInteger {
		at := n.Value.Int64
		if at < 1 || at > int64(len(b.Columns)) || slices.ContainsFunc(b.Columns[:at], func(item SelectItem) bool { return item.Star }) {
			// It is not known here which column has this position.
			b.GroupExprs = append(b.GroupExprs, PartsExpr{Form: "position"})
			return
		}
		e = b.Columns[at-1].Expr
		if c, ok := e.(ColumnRef); ok {
			b.GroupBy = append(b.GroupBy, c)
			return
		}
	}
	b.GroupExprs = append(b.GroupExprs, e)
}
