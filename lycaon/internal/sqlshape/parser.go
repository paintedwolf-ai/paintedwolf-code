package sqlshape

import (
	"fmt"
	"strconv"
	"strings"
)

// QueryAST represents a parsed SELECT or compound SELECT statement.
type QueryAST struct {
	With      []NamedQuery
	Branches  []*SelectBranch
	Operators []string // "UNION ALL", "UNION", "INTERSECT", "EXCEPT"
	RowOrder
}

// RowOrder is the ORDER BY and LIMIT that end a statement or a subquery.
type RowOrder struct {
	OrderBy []OrderItem
	Limit   Expr
	Offset  Expr
}

// SelectBranch is one SELECT core in a query.
type SelectBranch struct {
	Distinct    bool
	SelectStart int // byte offset of SELECT keyword
	SelectEnd   int // byte offset right after SELECT [DISTINCT]
	Columns     []SelectItem
	From        *TableRef
	Joins       []JoinClause
	Where       Expr
	GroupBy     []ColumnRef
	GroupExprs  []Expr // the other terms of GROUP BY
	Windows     map[string]*Window
	values      bool // VALUES in place of SELECT
	Having      Expr
	RowOrder
}

// SelectItem is one projected expression in SELECT.
type SelectItem struct {
	Star      bool
	TableStar string // "t" for t.*
	Expr      Expr
	Alias     string
}

// TableRef is one table in FROM or JOIN.
type TableRef struct {
	Schema string
	Name   string
	Alias  string
	Query  *QueryAST // a query in place of a table
}

// EffectiveName returns the alias if set, otherwise the table name.
func (t TableRef) EffectiveName() string {
	if t.Alias != "" {
		return strings.ToLower(t.Alias)
	}
	return strings.ToLower(t.Name)
}

// JoinClause is one INNER or LEFT [OUTER] JOIN.
type JoinClause struct {
	Kind  string // "INNER" or "LEFT"
	Table TableRef
	On    Expr
}

// OrderItem is one term in ORDER BY.
type OrderItem struct {
	Expr Expr
	Desc bool
}

// Expr is a parsed SQL expression node.
type Expr interface {
	exprNode()
}

type ColumnRef struct {
	Table  string
	Column string
}

func (ColumnRef) exprNode() {}

type LiteralExpr struct {
	Value ParamValue
}

func (LiteralExpr) exprNode() {}

type ParamExpr struct {
	Index int // 0-based index into AnalyzeRequest.Params
}

func (ParamExpr) exprNode() {}

type ClockKeywordExpr struct {
	Keyword string // CURRENT_DATE, CURRENT_TIME, CURRENT_TIMESTAMP
}

func (ClockKeywordExpr) exprNode() {}

type UnaryExpr struct {
	Op   string // NOT, -, +
	Expr Expr
}

func (UnaryExpr) exprNode() {}

type BinaryExpr struct {
	Op    string // AND, OR, =, <>, !=, <, <=, >, >=, LIKE, +, -, *, /, ||
	Left  Expr
	Right Expr
}

func (BinaryExpr) exprNode() {}

type IsNullExpr struct {
	Expr Expr
	Not  bool
}

func (IsNullExpr) exprNode() {}

type InListExpr struct {
	Expr Expr
	Not  bool
	List []Expr
}

func (InListExpr) exprNode() {}

type BetweenExpr struct {
	Expr Expr
	Not  bool
	Low  Expr
	High Expr
}

func (BetweenExpr) exprNode() {}

type ExistsExpr struct {
	Not   bool
	Query *SelectBranch
}

func (ExistsExpr) exprNode() {}

type FuncCallExpr struct {
	Name     string
	Star     bool
	Distinct bool
	Args     []Expr
	OrderBy  []OrderItem
	Filter   Expr
	Over     *Window
}

func (FuncCallExpr) exprNode() {}

// parser parses the strict allowlisted SQL grammar.
type parser struct {
	tokens []Token
	pos    int
	full   bool // reads more than the strict grammar
}

// ParseStrict parses tokens under the strict allowlisted grammar.
// Returns an error if the statement uses constructs outside the strict grammar
// (CTEs, window functions, scalar subqueries, RIGHT/FULL/CROSS JOIN, CASE, etc.).
func ParseStrict(tokens []Token) (*QueryAST, error) {
	return parseStatement(&parser{tokens: tokens})
}

func parseStatement(p *parser) (*QueryAST, error) {
	q, err := p.parseQuery()
	if err != nil {
		return nil, err
	}
	for p.peek().Kind == TokPunct && p.peek().Raw == ";" {
		p.pos++
	}
	if p.peek().Kind != TokEOF {
		return nil, fmt.Errorf("unexpected trailing token %q", p.peek().Raw)
	}
	return q, nil
}

func (p *parser) peek() Token {
	if p.pos >= len(p.tokens) {
		return Token{Kind: TokEOF}
	}
	return p.tokens[p.pos]
}

func (p *parser) next() Token {
	tok := p.peek()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return tok
}

func (p *parser) matchKW(kw string) bool {
	tok := p.peek()
	if tok.Kind == TokIdent && tok.Upper == kw {
		p.pos++
		return true
	}
	return false
}

func (p *parser) matchPunct(s string) bool {
	tok := p.peek()
	if tok.Kind == TokPunct && tok.Raw == s {
		p.pos++
		return true
	}
	return false
}

func (p *parser) parseQuery() (*QueryAST, error) {
	var with []NamedQuery
	if p.full {
		var err error
		if with, err = p.parseWith(); err != nil {
			return nil, err
		}
	}
	first, err := p.parseSelectBranch()
	if err != nil {
		return nil, err
	}
	ast := &QueryAST{With: with, Branches: []*SelectBranch{first}}
	for p.peek().Kind == TokIdent {
		op := p.peek().Upper
		if op != "UNION" && op != "INTERSECT" && op != "EXCEPT" {
			break
		}
		p.pos++
		if op == "UNION" && p.matchKW("ALL") {
			op = "UNION ALL"
		}
		branch, err := p.parseSelectBranch()
		if err != nil {
			return nil, err
		}
		ast.Operators = append(ast.Operators, op)
		ast.Branches = append(ast.Branches, branch)
	}
	// SQLite applies a final ORDER BY and LIMIT to the whole compound.
	order, err := p.parseRowOrder()
	if err != nil {
		return nil, err
	}
	ast.RowOrder = order
	if len(ast.Branches) == 1 {
		first.RowOrder = order
	}
	return ast, nil
}

func (p *parser) parseSelectBranch() (*SelectBranch, error) {
	if p.full && p.matchKW("VALUES") {
		return p.parseValues()
	}
	selTok := p.peek()
	if !p.matchKW("SELECT") {
		return nil, fmt.Errorf("expected SELECT, got %q", selTok.Raw)
	}
	b := &SelectBranch{SelectStart: selTok.Pos, SelectEnd: selTok.End}
	if p.matchKW("DISTINCT") {
		b.Distinct = true
		b.SelectEnd = p.tokens[p.pos-1].End
	} else if p.matchKW("ALL") {
		b.SelectEnd = p.tokens[p.pos-1].End
	}
	// Projection list
	for {
		item, err := p.parseSelectItem()
		if err != nil {
			return nil, err
		}
		b.Columns = append(b.Columns, item)
		if !p.matchPunct(",") {
			break
		}
	}
	// FROM
	if p.matchKW("FROM") {
		if err := p.parseSources(b); err != nil {
			return nil, err
		}
	}
	// WHERE
	if p.matchKW("WHERE") {
		w, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		b.Where = w
	}
	// GROUP BY
	if p.matchKW("GROUP") {
		if !p.matchKW("BY") {
			return nil, fmt.Errorf("expected BY after GROUP")
		}
		for {
			if p.full {
				e, err := p.parseExpr()
				if err != nil {
					return nil, err
				}
				b.groupTerm(e)
				if !p.matchPunct(",") {
					break
				}
				continue
			}
			e, err := p.parsePrimary()
			if err != nil {
				return nil, err
			}
			col, ok := e.(ColumnRef)
			if !ok {
				return nil, fmt.Errorf("GROUP BY in strict grammar requires column references")
			}
			b.GroupBy = append(b.GroupBy, col)
			if !p.matchPunct(",") {
				break
			}
		}
	}
	// HAVING
	if p.matchKW("HAVING") {
		h, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		b.Having = h
	}
	if p.full {
		return b, p.parseWindowClause(b)
	}
	return b, nil
}

// parseSources reads what stands after FROM.
func (p *parser) parseSources(b *SelectBranch) error {
	tbl, err := p.parseTableRef()
	if err != nil {
		return err
	}
	b.From = &tbl
	for {
		join, ok, err := p.parseJoin(b)
		if err != nil || !ok {
			return err
		}
		b.Joins = append(b.Joins, join)
	}
}

func (p *parser) parseRowOrder() (order RowOrder, err error) {
	if p.matchKW("ORDER") {
		if !p.matchKW("BY") {
			return order, fmt.Errorf("expected BY after ORDER")
		}
		if order.OrderBy, err = p.parseOrderList(); err != nil {
			return order, err
		}
	}
	if !p.matchKW("LIMIT") {
		return order, nil
	}
	if order.Limit, err = p.parseExpr(); err != nil {
		return order, err
	}
	if p.matchPunct(",") {
		// The first of two numbers is how many rows to skip.
		order.Offset = order.Limit
		order.Limit, err = p.parseExpr()
	} else if p.matchKW("OFFSET") {
		order.Offset, err = p.parseExpr()
	}
	return order, err
}

func (p *parser) parseSelectItem() (SelectItem, error) {
	if p.peek().Kind == TokOp && p.peek().Raw == "*" {
		p.pos++
		return SelectItem{Star: true}, nil
	}
	// Check t.*
	if (p.peek().Kind == TokIdent || p.peek().Kind == TokQuotedIdent) &&
		p.pos+2 < len(p.tokens) && p.tokens[p.pos+1].Raw == "." && p.tokens[p.pos+2].Raw == "*" {
		tbl := p.next().Value
		p.pos += 2
		return SelectItem{Star: true, TableStar: tbl}, nil
	}
	expr, err := p.parseExpr()
	if err != nil {
		return SelectItem{}, err
	}
	alias := ""
	if p.matchKW("AS") {
		tok := p.next()
		if tok.Kind != TokIdent && tok.Kind != TokQuotedIdent && tok.Kind != TokString {
			return SelectItem{}, fmt.Errorf("expected alias after AS, got %q", tok.Raw)
		}
		alias = tok.Value
	} else if (p.peek().Kind == TokIdent || p.peek().Kind == TokQuotedIdent) && !isClauseKeyword(p.peek().Upper) {
		alias = p.next().Value
	}
	return SelectItem{Expr: expr, Alias: alias}, nil
}

func (p *parser) parseTableRef() (TableRef, error) {
	tok := p.next()
	var query *QueryAST
	if p.full && tok.Raw == "(" && !p.startsQuery(p.pos) {
		ref, err := p.parseTableRef()
		if err != nil {
			return TableRef{}, err
		}
		return ref, p.expect(")")
	}
	if p.full && tok.Raw == "(" {
		var err error
		if query, err = p.parseInnerQuery(); err != nil {
			return TableRef{}, err
		}
	} else if tok.Kind != TokIdent && tok.Kind != TokQuotedIdent {
		return TableRef{}, fmt.Errorf("expected table name, got %q", tok.Raw)
	}
	ref := TableRef{Name: tok.Value}
	if query != nil {
		// No table can have this name.
		ref = TableRef{Name: "(" + strconv.Itoa(tok.Pos), Query: query}
	}
	if query == nil && p.matchPunct(".") {
		t2 := p.next()
		if t2.Kind != TokIdent && t2.Kind != TokQuotedIdent {
			return TableRef{}, fmt.Errorf("expected table name after schema, got %q", t2.Raw)
		}
		ref.Schema = ref.Name
		ref.Name = t2.Value
	}
	if p.matchKW("AS") {
		a := p.next()
		if a.Kind != TokIdent && a.Kind != TokQuotedIdent {
			return TableRef{}, fmt.Errorf("expected table alias, got %q", a.Raw)
		}
		ref.Alias = a.Value
	} else if (p.peek().Kind == TokIdent || p.peek().Kind == TokQuotedIdent) && !isClauseKeyword(p.peek().Upper) {
		ref.Alias = p.next().Value
	}
	return ref, nil
}

func (p *parser) parseJoin(b *SelectBranch) (JoinClause, bool, error) {
	if p.full {
		return p.parseFullJoin(b)
	}
	kind := ""
	switch {
	case p.matchKW("JOIN"):
		kind = "INNER"
	case p.matchKW("INNER"):
		if !p.matchKW("JOIN") {
			return JoinClause{}, false, fmt.Errorf("expected JOIN after INNER")
		}
		kind = "INNER"
	case p.matchKW("LEFT"):
		p.matchKW("OUTER")
		if !p.matchKW("JOIN") {
			return JoinClause{}, false, fmt.Errorf("expected JOIN after LEFT")
		}
		kind = "LEFT"
	default:
		return JoinClause{}, false, nil
	}
	tbl, err := p.parseTableRef()
	if err != nil {
		return JoinClause{}, false, err
	}
	if !p.matchKW("ON") {
		return JoinClause{}, false, fmt.Errorf("JOIN in strict grammar requires ON clause")
	}
	onExpr, err := p.parseExpr()
	if err != nil {
		return JoinClause{}, false, err
	}
	if !isColumnEqualityConjunction(onExpr) {
		return JoinClause{}, false, fmt.Errorf("JOIN ON in strict grammar must be a conjunction of column equalities")
	}
	return JoinClause{Kind: kind, Table: tbl, On: onExpr}, true, nil
}

func isColumnEqualityConjunction(e Expr) bool {
	switch n := e.(type) {
	case BinaryExpr:
		if n.Op == "AND" {
			return isColumnEqualityConjunction(n.Left) && isColumnEqualityConjunction(n.Right)
		}
		if n.Op == "=" {
			_, lCol := n.Left.(ColumnRef)
			_, rCol := n.Right.(ColumnRef)
			return lCol && rCol
		}
		return false
	default:
		return false
	}
}

func (p *parser) parseOrderList() ([]OrderItem, error) {
	var items []OrderItem
	for {
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		desc := false
		if p.matchKW("DESC") {
			desc = true
		} else {
			p.matchKW("ASC")
		}
		if p.full && p.matchKW("NULLS") {
			p.pos++
		}
		items = append(items, OrderItem{Expr: e, Desc: desc})
		if !p.matchPunct(",") {
			break
		}
	}
	return items, nil
}

func (p *parser) parseExpr() (Expr, error) {
	if p.full {
		return p.parseFullExpr()
	}
	return p.parseOr()
}

func (p *parser) parseOr() (Expr, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.matchKW("OR") {
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = BinaryExpr{Op: "OR", Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseAnd() (Expr, error) {
	left, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for p.matchKW("AND") {
		right, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		left = BinaryExpr{Op: "AND", Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseNot() (Expr, error) {
	if p.matchKW("NOT") {
		if p.matchKW("EXISTS") {
			return p.parseExists(true)
		}
		inner, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		return UnaryExpr{Op: "NOT", Expr: inner}, nil
	}
	if p.matchKW("EXISTS") {
		return p.parseExists(false)
	}
	return p.parseComparison()
}

func (p *parser) parseExists(not bool) (Expr, error) {
	if !p.matchPunct("(") {
		return nil, fmt.Errorf("expected '(' after EXISTS")
	}
	sub, err := p.parseSelectBranch()
	if err != nil {
		return nil, err
	}
	order, err := p.parseRowOrder()
	if err != nil {
		return nil, err
	}
	sub.RowOrder = order
	if !p.matchPunct(")") {
		return nil, fmt.Errorf("expected ')' after EXISTS subquery")
	}
	return ExistsExpr{Not: not, Query: sub}, nil
}

func (p *parser) parseComparison() (Expr, error) {
	left, err := p.parseAdditive()
	if err != nil {
		return nil, err
	}
	// IS [NOT] NULL
	if p.matchKW("IS") {
		not := p.matchKW("NOT")
		if !p.matchKW("NULL") {
			return nil, fmt.Errorf("expected NULL after IS")
		}
		return IsNullExpr{Expr: left, Not: not}, nil
	}
	// [NOT] IN / BETWEEN / LIKE
	not := false
	if p.peek().Kind == TokIdent && p.peek().Upper == "NOT" {
		if p.pos+1 < len(p.tokens) {
			nextKW := p.tokens[p.pos+1].Upper
			if nextKW == "IN" || nextKW == "BETWEEN" || nextKW == "LIKE" {
				p.pos++
				not = true
			}
		}
	}
	if p.matchKW("IN") {
		if !p.matchPunct("(") {
			return nil, fmt.Errorf("expected '(' after IN")
		}
		var list []Expr
		for {
			item, err := p.parseAdditive()
			if err != nil {
				return nil, err
			}
			list = append(list, item)
			if !p.matchPunct(",") {
				break
			}
		}
		if !p.matchPunct(")") {
			return nil, fmt.Errorf("expected ')' after IN list")
		}
		return InListExpr{Expr: left, Not: not, List: list}, nil
	}
	if p.matchKW("BETWEEN") {
		low, err := p.parseAdditive()
		if err != nil {
			return nil, err
		}
		if !p.matchKW("AND") {
			return nil, fmt.Errorf("expected AND in BETWEEN")
		}
		high, err := p.parseAdditive()
		if err != nil {
			return nil, err
		}
		return BetweenExpr{Expr: left, Not: not, Low: low, High: high}, nil
	}
	if p.matchKW("LIKE") {
		pat, err := p.parseAdditive()
		if err != nil {
			return nil, err
		}
		e := Expr(BinaryExpr{Op: "LIKE", Left: left, Right: pat})
		if not {
			e = UnaryExpr{Op: "NOT", Expr: e}
		}
		return e, nil
	}
	// Binary comparison operators
	tok := p.peek()
	if tok.Kind == TokOp {
		switch tok.Raw {
		case "=", "==", "<>", "!=", "<", "<=", ">", ">=":
			p.pos++
			right, err := p.parseAdditive()
			if err != nil {
				return nil, err
			}
			op := tok.Raw
			if op == "==" {
				op = "="
			}
			if op == "!=" {
				op = "<>"
			}
			return BinaryExpr{Op: op, Left: left, Right: right}, nil
		}
	}
	return left, nil
}

func (p *parser) parseAdditive() (Expr, error) {
	left, err := p.parseMultiplicative()
	if err != nil {
		return nil, err
	}
	for p.peek().Kind == TokOp && (p.peek().Raw == "+" || p.peek().Raw == "-" || p.peek().Raw == "||") {
		op := p.next().Raw
		right, err := p.parseMultiplicative()
		if err != nil {
			return nil, err
		}
		left = BinaryExpr{Op: op, Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseMultiplicative() (Expr, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for p.peek().Kind == TokOp && (p.peek().Raw == "*" || p.peek().Raw == "/" || p.peek().Raw == "%") {
		op := p.next().Raw
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		left = BinaryExpr{Op: op, Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseUnary() (Expr, error) {
	if p.peek().Kind == TokOp && (p.peek().Raw == "-" || p.peek().Raw == "+") {
		op := p.next().Raw
		inner, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		if lit, ok := inner.(LiteralExpr); ok {
			if op == "-" {
				if lit.Value.Type == ParamInteger {
					return LiteralExpr{Value: IntParam(-lit.Value.Int64)}, nil
				}
				if lit.Value.Type == ParamReal {
					return LiteralExpr{Value: RealParam(-lit.Value.Float64)}, nil
				}
			}
			if op == "+" {
				return lit, nil
			}
		}
		return UnaryExpr{Op: op, Expr: inner}, nil
	}
	return p.parsePrimary()
}

func (p *parser) parsePrimary() (Expr, error) {
	tok := p.peek()
	switch tok.Kind {
	case TokPunct:
		if tok.Raw == "(" {
			p.pos++
			inner, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			if !p.matchPunct(")") {
				return nil, fmt.Errorf("expected ')'")
			}
			return inner, nil
		}
	case TokInt:
		p.pos++
		v, err := parseSQLNumberLiteral(tok.Raw)
		if err != nil {
			return nil, err
		}
		return LiteralExpr{Value: v}, nil
	case TokReal:
		p.pos++
		v, err := parseSQLNumberLiteral(tok.Raw)
		if err != nil {
			return nil, err
		}
		return LiteralExpr{Value: v}, nil
	case TokString:
		p.pos++
		return LiteralExpr{Value: TextParam(tok.Value)}, nil
	case TokBlob:
		p.pos++
		v, err := ParseSQLLiteral(tok.Raw)
		if err != nil {
			return nil, err
		}
		return LiteralExpr{Value: v}, nil
	case TokParam:
		p.pos++
		return ParamExpr{Index: tok.Param - 1}, nil
	case TokIdent, TokQuotedIdent:
		if tok.Kind == TokIdent {
			switch tok.Upper {
			case "NULL":
				p.pos++
				return LiteralExpr{Value: NullParam()}, nil
			case "TRUE":
				p.pos++
				return LiteralExpr{Value: IntParam(1)}, nil
			case "FALSE":
				p.pos++
				return LiteralExpr{Value: IntParam(0)}, nil
			case "CURRENT_DATE", "CURRENT_TIME", "CURRENT_TIMESTAMP":
				p.pos++
				return ClockKeywordExpr{Keyword: tok.Upper}, nil
			}
		}
		p.pos++
		// Function call: ident(...)
		if tok.Kind == TokIdent && p.matchPunct("(") {
			return p.parseFuncCall(tok.Value)
		}
		// Qualified column: table.column
		if p.matchPunct(".") {
			col := p.next()
			if col.Kind != TokIdent && col.Kind != TokQuotedIdent {
				return nil, fmt.Errorf("expected column name after '.', got %q", col.Raw)
			}
			return ColumnRef{Table: tok.Value, Column: col.Value}, nil
		}
		return ColumnRef{Column: tok.Value}, nil
	}
	return nil, fmt.Errorf("unexpected token %q in expression", tok.Raw)
}

func (p *parser) parseFuncCall(name string) (Expr, error) {
	fn := FuncCallExpr{Name: strings.ToLower(name)}
	if p.matchPunct(")") {
		return fn, nil
	}
	if p.peek().Kind == TokOp && p.peek().Raw == "*" {
		p.pos++
		fn.Star = true
		if !p.matchPunct(")") {
			return nil, fmt.Errorf("expected ')' after %s(*)", name)
		}
		return fn, nil
	}
	if p.matchKW("DISTINCT") {
		fn.Distinct = true
	}
	for {
		arg, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		fn.Args = append(fn.Args, arg)
		if !p.matchPunct(",") {
			break
		}
	}
	// Optional in-aggregate ORDER BY
	if p.matchKW("ORDER") {
		if !p.matchKW("BY") {
			return nil, fmt.Errorf("expected BY after ORDER in %s()", name)
		}
		items, err := p.parseOrderList()
		if err != nil {
			return nil, err
		}
		fn.OrderBy = items
	}
	if !p.matchPunct(")") {
		return nil, fmt.Errorf("expected ')' after %s arguments", name)
	}
	// Reject window OVER (...) in strict grammar
	if p.peek().Kind == TokIdent && p.peek().Upper == "OVER" {
		return nil, fmt.Errorf("window functions are outside strict grammar")
	}
	return fn, nil
}

func isClauseKeyword(upper string) bool {
	switch upper {
	case "FROM", "WHERE", "GROUP", "HAVING", "ORDER", "LIMIT", "OFFSET",
		"UNION", "INTERSECT", "EXCEPT", "JOIN", "INNER", "LEFT", "RIGHT",
		"FULL", "CROSS", "ON", "USING", "AND", "OR", "AS", "SET", "VALUES", "WINDOW", "NATURAL":
		return true
	default:
		return false
	}
}
