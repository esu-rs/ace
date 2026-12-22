package ui

import (
	"fmt"
	"image"
	"image/color"
	"math/rand/v2"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"gioui.org/f32"
	"gioui.org/font"
	"gioui.org/io/input"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/paint"
	"gioui.org/text"
	"gioui.org/unit"
	"gioui.org/widget"
	"golang.org/x/image/math/fixed"

	"github.com/esu-rs/ace/internal/ui/fonts"
)

func newMarkdownTestApp() *App {
	return &App{
		th:         newAceTheme(),
		mdCache:    map[string]*cachedMarkdown{},
		copyClicks: map[string]*widget.Clickable{},
		sources:    map[string]*sourceText{},
	}
}

func markdownTestContext(ops *op.Ops, r *input.Router, width int) layout.Context {
	return layout.Context{
		Ops:         ops,
		Source:      r.Source(),
		Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
		Constraints: layout.Constraints{Max: image.Pt(width, 1<<20)},
	}
}

// --- Legacy inline parser, kept verbatim (plus depth tracking) as the
// reference for the differential test. ---

func legacyParseInlineSpans(s string) (spans []mdSpan, maxDepth int) {
	raw := legacyParseInlineStyled(s, mdSpan{}, 0, &maxDepth)
	if len(raw) == 0 {
		return nil, maxDepth
	}
	out := make([]mdSpan, 0, len(raw))
	for _, sp := range raw {
		if sp.Text == "" {
			continue
		}
		if n := len(out); n > 0 && legacySameSpanStyle(out[n-1], sp) {
			out[n-1].Text += sp.Text
		} else {
			out = append(out, sp)
		}
	}
	return out, maxDepth
}

func legacySameSpanStyle(a, b mdSpan) bool {
	return a.Bold == b.Bold &&
		a.Italic == b.Italic &&
		a.Code == b.Code &&
		a.Strike == b.Strike &&
		a.Link == b.Link
}

// isLeadingSnakeIdentifier is the original rescanning form of
// inlineParser.snakeIdentifierAt, kept as the reference for the legacy parser
// and for TestSnakeIdentifierAtMatchesReference.
func isLeadingSnakeIdentifier(afterUnderscore string) bool {
	if afterUnderscore == "" {
		return false
	}
	sawAlnum := false
	sawInnerUnderscore := false
	var lastRune rune
	for off := 0; off < len(afterUnderscore); {
		r, sz := utf8.DecodeRuneInString(afterUnderscore[off:])
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			sawAlnum = true
			lastRune = r
			off += sz
			continue
		}
		if r == '_' && sawAlnum {
			sawInnerUnderscore = true
			lastRune = r
			off += sz
			continue
		}
		break
	}
	return sawAlnum && sawInnerUnderscore && lastRune != '_'
}

// TestSnakeIdentifierAtMatchesReference compares the constant-time check
// with the rescanning reference on every rune-aligned range of random
// strings drawn from letters, digits, underscores, punctuation, multi-byte
// runes, and invalid UTF-8.
func TestSnakeIdentifierAtMatchesReference(t *testing.T) {
	alphabet := []string{"a", "Z", "7", "_", "_", "_", " ", "*", "-", "é", "日", "٣", "\xff"}
	rng := rand.New(rand.NewPCG(1, 2))
	for iter := range 3000 {
		var sb strings.Builder
		for range rng.IntN(14) + 1 {
			sb.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		s := sb.String()
		var bounds []int
		for off := 0; off < len(s); {
			bounds = append(bounds, off)
			_, sz := utf8.DecodeRuneInString(s[off:])
			off += sz
		}
		bounds = append(bounds, len(s))
		p := newInlineParser(s)
		for a, j := range bounds {
			for _, hi := range bounds[a:] {
				if got, want := p.snakeIdentifierAt(j, hi), isLeadingSnakeIdentifier(s[j:hi]); got != want {
					t.Fatalf("iteration %d: snakeIdentifierAt(%q, %d, %d) = %v, reference says %v", iter, s, j, hi, got, want)
				}
			}
		}
	}
}

func legacyParseInlineStyled(s string, base mdSpan, depth int, maxDepth *int) []mdSpan {
	*maxDepth = max(*maxDepth, depth)
	var out []mdSpan
	var plain strings.Builder

	flushPlain := func() {
		if plain.Len() > 0 {
			sp := base
			sp.Text = plain.String()
			out = append(out, sp)
			plain.Reset()
		}
	}

	for i := 0; i < len(s); {
		ch := s[i]

		if ch == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]) {
			plain.WriteByte(s[i+1])
			i += 2
			continue
		}

		if ch == '`' {
			k := 0
			for i+k < len(s) && s[i+k] == '`' {
				k++
			}
			if closeIdx := legacyFindExactBacktickRun(s, i+k, k); closeIdx >= 0 {
				flushPlain()
				content := s[i+k : closeIdx]
				if len(content) >= 2 && content[0] == ' ' && content[len(content)-1] == ' ' && strings.Trim(content, " ") != "" {
					content = content[1 : len(content)-1]
				}
				codeSpan := base
				codeSpan.Code = true
				codeSpan.Text = content
				out = append(out, codeSpan)
				i = closeIdx + k
				continue
			}
			plain.WriteString(s[i : i+k])
			i += k
			continue
		}

		if ch == '[' {
			if label, nextPos, ok := legacyMatchInlineLink(s, i); ok {
				flushPlain()
				linkBase := base
				linkBase.Link = true
				out = append(out, legacyParseInlineStyled(label, linkBase, depth+1, maxDepth)...)
				i = nextPos
				continue
			}
		}

		if ch == '~' && i+1 < len(s) && s[i+1] == '~' {
			if closeIdx := legacyFindClosingDelimiter(s, i+2, "~~", false); closeIdx > i+2 {
				if !isSpaceAtStart(s[i+2:closeIdx]) && !isSpaceAtEnd(s[i+2:closeIdx]) {
					flushPlain()
					stBase := base
					stBase.Strike = true
					out = append(out, legacyParseInlineStyled(s[i+2:closeIdx], stBase, depth+1, maxDepth)...)
					i = closeIdx + 2
					continue
				}
			}
		}

		if ch == '*' || ch == '_' {
			isUnderscore := ch == '_'
			if isUnderscore && i > 0 {
				prevRune, _ := utf8.DecodeLastRuneInString(s[:i])
				if unicode.IsLetter(prevRune) || unicode.IsDigit(prevRune) {
					plain.WriteByte(ch)
					i++
					continue
				}
			}

			run := 0
			for i+run < len(s) && s[i+run] == ch {
				run++
			}
			if isUnderscore && run == 1 && isLeadingSnakeIdentifier(s[i+1:]) {
				plain.WriteByte(ch)
				i++
				continue
			}
			for _, tryLen := range emphasisTryLengths(run) {
				delim := s[i : i+tryLen]
				bodyStart := i + tryLen
				if bodyStart >= len(s) {
					continue
				}
				firstBodyRune, _ := utf8.DecodeRuneInString(s[bodyStart:])
				if unicode.IsSpace(firstBodyRune) {
					continue
				}
				closeIdx := legacyFindClosingDelimiter(s, bodyStart, delim, isUnderscore)
				if closeIdx > bodyStart {
					flushPlain()
					emBase := base
					if tryLen >= 2 {
						emBase.Bold = true
					}
					if tryLen == 1 || tryLen == 3 {
						emBase.Italic = true
					}
					out = append(out, legacyParseInlineStyled(s[bodyStart:closeIdx], emBase, depth+1, maxDepth)...)
					i = closeIdx + tryLen
					goto nextChar
				}
			}
		}

		plain.WriteByte(ch)
		i++
	nextChar:
	}

	flushPlain()
	return out
}

func legacyFindExactBacktickRun(s string, from int, want int) int {
	for i := from; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		k := 0
		for i+k < len(s) && s[i+k] == '`' {
			k++
		}
		if k == want {
			return i
		}
		i += k
	}
	return -1
}

func legacyFindClosingDelimiter(s string, from int, delim string, intrawordCheck bool) int {
	dLen := len(delim)
	ch := delim[0]
	for i := from; i+dLen <= len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if s[i] == '`' {
			k := 0
			for i+k < len(s) && s[i+k] == '`' {
				k++
			}
			if closeTicks := legacyFindExactBacktickRun(s, i+k, k); closeTicks >= 0 {
				i = closeTicks + k
				continue
			}
			i += k
			continue
		}
		if s[i] != ch {
			i++
			continue
		}
		run := 0
		for i+run < len(s) && s[i+run] == ch {
			run++
		}
		if run < dLen {
			i += run
			continue
		}
		if dLen == 1 && run%2 == 0 {
			i += run
			continue
		}
		candPos := i + (run - dLen)
		prevRune, _ := utf8.DecodeLastRuneInString(s[:i])
		if unicode.IsSpace(prevRune) {
			i += run
			continue
		}
		if intrawordCheck && i+run < len(s) {
			nextRune, _ := utf8.DecodeRuneInString(s[i+run:])
			if unicode.IsLetter(nextRune) || unicode.IsDigit(nextRune) {
				i += run
				continue
			}
		}
		return candPos
	}
	return -1
}

func legacyMatchInlineLink(s string, openBracket int) (label string, nextPos int, ok bool) {
	depth := 0
	closeBracket := -1
	for i := openBracket; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if s[i] == '`' {
			k := 0
			for i+k < len(s) && s[i+k] == '`' {
				k++
			}
			if ct := legacyFindExactBacktickRun(s, i+k, k); ct >= 0 {
				i = ct + k
				continue
			}
			i += k
			continue
		}
		if s[i] == '[' {
			depth++
		} else if s[i] == ']' {
			depth--
			if depth == 0 {
				closeBracket = i
				break
			}
		}
		if s[i] == '\n' {
			return "", 0, false
		}
		i++
	}
	if closeBracket <= openBracket+1 || closeBracket+1 >= len(s) || s[closeBracket+1] != '(' {
		return "", 0, false
	}
	pDepth := 0
	for j := closeBracket + 1; j < len(s); j++ {
		if s[j] == '\\' && j+1 < len(s) {
			j++
			continue
		}
		if s[j] == '\n' {
			return "", 0, false
		}
		if s[j] == '(' {
			pDepth++
		} else if s[j] == ')' {
			pDepth--
			if pDepth == 0 {
				lbl := s[openBracket+1 : closeBracket]
				return lbl, j + 1, true
			}
		}
	}
	return "", 0, false
}

// legacyComparable drops the fields the legacy parser did not have and
// re-coalesces spans the way it did.
func legacyComparable(spans []mdSpan) []mdSpan {
	var out []mdSpan
	for _, sp := range spans {
		sp.URL, sp.Title = "", ""
		if n := len(out); n > 0 && legacySameSpanStyle(out[n-1], sp) {
			out[n-1].Text += sp.Text
			continue
		}
		out = append(out, sp)
	}
	return out
}

func checkInlineMatchesLegacy(t *testing.T, s string) {
	t.Helper()
	want, depth := legacyParseInlineSpans(s)
	if depth >= maxInlineNesting {
		return
	}
	got := legacyComparable(parseInlineSpans(s))
	if !slices.Equal(got, want) {
		t.Fatalf("inline parse of %q differs from legacy parser:\n got  %+v\n want %+v", s, got, want)
	}
}

func TestInlineParserMatchesLegacy(t *testing.T) {
	corpus := []string{
		"vars ssl_protocols and _preferred_kex vs _real italic_ and 2 * 3 * 4",
		"**bold `code` and *both***",
		"***x*** and **a *b* c** and *a **b** c*",
		"__init__ and __dunder__ and snake_case_name",
		"~~strike *em* `code`~~ ~~ not ~~ ~~a~~b",
		"`a``b` and ``a ` b`` and ` `` ` and ```",
		`\*not\* \_x\_ \` + "`" + `tick\` + "`" + ` \\*real*`,
		"[link](http://x) and **[bold link](y)** and [a [b] c](u)",
		`[a\]b](u(v)) and [x](a\)b) and [](empty) and [e]()`,
		"[outer [inner](i) text](o) [`]`](code) [a\n b](c)",
		"*a\nb* and **multi\nline** and [x](y\nz)",
		"_a_b_ and a_b_c and _a_ and __a__b",
		"*** **  * *a* ** ***",
		"中文*强调*和**粗体**以及_下划线_",
		"emoji 😀 *em 😀* `👍` ~~🙂~~",
		"a*b*c a**b**c a_b_c a__b__c",
		"\"quoted\" [a](u \"t\") [b](u 't') [c](u (t))",
	}
	for _, s := range corpus {
		checkInlineMatchesLegacy(t, s)
	}

	alphabet := []string{"a", "b", " ", "*", "*", "_", "_", "~", "~~", "`", "``", "[", "]", "(", ")", `\`, "\n", "é", "中", `"`, "x_y", "**"}
	rng := rand.New(rand.NewPCG(1, 2))
	iterations := 40000
	if testing.Short() {
		iterations = 4000
	}
	var sb strings.Builder
	for range iterations {
		sb.Reset()
		n := rng.IntN(32)
		for range n {
			sb.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		checkInlineMatchesLegacy(t, sb.String())
	}
}

func FuzzParseInlineSpans(f *testing.F) {
	f.Add("**bold `code` and *both***")
	f.Add("[a](b \"c\") ![d](e) <http://f> <g@h.io>")
	f.Add("~~a~~ _b_ __c__ `d`")
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 4096 {
			return
		}
		spans := parseInlineSpans(s)
		if !strings.ContainsAny(s, "!<") {
			if want, depth := legacyParseInlineSpans(s); depth < maxInlineNesting {
				if got := legacyComparable(spans); !slices.Equal(got, want) {
					t.Fatalf("differs from legacy:\n got  %+v\n want %+v", got, want)
				}
			}
		}
	})
}

func FuzzParseMarkdown(f *testing.F) {
	f.Add("# h\n\n> > q\n\n- a\n  1. b\n\n| a | `b |\n|---|---|\n| 1 | 2 |\n\n```go\n\tx\n```")
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 8192 {
			return
		}
		parseMarkdown(s)
	})
}

// checkLinearGrowth runs parse on build(n) and build(4*n) and fails when
// quadrupling the input multiplies the time per parse by more than 10
// (linear parsing gives about 4, quadratic about 16), or when one parse
// takes over 2 seconds. Each size is parsed repeatedly in three batches of
// at least 10ms, so coarse system timers still give a nonzero time per
// parse, and the fastest batch is used; growth is only judged once the
// larger parse takes over 20ms. Scheduler and garbage-collector noise
// therefore cannot fail the test.
func checkLinearGrowth(t *testing.T, name string, n int, build func(int) string, parse func(string)) {
	t.Helper()
	measure := func(s string) time.Duration {
		best := time.Duration(1<<63 - 1)
		for range 3 {
			runs := 0
			start := time.Now()
			for {
				parse(s)
				runs++
				if elapsed := time.Since(start); elapsed >= 10*time.Millisecond || runs >= 1000 {
					best = min(best, elapsed/time.Duration(runs))
					break
				}
			}
		}
		return best
	}
	small, large := build(n), build(4*n)
	ts, tl := measure(small), measure(large)
	t.Logf("%-14s %7d bytes: %v, %7d bytes: %v", name, len(small), ts, len(large), tl)
	if tl > 2*time.Second {
		t.Errorf("%s: parsing %d bytes took %v; parsing must stay linear", name, len(large), tl)
	}
	if tl > 20*time.Millisecond && tl > 10*ts {
		t.Errorf("%s: parse time grew %.1fx (%v to %v) for 4x the input; parsing must stay linear", name, float64(tl)/float64(max(ts, 1)), ts, tl)
	}
}

// TestInlineParserLinearTime checks that adversarial inline inputs parse in
// linear time.
func TestInlineParserLinearTime(t *testing.T) {
	repeat := func(unit string) func(int) string {
		return func(n int) string { return strings.Repeat(unit, n) }
	}
	cases := map[string]func(n int) string{
		"stars":          repeat("*a "),
		"underscores":    repeat("_a "),
		"tildes":         repeat("~~a "),
		"brackets":       repeat("[a "),
		"double stars":   repeat("**a "),
		"star run":       func(n int) string { return "a" + strings.Repeat("*", 3*n) },
		"underscore run": func(n int) string { return "a " + strings.Repeat("_", 3*n) },
		"backtick runs": func(n int) string {
			var ticks strings.Builder
			for k := 1; ticks.Len() < 3*n; k++ {
				ticks.WriteString(strings.Repeat("`", k%300+1))
				ticks.WriteString("a ")
			}
			return ticks.String()
		},
		"open links":     repeat("[a]("),
		"open images":    repeat("![a]("),
		"closed labels":  repeat("[a]"),
		"parens":         func(n int) string { return "[a](" + strings.Repeat("(", 3*n) },
		"angles":         repeat("<a"),
		"open autolinks": repeat("<http://a "),
		"nested labels":  func(n int) string { return strings.Repeat("[", n) + "a" + strings.Repeat("](b)", n) },
		"nested emph":    func(n int) string { return strings.Repeat("*a ", n) + strings.Repeat(" a*", n) },
		"bracket ticks":  repeat("[`"),
		"snake":          repeat(" _a_b"),
		"snake chain":    repeat("a__"),
		"backslashes":    func(n int) string { return strings.Repeat(`\`, 3*n) },
		"mixed":          func(n int) string { return strings.Repeat("*[_~~`<!", n/2) },
	}
	for name, build := range cases {
		checkLinearGrowth(t, name, 10000, build, func(s string) {
			if plainSpanText(parseInlineSpans(s)) == "" {
				t.Fatalf("%s: parse produced no text", name)
			}
		})
	}
}

// TestListContinuationLinearTime checks that a list item with many
// continuation lines parses in linear time and keeps every line.
func TestListContinuationLinearTime(t *testing.T) {
	build := func(n int) string { return "- item\n" + strings.Repeat("  more text\n", n) }
	checkLinearGrowth(t, "continuation", 20000, build, func(s string) {
		doc := parseMarkdown(s)
		if len(doc.Blocks) != 1 || len(doc.Blocks[0].ListItems) != 1 {
			t.Fatalf("expected one list item, got %d blocks", len(doc.Blocks))
		}
		text := plainSpanText(doc.Blocks[0].ListItems[0].Spans)
		if want := strings.Count(s, "more text"); strings.Count(text, "more text") != want {
			t.Fatalf("list item kept %d of %d continuation lines", strings.Count(text, "more text"), want)
		}
	})
}

func TestInlineLinksImagesAndAutolinks(t *testing.T) {
	cases := []struct {
		in   string
		want []mdSpan
	}{
		{`[label](https://x.y/a_(b) "T")`, []mdSpan{{Text: "label", Link: true, URL: "https://x.y/a_(b)", Title: "T"}}},
		{`[a](<my file.png> 'T')`, []mdSpan{{Text: "a", Link: true, URL: "my file.png", Title: "T"}}},
		{`[a](u (T))`, []mdSpan{{Text: "a", Link: true, URL: "u", Title: "T"}}},
		{`[a](foo\)bar)`, []mdSpan{{Text: "a", Link: true, URL: "foo)bar"}}},
		{`[a\]b](u)`, []mdSpan{{Text: "a]b", Link: true, URL: "u"}}},
		{`[a [b] c](u)`, []mdSpan{{Text: "a [b] c", Link: true, URL: "u"}}},
		{`[**b** c](u)`, []mdSpan{{Text: "b", Bold: true, Link: true, URL: "u"}, {Text: " c", Link: true, URL: "u"}}},
		{`[a](u "x\"")`, []mdSpan{{Text: "a", Link: true, URL: "u", Title: `x"`}}},
		{`<https://example.com/a?b=c>`, []mdSpan{{Text: "https://example.com/a?b=c", Link: true, URL: "https://example.com/a?b=c"}}},
		{`<User@Example.com>`, []mdSpan{{Text: "User@Example.com", Link: true, URL: "mailto:User@Example.com"}}},
		{`<not a link> <a:b> <@x.y>`, []mdSpan{{Text: "<not a link> <a:b> <@x.y>"}}},
		{`![alt *x*](img.png "T")`, []mdSpan{{Text: "alt x", Image: true, Src: "img.png", Title: "T"}}},
		{`![](a.png)`, []mdSpan{{Image: true, Src: "a.png"}}},
		{`[![alt](i.png)](https://l)`, []mdSpan{{Text: "alt", Link: true, URL: "https://l", Image: true, Src: "i.png"}}},
		{`\![a](b)`, []mdSpan{{Text: "!"}, {Text: "a", Link: true, URL: "b"}}},
		{`!not [an image]`, []mdSpan{{Text: "!not [an image]"}}},
		{"x ![a](p.png) y", []mdSpan{{Text: "x "}, {Text: "a", Image: true, Src: "p.png"}, {Text: " y"}}},
		{`[a](x)[b](y)`, []mdSpan{{Text: "a", Link: true, URL: "x"}, {Text: "b", Link: true, URL: "y"}}},
	}
	for _, tc := range cases {
		if got := parseInlineSpans(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("parseInlineSpans(%q):\n got  %+v\n want %+v", tc.in, got, tc.want)
		}
	}
}

func TestMarkdownURLSchemeRules(t *testing.T) {
	schemes := map[string]string{
		"HTTPS://x":          "https",
		"mailto:a@b.co":      "mailto",
		"javascript:alert()": "javascript",
		"file:///C:/x.png":   "file",
		`C:\x.png`:           "",
		"img/x.png":          "",
		"/abs/x.png":         "",
		"1http://x":          "",
	}
	for in, want := range schemes {
		if got := mdURLScheme(in); got != want {
			t.Errorf("mdURLScheme(%q) = %q, want %q", in, got, want)
		}
	}

	opts := defaultMDTheme()
	if opts.linkClickable("https://x") {
		t.Fatal("links must not be clickable without an OpenLink hook")
	}
	opts.OpenLink = func(string) {}
	for url, want := range map[string]bool{
		"https://x": true, "HTTP://x": true, "mailto:a@b.co": true,
		"javascript:alert(1)": false, "file:///etc/passwd": false, "ftp://x": false,
		"docs/readme.md": false, "": false,
	} {
		if got := opts.linkClickable(url); got != want {
			t.Errorf("linkClickable(%q) = %v, want %v", url, got, want)
		}
	}

	for src, want := range map[string]bool{
		"https://x/a.png": true, "HTTP://x/a.png": true, "data:image/png;base64,AAAA": true,
		"//cdn.example/x.png": true, `\\server\share\x.png`: true, `/\server\share\x.png`: true, `\/server/share/x.png`: true,
		` //cdn.example/x.png`: true,
		"file:///C:/x.png":     false, `C:\x.png`: false, "img/x.png": false, "/abs.png": false, "./a b.png": false,
	} {
		if got := isRemoteImageSource(src); got != want {
			t.Errorf("isRemoteImageSource(%q) = %v, want %v", src, got, want)
		}
	}
}

func TestPrepareRichSpansLinkDestinations(t *testing.T) {
	spans := parseInlineSpans("[run](javascript:alert(1)) [**docs** page](docs/a.md) [https://x.io](https://x.io) <a@b.co> `a\tb`")
	got := prepareRichSpans(spans, defaultMDTheme())
	var muted []string
	for _, sp := range got {
		if sp.Muted {
			muted = append(muted, sp.Text)
		}
		if sp.Code && sp.Text != "a   b" {
			t.Errorf("inline code tabs not expanded: %q", sp.Text)
		}
	}
	if want := []string{" (javascript:alert(1))", " (docs/a.md)"}; !slices.Equal(muted, want) {
		t.Fatalf("muted destinations = %q, want %q", muted, want)
	}

	opts := defaultMDTheme()
	opts.OpenLink = func(string) {}
	clickable := prepareRichSpans(parseInlineSpans("[x](https://example.com) [y](ftp://example.com)"), opts)
	muted = muted[:0]
	for _, sp := range clickable {
		if sp.Muted {
			muted = append(muted, sp.Text)
		}
	}
	if want := []string{" (example.com)", " (ftp://example.com)"}; !slices.Equal(muted, want) {
		t.Fatalf("with OpenLink, muted destinations = %q, want %q", muted, want)
	}
}

// A clickable link says where it leads whenever its label does not.
func TestLinkTarget(t *testing.T) {
	for _, tc := range []struct{ dest, label, want string }{
		{"https://docs.example.com/a?b#c", "the docs", "docs.example.com"},
		{"https://evil.example/x", "https://github.com/x", "evil.example"},
		{"https://evil.example/x", "github.com", "evil.example"},
		{"https://github.com@evil.example/", "GitHub", "evil.example"},
		{"https://evil.example/", "https://github.com@evil.example/login", "evil.example"},
		{"https://github.com@evil.example/", "https://github.com@evil.example/", "evil.example"},
		{"https://localhost:8080/", "app", "localhost:8080"},
		{"mailto:a@b.co", "write to us", "a@b.co"},
		// The host's first i is Cyrillic.
		{"https://g\u0456thub.com/x", "https://g\u0456thub.com/x", `g\u0456thub.com`},
		{"https://bad host/", "x", "https://bad host/"},

		{"https://example.com/a", "https://example.com/a", ""},
		{"https://example.com/a", "example.com", ""},
		{"https://example.com/a/b", "Example.com/a", ""},
		{"https://example.com/a", "http://example.com", ""},
		{"mailto:a@b.co", "a@b.co", ""},
		{"mailto:a@b.co", "mailto:a@b.co", ""},
	} {
		if got := linkTarget(tc.dest, tc.label); got != tc.want {
			t.Errorf("linkTarget(%q, %q) = %q, want %q", tc.dest, tc.label, got, tc.want)
		}
	}
}

func TestMarkdownLinkClickOpensOnlyWebLinks(t *testing.T) {
	a := newMarkdownTestApp()
	var opened []string
	opts := defaultMDTheme()
	opts.OpenLink = func(url string) { opened = append(opened, url) }

	var ops op.Ops
	var r input.Router
	frame := func(key, src string) {
		ops.Reset()
		a.layoutMarkdown(markdownTestContext(&ops, &r, 600), key, src, opts)
		r.Frame(&ops)
	}
	click := func(p f32.Point) {
		r.Queue(
			pointer.Event{Kind: pointer.Move, Position: p, Source: pointer.Mouse},
			pointer.Event{Kind: pointer.Press, Position: p, Buttons: pointer.ButtonPrimary, Source: pointer.Mouse},
			pointer.Event{Kind: pointer.Release, Position: p, Source: pointer.Mouse},
		)
	}
	at := f32.Pt(6, 8)

	frame("web", "[go](https://example.com/x) after")
	click(at)
	frame("web", "[go](https://example.com/x) after")
	if !slices.Equal(opened, []string{"https://example.com/x"}) {
		t.Fatalf("clicking a web link opened %q", opened)
	}
	if got := r.Cursor(); got != pointer.CursorPointer {
		t.Errorf("cursor over a web link = %v, want CursorPointer", got)
	}

	opened = nil
	frame("js", "[go](javascript:alert(1)) after")
	r.Queue(pointer.Event{Kind: pointer.Move, Position: at.Add(f32.Pt(1, 0)), Source: pointer.Mouse})
	click(at)
	frame("js", "[go](javascript:alert(1)) after")
	if len(opened) != 0 {
		t.Fatalf("clicking a javascript: link opened %q", opened)
	}
	if got := r.Cursor(); got == pointer.CursorPointer {
		t.Error("cursor over a javascript: link must not be the pointer cursor")
	}
}

func TestResolveMDImage(t *testing.T) {
	opts := defaultMDTheme()
	texts := func(spans []mdSpan) []string {
		var out []string
		for _, sp := range spans {
			out = append(out, sp.Text)
		}
		return out
	}

	remote := mdSpan{Text: "chart", Image: true, Src: "https://example.com/c.png"}
	_, fb := resolveMDImage(remote, opts)
	if want := []string{"[image: chart]", " ", "https://example.com/c.png"}; !slices.Equal(texts(fb), want) || !fb[2].Link || fb[2].URL != remote.Src {
		t.Fatalf("remote image fallback = %+v", fb)
	}

	local := mdSpan{Image: true, Src: "out/plot.png"}
	if _, fb := resolveMDImage(local, opts); !slices.Equal(texts(fb), []string{"[image: image]"}) {
		t.Fatalf("image without hook fallback = %+v", fb)
	}

	var calls []string
	state := MarkdownImage{Failed: true, Err: "file not found"}
	opts.Image = func(dest string) MarkdownImage {
		calls = append(calls, dest)
		return state
	}
	if _, fb := resolveMDImage(local, opts); !slices.Equal(texts(fb), []string{"[image: image]", " file not found"}) || !fb[1].Muted {
		t.Fatalf("failed image fallback = %+v", fb)
	}
	state = MarkdownImage{}
	if img, fb := resolveMDImage(local, opts); fb != nil || img.Ready {
		t.Fatalf("pending image should have no fallback, got %+v", fb)
	}
	state = MarkdownImage{Ready: true}
	if _, fb := resolveMDImage(local, opts); fb == nil {
		t.Fatal("ready image without a size must fall back to text")
	}
	resolveMDImage(remote, opts)
	resolveMDImage(mdSpan{Image: true, Src: "//cdn.example/x.png"}, opts)
	if want := []string{"out/plot.png", "out/plot.png", "out/plot.png"}; !slices.Equal(calls, want) {
		t.Fatalf("image hook calls = %q, want %q", calls, want)
	}
}

func TestMarkdownImageLayout(t *testing.T) {
	a := newMarkdownTestApp()
	var calls []string
	natural := image.Pt(400, 300)
	opts := defaultMDTheme()
	opts.Image = func(dest string) MarkdownImage {
		calls = append(calls, dest)
		if dest == "pending.png" {
			return MarkdownImage{}
		}
		return MarkdownImage{Ready: true, Op: paint.NewImageOp(image.NewNRGBA(image.Rectangle{Max: natural})), Size: natural}
	}
	var ops op.Ops
	var r input.Router
	layoutAt := func(width int, src string) layout.Dimensions {
		ops.Reset()
		return a.layoutMarkdown(markdownTestContext(&ops, &r, width), "img", src, opts)
	}

	if d := layoutAt(200, "![a](x.png)"); d.Size != image.Pt(200, 150) {
		t.Errorf("image scaled to width 200: got %v, want (200,150)", d.Size)
	}
	if d := layoutAt(1000, "![a](x.png)"); d.Size != image.Pt(400, 300) {
		t.Errorf("image must not upscale: got %v, want (400,300)", d.Size)
	}
	natural = image.Pt(100, 2000)
	if d := layoutAt(1000, "![a](tall.png)"); d.Size != image.Pt(24, 480) {
		t.Errorf("tall image must cap at 480dp: got %v, want (24,480)", d.Size)
	}
	natural = image.Pt(400, 300)

	calls = nil
	d := layoutAt(600, "see ![pic](p.png) here")
	if d.Size.Y < 300+20 {
		t.Errorf("image inside text should render a text line then the image block, height %d", d.Size.Y)
	}
	if !slices.Equal(calls, []string{"p.png"}) {
		t.Errorf("hook calls = %q", calls)
	}

	calls = nil
	d = layoutAt(600, "![a](pending.png)")
	if d.Size.Y <= 0 || d.Size.Y >= 100 {
		t.Errorf("pending image placeholder height = %d", d.Size.Y)
	}

	calls = nil
	layoutAt(600, "![r](https://example.com/r.png)\n\nx ![d](//cdn.example/d.png) ![l](local.png)\n\n![f](file:///tmp/f.png)")
	if want := []string{"local.png", "file:///tmp/f.png"}; !slices.Equal(calls, want) {
		t.Errorf("hook must only see local images: got %q, want %q", calls, want)
	}

	sizes := []struct{ natural, want image.Point }{
		{image.Pt(400, 300), image.Pt(200, 150)},
		{image.Pt(100, 50), image.Pt(100, 50)},
		{image.Pt(3000, 10), image.Pt(200, 1)},
		{image.Pt(0, 10), image.Point{}},
	}
	for _, tc := range sizes {
		if got := mdImageDisplaySize(tc.natural, 200, 480); got != tc.want {
			t.Errorf("mdImageDisplaySize(%v) = %v, want %v", tc.natural, got, tc.want)
		}
	}
}

func TestSplitTableRowCodeSpansAndEscapes(t *testing.T) {
	cases := []struct {
		row  string
		want []string
	}{
		{"| a ` b | c |", []string{"a ` b", "c"}},
		{"| `a | b` | c |", []string{"`a | b`", "c"}},
		{"| `x \\| y` | z |", []string{"`x | y`", "z"}},
		{"| a \\| b | c |", []string{"a | b", "c"}},
		{"| ``a ` | b`` | ` | c |", []string{"``a ` | b``", "`", "c"}},
		{"| \\`a | b` |", []string{"\\`a", "b`"}},
		{"a | b", []string{"a", "b"}},
	}
	for _, tc := range cases {
		if got := splitTableRow(tc.row); !slices.Equal(got, tc.want) {
			t.Errorf("splitTableRow(%q) = %q, want %q", tc.row, got, tc.want)
		}
	}

	doc := parseMarkdown("| a ` | b |\n|---|---|\n| `x \\| y` | 2 |")
	if len(doc.Blocks) != 1 || doc.Blocks[0].Kind != mdBlockTable {
		t.Fatalf("expected one table, got %+v", doc.Blocks)
	}
	tbl := doc.Blocks[0]
	if len(tbl.TableHead) != 2 || plainSpanText(tbl.TableHead[0]) != "a `" {
		t.Fatalf("stray backtick in header swallowed a pipe: %+v", tbl.TableHead)
	}
	if cell := tbl.TableRows[0][0]; len(cell) != 1 || !cell[0].Code || cell[0].Text != "x | y" {
		t.Fatalf(`escaped pipe in code span should render as "x | y", got %+v`, cell)
	}
}

// TestTableRowsFollowHeaderAndLargeTablesFallBack checks that body rows
// keep at most the header's cell count, as in GFM, and that tables past
// maxTableCols or maxTableCells render as their source lines in a code block.
func TestTableRowsFollowHeaderAndLargeTablesFallBack(t *testing.T) {
	doc := parseMarkdown("| a | b |\n|---|---|\n| 1 | 2 | 3 |\n| 4 |")
	if len(doc.Blocks) != 1 || doc.Blocks[0].Kind != mdBlockTable {
		t.Fatalf("expected one table, got %+v", doc.Blocks)
	}
	rows := doc.Blocks[0].TableRows
	if len(rows) != 2 || len(rows[0]) != 2 || plainSpanText(rows[0][1]) != "2" || len(rows[1]) != 1 {
		t.Fatalf("rows = %+v, want [[1 2] [4]]", rows)
	}

	table := func(cols, bodyRows int) string {
		lines := []string{"|" + strings.Repeat(" h |", cols), "|" + strings.Repeat("---|", cols)}
		for range bodyRows {
			lines = append(lines, "|"+strings.Repeat(" x |", cols))
		}
		return strings.Join(lines, "\n")
	}
	cases := []struct {
		name     string
		src      string
		wantGrid bool
	}{
		{"widest grid", table(maxTableCols, 1), true},
		{"too wide", table(maxTableCols+1, 1), false},
		{"largest grid", table(2, maxTableCells/2-1), true},
		{"too many cells", table(2, maxTableCells/2), false},
	}
	for _, tc := range cases {
		doc := parseMarkdown(tc.src + "\n\nafter")
		if len(doc.Blocks) != 2 || doc.Blocks[1].Kind != mdBlockParagraph || plainSpanText(doc.Blocks[1].Spans) != "after" {
			t.Fatalf("%s: the table did not end at the blank line: %d blocks", tc.name, len(doc.Blocks))
		}
		b := doc.Blocks[0]
		if tc.wantGrid {
			if b.Kind != mdBlockTable {
				t.Fatalf("%s: kind = %v, want a table", tc.name, b.Kind)
			}
			continue
		}
		if b.Kind != mdBlockCode || b.CodeText != tc.src {
			t.Fatalf("%s: kind = %v, want a code block holding the table source", tc.name, b.Kind)
		}
	}
}

func TestOrderedListNumbering(t *testing.T) {
	numbers := func(src string) []int {
		doc := parseMarkdown(src)
		if len(doc.Blocks) != 1 || doc.Blocks[0].Kind != mdBlockList {
			t.Fatalf("expected a single list for %q, got %+v", src, doc.Blocks)
		}
		var out []int
		for _, it := range doc.Blocks[0].ListItems {
			if it.Ordered {
				out = append(out, it.Number)
			} else {
				out = append(out, -1)
			}
		}
		return out
	}
	cases := []struct {
		src  string
		want []int
	}{
		{"1. a\n1. b\n1. c", []int{1, 2, 3}},
		{"3. a\n7. b\n1. c", []int{3, 4, 5}},
		{"0. a\n0. b", []int{0, 1}},
		{"1. a\n   1. x\n   1. y\n1. b", []int{1, 1, 2, 2}},
		{"1. a\n  1. x\n1. b\n  1. y", []int{1, 1, 2, 1}},
		{"1. a\n- b\n1. c", []int{1, -1, 1}},
		{"5) a\n\n5) b", []int{5, 6}},
	}
	for _, tc := range cases {
		if got := numbers(tc.src); !slices.Equal(got, tc.want) {
			t.Errorf("numbers for %q = %v, want %v", tc.src, got, tc.want)
		}
	}
}

func TestBlockquoteNestingIsCapped(t *testing.T) {
	src := strings.Repeat("> ", 9) + "deep\n" + strings.Repeat("> ", 9) + "> deeper"
	blocks := parseMarkdown(src).Blocks
	depth := 0
	for len(blocks) == 1 && blocks[0].Kind == mdBlockQuote {
		depth++
		blocks = blocks[0].Quote
	}
	if depth != maxQuoteDepth {
		t.Fatalf("quote nesting depth = %d, want %d", depth, maxQuoteDepth)
	}
	if len(blocks) != 1 || blocks[0].Kind != mdBlockParagraph || plainSpanText(blocks[0].Spans) != "deep\ndeeper" {
		t.Fatalf("flattened quote content = %+v", blocks)
	}

	shallow := parseMarkdown("> a\n> > b").Blocks
	if len(shallow) != 1 || len(shallow[0].Quote) != 2 || shallow[0].Quote[1].Kind != mdBlockQuote {
		t.Fatalf("two-level quote should nest normally, got %+v", shallow)
	}

	start := time.Now()
	parseMarkdown(strings.Repeat(strings.Repeat(">", 5000)+" x\n", 20))
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("deep quote markers took %v to parse", elapsed)
	}
}

func TestExpandTabs(t *testing.T) {
	cases := []struct {
		in    string
		width int
		want  string
	}{
		{"a\tb", 4, "a   b"},
		{"\tx", 4, "    x"},
		{"abcd\te", 4, "abcd    e"},
		{"ab\tc\n\td", 4, "ab  c\n    d"},
		{"é\tx", 4, "é   x"},
		{"中文\tx", 4, "中文  x"},
		{"a\tb", 0, "a b"},
		{"a\t\tb", 2, "a   b"},
		{"\xff\tx", 4, "\xff   x"},
		{"x\r\ty", 4, "x\r    y"},
		{"no tabs", 4, "no tabs"},
		{"", 4, ""},
	}
	for _, tc := range cases {
		if got := expandTabs(tc.in, tc.width); got != tc.want {
			t.Errorf("expandTabs(%q, %d) = %q, want %q", tc.in, tc.width, got, tc.want)
		}
	}
	doc := parseMarkdown("```\n\tx := 1\n```")
	if doc.Blocks[0].CodeText != "\tx := 1" {
		t.Fatalf("code block text must keep tabs for copying, got %q", doc.Blocks[0].CodeText)
	}
}

// --- Wrapping ---

type wrapPiece struct {
	text  string
	width int
}

// legacyShapeLine is the measuring half of the previous shapeSingleLineSpan,
// which shaped the whole remaining text for every line.
func legacyShapeLine(a *App, gtx layout.Context, sp mdSpan, baseSize unit.Sp, availW int, atLineStart bool) (width, trimmedWidth, runes int) {
	f := font.Font{Typeface: fonts.SansTypeface, Weight: font.Normal}
	sz := baseSize
	if sp.Code {
		f.Typeface = fonts.MonoTypeface
		sz = baseSize * 0.89
	}
	if sp.Bold {
		f.Weight = font.Bold
	}
	if sp.Italic && !sp.Code {
		f.Style = font.Italic
	}
	wrapPol := text.WrapWords
	if atLineStart {
		wrapPol = text.WrapHeuristically
	}
	sh := a.th.Shaper
	sh.LayoutString(text.Parameters{
		Font:             f,
		PxPerEm:          fixed.I(gtx.Sp(sz)),
		MaxLines:         2,
		MaxWidth:         availW,
		Truncator:        "\u200b",
		WrapPolicy:       wrapPol,
		Locale:           gtx.Locale,
		DisableSpaceTrim: true,
	}, sp.Text)
	first := true
	var firstX fixed.Int26_6
	minX, maxX, trimmedMaxX := 0, 0, 0
	for g, ok := sh.NextGlyph(); ok; g, ok = sh.NextGlyph() {
		if g.Flags&text.FlagTruncator != 0 {
			break
		}
		runes += int(g.Runes)
		if g.Flags&text.FlagParagraphBreak != 0 {
			break
		}
		var gx1 int
		if first {
			first = false
			firstX = g.X
			gx1 = g.Advance.Ceil()
			maxX = gx1
		} else {
			gx0 := (g.X - firstX).Floor()
			gx1 = (g.X - firstX + g.Advance).Ceil()
			minX = min(minX, gx0)
			maxX = max(maxX, gx1)
		}
		if g.Bounds.Min != g.Bounds.Max && gx1 > trimmedMaxX {
			trimmedMaxX = gx1
		}
		if g.Flags&text.FlagLineBreak != 0 {
			break
		}
	}
	w := max(0, maxX-minX)
	return w, min(max(0, trimmedMaxX-minX), w), runes
}

// legacyWrapLines is the previous layoutRichSpans line-filling loop.
func legacyWrapLines(a *App, gtx layout.Context, spans []mdSpan, baseSize unit.Sp, maxW int) [][]wrapPiece {
	codePadX := max(2, gtx.Dp(unit.Dp(4)))
	var lines [][]wrapPiece
	for _, lSpans := range splitSpansOnNewline(spans) {
		if len(lSpans) == 0 {
			lines = append(lines, nil)
			continue
		}
		queue := slices.Clone(lSpans)
		var line []wrapPiece
		lineX := 0
		wrapped := false
		flush := func() {
			lines = append(lines, line)
			line = nil
			lineX = 0
			wrapped = true
		}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if lineX == 0 && wrapped && !cur.Code {
				cur.Text = strings.TrimLeft(cur.Text, " \t")
			}
			if cur.Text == "" {
				continue
			}
			padX := 0
			if cur.Code {
				padX = codePadX
			}
			availW := maxW - lineX - 2*padX
			if availW <= 0 && lineX > 0 {
				flush()
				queue = append([]mdSpan{cur}, queue...)
				continue
			}
			availW = max(availW, 1)
			w, tw, runesFit := legacyShapeLine(a, gtx, cur, baseSize, availW, lineX == 0)
			totalRunes := utf8.RuneCountInString(cur.Text)
			fitW := w
			if runesFit < totalRunes && !cur.Code {
				fitW = tw
			}
			if lineX > 0 && (runesFit == 0 || fitW+2*padX > maxW-lineX) {
				flush()
				queue = append([]mdSpan{cur}, queue...)
				continue
			}
			if runesFit <= 0 {
				_, sz := utf8.DecodeRuneInString(cur.Text)
				head := cur
				head.Text = cur.Text[:sz]
				w, tw, _ = legacyShapeLine(a, gtx, head, baseSize, max(availW, 64), true)
				runesFit = 1
			}
			if runesFit < totalRunes && !cur.Code {
				w = tw
			}
			byteOff := runeIndexToByteOffset(cur.Text, runesFit)
			line = append(line, wrapPiece{cur.Text[:byteOff], w})
			lineX += w + 2*padX
			if runesFit < totalRunes {
				flush()
				if rest := cur.Text[byteOff:]; rest != "" {
					queue = append([]mdSpan{{Text: rest, Bold: cur.Bold, Italic: cur.Italic, Code: cur.Code, Strike: cur.Strike, Link: cur.Link}}, queue...)
				}
			}
		}
		if len(line) > 0 {
			lines = append(lines, line)
		}
	}
	return lines
}

func newWrapLines(a *App, gtx layout.Context, spans []mdSpan, baseSize unit.Sp, maxW int) [][]wrapPiece {
	var out [][]wrapPiece
	for _, pieces := range a.wrapRichSpans(gtx, spans, baseSize, uiPalette.Text, defaultMDTheme(), maxW) {
		var line []wrapPiece
		for _, p := range pieces {
			line = append(line, wrapPiece{p.span.Text, p.width})
		}
		out = append(out, line)
	}
	return out
}

func wrapCorpus() map[string][]mdSpan {
	prose := strings.Repeat("The quick brown fox jumps over the lazy dog, then naps; well-known re-entry e.g. state-of-the-art (parenthetical) “quoted” text. ", 7)
	cjk := strings.Repeat("中文排版测试，标点符号「引号」与英文word混排。日本語の文章も、ここに入ります。한국어 문장도 있습니다. ", 14)
	url := "https://example.com/" + strings.Repeat("very-long-path-segment/", 14) + "?q=" + strings.Repeat("x", 60)
	emoji := strings.Repeat("ok 👍🏽 family 👨‍👩‍👧‍👦 flags 🇺🇸🇯🇵 keycap 1️⃣ smile😀😀😀 ", 18)
	combining := strings.Repeat("cafe\u0301 nai\u0308ve Z\u0351\u0352\u0353algo e\u0301e\u0301e\u0301e\u0301 ", 22)
	rtl := strings.Repeat("hello שלום עולם world مرحبا بالعالم 123 ", 20)
	spaces := "lead" + strings.Repeat(" ", 300) + "after " + strings.Repeat("ab ", 150)

	var code []mdSpan
	for i := range 60 {
		code = append(code, mdSpan{Text: fmt.Sprintf(" step %d calls ", i)}, mdSpan{Text: fmt.Sprintf("fn_%d(arg, other)", i), Code: true})
	}
	return map[string][]mdSpan{
		"prose":     {{Text: "Note:", Bold: true}, {Text: " " + prose}},
		"cjk":       {{Text: "前言 "}, {Text: cjk, Bold: true}},
		"tokens":    {{Text: "see "}, {Text: url + " and " + url + " " + string([]rune(prose)[:300])}},
		"code":      code,
		"emoji":     {{Text: "x ", Italic: true}, {Text: emoji}},
		"combining": {{Text: "y "}, {Text: combining}},
		"rtl":       {{Text: "z "}, {Text: rtl}},
		"spaces":    {{Text: "s "}, {Text: spaces}},
		"newlines":  {{Text: "a\n\n"}, {Text: string([]rune(prose)[:600]) + "\n" + string([]rune(cjk)[:150]), Strike: true}},
	}
}

func TestWrapMatchesLegacy(t *testing.T) {
	a := newMarkdownTestApp()
	var ops op.Ops
	var r input.Router
	widths := []int{45, 160, 333, 700}
	if testing.Short() {
		widths = []int{160, 700}
	}
	for name, spans := range wrapCorpus() {
		for _, w := range widths {
			for _, metric := range []unit.Metric{{PxPerDp: 1, PxPerSp: 1}, {PxPerDp: 1.5, PxPerSp: 1.5}} {
				ops.Reset()
				gtx := markdownTestContext(&ops, &r, w)
				gtx.Metric = metric
				want := legacyWrapLines(a, gtx, spans, unit.Sp(16), w)
				got := newWrapLines(a, gtx, spans, unit.Sp(16), w)
				if !slices.EqualFunc(got, want, slices.Equal[[]wrapPiece]) {
					for i := range min(len(got), len(want)) {
						if !slices.Equal(got[i], want[i]) {
							t.Fatalf("%s at width %d (scale %v): line %d differs from legacy wrapping:\n got  %+v\n want %+v", name, w, metric.PxPerSp, i, got[i], want[i])
						}
					}
					t.Fatalf("%s at width %d (scale %v): %d lines, legacy %d", name, w, metric.PxPerSp, len(got), len(want))
				}
			}
		}
	}
}

func TestWrapRichSpansMultiSpan(t *testing.T) {
	a := newMarkdownTestApp()
	var ops op.Ops
	var r input.Router
	spans := []mdSpan{
		{Text: "alpha bravo "},
		{Text: "charlie delta echo", Bold: true},
		{Text: " "},
		{Text: "x := compute(y)", Code: true},
		{Text: " foxtrot golf "},
		{Text: "hotel india", Link: true, URL: "https://example.com"},
		{Text: " juliet kilo lima mike november oscar papa"},
	}
	var wantWords []string
	for _, sp := range spans {
		wantWords = append(wantWords, strings.Fields(sp.Text)...)
	}
	for _, maxW := range []int{120, 140, 230, 400} {
		ops.Reset()
		gtx := markdownTestContext(&ops, &r, maxW)
		lines := a.wrapRichSpans(gtx, spans, unit.Sp(16), uiPalette.Text, defaultMDTheme(), maxW)
		if maxW < 400 && len(lines) < 2 {
			t.Fatalf("width %d: expected several lines, got %d", maxW, len(lines))
		}
		var all strings.Builder
		for li, line := range lines {
			lineW := 0
			for pi, p := range line {
				lineW += p.width + 2*p.padX
				if li > 0 && pi == 0 && !p.span.Code && strings.HasPrefix(p.span.Text, " ") {
					t.Errorf("width %d: wrapped line %d starts with a space: %q", maxW, li, p.span.Text)
				}
				all.WriteString(p.span.Text)
				if pi == len(line)-1 {
					all.WriteString(" ")
				}
			}
			if lineW > maxW {
				t.Errorf("width %d: line %d is %d px wide", maxW, li, lineW)
			}
		}
		// Words are never split across lines and keep their order.
		if got := strings.Fields(all.String()); !slices.Equal(got, wantWords) {
			t.Fatalf("width %d: words after wrapping = %q, want %q", maxW, got, wantWords)
		}
		// Every piece keeps the style of the span it came from.
		for _, line := range lines {
			for _, p := range line {
				switch {
				case strings.Contains(p.span.Text, "charlie") || strings.Contains(p.span.Text, "echo"):
					if !p.span.Bold {
						t.Errorf("width %d: piece %q lost bold", maxW, p.span.Text)
					}
				case strings.Contains(p.span.Text, "compute"):
					if !p.span.Code || p.padX == 0 {
						t.Errorf("width %d: piece %q lost code styling", maxW, p.span.Text)
					}
				case strings.Contains(p.span.Text, "hotel") || strings.Contains(p.span.Text, "india"):
					if !p.span.Link || p.span.URL != "https://example.com" {
						t.Errorf("width %d: piece %q lost its link", maxW, p.span.Text)
					}
				}
			}
		}

		ops.Reset()
		dims := a.layoutRichSpans(markdownTestContext(&ops, &r, maxW), "multi", spans, unit.Sp(16), uiPalette.Text, defaultMDTheme(), text.Start)
		if dims.Size.X > maxW || dims.Size.Y < len(lines)*gtx.Sp(16) {
			t.Errorf("width %d: layout size %v for %d lines", maxW, dims.Size, len(lines))
		}
	}
}

func TestShapeSingleLineSpanPrefixIsBounded(t *testing.T) {
	a := newMarkdownTestApp()
	var ops op.Ops
	var r input.Router
	gtx := markdownTestContext(&ops, &r, 300)
	long := strings.Repeat("word ", 20000)
	piece, runes := a.shapeSingleLineSpan(gtx, mdSpan{Text: long}, unit.Sp(16), color.NRGBA{A: 255}, 300, 0, true)
	if runes <= 0 || runes > 100 || piece.complete || piece.width > 300 {
		t.Fatalf("first line of a long span: runes=%d complete=%v width=%d", runes, piece.complete, piece.width)
	}
	short := "two words"
	piece, runes = a.shapeSingleLineSpan(gtx, mdSpan{Text: short}, unit.Sp(16), color.NRGBA{A: 255}, 300, 0, true)
	if runes != utf8.RuneCountInString(short) || !piece.complete {
		t.Fatalf("short span should fit whole: runes=%d complete=%v", runes, piece.complete)
	}
}

func BenchmarkMarkdownWrapColdCache(b *testing.B) {
	words := strings.Fields("alpha bravo charlie delta echo foxtrot golf hotel india juliet")
	for _, n := range []int{2000, 10000, 40000} {
		var sb strings.Builder
		sb.WriteString("**Note:** `code` ")
		for i := 0; sb.Len() < n; i++ {
			sb.WriteString(words[i%len(words)])
			sb.WriteByte(' ')
		}
		src := sb.String()
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			var ops op.Ops
			var r input.Router
			for range b.N {
				b.StopTimer()
				a := newMarkdownTestApp()
				ops.Reset()
				gtx := markdownTestContext(&ops, &r, 700)
				b.StartTimer()
				a.layoutMarkdown(gtx, "bench", src, defaultMDTheme())
			}
		})
	}
}

func BenchmarkParseInlineAdversarial(b *testing.B) {
	for name, s := range map[string]string{
		"stars":    strings.Repeat("*a ", 30000),
		"tildes":   strings.Repeat("~~a ", 22500),
		"brackets": strings.Repeat("[a ", 30000),
	} {
		b.Run(name, func(b *testing.B) {
			for range b.N {
				parseInlineSpans(s)
			}
		})
	}
}

// FuzzLayoutMarkdown lays out arbitrary Markdown at arbitrary widths and
// checks that layout never panics and that the image hook never receives a
// remote source. The link hook asserts that it only receives http, https,
// or mailto URLs, though without clicks the fuzzer never calls it.
func FuzzLayoutMarkdown(f *testing.F) {
	f.Add("**a** `b` [c](https://d) ![e](f.png) <g@h.io>\n\n| x | `y |\n|---|---|\n| 1 | 2 |", 120)
	f.Add("中文 😀 "+strings.Repeat("word ", 50), 37)
	f.Add("![a](/\\\\srv\\x.png) ![b](\\\\/srv/x.png) ![c](https://x/y.png) ![d](file:///C:/x.png)", 300)
	a := newMarkdownTestApp()
	f.Fuzz(func(t *testing.T, src string, width int) {
		if len(src) > 2048 || width < 1 || width > 2000 {
			return
		}
		opts := defaultMDTheme()
		opts.OpenLink = func(url string) {
			switch mdURLScheme(url) {
			case "http", "https", "mailto":
			default:
				t.Errorf("link hook received %q", url)
			}
		}
		opts.Image = func(dest string) MarkdownImage {
			// Independent check (not calling isRemoteImageSource tautologically):
			// no control characters, no UNC/protocol-relative prefixes, and no
			// non-file or remote-authority file: URLs may ever reach the local hook.
			trimmed := strings.TrimSpace(dest)
			for i := 0; i < len(trimmed); i++ {
				if trimmed[i] < 0x20 || trimmed[i] == 0x7f {
					t.Errorf("image hook received control byte in %q", dest)
					return MarkdownImage{}
				}
			}
			if len(trimmed) >= 2 && (trimmed[0] == '/' || trimmed[0] == '\\') && (trimmed[1] == '/' || trimmed[1] == '\\') {
				t.Errorf("image hook received network path %q", dest)
			}
			if s := mdURLScheme(trimmed); s != "" {
				if s != "file" {
					t.Errorf("image hook received non-file scheme %q in %q", s, dest)
				} else if u, err := url.Parse(trimmed); err == nil && u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
					t.Errorf("image hook received remote file host %q in %q", u.Host, dest)
				}
			}
			return MarkdownImage{}
		}
		var ops op.Ops
		var r input.Router
		a.layoutMarkdown(markdownTestContext(&ops, &r, width), "fuzz", src, opts)
	})
}

func TestMarkdownImageGateLinkedFallbackCoalescingAndEscapedTablePipe(t *testing.T) {
	// 1. Remote/UNC file: URLs and control-byte URLs must be blocked as remote.
	for _, remote := range []string{
		"file://attacker.example/share/a.png",
		"file:////attacker.example/share/a.png",
		"file://///attacker.example/share/a.png",
		`file:/\attacker/a.png`,
		`file:\\attacker\share\a.png`,
		"\x01https://attacker.example/a.png",
	} {
		if !isRemoteImageSource(remote) {
			t.Errorf("isRemoteImageSource(%q) = false, want true", remote)
		}
	}
	for _, local := range []string{
		"file:///C:/Users/me/pic.png",
		"file://localhost/tmp/pic.png",
		"pic.png",
		`C:\Users\me\pic.png`,
	} {
		if isRemoteImageSource(local) {
			t.Errorf("isRemoteImageSource(%q) = true, want false", local)
		}
	}

	// 2. Linked Markdown image fallback must preserve the enclosing link URL.
	sp := mdSpan{Image: true, Text: "CI", Src: "https://example.com/badge.svg", Link: true, URL: "https://example.com/build/42"}
	_, fb := resolveMDImage(sp, defaultMDTheme())
	foundOuter := false
	for _, s := range fb {
		if s.Link && s.URL == "https://example.com/build/42" {
			foundOuter = true
		}
	}
	if !foundOuter {
		t.Fatalf("linked remote image fallback dropped outer link URL: %+v", fb)
	}

	// 3. Even backslashes before trailing pipe in a table row must not leave a phantom cell.
	cells := splitTableRow(`| a | b\\|`)
	if len(cells) != 2 || cells[0] != "a" || cells[1] != `b\\` {
		t.Fatalf("splitTableRow(`| a | b\\\\|`) = %q, want [a b\\\\]", cells)
	}

	// 4. Linear coalescing on thousands of adjacent identically styled spans must stay fast.
	big := strings.Repeat("[a](https://example.com)", 20_000)
	spans := parseInlineSpans(big)
	if len(spans) != 1 || !spans[0].Link || len(spans[0].Text) != 20_000 {
		t.Fatalf("expected 1 coalesced link span of length 20000, got len=%d", len(spans))
	}
}
