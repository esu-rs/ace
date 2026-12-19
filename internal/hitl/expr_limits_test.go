package hitl

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestStringConcatenationIsCapped(t *testing.T) {
	// Each computed variable doubles the previous one: v_i is 8 * 2^i bytes.
	computed := map[string]string{"v0": `"xxxxxxxx"`}
	for i := 1; i <= 40; i++ {
		computed[fmt.Sprintf("v%d", i)] = fmt.Sprintf("v%d + v%d", i-1, i-1)
	}
	env, err := EvalComputed(nil, computed)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("exceeds %d bytes", MaxExprStringBytes)) {
		t.Fatalf("expected the doubling chain to hit the string cap, got %v", err)
	}
	if s, _ := env["v11"].(string); len(s) != MaxExprStringBytes {
		t.Fatalf("a string of exactly the cap must be allowed, got %d bytes", len(s))
	}
	if _, ok := env["v12"]; ok {
		t.Fatal("a string over the cap must not be produced")
	}

	big := map[string]any{"s": strings.Repeat("a", MaxExprStringBytes)}
	if _, err := EvalExpr(`s + 1`, big); err == nil {
		t.Fatal("string + number must be capped too")
	}
	if _, err := EvalExpr(`"" + s`, big); err != nil {
		t.Fatalf("concatenating up to the cap must succeed: %v", err)
	}
	if v, err := EvalExpr(`1 + s`, map[string]any{"s": "b"}); err != nil || v != "1b" {
		t.Fatalf("number + string = %v, %v; want 1b", v, err)
	}
	if v, err := EvalExpr(`1 + 2`, nil); err != nil || v != 3.0 {
		t.Fatalf("numeric + must be unaffected, got %v, %v", v, err)
	}
}

func TestInterpolateTemplateIsCapped(t *testing.T) {
	vars := map[string]any{"s": strings.Repeat("é", 8000)} // 16,000 bytes
	tmpl := "x" + strings.Repeat("{{s}}", 10)
	out := InterpolateTemplate(tmpl, vars)
	if !utf8.ValidString(out) {
		t.Fatal("the cut split a character")
	}
	if !strings.HasSuffix(out, "…") || len(out) > maxInterpolatedBytes+len("…") {
		t.Fatalf("expected the output cut near %d bytes and marked, got %d bytes", maxInterpolatedBytes, len(out))
	}
	if len(out) < maxInterpolatedBytes-utf8.UTFMax {
		t.Fatalf("the output was cut early: %d bytes", len(out))
	}

	// Literal text is capped as well.
	long := strings.Repeat("y", maxInterpolatedBytes+10) + "{{s}}"
	if got := InterpolateTemplate(long, vars); len(got) != maxInterpolatedBytes+len("…") || strings.Contains(got, "é") {
		t.Fatalf("expected literal text capped before the placeholder, got %d bytes", len(got))
	}
	if got := InterpolateTemplate("short {{s}}", map[string]any{"s": 1.0}); got != "short 1" {
		t.Fatalf("short templates must be unaffected, got %q", got)
	}
}

func TestTruncateAtRuneBoundary(t *testing.T) {
	for _, tc := range []struct {
		s    string
		n    int
		want string
	}{
		{"abc", 5, "abc"},
		{"abc", 2, "ab"},
		{"aé", 2, "a"},
		{"aé", 3, "aé"},
		{"é", 1, ""},
		{"abc", 0, ""},
		{"abc", -1, ""},
	} {
		if got := truncateAtRuneBoundary(tc.s, tc.n); got != tc.want {
			t.Errorf("truncateAtRuneBoundary(%q, %d) = %q, want %q", tc.s, tc.n, got, tc.want)
		}
	}
}
