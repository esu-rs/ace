package hitl

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	maxExprLength = 512
	maxExprDepth  = 24
	maxExprNodes  = 128

	// exprCacheGeneration is the number of compiled expressions kept per cache
	// generation; the cache holds at most two generations.
	exprCacheGeneration = 1024

	// MaxExprStringBytes caps the length of a string built by +. Without it,
	// computed variables that each concatenate the previous one with itself
	// double in size at every step and exhaust memory within a few dozen
	// steps.
	MaxExprStringBytes = 16 << 10

	// maxInterpolatedBytes caps the text InterpolateTemplate produces from a
	// template, so a long template that repeats a placeholder cannot multiply
	// a large value into an unbounded label.
	maxInterpolatedBytes = 64 << 10
)

// NonNumberMarker is the text rendered wherever a numeric result is not a
// finite number (NaN or ±Inf): in {{expr}} interpolation, string
// concatenation, fmt(), metric values, and slider/plot labels. Invalid math
// such as x/0, x%0, sqrt(-1), log(0), or a NaN power yields NaN rather than a
// fake 0, so it always renders as this marker.
const NonNumberMarker = "—"

// compiledExpr is an immutable parsed expression shared by all evaluations of
// the same source text.
type compiledExpr struct {
	root *astNode
	vars []string // distinct variable names referenced, sorted
}

type exprCacheEntry struct {
	expr *compiledExpr
	err  error
}

// exprCache memoizes parse results keyed by trimmed expression text so the
// 60 FPS UI does not re-tokenize unchanged formulas. It is safe for
// concurrent use and bounded to two generations of exprCacheGeneration
// entries: when the current generation fills up it becomes the previous one,
// and entries still in use are promoted back on their next lookup. Panels
// that use more distinct expressions than fit in the cache (for example a
// large table with a different placeholder in each cell) re-parse some of
// them every frame.
type exprCache struct {
	mu   sync.Mutex
	cur  map[string]exprCacheEntry
	prev map[string]exprCacheEntry
}

var sharedExprCache = &exprCache{cur: make(map[string]exprCacheEntry)}

func (c *exprCache) lookup(key string) (exprCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.cur[key]; ok {
		return e, true
	}
	if e, ok := c.prev[key]; ok {
		// key may be a substring of a larger template, so clone it as store
		// does rather than keep the whole template alive.
		c.insertLocked(strings.Clone(key), e)
		return e, true
	}
	return exprCacheEntry{}, false
}

func (c *exprCache) storeOwned(ownedKey string, e exprCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.insertLocked(ownedKey, e)
}

func (c *exprCache) insertLocked(key string, e exprCacheEntry) {
	if len(c.cur) >= exprCacheGeneration {
		c.prev = c.cur
		c.cur = make(map[string]exprCacheEntry, exprCacheGeneration)
	}
	c.cur[key] = e
}

func (c *exprCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.cur) + len(c.prev)
}

// compileExpr returns the cached compiled form of expr, parsing it on first use.
func compileExpr(expr string) (*compiledExpr, error) {
	key := strings.TrimSpace(expr)
	if key == "" {
		return nil, errors.New("empty expression")
	}
	if len(key) > maxExprLength {
		return nil, fmt.Errorf("expression exceeds max length %d", maxExprLength)
	}
	if e, ok := sharedExprCache.lookup(key); ok {
		return e.expr, e.err
	}
	// Clone before parsing/storing so cached AST variable names and map keys
	// never pin a large caller template buffer in memory.
	ownedKey := strings.Clone(key)
	var entry exprCacheEntry
	if root, err := parseExprAST(ownedKey); err != nil {
		entry.err = err
	} else {
		entry.expr = &compiledExpr{root: root, vars: collectVars(root)}
	}
	sharedExprCache.storeOwned(ownedKey, entry)
	return entry.expr, entry.err
}

func collectVars(n *astNode) []string {
	seen := make(map[string]bool)
	var walk func(*astNode)
	walk = func(n *astNode) {
		if n == nil {
			return
		}
		if n.kind == "var" {
			seen[n.name] = true
		}
		walk(n.cond)
		walk(n.left)
		walk(n.right)
		for _, a := range n.args {
			walk(a)
		}
	}
	walk(n)
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// exprVars returns the sorted distinct variable names referenced by expr.
func exprVars(expr string) ([]string, error) {
	ce, err := compileExpr(expr)
	if err != nil {
		return nil, err
	}
	return ce.vars, nil
}

// parseExprAST validates and compiles expr into a bounded AST.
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
	ce, err := compileExpr(expr)
	if err != nil {
		return err
	}
	return validateASTBuiltins(ce.root)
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

// EvalExpr evaluates a pure, bounded reactive expression against vars.
// Zero loops, zero I/O, deterministic 60 FPS evaluation for interactive knobs;
// the parsed form of each distinct expression text is cached.
//
// Numeric results follow IEEE-754 except that every invalid operation yields
// NaN instead of a substitute value: x/0, x%0, sqrt of a negative number, log
// or log10 of a non-positive number, and ^ or pow() with an undefined result
// such as (-8)^(1/3). NaN propagates through arithmetic (including ^ and
// pow(), even with a zero exponent), min(), max(), and clamp(); it is falsy in
// conditions and renders as NonNumberMarker. Overflow (for example exp(1000))
// still yields ±Inf.
func EvalExpr(expr string, vars map[string]any) (any, error) {
	ce, err := compileExpr(expr)
	if err != nil {
		return nil, err
	}
	return evalNode(ce.root, vars)
}

// EvalNumber evaluates expr and converts the result to a float64. It returns
// an error when the expression fails or its result is not a finite number,
// so a successful result is always finite.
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
// and returns the combined environment. Computed variables are evaluated once
// each in dependency order (a variable is evaluated after every computed
// variable it references; ties are broken by name), so chains of any length
// resolve in a single pass. Variables that fail to evaluate, that belong to a
// dependency cycle, or that depend on a cycle are left out of the
// environment (a computed variable that shares a state key's name leaves the
// state value in place). The returned error describes every evaluation
// failure and names one dependency cycle when there are any; variables on
// other cycles, or that depend on a cycle, are left out without being named.
// The environment is always returned, even when the error is non-nil.
func EvalComputed(state map[string]any, computed map[string]string) (map[string]any, error) {
	env := make(map[string]any, len(state)+len(computed))
	for k, v := range state {
		env[k] = v
	}
	if len(computed) == 0 {
		return env, nil
	}
	order, cycleErr := computedOrder(computed)
	var errs []error
	for _, k := range order {
		val, err := EvalExpr(computed[k], env)
		if err != nil {
			errs = append(errs, fmt.Errorf("computed %q: %w", k, err))
			continue
		}
		env[k] = val
	}
	if cycleErr != nil {
		errs = append(errs, cycleErr)
	}
	return env, errors.Join(errs...)
}

// computedOrder returns the computed variable names in dependency order. Names
// that cannot be ordered because they are part of, or depend on, a dependency
// cycle are omitted, and the returned error names one of the cycles.
func computedOrder(computed map[string]string) ([]string, error) {
	keys := make([]string, 0, len(computed))
	for k := range computed {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	deps := make(map[string][]string, len(keys))
	dependents := make(map[string][]string, len(keys))
	indeg := make(map[string]int, len(keys))
	for _, k := range keys {
		vars, err := exprVars(computed[k])
		if err != nil {
			continue
		}
		for _, v := range vars {
			if _, ok := computed[v]; ok {
				deps[k] = append(deps[k], v)
				dependents[v] = append(dependents[v], k)
				indeg[k]++
			}
		}
	}

	ready := make([]string, 0, len(keys))
	for _, k := range keys {
		if indeg[k] == 0 {
			ready = append(ready, k)
		}
	}
	order := make([]string, 0, len(keys))
	for len(ready) > 0 {
		k := ready[0]
		ready = ready[1:]
		order = append(order, k)
		for _, d := range dependents[k] {
			indeg[d]--
			if indeg[d] == 0 {
				pos := sort.SearchStrings(ready, d)
				ready = append(ready, "")
				copy(ready[pos+1:], ready[pos:])
				ready[pos] = d
			}
		}
	}
	if len(order) == len(keys) {
		return order, nil
	}

	unordered := make(map[string]bool)
	for _, k := range keys {
		if indeg[k] > 0 {
			unordered[k] = true
		}
	}
	return order, &ComputedCycleError{Cycle: findComputedCycle(keys, deps, unordered)}
}

// findComputedCycle returns one dependency cycle among the unordered names as
// a path whose first and last elements are equal.
func findComputedCycle(keys []string, deps map[string][]string, unordered map[string]bool) []string {
	state := make(map[string]int) // 0 = unvisited, 1 = on stack, 2 = done
	var stack []string
	var cycle []string
	var visit func(k string) bool
	visit = func(k string) bool {
		state[k] = 1
		stack = append(stack, k)
		for _, d := range deps[k] {
			if !unordered[d] {
				continue
			}
			switch state[d] {
			case 1:
				for i, s := range stack {
					if s == d {
						cycle = append(append([]string(nil), stack[i:]...), d)
						return true
					}
				}
			case 0:
				if visit(d) {
					return true
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[k] = 2
		return false
	}
	for _, k := range keys {
		if unordered[k] && state[k] == 0 && visit(k) {
			return cycle
		}
	}
	return nil
}

// ComputedCycleError reports computed variables that reference each other in
// a loop and therefore can never be evaluated.
type ComputedCycleError struct {
	Cycle []string // dependency path whose first and last names are equal
}

func (e *ComputedCycleError) Error() string {
	return fmt.Sprintf("computed variables form a dependency cycle (%s); each computed expression may only reference state keys, control binds, and computed variables that do not depend back on it", strings.Join(e.Cycle, " -> "))
}

// scanTemplate splits text into literal runs and {{expr}} placeholders, in
// order. lit receives literal text; placeholder receives the text between
// the braces exactly as written. A backslash directly before {{ escapes it:
// the pair becomes a literal {{, so text such as GitHub Actions
// ${{ github.ref }} or Helm {{ .Values.image }} can be shown by writing
// $\{{ github.ref }} or \{{ .Values.image }}. A {{ with no later }} is
// literal.
func scanTemplate(text string, lit, placeholder func(string)) {
	cur := text
	for {
		start := strings.Index(cur, "{{")
		if start < 0 {
			lit(cur)
			return
		}
		if start > 0 && cur[start-1] == '\\' {
			lit(cur[:start-1])
			lit("{{")
			cur = cur[start+2:]
			continue
		}
		rest := cur[start+2:]
		end := strings.Index(rest, "}}")
		if end < 0 {
			lit(cur[:start+2])
			cur = rest
			continue
		}
		lit(cur[:start])
		placeholder(rest[:end])
		cur = rest[end+2:]
	}
}

// forEachTemplateExpr calls fn with the trimmed expression of every {{expr}}
// placeholder in text, in order, using the same scanning rules as
// InterpolateTemplate.
func forEachTemplateExpr(text string, fn func(expr string)) {
	if !strings.Contains(text, "{{") {
		return
	}
	scanTemplate(text, func(string) {}, func(raw string) {
		fn(strings.TrimSpace(raw))
	})
}

// InterpolateTemplate replaces {{expr}} placeholders in text using vars. Text
// outside placeholders is copied verbatim except that \{{ becomes a literal
// {{; a placeholder whose expression fails to evaluate is left exactly as
// written. Values are formatted with FormatValue, so non-finite numbers
// render as NonNumberMarker. Output longer than maxInterpolatedBytes is cut
// at a character boundary and ends with "…"; placeholders after the cut are
// not evaluated.
func InterpolateTemplate(text string, vars map[string]any) string {
	if !strings.Contains(text, "{{") {
		return text
	}
	var out strings.Builder
	full := false
	write := func(s string) {
		if full {
			return
		}
		if room := maxInterpolatedBytes - out.Len(); len(s) > room {
			out.WriteString(truncateAtRuneBoundary(s, room))
			out.WriteString("…")
			full = true
			return
		}
		out.WriteString(s)
	}
	scanTemplate(text, write, func(raw string) {
		if full {
			return
		}
		val, err := EvalExpr(strings.TrimSpace(raw), vars)
		if err != nil {
			write("{{")
			write(raw)
			write("}}")
			return
		}
		write(FormatValue(val))
	})
	return out.String()
}

// truncateAtRuneBoundary returns the longest prefix of s that is at most n
// bytes long and does not split a UTF-8 sequence.
func truncateAtRuneBoundary(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// FormatValue renders an expression result for display: numbers via
// FormatNumber, booleans as true/false, strings verbatim.
func FormatValue(v any) string {
	switch x := v.(type) {
	case float64:
		return FormatNumber(x)
	case float32:
		return FormatNumber(float64(x))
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

// FormatNumber renders v for display without ever showing a non-zero value as
// zero:
//   - NaN and ±Inf render as NonNumberMarker;
//   - whole numbers below 1e15 in magnitude render without a fractional part;
//   - magnitudes in [1, 1e15) render with at most two decimals;
//   - magnitudes in [1e-4, 1) render with three significant digits
//     (0.004 -> "0.004", 0.012345 -> "0.0123");
//   - smaller non-zero magnitudes and magnitudes of at least 1e15 render in
//     exponent notation with three significant digits (1.23e-07);
//
// and trailing fractional zeros are dropped. fmt(decimals, value) is the
// expression-level way to request an exact number of decimals instead.
func FormatNumber(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return NonNumberMarker
	}
	if v == 0 {
		return "0"
	}
	abs := math.Abs(v)
	if abs >= 1e15 || abs < 1e-4 {
		return strconv.FormatFloat(v, 'g', 3, 64)
	}
	if r := math.Round(v); math.Abs(v-r) <= math.Min(1e-6, 1e-9*math.Max(1, abs)) {
		return strconv.FormatFloat(r, 'f', 0, 64)
	}
	decimals := 2
	if abs < 1 {
		decimals = 2 - int(math.Floor(math.Log10(abs)))
	}
	return trimFractionZeros(strconv.FormatFloat(v, 'f', decimals, 64))
}

func trimFractionZeros(s string) string {
	if !strings.Contains(s, ".") {
		return s
	}
	s = strings.TrimRight(s, "0")
	s = strings.TrimSuffix(s, ".")
	if s == "-0" {
		return "0"
	}
	return s
}

// formatFixed implements fmt(decimals, value): exactly decimals digits after
// the decimal point (clamped to 0..6), no negative zero, and NonNumberMarker
// for non-finite values.
func formatFixed(decimals int, v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return NonNumberMarker
	}
	decimals = max(0, min(decimals, 6))
	s := strconv.FormatFloat(v, 'f', decimals, 64)
	if strings.HasPrefix(s, "-") && strings.Trim(s[1:], "0.") == "" {
		s = s[1:]
	}
	return s
}

// Truthy reports whether v counts as true in conditions: ternaries, if(),
// &&, ||, !, and graph highlight expressions. false, nil, 0, NaN, the empty
// string, the strings "false" and "0", and empty lists and maps are false
// (so a checkbox_group, whose state is the list of selected option IDs, is
// true when any option is selected); a map[string]bool is true when any
// entry is true; every other value is true.
func Truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0 && !math.IsNaN(x)
	case float32:
		return x != 0 && !math.IsNaN(float64(x))
	case int:
		return x != 0
	case int64:
		return x != 0
	case string:
		return x != "" && x != "false" && x != "0"
	case map[string]bool:
		for _, on := range x {
			if on {
				return true
			}
		}
		return false
	}
	switch rv := reflect.ValueOf(v); rv.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map:
		return rv.Len() > 0
	case reflect.Pointer, reflect.Interface:
		return !rv.IsNil()
	}
	return true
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
			return !Truthy(v), nil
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
		if Truthy(c) {
			return evalNode(n.left, vars)
		}
		return evalNode(n.right, vars)
	case "binary":
		if n.op == "&&" {
			lv, err := evalNode(n.left, vars)
			if err != nil {
				return nil, err
			}
			if !Truthy(lv) {
				return false, nil
			}
			rv, err := evalNode(n.right, vars)
			if err != nil {
				return nil, err
			}
			return Truthy(rv), nil
		}
		if n.op == "||" {
			lv, err := evalNode(n.left, vars)
			if err != nil {
				return nil, err
			}
			if Truthy(lv) {
				return true, nil
			}
			rv, err := evalNode(n.right, vars)
			if err != nil {
				return nil, err
			}
			return Truthy(rv), nil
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
			ls, lStr := lv.(string)
			rs, rStr := rv.(string)
			if lStr || rStr {
				if !lStr {
					ls = FormatValue(lv)
				}
				if !rStr {
					rs = FormatValue(rv)
				}
				if len(ls)+len(rs) > MaxExprStringBytes {
					return nil, fmt.Errorf("string result exceeds %d bytes", MaxExprStringBytes)
				}
				return ls + rs, nil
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
					return math.NaN(), nil
				}
				return lf / rf, nil
			case "%":
				return math.Mod(lf, rf), nil
			case "^":
				return exprPow(lf, rf), nil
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
		if Truthy(c) {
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
		if math.IsNaN(decF) {
			// No decimal count is valid here, so the result is invalid like
			// any other undefined operation.
			return math.NaN(), nil
		}
		return formatFixed(int(max(-1, min(decF, 6))), valF), nil
	}

	nums := make([]float64, len(vals))
	for i, v := range vals {
		f, err := toFloat(v)
		if err != nil {
			return nil, err
		}
		nums[i] = f
	}
	anyNaN := false
	for _, v := range nums {
		if math.IsNaN(v) {
			anyNaN = true
			break
		}
	}

	switch name {
	case "min", "max":
		if len(nums) == 0 {
			return nil, fmt.Errorf("%s() requires at least 1 argument", name)
		}
		if anyNaN {
			return math.NaN(), nil
		}
		m := nums[0]
		for _, v := range nums[1:] {
			if (name == "min" && v < m) || (name == "max" && v > m) {
				m = v
			}
		}
		return m, nil
	case "clamp":
		if len(nums) != 3 {
			return nil, errors.New("clamp(v, lo, hi) requires 3 arguments")
		}
		if anyNaN {
			return math.NaN(), nil
		}
		lo, hi := nums[1], nums[2]
		if lo > hi {
			lo, hi = hi, lo
		}
		return math.Max(lo, math.Min(nums[0], hi)), nil
	case "abs", "round", "floor", "ceil", "sqrt", "log", "log10", "exp":
		if len(nums) != 1 {
			return nil, fmt.Errorf("%s() requires 1 argument", name)
		}
		x := nums[0]
		switch name {
		case "abs":
			return math.Abs(x), nil
		case "round":
			return math.Round(x), nil
		case "floor":
			return math.Floor(x), nil
		case "ceil":
			return math.Ceil(x), nil
		case "sqrt":
			return math.Sqrt(x), nil
		case "log":
			if x <= 0 {
				return math.NaN(), nil
			}
			return math.Log(x), nil
		case "log10":
			if x <= 0 {
				return math.NaN(), nil
			}
			return math.Log10(x), nil
		default:
			return math.Exp(x), nil
		}
	case "pow":
		if len(nums) != 2 {
			return nil, errors.New("pow() requires 2 arguments")
		}
		return exprPow(nums[0], nums[1]), nil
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

// exprPow implements ^ and pow(). Unlike math.Pow, which returns 1 for
// NaN^0 and 1^NaN and +Inf for 0^-1, NaN operands and zero to a negative power
// yield NaN consistently with division by zero.
func exprPow(base, exp float64) float64 {
	if math.IsNaN(base) || math.IsNaN(exp) || (base == 0 && exp < 0) {
		return math.NaN()
	}
	return math.Pow(base, exp)
}
