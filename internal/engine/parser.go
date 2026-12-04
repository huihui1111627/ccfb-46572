package engine

import (
	"fmt"
	"strconv"
	"strings"
)

// ---- tokenizer ----

type tokKind int

const (
	tEOF tokKind = iota
	tIdent
	tNumber
	tString
	tPunct
)

type token struct {
	kind tokKind
	text string
	num  float64
	pos  int
}

func tokenize(sql string) ([]token, error) {
	var toks []token
	i := 0
	n := len(sql)
	for i < n {
		c := sql[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '\'':
			j := i + 1
			var b strings.Builder
			for j < n && sql[j] != '\'' {
				if sql[j] == '\\' && j+1 < n {
					j++
				}
				b.WriteByte(sql[j])
				j++
			}
			if j >= n {
				return nil, fmt.Errorf("unterminated string at %d", i)
			}
			toks = append(toks, token{kind: tString, text: b.String(), pos: i})
			i = j + 1
		case c == '"' || c == '`':
			quote := c
			j := i + 1
			for j < n && sql[j] != quote {
				j++
			}
			if j >= n {
				return nil, fmt.Errorf("unterminated identifier at %d", i)
			}
			toks = append(toks, token{kind: tIdent, text: sql[i+1 : j], pos: i})
			i = j + 1
		case isDigit(c) || (c == '.' && i+1 < n && isDigit(sql[i+1])):
			j := i
			dot := false
			for j < n && (isDigit(sql[j]) || sql[j] == '.') {
				if sql[j] == '.' {
					if dot {
						return nil, fmt.Errorf("bad number at %d", i)
					}
					dot = true
				}
				j++
			}
			num, err := strconv.ParseFloat(sql[i:j], 64)
			if err != nil {
				return nil, err
			}
			toks = append(toks, token{kind: tNumber, text: sql[i:j], num: num, pos: i})
			i = j
		case isIdentStart(c):
			j := i + 1
			for j < n && isIdentPart(sql[j]) {
				j++
			}
			toks = append(toks, token{kind: tIdent, text: sql[i:j], pos: i})
			i = j
		default:
			// multi-char operators
			two := ""
			if i+1 < n {
				two = sql[i : i+2]
			}
			switch two {
			case "<=", ">=", "<>", "!=":
				toks = append(toks, token{kind: tPunct, text: two, pos: i})
				i += 2
			default:
				toks = append(toks, token{kind: tPunct, text: string(c), pos: i})
				i++
			}
		}
	}
	toks = append(toks, token{kind: tEOF, pos: n})
	return toks, nil
}

func isDigit(c byte) bool      { return c >= '0' && c <= '9' }
func isIdentStart(c byte) bool { return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
func isIdentPart(c byte) bool  { return isIdentStart(c) || isDigit(c) }

// ---- parser ----

type parser struct {
	toks []token
	pos  int
	q    *Query
	// alias -> table name (FROM ... AS x)
	aliases map[string]string
	// tables in scope
	tables map[string]bool
	// base expression dedup: expr text -> base index
	baseByText map[string]int
	// string literals mapped to dictionary ids per dimension
	dicts map[string]map[string]int
}

// ParseSQL parses the supported SQL subset. dicts maps column name to
// label->id for string literal resolution (cat names, supplier names, ...).
func ParseSQL(sql string, dicts map[string]map[string]int) (*Query, error) {
	toks, err := tokenize(sql)
	if err != nil {
		return nil, err
	}
	p := &parser{
		toks:       toks,
		aliases:    map[string]string{},
		tables:     map[string]bool{},
		baseByText: map[string]int{},
		dicts:      dicts,
		q:          &Query{Confidence: 0.95, Table: TblSales},
	}
	if err := p.parseQuery(); err != nil {
		return nil, err
	}
	if p.peek().kind != tEOF {
		return nil, fmt.Errorf("unexpected trailing input at %d: %q", p.peek().pos, p.peek().text)
	}
	if len(p.q.Measures) == 0 {
		return nil, fmt.Errorf("query has no measures")
	}
	return p.q, nil
}

func (p *parser) peek() token       { return p.toks[p.pos] }
func (p *parser) next() token       { t := p.toks[p.pos]; p.pos++; return t }
func (p *parser) atPunct(s string) bool {
	t := p.peek()
	return t.kind == tPunct && t.text == s
}
func (p *parser) eatPunct(s string) bool {
	if p.atPunct(s) {
		p.next()
		return true
	}
	return false
}
func (p *parser) atWord(w string) bool {
	t := p.peek()
	return t.kind == tIdent && strings.EqualFold(t.text, w)
}
func (p *parser) eatWord(w string) bool {
	if p.atWord(w) {
		p.next()
		return true
	}
	return false
}
func (p *parser) expectPunct(s string) error {
	if !p.eatPunct(s) {
		return fmt.Errorf("expected %q at %d, got %q", s, p.peek().pos, p.peek().text)
	}
	return nil
}

func (p *parser) parseQuery() error {
	if !p.eatWord("SELECT") {
		return fmt.Errorf("query must start with SELECT")
	}
	selectStart := p.pos
	// First pass: skip the select list to bind FROM (tables + aliases).
	if err := p.skipSelectList(); err != nil {
		return err
	}
	if err := p.parseFrom(); err != nil {
		return err
	}
	// Second pass: re-parse the select list now that column scope is known.
	// Reset anything the (skipping) first pass could not have populated anyway,
	// plus the dedup maps, so repeated parses cannot double-register.
	p.pos = selectStart
	p.q.GroupBy = nil
	p.q.Measures = nil
	p.q.Bases = nil
	p.baseByText = map[string]int{}
	if err := p.parseSelectList(); err != nil {
		return err
	}
	// The FROM clause was bound in the first pass; skip over its tokens.
	if err := p.skipFromClause(); err != nil {
		return err
	}
	if p.atWord("WHERE") {
		p.next()
		f, err := p.parseExpr()
		if err != nil {
			return err
		}
		p.q.Filter = f
	}
	if p.atWord("GROUP") {
		p.next()
		if !p.eatWord("BY") {
			return fmt.Errorf("expected BY after GROUP")
		}
		seenGB := map[int]bool{}
		for _, id := range p.q.GroupBy {
			seenGB[id] = true
		}
		for {
			col, err := p.parseColRef()
			if err != nil {
				return err
			}
			if !seenGB[col] {
				p.q.GroupBy = append(p.q.GroupBy, col)
				seenGB[col] = true
			}
			if !p.eatPunct(",") {
				break
			}
		}
	}
	return nil
}

// skipFromClause advances over the already-bound FROM/JOIN clause, stopping at
// WHERE, GROUP BY or end of input.
func (p *parser) skipFromClause() error {
	if !p.eatWord("FROM") {
		return fmt.Errorf("expected FROM")
	}
	depth := 0
	for {
		t := p.peek()
		if t.kind == tEOF {
			return nil
		}
		if depth == 0 && t.kind == tIdent &&
			(strings.EqualFold(t.text, "WHERE") || strings.EqualFold(t.text, "GROUP")) {
			return nil
		}
		if t.kind == tPunct && t.text == "(" {
			depth++
		}
		if t.kind == tPunct && t.text == ")" {
			depth--
		}
		p.next()
	}
}

// skipSelectList advances over the SELECT list without resolving anything,
// tracking parenthesis depth so commas inside function calls are ignored.
func (p *parser) skipSelectList() error {
	depth := 0
	for {
		t := p.peek()
		if t.kind == tEOF {
			return fmt.Errorf("query ends before FROM")
		}
		if t.kind == tPunct && t.text == "(" {
			depth++
		}
		if t.kind == tPunct && t.text == ")" {
			depth--
		}
		if depth == 0 && t.kind == tIdent && strings.EqualFold(t.text, "FROM") {
			// leave FROM unconsumed so parseFrom can eat it
			return nil
		}
		p.next()
	}
}

func (p *parser) parseSelectList() error {
	for {
		if err := p.parseSelectItem(); err != nil {
			return err
		}
		if !p.eatPunct(",") {
			break
		}
	}
	return nil
}

func (p *parser) parseSelectItem() error {
	t := p.peek()
	// measure function call?
	if t.kind == tIdent &&
		p.toks[p.pos+1].kind == tPunct && p.toks[p.pos+1].text == "(" {
		fn := strings.ToLower(t.text)
		switch fn {
		case "sum", "count", "avg", "ratio", "diff", "min", "max":
			return p.parseMeasure(fn)
		}
	}
	// plain column (grouping dimension)
	col, err := p.parseColRef()
	if err != nil {
		return err
	}
	p.q.GroupBy = append(p.q.GroupBy, col)
	p.eatWord("AS")
	if p.peek().kind == tIdent && !isClauseWord(p.peek().text) {
		p.next()
	}
	return nil
}

func (p *parser) parseMeasure(fn string) error {
	p.next() // function name
	p.next() // (
	m := &Measure{}
	emit := func() error {
		if p.eatWord("AS") {
			if p.peek().kind != tIdent {
				return fmt.Errorf("expected alias name after AS at %d", p.peek().pos)
			}
			m.Name = p.next().text
		} else if p.peek().kind == tIdent && !isClauseWord(p.peek().text) {
			// implicit alias without AS
			m.Name = p.next().text
		}
		p.q.Measures = append(p.q.Measures, m)
		return nil
	}
	switch fn {
	case "min", "max":
		// requirement 5: refuse rather than return a falsely precise number
		if err := p.skipCallArgs(); err != nil {
			return err
		}
		return unsupported("%s() cannot be estimated reliably from a sample: the %s of the un-sampled rows could exceed anything seen. Run an exact query instead", fn, fn)
	case "count":
		star := p.eatPunct("*")
		var e *Expr
		if !star {
			var err error
			e, err = p.parseExpr()
			if err != nil {
				return err
			}
		}
		if err := p.expectPunct(")"); err != nil {
			return err
		}
		if star || (e != nil && e.Kind == EKConst && e.Val == 1) {
			m.Kind, m.B1 = MKCount, p.baseForConstOne()
		} else {
			// COUNT(expr) -> SUM(CASE WHEN expr THEN 1 ELSE 0)
			m.Kind = MKSum
			m.B1 = p.baseFor(&Expr{Kind: EKCase, Whens: [][2]*Expr{{e, {Kind: EKConst, Val: 1}}}})
		}
		if m.Name == "" {
			m.Name = "count"
		}
		return emit()
	case "sum":
		e, err := p.parseAggArg()
		if err != nil {
			return err
		}
		if err := p.expectPunct(")"); err != nil {
			return err
		}
		m.Kind, m.B1 = MKSum, p.baseFor(e)
		if m.Name == "" {
			m.Name = "sum"
		}
		return emit()
	case "avg":
		e, err := p.parseAggArg()
		if err != nil {
			return err
		}
		if err := p.expectPunct(")"); err != nil {
			return err
		}
		m.Kind = MKAvg
		m.B1 = p.baseFor(e)
		m.B2 = p.baseForConstOne()
		if m.Name == "" {
			m.Name = "avg"
		}
		return emit()
	case "ratio":
		a, err := p.parseAggArg()
		if err != nil {
			return err
		}
		if err := p.expectPunct(","); err != nil {
			return err
		}
		b, err := p.parseAggArg()
		if err != nil {
			return err
		}
		if err := p.expectPunct(")"); err != nil {
			return err
		}
		m.Kind = MKRatio
		m.B1, m.B2 = p.baseFor(a), p.baseFor(b)
		if m.Name == "" {
			m.Name = "ratio"
		}
		return emit()
	case "diff":
		a, err := p.parseAggArg()
		if err != nil {
			return err
		}
		if err := p.expectPunct(","); err != nil {
			return err
		}
		b, err := p.parseAggArg()
		if err != nil {
			return err
		}
		if err := p.expectPunct(")"); err != nil {
			return err
		}
		m.Kind = MKDiff
		m.B1, m.B2 = p.baseFor(a), p.baseFor(b)
		if m.Name == "" {
			m.Name = "diff"
		}
		return emit()
	default:
		return unsupported("function %q", fn)
	}
}

// parseAggArg parses one aggregate argument. It accepts either a normal scalar
// expression (SUM(amount)) or a nested aggregate whose per-row expression is
// unwrapped (RATIO(SUM(CASE...), SUM(...))). COUNT(*) inside an argument is
// treated as the constant-1 base.
func (p *parser) parseAggArg() (*Expr, error) {
	t := p.peek()
	if t.kind == tIdent && p.toks[p.pos+1].kind == tPunct && p.toks[p.pos+1].text == "(" {
		fn := strings.ToLower(t.text)
		switch fn {
		case "sum", "avg":
			p.next() // name
			p.next() // (
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			if err := p.expectPunct(")"); err != nil {
				return nil, err
			}
			return e, nil
		case "count":
			p.next()
			p.next()
			if p.eatPunct("*") {
				if err := p.expectPunct(")"); err != nil {
					return nil, err
				}
				return &Expr{Kind: EKConst, Val: 1}, nil
			}
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			if err := p.expectPunct(")"); err != nil {
				return nil, err
			}
			_ = e
			return &Expr{Kind: EKConst, Val: 1}, nil
		}
	}
	return p.parseExpr()
}

func (p *parser) skipCallArgs() error {
	depth := 1
	for depth > 0 {
		t := p.next()
		if t.kind == tEOF {
			return fmt.Errorf("unterminated call")
		}
		if t.kind == tPunct && t.text == "(" {
			depth++
		}
		if t.kind == tPunct && t.text == ")" {
			depth--
		}
	}
	return nil
}

// baseFor registers one base aggregator (deduplicated by structural text so
// RATIO(a,b) and a nearby SUM(a) share accumulators).
func (p *parser) baseFor(e *Expr) int {
	key := exprText(e)
	if idx, ok := p.baseByText[key]; ok {
		return idx
	}
	idx := len(p.q.Bases)
	p.q.Bases = append(p.q.Bases, &Base{Expr: e})
	p.baseByText[key] = idx
	return idx
}

func (p *parser) baseForConstOne() int {
	return p.baseFor(&Expr{Kind: EKConst, Val: 1})
}

// exprText is a canonical structural serialization used for dedup.
func exprText(e *Expr) string {
	if e == nil {
		return "<nil>"
	}
	switch e.Kind {
	case EKCol:
		return fmt.Sprintf("c%d", e.Col)
	case EKConst:
		return strconv.FormatFloat(e.Val, 'g', -1, 64)
	case EKCase:
		s := "CASE"
		for _, w := range e.Whens {
			s += "|WHEN " + exprText(w[0]) + " THEN " + exprText(w[1])
		}
		if e.Else != nil {
			s += "|ELSE " + exprText(e.Else)
		}
		return s + "|END"
	default:
		s := kindOp(e.Kind)
		for _, k := range e.Kids {
			s += " " + exprText(k)
		}
		return "(" + s + ")"
	}
}

func kindOp(k ExprKind) string {
	switch k {
	case EKAdd:
		return "+"
	case EKSub:
		return "-"
	case EKMul:
		return "*"
	case EKDiv:
		return "/"
	case EKNeg:
		return "NEG"
	case EKAnd:
		return "AND"
	case EKOr:
		return "OR"
	case EKNot:
		return "NOT"
	case EKEq:
		return "="
	case EKNe:
		return "<>"
	case EKLt:
		return "<"
	case EKLe:
		return "<="
	case EKGt:
		return ">"
	case EKGe:
		return ">="
	default:
		return "?"
	}
}

// parseSelectTop is retained as an alias for documentation of the grammar.
func (p *parser) parseFrom() error {
	if !p.eatWord("FROM") {
		return fmt.Errorf("expected FROM")
	}
	name, err := p.parseTableName()
	if err != nil {
		return err
	}
	p.q.Table = name
	p.tables[name] = true
	p.maybeAlias(name)
	for p.atWord("JOIN") || p.atWord("INNER") {
		if p.eatWord("INNER") {
			if !p.eatWord("JOIN") {
				return fmt.Errorf("expected JOIN after INNER")
			}
		} else {
			p.next() // JOIN
		}
		jname, err := p.parseTableName()
		if err != nil {
			return err
		}
		p.tables[jname] = true
		p.maybeAlias(jname)
		if !p.eatWord("ON") {
			return fmt.Errorf("expected ON in join")
		}
		// parse and validate the equi-join condition (must reference the pair
		// the engine supports); arbitrary ON expressions are rejected.
		left, op, right, err := p.parseJoinCond()
		if err != nil {
			return err
		}
		if op != "=" {
			return unsupported("only equi-joins are supported")
		}
		if err := p.registerJoin(name, jname, left, right); err != nil {
			return err
		}
	}
	return nil
}

func (p *parser) maybeAlias(real string) {
	if p.eatWord("AS") {
		t := p.next()
		if t.kind == tIdent {
			p.aliases[strings.ToLower(t.text)] = real
			return
		}
	}
	// implicit alias: FROM sales s
	if t := p.peek(); t.kind == tIdent && !isClauseWord(t.text) {
		p.aliases[strings.ToLower(t.text)] = real
		p.next()
	}
}

func isClauseWord(s string) bool {
	switch strings.ToUpper(s) {
	case "FROM", "WHERE", "GROUP", "JOIN", "INNER", "ON", "ORDER", "LIMIT", "HAVING", "AS", "AND", "OR":
		return true
	}
	return false
}

func (p *parser) parseTableName() (string, error) {
	t := p.next()
	if t.kind != tIdent {
		return "", fmt.Errorf("expected table name at %d", t.pos)
	}
	switch strings.ToLower(t.text) {
	case TblSales, TblProducts, TblInbound:
		return strings.ToLower(t.text), nil
	default:
		return "", fmt.Errorf("unknown table %q (known: sales, products, inbound)", t.text)
	}
}

func (p *parser) parseJoinCond() (left int, op string, right int, err error) {
	l, err := p.parseColRef()
	if err != nil {
		return 0, "", 0, err
	}
	ot := p.next()
	if ot.kind != tPunct || (ot.text != "=" && ot.text != "<" && ot.text != ">" && ot.text != "<=" && ot.text != ">=") {
		return 0, "", 0, fmt.Errorf("expected comparison in ON at %d", ot.pos)
	}
	r, err := p.parseColRef()
	if err != nil {
		return 0, "", 0, err
	}
	return l, ot.text, r, nil
}

func (p *parser) registerJoin(leftTbl, rightTbl string, lcol, rcol int) error {
	cat := func(id int) *Column { return catalog[id] }
	l, r := cat(lcol), cat(rcol)
	switch {
	case (l.Table == TblSales && r.Table == TblProducts) || (r.Table == TblSales && l.Table == TblProducts):
		if l.Name != "prod_id" || r.Name != "prod_id" {
			return fmt.Errorf("sales-products join must be on prod_id")
		}
		p.q.Join = JoinProducts
	case (l.Table == TblSales && r.Table == TblInbound) || (r.Table == TblSales && l.Table == TblInbound):
		if l.Name != "prod_id" || r.Name != "prod_id" {
			return fmt.Errorf("sales-inbound join must be on prod_id (see docs for ripple-join notes)")
		}
		p.q.Join = JoinInbound
	default:
		return unsupported("join between %s and %s is not supported", l.Table, r.Table)
	}
	return nil
}

// parseColRef resolves [table.]name to a global column id in scope.
func (p *parser) parseColRef() (int, error) {
	t := p.next()
	if t.kind != tIdent {
		return 0, fmt.Errorf("expected column at %d", t.pos)
	}
	name := strings.ToLower(t.text)
	table := ""
	if p.eatPunct(".") {
		// t is the table qualifier
		if real, ok := p.aliases[name]; ok {
			table = real
		} else {
			table = name
		}
		ct := p.next()
		if ct.kind != tIdent {
			return 0, fmt.Errorf("expected column name after . at %d", ct.pos)
		}
		name = strings.ToLower(ct.text)
	}
	var found *Column
	for _, c := range catalog {
		if c.Name != name {
			continue
		}
		if table != "" {
			// explicit table/alias qualifier
			real := table
			if a, ok := p.aliases[strings.ToLower(table)]; ok {
				real = a
			}
			if c.Table != real {
				continue
			}
		} else if len(p.tables) > 0 && !p.tables[c.Table] {
			// unqualified column outside the query's tables
			continue
		}
		if found != nil {
			return 0, fmt.Errorf("column %q is ambiguous; qualify it with the table", name)
		}
		found = c
	}
	if found == nil {
		return 0, fmt.Errorf("unknown or out-of-scope column %q", name)
	}
	return found.ID, nil
}

// ---- scalar expressions (precedence climbing) ----

func (p *parser) parseExpr() (*Expr, error)      { return p.parseOr() }
func (p *parser) parseOr() (*Expr, error) {
	l, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.eatWord("OR") {
		r, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		l = &Expr{Kind: EKOr, Kids: []*Expr{l, r}}
	}
	return l, nil
}
func (p *parser) parseAnd() (*Expr, error) {
	l, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for p.eatWord("AND") {
		r, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		l = &Expr{Kind: EKAnd, Kids: []*Expr{l, r}}
	}
	return l, nil
}
func (p *parser) parseNot() (*Expr, error) {
	if p.eatWord("NOT") {
		e, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		return &Expr{Kind: EKNot, Kids: []*Expr{e}}, nil
	}
	return p.parseCmp()
}

var cmpKinds = map[string]ExprKind{
	"=": EKEq, "!=": EKNe, "<>": EKNe, "<": EKLt, "<=": EKLe, ">": EKGt, ">=": EKGe,
}

func (p *parser) parseCmp() (*Expr, error) {
	l, err := p.parseAdd()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		if t.kind != tPunct {
			break
		}
		k, ok := cmpKinds[t.text]
		if !ok {
			break
		}
		p.next()
		r, err := p.parseAdd()
		if err != nil {
			return nil, err
		}
		l = &Expr{Kind: k, Kids: []*Expr{l, r}}
	}
	return l, nil
}

func (p *parser) parseAdd() (*Expr, error) {
	l, err := p.parseMul()
	if err != nil {
		return nil, err
	}
	for p.atPunct("+") || p.atPunct("-") {
		op := p.next().text
		r, err := p.parseMul()
		if err != nil {
			return nil, err
		}
		if op == "+" {
			l = &Expr{Kind: EKAdd, Kids: []*Expr{l, r}}
		} else {
			l = &Expr{Kind: EKSub, Kids: []*Expr{l, r}}
		}
	}
	return l, nil
}
func (p *parser) parseMul() (*Expr, error) {
	l, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for p.atPunct("*") || p.atPunct("/") {
		op := p.next().text
		r, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		if op == "*" {
			l = &Expr{Kind: EKMul, Kids: []*Expr{l, r}}
		} else {
			l = &Expr{Kind: EKDiv, Kids: []*Expr{l, r}}
		}
	}
	return l, nil
}
func (p *parser) parseUnary() (*Expr, error) {
	if p.eatPunct("-") {
		e, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return &Expr{Kind: EKNeg, Kids: []*Expr{e}}, nil
	}
	if p.eatPunct("+") {
		return p.parseUnary()
	}
	return p.parsePrimary()
}

func (p *parser) parsePrimary() (*Expr, error) {
	t := p.peek()
	switch {
	case t.kind == tNumber:
		p.next()
		return &Expr{Kind: EKConst, Val: t.num}, nil
	case t.kind == tString:
		p.next()
		return p.stringLiteral(t.text)
	case t.kind == tPunct && t.text == "(":
		p.next()
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if err := p.expectPunct(")"); err != nil {
			return nil, err
		}
		return e, nil
	case strings.EqualFold(t.text, "CASE"):
		return p.parseCase()
	case t.kind == tIdent:
		// function call?
		if p.toks[p.pos+1].kind == tPunct && p.toks[p.pos+1].text == "(" {
			return p.parseFuncCall()
		}
		id, err := p.parseColRef()
		if err != nil {
			return nil, err
		}
		return &Expr{Kind: EKCol, Col: id}, nil
	default:
		return nil, fmt.Errorf("unexpected token %q at %d", t.text, t.pos)
	}
}

func (p *parser) parseCase() (*Expr, error) {
	p.next() // CASE
	e := &Expr{Kind: EKCase}
	for p.atWord("WHEN") {
		p.next()
		cond, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if !p.eatWord("THEN") {
			return nil, fmt.Errorf("expected THEN")
		}
		then, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		e.Whens = append(e.Whens, [2]*Expr{cond, then})
	}
	if p.eatWord("ELSE") {
		el, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		e.Else = el
	}
	if !p.eatWord("END") {
		return nil, fmt.Errorf("expected END")
	}
	return e, nil
}

func (p *parser) parseFuncCall() (*Expr, error) {
	name := strings.ToLower(p.next().text)
	p.next() // (
	switch name {
	case "case":
		return p.parseCase()
	default:
		return nil, unsupported("scalar function %q is not supported", name)
	}
}

// stringLiteral resolves a quoted label to its dictionary id. Which column the
// literal is compared against is decided by the comparison itself; here we only
// accept labels that exist in exactly one dictionary, otherwise the query must
// use numeric ids.
func (p *parser) stringLiteral(s string) (*Expr, error) {
	var id int64 = -1
	hits := 0
	for _, d := range p.dicts {
		if v, ok := d[s]; ok {
			id = int64(v)
			hits++
		}
	}
	if hits == 1 {
		return &Expr{Kind: EKConst, Val: float64(id)}, nil
	}
	if hits > 1 {
		return nil, fmt.Errorf("string %q matches multiple dictionaries; use the numeric id", s)
	}
	return nil, fmt.Errorf("unknown label %q", s)
}
