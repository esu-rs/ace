package hitl

import (
	"errors"
	"fmt"
	"image/color"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestExprCacheReusesCompiledExpressions(t *testing.T) {
	first, err := compileExpr("cache_probe_a * 2 + 1")
	if err != nil {
		t.Fatal(err)
	}
	again, _ := compileExpr("  cache_probe_a * 2 + 1\t")
	if first != again {
		t.Fatal("the same expression text (modulo surrounding space) must reuse one compiled AST")
	}
	if _, err := EvalNumber("cache_probe_a * 2 + 1", map[string]any{"cache_probe_a": 3.0}); err != nil {
		t.Fatal(err)
	}
	if third, _ := compileExpr("cache_probe_a * 2 + 1"); third != first {
		t.Fatal("evaluation must use the cached AST")
	}
	if got := strings.Join(first.vars, ","); got != "cache_probe_a" {
		t.Fatalf("cached variable list = %q", got)
	}

	_, errA := compileExpr("cache_probe_b +")
	_, errB := compileExpr("cache_probe_b +")
	if errA == nil || errA != errB {
		t.Fatalf("parse errors must be cached too: %v, %v", errA, errB)
	}

	// The cache stays bounded however many distinct expressions are seen, and
	// an expression in steady use survives generation turnover.
	hot := "cache_probe_hot + 1"
	hotExpr, _ := compileExpr(hot)
	for i := range 5 * exprCacheGeneration {
		if _, err := compileExpr(fmt.Sprintf("cache_fill_%d + 1", i)); err != nil {
			t.Fatal(err)
		}
		if i%(exprCacheGeneration/2) == 0 {
			if e, _ := compileExpr(hot); e != hotExpr {
				t.Fatal("an expression in steady use was evicted")
			}
		}
	}
	if n := sharedExprCache.len(); n > 2*exprCacheGeneration {
		t.Fatalf("expression cache holds %d entries, bound is %d", n, 2*exprCacheGeneration)
	}
}

func TestExprCacheConcurrentUse(t *testing.T) {
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 600 {
				k := (i + g*75) % 900
				expr := fmt.Sprintf("x * %d + 1", k)
				got, err := EvalNumber(expr, map[string]any{"x": 2.0})
				if err != nil || got != float64(2*k+1) {
					errs <- fmt.Errorf("%s = %v, %v", expr, got, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestInvalidMathYieldsNaN(t *testing.T) {
	for _, expr := range []string{
		"1/0", "-1/0", "0/0", "5%0", "sqrt(-1)", "log(0)", "log(-1)", "log10(0)", "log10(-5)",
		"(-8)^(1/3)", "pow(-8, 0.5)", "0^-1", "pow(0, -1)", "(0/0)^0", "min(1, 0/0)", "max(0/0, 1)", "clamp(0/0, 0, 1)",
		"clamp(1, 0/0, 2)", "abs(0/0)", "round(0/0)", "fmt(0/0, 1)",
	} {
		v, err := EvalExpr(expr, nil)
		if err != nil {
			t.Errorf("%s: unexpected error %v", expr, err)
			continue
		}
		if f, ok := v.(float64); !ok || !math.IsNaN(f) {
			t.Errorf("%s = %v, want NaN", expr, v)
		}
		if _, err := EvalNumber(expr, nil); err == nil {
			t.Errorf("EvalNumber(%s) must fail for a NaN result", expr)
		}
		if got := InterpolateTemplate("{{"+expr+"}}", nil); got != NonNumberMarker {
			t.Errorf("{{%s}} rendered %q, want %q", expr, got, NonNumberMarker)
		}
	}
	if v, _ := EvalExpr("exp(1000)", nil); !math.IsInf(v.(float64), 1) {
		t.Errorf("exp(1000) = %v, want +Inf", v)
	}
	if _, err := EvalNumber("exp(1000)", nil); err == nil {
		t.Error("EvalNumber must reject infinite results")
	}
	for expr, want := range map[string]float64{
		"7 % 3": 1, "-7 % 3": -1, "7.5 % 2": 1.5, "2^10": 1024, "sqrt(4)": 2, "log10(1000)": 3,
		"min(3, 1, 2)": 1, "max(3, 1, 2)": 3, "clamp(5, 0, 2)": 2, "1/4": 0.25,
	} {
		if got, err := EvalNumber(expr, nil); err != nil || math.Abs(got-want) > 1e-12 {
			t.Errorf("%s = %v, %v; want %v", expr, got, err, want)
		}
	}
}

func TestFormatNumber(t *testing.T) {
	cases := map[float64]string{
		0: "0", math.Copysign(0, -1): "0", 1: "1", -3: "-3", 1.5: "1.5", 1234.5678: "1234.57",
		0.5: "0.5", 0.004: "0.004", 0.012345: "0.0123", -0.0001: "-0.0001", 0.00042: "0.00042",
		0.00001234: "1.23e-05", 1e-300: "1e-300", 1e20: "1e+20", 2.0000000001: "2",
		0.1 + 0.2: "0.3", 999.999: "1000", 123456789012: "123456789012",
		10000000.01: "10000000.01", 500000000.4: "500000000.4", 1000000000.49: "1000000000.49",
		math.NaN(): NonNumberMarker, math.Inf(1): NonNumberMarker, math.Inf(-1): NonNumberMarker,
	}
	for v, want := range cases {
		if got := FormatNumber(v); got != want {
			t.Errorf("FormatNumber(%v) = %q, want %q", v, got, want)
		}
	}
	// No non-zero value ever renders as zero.
	for exp := -320; exp <= 300; exp++ {
		for _, mant := range []float64{1, 1.5, 4.99, 9.99} {
			v := mant * math.Pow(10, float64(exp))
			if v == 0 || math.IsInf(v, 0) {
				continue
			}
			for _, s := range []float64{v, -v} {
				got := FormatNumber(s)
				f, err := strconv.ParseFloat(got, 64)
				if err != nil || f == 0 {
					t.Fatalf("FormatNumber(%v) = %q renders as zero or unparsable", s, got)
				}
			}
		}
	}

	for expr, want := range map[string]string{
		"fmt(2, 1/3)":    "0.33",
		"fmt(0, -0.4)":   "0",
		"fmt(2, -0.001)": "0.00",
		"fmt(9, 1)":      "1.000000",
		"fmt(-1, 2.5)":   "2",
		"fmt(2, 1/0)":    NonNumberMarker,
		"'v=' + 1/0":     "v=" + NonNumberMarker,
		"'v=' + 0.004":   "v=0.004",
	} {
		v, err := EvalExpr(expr, nil)
		if err != nil || v != want {
			t.Errorf("%s = %v, %v; want %q", expr, v, err, want)
		}
	}
	if got := InterpolateTemplate("rate {{r}}/s, {{bad +}}", map[string]any{"r": 0.00042}); got != "rate 0.00042/s, {{bad +}}" {
		t.Errorf("interpolation = %q", got)
	}
}

// TestTemplateEscapesAndFailedPlaceholders checks that \{{ shows literal
// braces without evaluating them and that a placeholder that fails to
// evaluate is shown exactly as written, spaces included.
func TestTemplateEscapesAndFailedPlaceholders(t *testing.T) {
	vars := map[string]any{"a": 1.0}
	for in, want := range map[string]string{
		`ref: $\{{ github.ref }}`:     `ref: ${{ github.ref }}`,
		`image: \{{ .Values.image }}`: `image: {{ .Values.image }}`,
		`\{{a}} is {{a}}`:             `{{a}} is 1`,
		`{{ a + }} and {{ a }}`:       `{{ a + }} and 1`,
		`{{ missing }}`:               `{{ missing }}`,
		`a \ b {{a}}`:                 `a \ b 1`,
		`open {{ only`:                `open {{ only`,
		`open {{ and \{{ escaped`:     `open {{ and {{ escaped`,
		`\{{ and }}`:                  `{{ and }}`,
	} {
		if got := InterpolateTemplate(in, vars); got != want {
			t.Errorf("InterpolateTemplate(%q) = %q, want %q", in, got, want)
		}
	}
	var exprs []string
	forEachTemplateExpr(`$\{{ github.ref }} {{ a * 2 }} \{{x}} {{b}}`, func(e string) { exprs = append(exprs, e) })
	if !slices.Equal(exprs, []string{"a * 2", "b"}) {
		t.Errorf("placeholders = %q, want [a * 2 b]", exprs)
	}
}

func TestTruthy(t *testing.T) {
	var nilMap map[string]any
	var nilPtr *int
	cases := []struct {
		v    any
		want bool
	}{
		{nil, false}, {false, false}, {true, true},
		{0.0, false}, {math.NaN(), false}, {-0.5, true}, {math.Inf(1), true},
		{0, false}, {int64(3), true}, {float32(0), false},
		{"", false}, {"false", false}, {"0", false}, {"no", true}, {" ", true},
		{[]any{}, false}, {[]any{"a"}, true}, {[]string{}, false}, {[0]int{}, false},
		{map[string]any{}, false}, {nilMap, false}, {map[string]any{"a": 1}, true},
		{map[string]bool{"a": false}, false}, {map[string]bool{"a": false, "b": true}, true},
		{nilPtr, false},
	}
	for _, tc := range cases {
		if got := Truthy(tc.v); got != tc.want {
			t.Errorf("Truthy(%#v) = %v, want %v", tc.v, got, tc.want)
		}
	}

	vars := map[string]any{"empty": "", "list": []any{}, "full": []any{1.0}, "nan": math.NaN(), "checks": map[string]bool{"x": true}}
	for expr, want := range map[string]any{
		"empty ? 1 : 2":     2.0,
		"list ? 1 : 2":      2.0,
		"full ? 1 : 2":      1.0,
		"nan ? 1 : 2":       2.0,
		"if(checks, 1, 2)":  1.0,
		"!list":             true,
		"full && !empty":    true,
		"empty || nan":      false,
		"(0/0) ? 'y' : 'n'": "n",
	} {
		if got, err := EvalExpr(expr, vars); err != nil || got != want {
			t.Errorf("%s = %v, %v; want %v", expr, got, err, want)
		}
	}
}

func TestEvalComputedDependencyOrder(t *testing.T) {
	env, err := EvalComputed(map[string]any{"s": 1.0}, map[string]string{
		"a": "b + 1",
		"b": "c * 2",
		"c": "s + 1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if env["a"] != 5.0 || env["b"] != 4.0 || env["c"] != 2.0 {
		t.Fatalf("chained computed values = a:%v b:%v c:%v", env["a"], env["b"], env["c"])
	}

	env, err = EvalComputed(map[string]any{"s": 1.0}, map[string]string{
		"x": "y + 1",
		"y": "x + 1",
		"z": "x + 1",
		"w": "s * 10",
	})
	var cycle *ComputedCycleError
	if !errors.As(err, &cycle) || strings.Join(cycle.Cycle, " -> ") != "x -> y -> x" {
		t.Fatalf("expected the x/y cycle, got %v", err)
	}
	if !strings.Contains(err.Error(), "x -> y -> x") {
		t.Fatalf("cycle error should name the cycle: %v", err)
	}
	for _, k := range []string{"x", "y", "z"} {
		if _, ok := env[k]; ok {
			t.Fatalf("%s should be absent from the environment", k)
		}
	}
	if env["w"] != 10.0 || env["s"] != 1.0 {
		t.Fatalf("independent values must still resolve: %v", env)
	}

	env, err = EvalComputed(nil, map[string]string{"bad": "missing + 1", "dep": "bad * 2", "ok": "3"})
	if err == nil || !strings.Contains(err.Error(), `computed "bad"`) || !strings.Contains(err.Error(), `computed "dep"`) {
		t.Fatalf("failures should be reported per variable, got %v", err)
	}
	if env["ok"] != 3.0 {
		t.Fatalf("ok = %v", env["ok"])
	}
}

func TestParseColor(t *testing.T) {
	ok := map[string]Color{
		"":            {Kind: ColorUnset},
		" none ":      {Kind: ColorNone},
		"TRANSPARENT": {Kind: ColorNone},
		"#abc":        {Kind: ColorRGBA, RGBA: rgba(0xaa, 0xbb, 0xcc, 0xff)},
		"#A1B2C3":     {Kind: ColorRGBA, RGBA: rgba(0xa1, 0xb2, 0xc3, 0xff)},
		"#11223344":   {Kind: ColorRGBA, RGBA: rgba(0x11, 0x22, 0x33, 0x44)},
		"Navy":        {Kind: ColorRGBA, RGBA: rgba(0, 0, 0x80, 0xff)},
		"grey":        {Kind: ColorRGBA, RGBA: rgba(0x80, 0x80, 0x80, 0xff)},
		"good":        {Kind: ColorTone, Tone: "good"},
		"Violet":      {Kind: ColorTone, Tone: "violet"},
	}
	for in, want := range ok {
		if got, err := ParseColor(in); err != nil || got != want {
			t.Errorf("ParseColor(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, in := range []string{"#12", "#12345", "#1234567", "#ggg", "rgb(1,2,3)", "rebeccapurple", "#", "red!"} {
		_, err := ParseColor(in)
		if err == nil || !strings.Contains(err.Error(), "#RGB, #RRGGBB, #RRGGBBAA, none, transparent") || !strings.Contains(err.Error(), "navy") {
			t.Errorf("ParseColor(%q) error %v should list the accepted formats", in, err)
		}
	}
}

func validTestPanel(root UINode) *VisualPanel {
	return &VisualPanel{ID: "p", Title: "Panel", State: map[string]any{"k": 1.0}, Root: root}
}

func TestValidateVisualPanelReferences(t *testing.T) {
	metric := func(value string) UINode { return UINode{Type: "metric", Label: "m", Value: value} }
	plot := func(formula, color string) UINode {
		return UINode{Type: "plot", Plot: &PlotSpec{XMin: 0, XMax: 1, Series: []PlotSeries{{Name: "s", Formula: formula, Color: color}}}}
	}
	canvas := func(fill string) UINode {
		return UINode{Type: "canvas", Canvas: &CanvasSpec{Width: 100, Height: 100, Shapes: []CanvasShape{{Kind: "rect", W: 10, H: 10, Fill: fill}}}}
	}
	vstack := func(children ...UINode) UINode { return UINode{Type: "vstack", Children: children} }

	cases := []struct {
		name    string
		panel   *VisualPanel
		wantErr []string // substrings; nil means valid
	}{
		{"verbatim metric value", validTestPanel(metric("4-6")), nil},
		{"metric placeholder", validTestPanel(metric("{{k * 2}} ms")), nil},
		{"bind defines a variable", validTestPanel(vstack(UINode{Type: "slider", Bind: "speed", Min: 0, Max: 10}, metric("{{speed * 2}}"))), nil},
		{"graph select_bind defines a variable", validTestPanel(vstack(
			UINode{Type: "graph", Graph: &GraphSpec{SelectBind: "sel", Nodes: []GraphNode{{ID: "a", Label: "A"}}}},
			metric("{{sel}}"))), nil},
		{"x in a plot formula", validTestPanel(plot("x * k", "")), nil},
		{"plot colors", validTestPanel(vstack(plot("x", "#abc"), plot("x", "Navy"), plot("x", "good"))), nil},
		{"canvas none fill", validTestPanel(canvas("none")), nil},
		{"undefined in placeholder", validTestPanel(vstack(metric("ok"), metric("{{bar + 1}}"))),
			[]string{`root.children[1] (metric) value placeholder {{bar + 1}}`, `undefined variable "bar"`, `add "bar" to state or computed`, "defined: k"}},
		{"x outside plots", validTestPanel(metric("{{x}}")),
			[]string{`undefined variable "x"`, "only defined inside plot series formulas"}},
		{"bad placeholder syntax", validTestPanel(UINode{Type: "text", Text: "a {{1 +}} b"}), []string{"text placeholder", "is invalid", `write \{{`}},
		{"GitHub Actions expression", validTestPanel(UINode{Type: "text", Text: "ref: ${{ github.ref }}"}),
			[]string{`undefined variable "github.ref"`, `to show {{ as literal text instead, write \{{`}},
		{"escaped GitHub Actions expression", validTestPanel(UINode{Type: "text", Text: `ref: $\{{ github.ref }}`}), nil},
		{"escaped Helm template in a table", validTestPanel(UINode{Type: "table", Columns: []string{"key"}, Rows: [][]string{{`\{{ .Values.image }}`}}}), nil},
		{"computed shadows a bind", &VisualPanel{Title: "t", Computed: map[string]string{"speed": "3"}, Root: vstack(UINode{Type: "slider", Bind: "speed", Min: 0, Max: 10}, metric("{{speed}}"))},
			[]string{`computed variable "speed" has the same name as a control's bind`}},
		{"computed shadows a graph select_bind", &VisualPanel{Title: "t", Computed: map[string]string{"sel": "1"}, Root: UINode{Type: "graph", Graph: &GraphSpec{SelectBind: "sel", Nodes: []GraphNode{{ID: "a", Label: "A"}}}}},
			[]string{`computed variable "sel" has the same name as a control's bind`}},
		{"dotted name suggestion", &VisualPanel{Title: "t", State: map[string]any{"net.rx-bytes": 1}, Root: metric("1")},
			[]string{"letters, digits, underscores, and dots", `"net.rx_bytes"`}},
		{"undefined in highlight", validTestPanel(UINode{Type: "graph", Graph: &GraphSpec{Nodes: []GraphNode{{ID: "a", Label: "A", Highlight: "hot > 1"}}}}),
			[]string{`undefined variable "hot"`}},
		{"bad state key", &VisualPanel{Title: "t", State: map[string]any{"my-key": 1}, Root: metric("1")},
			[]string{`state key "my-key" is not a valid expression identifier`, `"my_key"`}},
		{"bad bind", validTestPanel(UINode{Type: "toggle", Bind: "2fast"}), []string{`bind "2fast" is not a valid expression identifier`, `"v_2fast"`}},
		{"bad computed name", &VisualPanel{Title: "t", Computed: map[string]string{"a b": "1"}, Root: metric("1")},
			[]string{`computed variable name "a b"`, `"a_b"`}},
		{"computed shadows state", &VisualPanel{Title: "t", State: map[string]any{"a": 1}, Computed: map[string]string{"a": "2"}, Root: metric("1")},
			[]string{`computed variable "a" has the same name as a state key`}},
		{"computed cycle", &VisualPanel{Title: "t", Computed: map[string]string{"a": "b + 1", "b": "a + 1"}, Root: metric("1")},
			[]string{"dependency cycle (a -> b -> a)"}},
		{"computed self reference", &VisualPanel{Title: "t", Computed: map[string]string{"a": "a + 1"}, Root: metric("1")},
			[]string{"dependency cycle (a -> a)"}},
		{"computed undefined", &VisualPanel{Title: "t", Computed: map[string]string{"a": "foo * 2"}, Root: metric("1")},
			[]string{`computed "a" references undefined variable "foo"`}},
		{"bad series color", validTestPanel(plot("x", "#12345")), []string{`plot series "s" color`, "#RGB, #RRGGBB, #RRGGBBAA"}},
		{"invisible series", validTestPanel(plot("x", "transparent")), []string{"would hide the series"}},
		{"zero-alpha series", validTestPanel(plot("x", "#ff000000")), []string{"would hide the series"}},
		{"unknown plot kind", validTestPanel(UINode{Type: "plot", Plot: &PlotSpec{Kind: "histogram", XMin: 0, XMax: 1, Series: []PlotSeries{{Name: "s", Formula: "x"}}}}), []string{`plot kind "histogram" is not supported`}},
		{"bad canvas fill", validTestPanel(canvas("rebeccapurple")), []string{"canvas shape 1 fill", "named color"}},
	}
	for _, tc := range cases {
		err := ValidateVisualPanel(tc.panel)
		switch {
		case tc.wantErr == nil && err != nil:
			t.Errorf("%s: unexpected error: %v", tc.name, err)
		case tc.wantErr != nil && err == nil:
			t.Errorf("%s: expected an error", tc.name)
		case err != nil:
			for _, want := range tc.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s: error %q should contain %q", tc.name, err, want)
				}
			}
		}
	}

	many := &VisualPanel{Title: "t", Computed: map[string]string{}, Root: metric("1")}
	for i := range MaxComputedVars + 1 {
		many.Computed[fmt.Sprintf("c%d", i)] = "1"
	}
	if err := ValidateVisualPanel(many); err == nil || !strings.Contains(err.Error(), "computed variable count") {
		t.Errorf("too many computed variables: %v", err)
	}

	padded := &VisualPanel{ID: "  p-1  ", Title: "t", Root: metric("1")}
	if err := ValidateVisualPanel(padded); err != nil || padded.ID != "p-1" {
		t.Errorf("expected ValidateVisualPanel to trim ID, got id=%q err=%v", padded.ID, err)
	}
	emptyID := &VisualPanel{Title: "t", Root: metric("1")}
	if err := ValidateVisualPanel(emptyID); err != nil || emptyID.ID != "" {
		t.Errorf("expected ValidateVisualPanel to preserve empty ID for caller assignment, got id=%q err=%v", emptyID.ID, err)
	}
}

func BenchmarkEvalNumberPlotMax(b *testing.B) {
	formula := "clamp(a * x^2 + b * sqrt(abs(x) + 1) - c * log(x + 2) + max(d, x / 3) * (x > e ? 1.5 : 0.5) + round(x * f) / 10, -1000, 1000)"
	env := map[string]any{"a": 0.5, "b": 2.0, "c": 1.5, "d": 3.0, "e": 4.0, "f": 7.0}
	for range b.N {
		for range MaxPlotSeries {
			for k := range MaxPlotSamples {
				env["x"] = float64(k) / 25.5
				if _, err := EvalNumber(formula, env); err != nil {
					b.Fatal(err)
				}
			}
		}
	}
}

func rgba(r, g, b, a uint8) color.NRGBA {
	return color.NRGBA{R: r, G: g, B: b, A: a}
}

func FuzzEvalExpr(f *testing.F) {
	f.Add("clamp(a * x^2 + sqrt(abs(x)) - log(x + 2), -10, 10)")
	f.Add("fmt(2, a / 0) + ' ' + (b ? 'y' : 'n')")
	f.Add("if(a > 1, pow(a, 0/0), max(1, 2, a) % 0)")
	f.Fuzz(func(t *testing.T, expr string) {
		vars := map[string]any{"a": 2.0, "b": "", "x": -1.5, "list": []any{1.0}}
		v, err := EvalExpr(expr, vars)
		if err == nil {
			FormatValue(v)
			Truthy(v)
		}
		if n, err := EvalNumber(expr, vars); err == nil && (math.IsNaN(n) || math.IsInf(n, 0)) {
			t.Fatalf("EvalNumber(%q) returned non-finite %v without an error", expr, n)
		}
	})
}
