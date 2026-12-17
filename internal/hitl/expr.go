package hitl

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

const (
	maxExprLength = 512
	maxExprDepth  = 24
	maxExprNodes  = 128
)

// ParseAST validates and compiles expr into a bounded AST.
func parseExprAST(expr string) (*astNode, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return nil, errors.New("empty expression")
	}
	if len(expr) > maxExprLength {
		return nil, fmt.Errorf("expression exceeds max length %d", maxExprLength)
	}
	tokens, err := tokenizeExpr(expr)
	if err != nil {
		return nil, err
	}
	p := &exprParser{tokens: tokens}
	node, err := p.parseTernary(0)
	if err != nil {
		return nil, err
	}
	if p.pos < len(p.tokens) {
		return nil, fmt.Errorf("unexpected token %q", p.tokens[p.pos].lit)
	}
	return node, nil
}

// ValidateExpr checks expression length, syntax, nesting bounds, and builtin
// function names/arities at tool-validation time without requiring runtime variables.
func ValidateExpr(expr string) error {
	node, err := parseExprAST(expr)
	if err != nil {
		return err
	}
	return validateASTBuiltins(node)
}

func validateASTBuiltins(n *astNode) error {
	if n == nil {
		return nil
	}
	if n.kind == "call" {
		switch n.name {
		case "if", "clamp":
			if len(n.args) != 3 {
				return fmt.Errorf("%s() requires 3 arguments, got %d", n.name, len(n.args))
			}
		case "fmt", "pow":
			if len(n.args) != 2 {
				return fmt.Errorf("%s() requires 2 arguments, got %d", n.name, len(n.args))
			}
		case "abs", "round", "floor", "ceil", "sqrt", "log", "log10", "exp":
			if len(n.args) != 1 {
				return fmt.Errorf("%s() requires 1 argument, got %d", n.name, len(n.args))
			}
		case "min", "max":
			if len(n.args) == 0 {
				return fmt.Errorf("%s() requires at least 1 argument", n.name)
			}
		default:
			return fmt.Errorf("unknown function %q", n.name)
		}
	}
	if err := validateASTBuiltins(n.cond); err != nil {
		return err
	}
	if err := validateASTBuiltins(n.left); err != nil {
		return err
	}
	if err := validateASTBuiltins(n.right); err != nil {
		return err
	}
	for _, a := range n.args {
		if err := validateASTBuiltins(a); err != nil {
			return err
		}
	}
	return nil
}

// EvalExpr parses and evaluates a pure, bounded reactive expression against vars.
// Zero loops, zero I/O, deterministic 60 FPS evaluation for interactive knobs.
func EvalExpr(expr string, vars map[string]any) (any, error) {
	node, err := parseExprAST(expr)
	if err != nil {
		return nil, err
	}
	return evalNode(node, vars)
}

// EvalNumber evaluates expr and converts the result to a finite float64.
func EvalNumber(expr string, vars map[string]any) (float64, error) {
	v, err := EvalExpr(expr, vars)
	if err != nil {
		return 0, err
	}
	f, err := toFloat(v)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, errors.New("expression evaluated to non-finite number")
	}
	return f, nil
}

// EvalComputed resolves a panel's computed expressions against its base state
// (up to 4 passes to support simple dependency chains without cycles).
func EvalComputed(state map[string]any, computed map[string]string) map[string]any {
	env := make(map[string]any, len(state)+len(computed))
	for k, v := range state {
		env[k] = v
	}
	if len(computed) == 0 {
		return env
	}
	keys := make([]string, 0, len(computed))
	for k := range computed {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for pass := 0; pass < 4; pass++ {
		changed := false
		for _, k := range keys {
			val, err := EvalExpr(computed[k], env)
			if err != nil {
				continue
			}
			if prev, exists := env[k]; !exists || !reflect.DeepEqual(prev, val) {
				env[k] = val
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return env
}

// InterpolateTemplate replaces {{expr}} placeholders in text using vars.
func InterpolateTemplate(text string, vars map[string]any) string {
	if !strings.Contains(text, "{{") {
		return text
	}
	var out strings.Builder
	cur := text
	for {
		start := strings.Index(cur, "{{")
		if start < 0 {
			out.WriteString(cur)
			break
		}
		out.WriteString(cur[:start])
		rest := cur[start+2:]
		end := strings.Index(rest, "}}")
		if end < 0 {
			out.WriteString(cur[start:])
			break
		}
		expr := strings.TrimSpace(rest[:end])
		val, err := EvalExpr(expr, vars)
		if err != nil {
			out.WriteString("{{")
			out.WriteString(expr)
			out.WriteString("}}")
		} else {
			out.WriteString(formatExprValue(val))
		}
		cur = rest[end+2:]
	}
	return out.String()
}

func formatExprValue(v any) string {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return "—"
		}
		if math.Abs(x-math.Round(x)) < 1e-9 && math.Abs(x) < 1e12 {
			return strconv.FormatInt(int64(math.Round(x)), 10)
		}
		return strconv.FormatFloat(x, 'f', 2, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case string:
		return x
	default:
		return fmt.Sprintf("%v", v)
	}
}

type tokKind int

const (
	tokNumber tokKind = iota
	tokString
	tokIdent
	tokOp
	tokLParen
	tokRParen
	tokComma
	tokQuestion
	tokColon
)

type exprTok struct {
	kind tokKind
	lit  string
}

func tokenizeExpr(s string) ([]exprTok, error) {
	var toks []exprTok
	i := 0
	for i < len(s) {
		ch := s[i]
		if unicode.IsSpace(rune(ch)) {
			i++
			continue
		}
		if ch == '"' || ch == '\'' {
			quote := ch
			i++
			var sb strings.Builder
			closed := false
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) {
					i++
					switch s[i] {
					case 'n':
						sb.WriteByte('\n')
					case 't':
						sb.WriteByte('\t')
					default:
						sb.WriteByte(s[i])
					}
					i++
					continue
				}
				if s[i] == quote {
					closed = true
					i++
					break
				}
				sb.WriteByte(s[i])
				i++
			}
			if !closed {
				return nil, errors.New("unterminated string literal")
			}
			toks = append(toks, exprTok{kind: tokString, lit: sb.String()})
			continue
		}
		if (ch >= '0' && ch <= '9') || (ch == '.' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9') {
			start := i
			seenDot := false
			for i < len(s) && ((s[i] >= '0' && s[i] <= '9') || (s[i] == '.' && !seenDot)) {
				if s[i] == '.' {
					seenDot = true
				}
				i++
			}
			if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
				expPos := i + 1
				if expPos < len(s) && (s[expPos] == '+' || s[expPos] == '-') {
					expPos++
				}
				if expPos < len(s) && s[expPos] >= '0' && s[expPos] <= '9' {
					i = expPos + 1
					for i < len(s) && s[i] >= '0' && s[i] <= '9' {
						i++
					}
				}
			}
			toks = append(toks, exprTok{kind: tokNumber, lit: s[start:i]})
			continue
		}
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_' {
			start := i
			for i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= '0' && s[i] <= '9') || s[i] == '_' || s[i] == '.') {
				i++
			}
			toks = append(toks, exprTok{kind: tokIdent, lit: s[start:i]})
			continue
		}
		if i+1 < len(s) {
			two := s[i : i+2]
			if two == "**" {
				toks = append(toks, exprTok{kind: tokOp, lit: "^"})
				i += 2
				continue
			}
			if two == "==" || two == "!=" || two == "<=" || two == ">=" || two == "&&" || two == "||" {
				toks = append(toks, exprTok{kind: tokOp, lit: two})
				i += 2
				continue
			}
		}
		switch ch {
		case '(':
			toks = append(toks, exprTok{kind: tokLParen, lit: "("})
		case ')':
			toks = append(toks, exprTok{kind: tokRParen, lit: ")"})
		case ',':
			toks = append(toks, exprTok{kind: tokComma, lit: ","})
		case '?':
			toks = append(toks, exprTok{kind: tokQuestion, lit: "?"})
		case ':':
			toks = append(toks, exprTok{kind: tokColon, lit: ":"})
		case '+', '-', '*', '/', '%', '^', '<', '>', '!':
			toks = append(toks, exprTok{kind: tokOp, lit: string(ch)})
		default:
			return nil, fmt.Errorf("unexpected character %q", ch)
		}
		i++
	}
	return toks, nil
}

type astNode struct {
	kind  string // lit | var | unary | binary | ternary | call
	val   any
	op    string
	name  string
	left  *astNode
	right *astNode
	cond  *astNode
	args  []*astNode
}

type exprParser struct {
	tokens []exprTok
	pos    int
	nodes  int
}

func (p *exprParser) alloc(n *astNode) (*astNode, error) {
	p.nodes++
	if p.nodes > maxExprNodes {
		return nil, fmt.Errorf("expression exceeds max AST nodes (%d)", maxExprNodes)
	}
	return n, nil
}

func (p *exprParser) peek() (exprTok, bool) {
	if p.pos >= len(p.tokens) {
		return exprTok{}, false
	}
	return p.tokens[p.pos], true
}

func (p *exprParser) parseTernary(depth int) (*astNode, error) {
	if depth > maxExprDepth {
		return nil, errors.New("expression nesting too deep")
	}
	cond, err := p.parseOr(depth)
	if err != nil {
		return nil, err
	}
	if tok, ok := p.peek(); ok && tok.kind == tokQuestion {
		p.pos++
		thenN, err := p.parseTernary(depth + 1)
		if err != nil {
			return nil, err
		}
		colon, ok := p.peek()
		if !ok || colon.kind != tokColon {
			return nil, errors.New("expected ':' in ternary expression")
		}
		p.pos++
		elseN, err := p.parseTernary(depth + 1)
		if err != nil {
			return nil, err
		}
		return p.alloc(&astNode{kind: "ternary", cond: cond, left: thenN, right: elseN})
	}
	return cond, nil
}

func (p *exprParser) parseOr(depth int) (*astNode, error) {
	left, err := p.parseAnd(depth)
	if err != nil {
		return nil, err
	}
	for {
		tok, ok := p.peek()
		if !ok || tok.kind != tokOp || tok.lit != "||" {
			break
		}
		p.pos++
		right, err := p.parseAnd(depth)
		if err != nil {
			return nil, err
		}
		left, err = p.alloc(&astNode{kind: "binary", op: "||", left: left, right: right})
		if err != nil {
			return nil, err
		}
	}
	return left, nil
}

func (p *exprParser) parseAnd(depth int) (*astNode, error) {
	left, err := p.parseEq(depth)
	if err != nil {
		return nil, err
	}
	for {
		tok, ok := p.peek()
		if !ok || tok.kind != tokOp || tok.lit != "&&" {
			break
		}
		p.pos++
		right, err := p.parseEq(depth)
		if err != nil {
			return nil, err
		}
		left, err = p.alloc(&astNode{kind: "binary", op: "&&", left: left, right: right})
		if err != nil {
			return nil, err
		}
	}
	return left, nil
}

func (p *exprParser) parseEq(depth int) (*astNode, error) {
	left, err := p.parseCmp(depth)
	if err != nil {
		return nil, err
	}
	for {
		tok, ok := p.peek()
		if !ok || tok.kind != tokOp || (tok.lit != "==" && tok.lit != "!=") {
			break
		}
		p.pos++
		right, err := p.parseCmp(depth)
		if err != nil {
			return nil, err
		}
		left, err = p.alloc(&astNode{kind: "binary", op: tok.lit, left: left, right: right})
		if err != nil {
			return nil, err
		}
	}
	return left, nil
}

func (p *exprParser) parseCmp(depth int) (*astNode, error) {
	left, err := p.parseAdd(depth)
	if err != nil {
		return nil, err
	}
	for {
		tok, ok := p.peek()
		if !ok || tok.kind != tokOp || (tok.lit != "<" && tok.lit != "<=" && tok.lit != ">" && tok.lit != ">=") {
			break
		}
		p.pos++
		right, err := p.parseAdd(depth)
		if err != nil {
			return nil, err
		}
		left, err = p.alloc(&astNode{kind: "binary", op: tok.lit, left: left, right: right})
		if err != nil {
			return nil, err
		}
	}
	return left, nil
}

func (p *exprParser) parseAdd(depth int) (*astNode, error) {
	left, err := p.parseMul(depth)
	if err != nil {
		return nil, err
	}
	for {
		tok, ok := p.peek()
		if !ok || tok.kind != tokOp || (tok.lit != "+" && tok.lit != "-") {
			break
		}
		p.pos++
		right, err := p.parseMul(depth)
		if err != nil {
			return nil, err
		}
		left, err = p.alloc(&astNode{kind: "binary", op: tok.lit, left: left, right: right})
		if err != nil {
			return nil, err
		}
	}
	return left, nil
}

func (p *exprParser) parseMul(depth int) (*astNode, error) {
	left, err := p.parseUnary(depth)
	if err != nil {
		return nil, err
	}
	for {
		tok, ok := p.peek()
		if !ok || tok.kind != tokOp || (tok.lit != "*" && tok.lit != "/" && tok.lit != "%") {
			break
		}
		p.pos++
		right, err := p.parseUnary(depth)
		if err != nil {
			return nil, err
		}
		left, err = p.alloc(&astNode{kind: "binary", op: tok.lit, left: left, right: right})
		if err != nil {
			return nil, err
		}
	}
	return left, nil
}

func (p *exprParser) parseUnary(depth int) (*astNode, error) {
	if depth > maxExprDepth {
		return nil, errors.New("expression nesting too deep")
	}
	if tok, ok := p.peek(); ok && tok.kind == tokOp && (tok.lit == "-" || tok.lit == "+" || tok.lit == "!") {
		p.pos++
		arg, err := p.parseUnary(depth + 1)
		if err != nil {
			return nil, err
		}
		return p.alloc(&astNode{kind: "unary", op: tok.lit, left: arg})
	}
	return p.parsePow(depth)
}

func (p *exprParser) parsePow(depth int) (*astNode, error) {
	left, err := p.parsePrimary(depth)
	if err != nil {
		return nil, err
	}
	if tok, ok := p.peek(); ok && tok.kind == tokOp && tok.lit == "^" {
		p.pos++
		right, err := p.parseUnary(depth + 1)
		if err != nil {
			return nil, err
		}
		return p.alloc(&astNode{kind: "binary", op: "^", left: left, right: right})
	}
	return left, nil
}

func (p *exprParser) parsePrimary(depth int) (*astNode, error) {
	if depth > maxExprDepth {
		return nil, errors.New("expression nesting too deep")
	}
	tok, ok := p.peek()
	if !ok {
		return nil, errors.New("unexpected end of expression")
	}
	switch tok.kind {
	case tokNumber:
		p.pos++
		v, err := strconv.ParseFloat(tok.lit, 64)
		if err != nil {
			return nil, err
		}
		return p.alloc(&astNode{kind: "lit", val: v})
	case tokString:
		p.pos++
		return p.alloc(&astNode{kind: "lit", val: tok.lit})
	case tokIdent:
		p.pos++
		if tok.lit == "true" {
			return p.alloc(&astNode{kind: "lit", val: true})
		}
		if tok.lit == "false" {
			return p.alloc(&astNode{kind: "lit", val: false})
		}
		if next, ok := p.peek(); ok && next.kind == tokLParen {
			p.pos++
			var args []*astNode
			if closeTok, ok := p.peek(); ok && closeTok.kind == tokRParen {
				p.pos++
			} else {
				for {
					a, err := p.parseTernary(depth + 1)
					if err != nil {
						return nil, err
					}
					args = append(args, a)
					sep, ok := p.peek()
					if !ok {
						return nil, errors.New("unclosed function call")
					}
					if sep.kind == tokRParen {
						p.pos++
						break
					}
					if sep.kind != tokComma {
						return nil, fmt.Errorf("expected ',' or ')' in call, got %q", sep.lit)
					}
					p.pos++
				}
			}
			return p.alloc(&astNode{kind: "call", name: tok.lit, args: args})
		}
		return p.alloc(&astNode{kind: "var", name: tok.lit})
	case tokLParen:
		p.pos++
		inner, err := p.parseTernary(depth + 1)
		if err != nil {
			return nil, err
		}
		rp, ok := p.peek()
		if !ok || rp.kind != tokRParen {
			return nil, errors.New("expected ')'")
		}
		p.pos++
		return inner, nil
	default:
		return nil, fmt.Errorf("unexpected token %q", tok.lit)
	}
}

func evalNode(n *astNode, vars map[string]any) (any, error) {
	switch n.kind {
	case "lit":
		return n.val, nil
	case "var":
		if vars == nil {
			return nil, fmt.Errorf("undefined variable %q", n.name)
		}
		v, ok := vars[n.name]
		if !ok {
			return nil, fmt.Errorf("undefined variable %q", n.name)
		}
		return normalizeVar(v), nil
	case "unary":
		v, err := evalNode(n.left, vars)
		if err != nil {
			return nil, err
		}
		if n.op == "!" {
			return !toBool(v), nil
		}
		f, err := toFloat(v)
		if err != nil {
			return nil, err
		}
		if n.op == "+" {
			return f, nil
		}
		return -f, nil
	case "ternary":
		c, err := evalNode(n.cond, vars)
		if err != nil {
			return nil, err
		}
		if toBool(c) {
			return evalNode(n.left, vars)
		}
		return evalNode(n.right, vars)
	case "binary":
		if n.op == "&&" {
			lv, err := evalNode(n.left, vars)
			if err != nil {
				return nil, err
			}
			if !toBool(lv) {
				return false, nil
			}
			rv, err := evalNode(n.right, vars)
			if err != nil {
				return nil, err
			}
			return toBool(rv), nil
		}
		if n.op == "||" {
			lv, err := evalNode(n.left, vars)
			if err != nil {
				return nil, err
			}
			if toBool(lv) {
				return true, nil
			}
			rv, err := evalNode(n.right, vars)
			if err != nil {
				return nil, err
			}
			return toBool(rv), nil
		}
		lv, err := evalNode(n.left, vars)
		if err != nil {
			return nil, err
		}
		rv, err := evalNode(n.right, vars)
		if err != nil {
			return nil, err
		}
		switch n.op {
		case "==":
			return valuesEqual(lv, rv), nil
		case "!=":
			return !valuesEqual(lv, rv), nil
		case "+":
			if ls, ok := lv.(string); ok {
				return ls + formatExprValue(rv), nil
			}
			if rs, ok := rv.(string); ok {
				return formatExprValue(lv) + rs, nil
			}
			lf, err := toFloat(lv)
			if err != nil {
				return nil, err
			}
			rf, err := toFloat(rv)
			if err != nil {
				return nil, err
			}
			return lf + rf, nil
		default:
			lf, err := toFloat(lv)
			if err != nil {
				return nil, err
			}
			rf, err := toFloat(rv)
			if err != nil {
				return nil, err
			}
			switch n.op {
			case "-":
				return lf - rf, nil
			case "*":
				return lf * rf, nil
			case "/":
				if rf == 0 {
					return 0.0, nil
				}
				return lf / rf, nil
			case "%":
				if rf == 0 {
					return 0.0, nil
				}
				return math.Mod(lf, rf), nil
			case "^":
				res := math.Pow(lf, rf)
				if math.IsNaN(res) {
					return 0.0, nil
				}
				return res, nil
			case "<":
				return lf < rf, nil
			case "<=":
				return lf <= rf, nil
			case ">":
				return lf > rf, nil
			case ">=":
				return lf >= rf, nil
			}
		}
	case "call":
		return evalBuiltin(n.name, n.args, vars)
	}
	return nil, errors.New("invalid AST node")
}

func evalBuiltin(name string, args []*astNode, vars map[string]any) (any, error) {
	if name == "if" {
		if len(args) != 3 {
			return nil, errors.New("if() requires 3 arguments")
		}
		c, err := evalNode(args[0], vars)
		if err != nil {
			return nil, err
		}
		if toBool(c) {
			return evalNode(args[1], vars)
		}
		return evalNode(args[2], vars)
	}

	vals := make([]any, len(args))
	for i, a := range args {
		v, err := evalNode(a, vars)
		if err != nil {
			return nil, err
		}
		vals[i] = v
	}

	if name == "fmt" {
		if len(vals) != 2 {
			return nil, errors.New("fmt(decimals, value) requires 2 arguments")
		}
		decF, err := toFloat(vals[0])
		if err != nil {
			return nil, err
		}
		valF, err := toFloat(vals[1])
		if err != nil {
			return nil, err
		}
		prec := int(decF)
		if prec < 0 {
			prec = 0
		}
		if prec > 6 {
			prec = 6
		}
		return strconv.FormatFloat(valF, 'f', prec, 64), nil
	}

	nums := make([]float64, len(vals))
	for i, v := range vals {
		f, err := toFloat(v)
		if err != nil {
			return nil, err
		}
		nums[i] = f
	}

	switch name {
	case "min":
		if len(nums) == 0 {
			return nil, errors.New("min() requires at least 1 argument")
		}
		m := math.NaN()
		for _, v := range nums {
			if math.IsNaN(v) {
				continue
			}
			if math.IsNaN(m) || v < m {
				m = v
			}
		}
		if math.IsNaN(m) {
			return 0.0, nil
		}
		return m, nil
	case "max":
		if len(nums) == 0 {
			return nil, errors.New("max() requires at least 1 argument")
		}
		m := math.NaN()
		for _, v := range nums {
			if math.IsNaN(v) {
				continue
			}
			if math.IsNaN(m) || v > m {
				m = v
			}
		}
		if math.IsNaN(m) {
			return 0.0, nil
		}
		return m, nil
	case "clamp":
		if len(nums) != 3 {
			return nil, errors.New("clamp(v, lo, hi) requires 3 arguments")
		}
		lo, hi := nums[1], nums[2]
		if lo > hi {
			lo, hi = hi, lo
		}
		if math.IsNaN(nums[0]) || nums[0] < lo {
			return lo, nil
		}
		if nums[0] > hi {
			return hi, nil
		}
		return nums[0], nil
	case "abs":
		if len(nums) != 1 {
			return nil, errors.New("abs() requires 1 argument")
		}
		return math.Abs(nums[0]), nil
	case "round":
		if len(nums) != 1 {
			return nil, errors.New("round() requires 1 argument")
		}
		return math.Round(nums[0]), nil
	case "floor":
		if len(nums) != 1 {
			return nil, errors.New("floor() requires 1 argument")
		}
		return math.Floor(nums[0]), nil
	case "ceil":
		if len(nums) != 1 {
			return nil, errors.New("ceil() requires 1 argument")
		}
		return math.Ceil(nums[0]), nil
	case "sqrt":
		if len(nums) != 1 {
			return nil, errors.New("sqrt() requires 1 argument")
		}
		if nums[0] < 0 {
			return 0.0, nil
		}
		return math.Sqrt(nums[0]), nil
	case "log":
		if len(nums) != 1 {
			return nil, errors.New("log() requires 1 argument")
		}
		if nums[0] <= 0 {
			return 0.0, nil
		}
		return math.Log(nums[0]), nil
	case "log10":
		if len(nums) != 1 {
			return nil, errors.New("log10() requires 1 argument")
		}
		if nums[0] <= 0 {
			return 0.0, nil
		}
		return math.Log10(nums[0]), nil
	case "exp":
		if len(nums) != 1 {
			return nil, errors.New("exp() requires 1 argument")
		}
		return math.Exp(nums[0]), nil
	case "pow":
		if len(nums) != 2 {
			return nil, errors.New("pow() requires 2 arguments")
		}
		res := math.Pow(nums[0], nums[1])
		if math.IsNaN(res) {
			return 0.0, nil
		}
		return res, nil
	default:
		return nil, fmt.Errorf("unknown function %q", name)
	}
}

func normalizeVar(v any) any {
	switch x := v.(type) {
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case float32:
		return float64(x)
	default:
		return v
	}
}

func toFloat(v any) (float64, error) {
	switch x := v.(type) {
	case float64:
		return x, nil
	case float32:
		return float64(x), nil
	case int:
		return float64(x), nil
	case int64:
		return float64(x), nil
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case string:
		return strconv.ParseFloat(strings.TrimSpace(x), 64)
	default:
		return 0, fmt.Errorf("cannot convert %T to number", v)
	}
}

func toBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case float64:
		return x != 0
	case int:
		return x != 0
	case string:
		return x != "" && x != "false" && x != "0"
	default:
		return v != nil
	}
}

func numericOnlyToFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	default:
		return 0, false
	}
}

func valuesEqual(a, b any) bool {
	if ab, okA := a.(bool); okA {
		bb, okB := b.(bool)
		return okB && ab == bb
	}
	if _, okB := b.(bool); okB {
		return false
	}
	if as, okA := a.(string); okA {
		bs, okB := b.(string)
		return okB && as == bs
	}
	if _, okB := b.(string); okB {
		return false
	}
	af, aOk := numericOnlyToFloat(a)
	bf, bOk := numericOnlyToFloat(b)
	if aOk && bOk {
		if math.IsNaN(af) || math.IsNaN(bf) {
			return false
		}
		if math.IsInf(af, 0) || math.IsInf(bf, 0) {
			return af == bf
		}
		scale := math.Max(1.0, math.Max(math.Abs(af), math.Abs(bf)))
		return math.Abs(af-bf) <= 1e-12*scale
	}
	return reflect.DeepEqual(a, b)
}
