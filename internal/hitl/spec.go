package hitl

import (
	"errors"
	"fmt"
	"image/color"
	"math"
	"sort"
	"strings"
)

const (
	MaxVisualDepth   = 12
	MaxVisualNodes   = 250
	MaxGraphNodes    = 120
	MaxGraphEdges    = 300
	MaxPlotSeries    = 16
	MaxPlotPoints    = 2048
	MaxPlotSamples   = 256
	MaxCanvasShapes  = 300
	MaxCanvasDim     = 10_000
	MaxPolygonPoints = 256
	MaxTableCols     = 24
	MaxTableRows     = 500
	MaxDiffLines     = 1000
	MaxOptions       = 64
	MaxQuizQuestions = 20
	MaxComputedVars  = 128
)

// DefaultPlotSamples is the number of formula samples drawn when a plot series
// leaves samples unset (or below 2).
const DefaultPlotSamples = 48

// VisualPanel is the declarative specification accepted by present_visual
// (and optionally embedded inside decision_prompt).
type VisualPanel struct {
	ID       string            `json:"id"`
	Title    string            `json:"title"`
	Subtitle string            `json:"subtitle,omitempty"`
	State    map[string]any    `json:"state,omitempty"`
	Computed map[string]string `json:"computed,omitempty"`
	Root     UINode            `json:"root"`
	Order    int               `json:"order,omitempty"`
}

// Option describes one choice in a select, radio, checkbox_group, or quiz question.
type Option struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// UINode is one declarative node in a VisualPanel tree.
type UINode struct {
	Type        string      `json:"type"` // vstack, hstack, grid, card, text, metric, callout, table, diff, slider, toggle, select, checkbox_group, text_input, graph, plot, canvas
	Title       string      `json:"title,omitempty"`
	Label       string      `json:"label,omitempty"`
	Text        string      `json:"text,omitempty"`
	Value       string      `json:"value,omitempty"` // shown as written except {{expr}} placeholders, which are evaluated (\{{ is a literal {{)
	Unit        string      `json:"unit,omitempty"`
	Tone        string      `json:"tone,omitempty"` // neutral | muted | info | good | warn | danger | violet; others render as neutral
	Bind        string      `json:"bind,omitempty"` // state key for interactive controls
	Min         float64     `json:"min,omitempty"`
	Max         float64     `json:"max,omitempty"`
	Step        float64     `json:"step,omitempty"`
	Placeholder string      `json:"placeholder,omitempty"`
	Options     []Option    `json:"options,omitempty"`
	Columns     []string    `json:"columns,omitempty"`
	Rows        [][]string  `json:"rows,omitempty"`
	DiffLines   []string    `json:"diff_lines,omitempty"`
	Graph       *GraphSpec  `json:"graph,omitempty"`
	Plot        *PlotSpec   `json:"plot,omitempty"`
	Canvas      *CanvasSpec `json:"canvas,omitempty"`
	Children    []UINode    `json:"children,omitempty"`
}

// GraphSpec defines a flowchart / DAG / state machine laid out automatically by ace.
type GraphSpec struct {
	Direction  string      `json:"direction,omitempty"` // "TB" (default) | "LR"
	SelectBind string      `json:"select_bind,omitempty"`
	Nodes      []GraphNode `json:"nodes"`
	Edges      []GraphEdge `json:"edges,omitempty"`
}

type GraphNode struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Subtitle  string `json:"subtitle,omitempty"`
	Tone      string `json:"tone,omitempty"`      // neutral | muted | info | good | warn | danger | violet; others render as neutral
	Highlight string `json:"highlight,omitempty"` // optional reactive bool expression
}

type GraphEdge struct {
	From      string `json:"from"`
	To        string `json:"to"`
	Label     string `json:"label,omitempty"`
	Dashed    bool   `json:"dashed,omitempty"`
	Highlight string `json:"highlight,omitempty"` // optional reactive bool expression
}

// PlotSpec defines a 2D tradeoff / data plot (static points or reactive x-expressions).
type PlotSpec struct {
	Kind   string       `json:"kind,omitempty"` // "line" (default) | "bar" | "scatter"
	Title  string       `json:"title,omitempty"`
	XLabel string       `json:"x_label,omitempty"`
	YLabel string       `json:"y_label,omitempty"`
	XMin   float64      `json:"x_min,omitempty"`
	XMax   float64      `json:"x_max,omitempty"`
	Series []PlotSeries `json:"series"`
}

type PlotSeries struct {
	Name    string      `json:"name"`
	Color   string      `json:"color,omitempty"` // see ParseColor; "none" is not allowed for series
	Points  []PlotPoint `json:"points,omitempty"`
	Formula string      `json:"formula,omitempty"` // reactive expression in variable "x" plus panel state
	Samples int         `json:"samples,omitempty"`
}

type PlotPoint struct {
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Label string  `json:"label,omitempty"`
}

// CanvasSpec defines a 2D vector graphic scene rendered natively via Gio paths.
type CanvasSpec struct {
	Width  float64       `json:"width"`
	Height float64       `json:"height"`
	Shapes []CanvasShape `json:"shapes"`
}

// CanvasShape supports static coordinates or reactive expression strings (XExpr, etc.).
type CanvasShape struct {
	Kind   string       `json:"kind"` // rect | circle | line | bezier | polygon | text
	X      float64      `json:"x,omitempty"`
	Y      float64      `json:"y,omitempty"`
	W      float64      `json:"w,omitempty"`
	H      float64      `json:"h,omitempty"`
	R      float64      `json:"r,omitempty"`
	X2     float64      `json:"x2,omitempty"`
	Y2     float64      `json:"y2,omitempty"`
	CX1    float64      `json:"cx1,omitempty"`
	CY1    float64      `json:"cy1,omitempty"`
	CX2    float64      `json:"cx2,omitempty"`
	CY2    float64      `json:"cy2,omitempty"`
	XExpr  string       `json:"x_expr,omitempty"`
	YExpr  string       `json:"y_expr,omitempty"`
	WExpr  string       `json:"w_expr,omitempty"`
	HExpr  string       `json:"h_expr,omitempty"`
	RExpr  string       `json:"r_expr,omitempty"`
	Points [][2]float64 `json:"points,omitempty"`
	Fill   string       `json:"fill,omitempty"`   // see ParseColor
	Stroke string       `json:"stroke,omitempty"` // see ParseColor
	Width  float64      `json:"stroke_width,omitempty"`
	Text   string       `json:"text,omitempty"`
}

// ColorKind classifies a parsed color string.
type ColorKind int

const (
	ColorUnset ColorKind = iota // empty string: the renderer's default applies
	ColorNone                   // "none" or "transparent": paint nothing
	ColorRGBA                   // hex or named color, see Color.RGBA
	ColorTone                   // theme tone name, see Color.Tone
)

// Color is a parsed color specification.
type Color struct {
	Kind ColorKind
	RGBA color.NRGBA // set for ColorRGBA
	Tone string      // set for ColorTone (lowercase tone name)
}

// ColorTones are the theme tone names accepted as colors.
var ColorTones = []string{"neutral", "muted", "info", "good", "warn", "danger", "violet"}

// namedColors is the small set of CSS named colors accepted by ParseColor,
// with their CSS values.
var namedColors = map[string]color.NRGBA{
	"black":   {0x00, 0x00, 0x00, 0xff},
	"white":   {0xff, 0xff, 0xff, 0xff},
	"gray":    {0x80, 0x80, 0x80, 0xff},
	"grey":    {0x80, 0x80, 0x80, 0xff},
	"silver":  {0xc0, 0xc0, 0xc0, 0xff},
	"red":     {0xff, 0x00, 0x00, 0xff},
	"maroon":  {0x80, 0x00, 0x00, 0xff},
	"orange":  {0xff, 0xa5, 0x00, 0xff},
	"yellow":  {0xff, 0xff, 0x00, 0xff},
	"olive":   {0x80, 0x80, 0x00, 0xff},
	"lime":    {0x00, 0xff, 0x00, 0xff},
	"green":   {0x00, 0x80, 0x00, 0xff},
	"teal":    {0x00, 0x80, 0x80, 0xff},
	"cyan":    {0x00, 0xff, 0xff, 0xff},
	"aqua":    {0x00, 0xff, 0xff, 0xff},
	"blue":    {0x00, 0x00, 0xff, 0xff},
	"navy":    {0x00, 0x00, 0x80, 0xff},
	"purple":  {0x80, 0x00, 0x80, 0xff},
	"magenta": {0xff, 0x00, 0xff, 0xff},
	"fuchsia": {0xff, 0x00, 0xff, 0xff},
	"pink":    {0xff, 0xc0, 0xcb, 0xff},
	"brown":   {0xa5, 0x2a, 0x2a, 0xff},
}

// NamedColors returns the accepted CSS color names in sorted order.
func NamedColors() []string {
	return sortedKeys(namedColors)
}

func colorFormatsHint() string {
	return fmt.Sprintf("use #RGB, #RRGGBB, #RRGGBBAA, none, transparent, a tone (%s), or a named color (%s)",
		strings.Join(ColorTones, ", "), strings.Join(NamedColors(), ", "))
}

// ParseColor parses a visual color string. Accepted forms (case-insensitive,
// surrounding spaces ignored) are #RGB, #RRGGBB, #RRGGBBAA, none or
// transparent (paint nothing), the tones in ColorTones, and the CSS names in
// NamedColors. The empty string parses as ColorUnset.
func ParseColor(raw string) (Color, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case s == "":
		return Color{Kind: ColorUnset}, nil
	case s == "none" || s == "transparent":
		return Color{Kind: ColorNone}, nil
	case strings.HasPrefix(s, "#"):
		hex := s[1:]
		var digits [8]uint8
		if len(hex) != 3 && len(hex) != 6 && len(hex) != 8 {
			break
		}
		ok := true
		for i := 0; i < len(hex); i++ {
			d, valid := hexDigit(hex[i])
			if !valid {
				ok = false
				break
			}
			digits[i] = d
		}
		if !ok {
			break
		}
		c := color.NRGBA{A: 0xff}
		switch len(hex) {
		case 3:
			c.R, c.G, c.B = digits[0]*17, digits[1]*17, digits[2]*17
		default:
			c.R, c.G, c.B = digits[0]<<4|digits[1], digits[2]<<4|digits[3], digits[4]<<4|digits[5]
			if len(hex) == 8 {
				c.A = digits[6]<<4 | digits[7]
			}
		}
		return Color{Kind: ColorRGBA, RGBA: c}, nil
	default:
		if c, ok := namedColors[s]; ok {
			return Color{Kind: ColorRGBA, RGBA: c}, nil
		}
		for _, tone := range ColorTones {
			if s == tone {
				return Color{Kind: ColorTone, Tone: tone}, nil
			}
		}
	}
	return Color{}, fmt.Errorf("unsupported color %q; %s", raw, colorFormatsHint())
}

func hexDigit(c byte) (uint8, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	}
	return 0, false
}

// DecisionQuestion represents one interactive input inside a blocking decision_prompt.
type DecisionQuestion struct {
	ID          string   `json:"id"`
	Prompt      string   `json:"prompt"`
	Kind        string   `json:"kind"` // single_choice | multi_choice | text | slider
	Options     []Option `json:"options,omitempty"`
	Min         float64  `json:"min,omitempty"`
	Max         float64  `json:"max,omitempty"`
	Step        float64  `json:"step,omitempty"`
	Unit        string   `json:"unit,omitempty"`
	Default     any      `json:"default,omitempty"`
	Placeholder string   `json:"placeholder,omitempty"`
}

// DecisionSpec is the schema for the blocking decision_prompt tool.
type DecisionSpec struct {
	Title           string             `json:"title"`
	Context         string             `json:"context"`
	Visual          *VisualPanel       `json:"visual,omitempty"`
	Questions       []DecisionQuestion `json:"questions"`
	AllowCustomNote bool               `json:"allow_custom_note,omitempty"`
}

// QuizQuestion is one item in the optional post-task comprehension quiz on Finished.
type QuizQuestion struct {
	ID          string   `json:"id"`
	Prompt      string   `json:"prompt"`
	Options     []Option `json:"options"`
	CorrectID   string   `json:"correct_id"`
	Explanation string   `json:"explanation"`
}

// QuizSpec defines the optional comprehension quiz presented when a task finishes.
type QuizSpec struct {
	Title     string         `json:"title"`
	Intro     string         `json:"intro,omitempty"`
	Questions []QuizQuestion `json:"questions"`
}

// Blank reports whether q has nothing to show. Models that fill in every field
// send such a quiz when they have none.
func (q *QuizSpec) Blank() bool {
	if strings.TrimSpace(q.Title) != "" {
		return false
	}
	for _, item := range q.Questions {
		if strings.TrimSpace(item.Prompt) != "" {
			return false
		}
	}
	return true
}

// ValidateVisualPanel checks a present_visual / decision_prompt panel before
// it is shown and normalizes some fields in place (trimmed IDs and binds,
// canonical graph direction, default canvas size, clamped sample counts). It
// enforces structural and size limits so the work needed to render one frame
// of a panel is bounded, checks expression syntax and builtin arities, and
// rejects expressions that reference undefined variables, computed variables
// that depend on themselves, state/computed/bind keys that expressions cannot
// name, and unsupported color strings. Error messages name the offending
// field and say how to fix it.
func ValidateVisualPanel(p *VisualPanel) error {
	if p == nil {
		return errors.New("visual panel is nil")
	}
	if strings.TrimSpace(p.Title) == "" {
		return errors.New("visual panel title must be non-empty")
	}
	p.ID = strings.TrimSpace(p.ID)
	v := &panelValidator{binds: make(map[string]bool)}
	v.addTemplates("panel", "title", p.Title)
	v.addTemplates("panel", "subtitle", p.Subtitle)
	count := 0
	if err := v.validateNode(&p.Root, 0, &count, "root"); err != nil {
		return err
	}

	if len(p.Computed) > MaxComputedVars {
		return fmt.Errorf("computed variable count %d exceeds %d", len(p.Computed), MaxComputedVars)
	}
	for _, k := range sortedKeys(p.State) {
		if err := checkIdentifier("state key", k); err != nil {
			return err
		}
	}
	computedKeys := sortedKeys(p.Computed)
	for _, k := range computedKeys {
		if err := checkIdentifier("computed variable name", k); err != nil {
			return err
		}
		if _, clash := p.State[k]; clash {
			return fmt.Errorf("computed variable %q has the same name as a state key; rename one of them so controls and expressions refer to a single value", k)
		}
		if v.binds[k] {
			return fmt.Errorf("computed variable %q has the same name as a control's bind; rename one of them so controls and expressions refer to a single value", k)
		}
		if err := ValidateExpr(p.Computed[k]); err != nil {
			return fmt.Errorf("computed expression %q invalid: %w", k, err)
		}
	}
	if _, err := computedOrder(p.Computed); err != nil {
		return err
	}

	defined := make(map[string]bool, len(p.State)+len(p.Computed)+len(v.binds))
	for k := range p.State {
		defined[k] = true
	}
	for k := range p.Computed {
		defined[k] = true
	}
	for k := range v.binds {
		defined[k] = true
	}
	for _, k := range computedKeys {
		if err := checkReferences(fmt.Sprintf("computed %q", k), p.Computed[k], defined, false); err != nil {
			return err
		}
	}
	for _, ref := range v.refs {
		err := ValidateExpr(ref.expr)
		if err != nil {
			err = fmt.Errorf("%s is invalid: %w", ref.where, err)
		} else {
			err = checkReferences(ref.where, ref.expr, defined, ref.allowX)
		}
		if err != nil && ref.placeholder {
			return fmt.Errorf("%w (to show {{ as literal text instead, write \\{{)", err)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// panelValidator collects bind keys and expression references while walking
// a panel tree so cross-references can be checked once the walk is complete.
type panelValidator struct {
	binds map[string]bool
	refs  []exprRef
}

type exprRef struct {
	where       string // human-readable location used in error messages
	expr        string
	allowX      bool // plot series formulas may reference the sample variable x
	placeholder bool // a {{expr}} in text, which can be escaped instead
}

func (v *panelValidator) addExpr(where, expr string, allowX bool) {
	v.refs = append(v.refs, exprRef{where: where, expr: expr, allowX: allowX})
}

// addTemplates records every {{expr}} placeholder in text. Placeholders are
// always evaluated, so their syntax and variables are validated like any
// other expression; errors point out the \{{ escape for literal braces.
func (v *panelValidator) addTemplates(where, field, text string) {
	forEachTemplateExpr(text, func(expr string) {
		v.refs = append(v.refs, exprRef{where: fmt.Sprintf("%s %s placeholder {{%s}}", where, field, expr), expr: expr, placeholder: true})
	})
}

func (v *panelValidator) addBind(what, bind string) error {
	if err := checkIdentifier(what, bind); err != nil {
		return err
	}
	v.binds[bind] = true
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// isExprIdentifier reports whether name can be referenced as a variable in an
// expression: an ASCII letter or underscore followed by ASCII letters,
// digits, underscores, or dots, and not the literal true or false.
func isExprIdentifier(name string) bool {
	if name == "" || name == "true" || name == "false" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
		case i > 0 && (c >= '0' && c <= '9' || c == '.'):
		default:
			return false
		}
	}
	return true
}

func checkIdentifier(what, name string) error {
	if isExprIdentifier(name) {
		return nil
	}
	var sb strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '.':
			sb.WriteByte(c)
		default:
			sb.WriteByte('_')
		}
	}
	suggestion := sb.String()
	if suggestion == "" || suggestion[0] >= '0' && suggestion[0] <= '9' || suggestion[0] == '.' || suggestion == "true" || suggestion == "false" {
		suggestion = "v_" + suggestion
	}
	return fmt.Errorf("%s %q is not a valid expression identifier; use only ASCII letters, digits, underscores, and dots, starting with a letter or underscore, and not true or false (for example %q)", what, name, suggestion)
}

func checkReferences(where, expr string, defined map[string]bool, allowX bool) error {
	vars, err := exprVars(expr)
	if err != nil {
		return fmt.Errorf("%s is invalid: %w", where, err)
	}
	for _, name := range vars {
		if defined[name] || (allowX && name == "x") {
			continue
		}
		if name == "x" {
			return fmt.Errorf("%s references undefined variable \"x\"; x is only defined inside plot series formulas, so add x to state or computed to use it here", where)
		}
		known := sortedKeys(defined)
		if allowX {
			known = append(known, "x")
			sort.Strings(known)
		}
		list := "none"
		if len(known) > 0 {
			if len(known) > 24 {
				known = append(known[:24], "...")
			}
			list = strings.Join(known, ", ")
		}
		return fmt.Errorf("%s references undefined variable %q; add %q to state or computed, bind a control to it, or use a defined variable (defined: %s)", where, name, name, list)
	}
	return nil
}

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func validateSliderRange(owner string, minV, maxV, stepV float64) error {
	if !isFinite(minV) || !isFinite(maxV) || !isFinite(stepV) {
		return fmt.Errorf("slider %q min/max/step must be finite numbers", owner)
	}
	if maxV <= minV || !isFinite(maxV-minV) {
		return fmt.Errorf("slider %q requires finite min < max (got min=%v, max=%v)", owner, minV, maxV)
	}
	if stepV < 0 {
		return fmt.Errorf("slider %q step must be >= 0 (got %v)", owner, stepV)
	}
	return nil
}

func (v *panelValidator) validateNode(n *UINode, depth int, count *int, path string) error {
	if depth > MaxVisualDepth {
		return fmt.Errorf("visual tree depth exceeds %d", MaxVisualDepth)
	}
	*count++
	if *count > MaxVisualNodes {
		return fmt.Errorf("visual tree node count exceeds %d", MaxVisualNodes)
	}
	switch n.Type {
	case "vstack", "hstack", "grid", "card", "text", "metric", "callout", "table", "diff",
		"slider", "toggle", "select", "checkbox_group", "text_input", "graph", "plot", "canvas":
	default:
		return fmt.Errorf("%s has unsupported type %q (expected vstack, hstack, grid, card, text, metric, callout, table, diff, slider, toggle, select, checkbox_group, text_input, graph, plot, or canvas)", path, n.Type)
	}
	where := fmt.Sprintf("%s (%s)", path, n.Type)
	v.addTemplates(where, "title", n.Title)
	v.addTemplates(where, "label", n.Label)
	v.addTemplates(where, "text", n.Text)
	v.addTemplates(where, "value", n.Value)

	switch n.Type {
	case "slider", "toggle", "select", "checkbox_group", "text_input":
		n.Bind = strings.TrimSpace(n.Bind)
		if n.Bind == "" {
			return fmt.Errorf("%s control requires a non-empty bind state key", n.Type)
		}
		if err := v.addBind(where+" bind", n.Bind); err != nil {
			return err
		}
	}

	if n.Type == "slider" {
		if err := validateSliderRange(n.Bind, n.Min, n.Max, n.Step); err != nil {
			return err
		}
	}

	if n.Type == "select" || n.Type == "checkbox_group" {
		if len(n.Options) == 0 {
			return fmt.Errorf("%s control %q requires at least one option", n.Type, n.Bind)
		}
		if err := validateOptions(n.Bind, n.Options); err != nil {
			return err
		}
	}

	if n.Type == "table" {
		if len(n.Columns) > MaxTableCols {
			return fmt.Errorf("table column count exceeds %d", MaxTableCols)
		}
		if len(n.Rows) > MaxTableRows {
			return fmt.Errorf("table row count exceeds %d", MaxTableRows)
		}
		for ci, col := range n.Columns {
			v.addTemplates(where, fmt.Sprintf("columns[%d]", ci), col)
		}
		for rIdx, row := range n.Rows {
			if len(row) > MaxTableCols {
				return fmt.Errorf("table row %d cell count exceeds %d", rIdx+1, MaxTableCols)
			}
			for ci, cell := range row {
				v.addTemplates(where, fmt.Sprintf("rows[%d][%d]", rIdx, ci), cell)
			}
		}
	}

	if n.Type == "diff" && len(n.DiffLines) > MaxDiffLines {
		return fmt.Errorf("diff line count exceeds %d", MaxDiffLines)
	}

	if n.Type == "graph" {
		if n.Graph == nil || len(n.Graph.Nodes) == 0 {
			return fmt.Errorf("%s needs a graph object with at least one entry in nodes", where)
		}
		if len(n.Graph.Nodes) > MaxGraphNodes {
			return fmt.Errorf("graph node count exceeds %d", MaxGraphNodes)
		}
		if len(n.Graph.Edges) > MaxGraphEdges {
			return fmt.Errorf("graph edge count exceeds %d", MaxGraphEdges)
		}
		dir := strings.ToUpper(strings.TrimSpace(n.Graph.Direction))
		switch dir {
		case "", "TB", "TD":
			if dir == "TD" {
				n.Graph.Direction = "TB"
			} else {
				n.Graph.Direction = dir
			}
		case "LR":
			n.Graph.Direction = "LR"
		default:
			return fmt.Errorf("unsupported graph direction %q (expected TB or LR)", n.Graph.Direction)
		}
		n.Graph.SelectBind = strings.TrimSpace(n.Graph.SelectBind)
		if n.Graph.SelectBind != "" {
			if err := v.addBind(where+" select_bind", n.Graph.SelectBind); err != nil {
				return err
			}
		}
		nodeIDs := make(map[string]bool, len(n.Graph.Nodes))
		for i := range n.Graph.Nodes {
			gn := &n.Graph.Nodes[i]
			gn.ID = strings.TrimSpace(gn.ID)
			gn.Label = strings.TrimSpace(gn.Label)
			if gn.ID == "" {
				return fmt.Errorf("graph node %d id must be non-empty", i+1)
			}
			if gn.Label == "" {
				gn.Label = gn.ID
			}
			if nodeIDs[gn.ID] {
				return fmt.Errorf("duplicate graph node id %q", gn.ID)
			}
			nodeIDs[gn.ID] = true
			nodeWhere := fmt.Sprintf("%s graph node %q", where, gn.ID)
			v.addTemplates(nodeWhere, "label", gn.Label)
			v.addTemplates(nodeWhere, "subtitle", gn.Subtitle)
			if strings.TrimSpace(gn.Highlight) != "" {
				if err := ValidateExpr(gn.Highlight); err != nil {
					return fmt.Errorf("graph node %q highlight expression invalid: %w", gn.ID, err)
				}
				v.addExpr(nodeWhere+" highlight", gn.Highlight, false)
			}
		}
		for i := range n.Graph.Edges {
			ge := &n.Graph.Edges[i]
			ge.From = strings.TrimSpace(ge.From)
			ge.To = strings.TrimSpace(ge.To)
			for _, id := range []string{ge.From, ge.To} {
				if !nodeIDs[id] {
					return fmt.Errorf("graph edge %d (%q -> %q) references unknown node id %q; add a node with that id, or correct the edge", i+1, ge.From, ge.To, id)
				}
			}
			edgeWhere := fmt.Sprintf("%s graph edge %d (%s -> %s)", where, i+1, ge.From, ge.To)
			v.addTemplates(edgeWhere, "label", ge.Label)
			if strings.TrimSpace(ge.Highlight) != "" {
				if err := ValidateExpr(ge.Highlight); err != nil {
					return fmt.Errorf("graph edge %d highlight expression invalid: %w", i+1, err)
				}
				v.addExpr(edgeWhere+" highlight", ge.Highlight, false)
			}
		}
	}

	if n.Type == "plot" {
		if n.Plot == nil || len(n.Plot.Series) == 0 {
			return fmt.Errorf("%s needs a plot object with at least one entry in series", where)
		}
		kind := strings.ToLower(strings.TrimSpace(n.Plot.Kind))
		switch kind {
		case "", "line", "bar", "scatter":
			if kind == "" {
				kind = "line"
			}
			n.Plot.Kind = kind
		default:
			return fmt.Errorf("plot kind %q is not supported (expected line, bar, or scatter)", n.Plot.Kind)
		}
		if len(n.Plot.Series) > MaxPlotSeries {
			return fmt.Errorf("plot series count exceeds %d", MaxPlotSeries)
		}
		if !isFinite(n.Plot.XMin) || !isFinite(n.Plot.XMax) {
			return errors.New("plot x_min/x_max must be finite")
		}
		v.addTemplates(where, "plot title", n.Plot.Title)
		v.addTemplates(where, "plot x_label", n.Plot.XLabel)
		v.addTemplates(where, "plot y_label", n.Plot.YLabel)
		for i := range n.Plot.Series {
			s := &n.Plot.Series[i]
			if s.Samples > MaxPlotSamples {
				s.Samples = MaxPlotSamples
			}
			if len(s.Points) > MaxPlotPoints {
				return fmt.Errorf("plot series %q point count exceeds %d", s.Name, MaxPlotPoints)
			}
			if strings.TrimSpace(s.Formula) == "" && len(s.Points) == 0 {
				return fmt.Errorf("plot series %q requires either formula or points", s.Name)
			}
			if strings.TrimSpace(s.Formula) != "" {
				if err := ValidateExpr(s.Formula); err != nil {
					return fmt.Errorf("plot series %q formula invalid: %w", s.Name, err)
				}
				v.addExpr(fmt.Sprintf("%s plot series %q formula", where, s.Name), s.Formula, true)
			}
			for pi, pt := range s.Points {
				if !isFinite(pt.X) || !isFinite(pt.Y) {
					return fmt.Errorf("plot series %q point %d has non-finite coordinate", s.Name, pi+1)
				}
			}
			c, err := ParseColor(s.Color)
			if err != nil {
				return fmt.Errorf("plot series %q color: %w", s.Name, err)
			}
			if c.Kind == ColorNone || (c.Kind == ColorRGBA && c.RGBA.A == 0) {
				return fmt.Errorf("plot series %q color %q would hide the series; omit color for the default palette or %s", s.Name, s.Color, colorFormatsHint())
			}
		}
	}

	if n.Type == "canvas" {
		if n.Canvas == nil {
			return fmt.Errorf("%s needs a canvas object with width, height, and shapes", where)
		}
		if len(n.Canvas.Shapes) > MaxCanvasShapes {
			return fmt.Errorf("canvas shape count exceeds %d", MaxCanvasShapes)
		}
		if !isFinite(n.Canvas.Width) || !isFinite(n.Canvas.Height) {
			return errors.New("canvas width and height must be finite")
		}
		if n.Canvas.Width <= 0 {
			n.Canvas.Width = 600
		}
		if n.Canvas.Height <= 0 {
			n.Canvas.Height = 320
		}
		if n.Canvas.Width > MaxCanvasDim || n.Canvas.Height > MaxCanvasDim {
			return fmt.Errorf("canvas dimensions (%vx%v) exceed maximum %d", n.Canvas.Width, n.Canvas.Height, MaxCanvasDim)
		}
		for i := range n.Canvas.Shapes {
			sh := &n.Canvas.Shapes[i]
			sh.Kind = strings.ToLower(strings.TrimSpace(sh.Kind))
			switch sh.Kind {
			case "rect", "circle", "line", "bezier", "polygon", "text":
			default:
				return fmt.Errorf("canvas shape %d has unsupported kind %q (expected rect, circle, line, bezier, polygon, or text)", i+1, sh.Kind)
			}
			if len(sh.Points) > MaxPolygonPoints {
				return fmt.Errorf("canvas polygon point count exceeds %d", MaxPolygonPoints)
			}
			for _, coord := range []float64{sh.X, sh.Y, sh.W, sh.H, sh.R, sh.X2, sh.Y2, sh.CX1, sh.CY1, sh.CX2, sh.CY2, sh.Width} {
				if !isFinite(coord) {
					return fmt.Errorf("canvas shape %d has non-finite numeric coordinate", i+1)
				}
			}
			for _, pt := range sh.Points {
				if !isFinite(pt[0]) || !isFinite(pt[1]) {
					return fmt.Errorf("canvas shape %d has non-finite polygon point", i+1)
				}
			}
			shapeWhere := fmt.Sprintf("%s canvas shape %d (%s)", where, i+1, sh.Kind)
			for _, field := range []struct{ name, expr string }{
				{"x_expr", sh.XExpr}, {"y_expr", sh.YExpr}, {"w_expr", sh.WExpr}, {"h_expr", sh.HExpr}, {"r_expr", sh.RExpr},
			} {
				if strings.TrimSpace(field.expr) != "" {
					if err := ValidateExpr(field.expr); err != nil {
						return fmt.Errorf("canvas shape %d reactive expression invalid: %w", i+1, err)
					}
					v.addExpr(shapeWhere+" "+field.name, field.expr, false)
				}
			}
			v.addTemplates(shapeWhere, "text", sh.Text)
			if _, err := ParseColor(sh.Fill); err != nil {
				return fmt.Errorf("canvas shape %d fill: %w", i+1, err)
			}
			if _, err := ParseColor(sh.Stroke); err != nil {
				return fmt.Errorf("canvas shape %d stroke: %w", i+1, err)
			}
		}
	}

	for i := range n.Children {
		if err := v.validateNode(&n.Children[i], depth+1, count, fmt.Sprintf("%s.children[%d]", path, i)); err != nil {
			return err
		}
	}
	return nil
}

// ValidateDecisionSpec validates a blocking decision_prompt payload.
func ValidateDecisionSpec(d *DecisionSpec) error {
	if d == nil {
		return errors.New("decision spec is nil")
	}
	if strings.TrimSpace(d.Title) == "" {
		return errors.New("decision title must be non-empty")
	}
	if len(d.Questions) == 0 {
		return errors.New("decision must include at least one question")
	}
	if len(d.Questions) > MaxQuizQuestions {
		return fmt.Errorf("decision question count exceeds %d", MaxQuizQuestions)
	}
	seen := make(map[string]bool)
	for i := range d.Questions {
		q := &d.Questions[i]
		q.ID = strings.TrimSpace(q.ID)
		if q.ID == "" {
			q.ID = fmt.Sprintf("q%d", i+1)
		}
		if seen[q.ID] {
			return fmt.Errorf("duplicate question id %q", q.ID)
		}
		seen[q.ID] = true
		if strings.TrimSpace(q.Prompt) == "" {
			return fmt.Errorf("question %q prompt must be non-empty", q.ID)
		}
		switch q.Kind {
		case "single_choice":
			if len(q.Options) == 0 {
				return fmt.Errorf("choice question %q requires options", q.ID)
			}
			if err := validateOptions(q.ID, q.Options); err != nil {
				return err
			}
			if q.Default != nil {
				defStr, ok := q.Default.(string)
				if !ok {
					return fmt.Errorf("single_choice question %q default must be an option id string", q.ID)
				}
				defStr = strings.TrimSpace(defStr)
				if defStr == "" {
					q.Default = nil
				} else {
					matched, ok := matchOptionID(q.Options, defStr)
					if !ok {
						return fmt.Errorf("single_choice question %q default %q does not match any option", q.ID, defStr)
					}
					q.Default = matched
				}
			}
		case "multi_choice":
			if len(q.Options) == 0 {
				return fmt.Errorf("choice question %q requires options", q.ID)
			}
			if err := validateOptions(q.ID, q.Options); err != nil {
				return err
			}
			if q.Default != nil {
				normList, err := normalizeMultiChoiceDefault(q.ID, q.Options, q.Default)
				if err != nil {
					return err
				}
				q.Default = normList
			}
		case "slider":
			if err := validateSliderRange(q.ID, q.Min, q.Max, q.Step); err != nil {
				return err
			}
			if q.Default != nil {
				defVal, err := toFloat(q.Default)
				if err != nil || !isFinite(defVal) {
					return fmt.Errorf("slider question %q default must be a finite number", q.ID)
				}
				if _, isBool := q.Default.(bool); isBool {
					return fmt.Errorf("slider question %q default must be numeric, got bool", q.ID)
				}
				if defVal < q.Min || defVal > q.Max {
					return fmt.Errorf("slider question %q default %v outside [%v, %v]", q.ID, defVal, q.Min, q.Max)
				}
				q.Default = defVal
			}
		case "text":
			if q.Default != nil {
				if _, ok := q.Default.(string); !ok {
					return fmt.Errorf("text question %q default must be a string", q.ID)
				}
			}
		default:
			return fmt.Errorf("question %q has unsupported kind %q (expected single_choice, multi_choice, slider, or text)", q.ID, q.Kind)
		}
	}
	if d.Visual != nil {
		if err := ValidateVisualPanel(d.Visual); err != nil {
			return fmt.Errorf("embedded visual invalid: %w", err)
		}
		if d.Visual.ID == "" {
			d.Visual.ID = "decision-visual"
		}
	}
	return nil
}

// ValidateQuizSpec validates an optional post-task comprehension quiz payload.
func ValidateQuizSpec(q *QuizSpec) error {
	if q == nil {
		return errors.New("quiz spec is nil")
	}
	if strings.TrimSpace(q.Title) == "" {
		return errors.New("quiz title must be non-empty")
	}
	if len(q.Questions) == 0 {
		return errors.New("quiz must include at least one question")
	}
	if len(q.Questions) > MaxQuizQuestions {
		return fmt.Errorf("quiz question count exceeds %d", MaxQuizQuestions)
	}
	seen := make(map[string]bool, len(q.Questions))
	for i := range q.Questions {
		item := &q.Questions[i]
		item.ID = strings.TrimSpace(item.ID)
		if item.ID == "" {
			item.ID = fmt.Sprintf("q%d", i+1)
		}
		if seen[item.ID] {
			return fmt.Errorf("duplicate quiz question id %q", item.ID)
		}
		seen[item.ID] = true
		if strings.TrimSpace(item.Prompt) == "" {
			return fmt.Errorf("quiz question %q prompt must be non-empty", item.ID)
		}
		if len(item.Options) == 0 {
			return fmt.Errorf("quiz question %q requires options", item.ID)
		}
		if err := validateOptions(item.ID, item.Options); err != nil {
			return err
		}
		correct := strings.TrimSpace(item.CorrectID)
		if correct == "" {
			return fmt.Errorf("quiz question %q correct_id must be non-empty", item.ID)
		}
		matched, ok := matchOptionID(item.Options, correct)
		if !ok {
			return fmt.Errorf("quiz question %q correct_id %q does not match any option id", item.ID, item.CorrectID)
		}
		item.CorrectID = matched
	}
	return nil
}

func validateOptions(ownerID string, opts []Option) error {
	if len(opts) > MaxOptions {
		return fmt.Errorf("question %q option count exceeds %d", ownerID, MaxOptions)
	}
	seen := make(map[string]bool, len(opts))
	for i := range opts {
		opts[i].Label = strings.TrimSpace(opts[i].Label)
		opts[i].ID = strings.TrimSpace(opts[i].ID)
		if opts[i].Label == "" && opts[i].ID == "" {
			return fmt.Errorf("question %q option %d must have a non-empty label", ownerID, i+1)
		}
		if opts[i].ID == "" {
			opts[i].ID = fmt.Sprintf("opt_%d", i+1)
		}
		if opts[i].Label == "" {
			opts[i].Label = opts[i].ID
		}
		if seen[opts[i].ID] {
			return fmt.Errorf("question %q has duplicate option id %q", ownerID, opts[i].ID)
		}
		seen[opts[i].ID] = true
	}
	return nil
}

func matchOptionID(opts []Option, raw string) (string, bool) {
	for _, opt := range opts {
		if opt.ID == raw {
			return opt.ID, true
		}
	}
	for _, opt := range opts {
		if strings.EqualFold(opt.ID, raw) || strings.EqualFold(opt.Label, raw) {
			return opt.ID, true
		}
	}
	return "", false
}

func normalizeMultiChoiceDefault(ownerID string, opts []Option, def any) ([]string, error) {
	var items []string
	switch v := def.(type) {
	case []string:
		items = v
	case []any:
		for _, elem := range v {
			s, ok := elem.(string)
			if !ok {
				return nil, fmt.Errorf("multi_choice question %q default elements must be strings", ownerID)
			}
			items = append(items, s)
		}
	case string:
		if strings.TrimSpace(v) != "" {
			items = []string{v}
		}
	default:
		return nil, fmt.Errorf("multi_choice question %q default must be an array of option id strings", ownerID)
	}
	seen := make(map[string]bool, len(items))
	var out []string
	for _, raw := range items {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		matched, ok := matchOptionID(opts, raw)
		if !ok {
			return nil, fmt.Errorf("multi_choice question %q default %q does not match any option", ownerID, raw)
		}
		if !seen[matched] {
			seen[matched] = true
			out = append(out, matched)
		}
	}
	return out, nil
}
