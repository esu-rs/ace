package ui

import (
	"fmt"
	"image"
	"slices"
	"strings"
	"testing"
	"time"

	"gioui.org/layout"

	"github.com/esu-rs/ace/internal/hitl"
)

func TestParseToolArguments(t *testing.T) {
	for _, c := range []struct {
		name, tool, raw string
		title, text     string
		notes           string
	}{
		{"shell", "shell", `{"command":"echo \"hi\"\nls","cwd":"C:\\work dir","timeout_seconds":90}`, "FULL COMMAND", "echo \"hi\"\nls", `in C:\work dir, timeout 1m30s`},
		{"shell defaults", "shell", `{"command":"ls"}`, "FULL COMMAND", "ls", ""},
		{"malformed shell", "shell", `{"command":`, "ARGUMENTS", `{"command":`, ""},
		{"shell without a command", "shell", `{"cmd":"ls"}`, "ARGUMENTS", `{"cmd":"ls"}`, ""},
		{"in order", "session_history", `{"view":"items","seq":12,"tags":["a", "b"],"text":"one\ntwo"}`, "ARGUMENTS", "view: items\nseq: 12\ntags: [\"a\",\"b\"]\ntext: \none\ntwo", ""},
		{"empty object", "x", `{}`, "ARGUMENTS", `{}`, ""},
		{"not an object", "x", `[1,2]`, "ARGUMENTS", `[1,2]`, ""},
		{"truncated", "x", `{"a":1,"b":`, "ARGUMENTS", `{"a":1,"b":`, ""},
	} {
		got := parseToolArguments(c.tool, c.raw)
		if got.title != c.title || got.text != c.text || strings.Join(got.notes, ", ") != c.notes || got.raw != c.raw {
			t.Errorf("%s: got %+v", c.name, got)
		}
	}
}

func TestSplitShellOutput(t *testing.T) {
	for _, c := range []struct {
		out, extra, body string
	}{
		{"exit_code: 0 | duration_ms: 12\nhello\nworld\n", "", "hello\nworld\n"},
		{"exit_code: -1 | duration_ms: 12 | timed_out: true | raw_capture_capped_at_64MB: true\nx", "raw_capture_capped_at_64MB: true", "x"},
		{"exit_code: -1 | duration_ms: 1 | wait_error: broken\n", "wait_error: broken", ""},
		{"exit_code: 0 | duration_ms: 12", "", ""},
		{"The reviewer rejected this call.\nexit_code: 0", "", "The reviewer rejected this call.\nexit_code: 0"},
	} {
		extra, body := splitShellOutput(c.out)
		if strings.Join(extra, ",") != c.extra || body != c.body {
			t.Errorf("%q: got %q and %q", c.out, extra, body)
		}
	}
}

func TestShellOutputInfo(t *testing.T) {
	for _, c := range []struct {
		card  hitl.ToolCard
		extra []string
		want  string
	}{
		{hitl.ToolCard{Status: "done", DurationMillis: 1234}, nil, "exit code 0  •  took 1.2 s"},
		{hitl.ToolCard{Status: "error", ExitCode: 3, DurationMillis: 45, Truncated: true}, nil, "exit code 3  •  took 45 ms  •  output shortened"},
		{hitl.ToolCard{Status: "error", ExitCode: -1, TimedOut: true, DurationMillis: 90_000, HasSpill: true, Truncated: true}, nil, "timed out after 1m30s  •  output shortened below; the full log is saved"},
		{hitl.ToolCard{Status: "canceled", ExitCode: -1, DurationMillis: 12_000}, []string{"io_wait_exceeded: true"}, "canceled after 12s  •  io_wait_exceeded: true"},
	} {
		if got := shellOutputInfo(c.card, c.extra); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
	for d, want := range map[time.Duration]string{-time.Second: "0 ms", 999 * time.Millisecond: "999 ms", 9999 * time.Millisecond: "9.9 s", 10 * time.Second: "10s"} {
		if got := formatShortDur(d); got != want {
			t.Errorf("%v is formatted as %q, want %q", d, got, want)
		}
	}
}

// sectionTitles renders tc expanded and returns the titles of its sections,
// from top to bottom.
func sectionTitles(a *App, h *frameHarness, tc hitl.ToolCard) []string {
	key := newToolCardKey(1, "step-1", tc)
	a.toolExpanded[key] = true
	h.render(func(gtx layout.Context) layout.Dimensions {
		gtx.Constraints.Min = image.Point{}
		return a.layoutToolCard(gtx, key, tc)
	}, nil)
	known := []string{"FULL COMMAND", "ARGUMENTS", "REVIEWER", "YOUR NOTE", "OUTPUT INFO", "RAW OUTPUT"}
	type title struct {
		text string
		y    int
	}
	var found []title
	for _, n := range h.router.AppendSemantics(nil) {
		if name, _, _ := strings.Cut(n.Desc.Label, " • "); slices.Contains(known, name) {
			found = append(found, title{n.Desc.Label, n.Desc.Bounds.Min.Y})
		}
	}
	slices.SortFunc(found, func(a, b title) int { return a.y - b.y })
	var out []string
	for _, f := range found {
		out = append(out, f.text)
	}
	return out
}

func TestToolCardSections(t *testing.T) {
	a := newTestEnv(t, noopClient{}).app
	var h frameHarness
	command := "go test ./...\ngit status"
	ran := hitl.ToolCard{
		CallID: "c1", CallSeq: 5, ToolName: "shell", Status: "done", Executed: true, DurationMillis: 2300,
		Arguments:       fmt.Sprintf(`{"command":%q,"cwd":"C:\\repo"}`, command),
		Output:          "exit_code: 0 | duration_ms: 2300\nok\n",
		ReviewerVerdict: "ask_human", ReviewerReason: "Writes to **disk**.", ReviewerSuggestedFix: "Use a copy.",
		ApprovalNote: "only once",
	}
	want := []string{"FULL COMMAND", "REVIEWER • ASK HUMAN", "YOUR NOTE", "OUTPUT INFO", "RAW OUTPUT"}
	if got := sectionTitles(a, &h, ran); !slices.Equal(got, want) {
		t.Fatalf("sections %q, want %q", got, want)
	}
	labels := h.labels()
	for _, s := range []string{`in C:\repo`, "Suggested fix", "only once", "exit code 0  •  took 2.3 s"} {
		if !containsLabel(labels, s) {
			t.Errorf("the card must show %q, labels=%q", s, labels)
		}
	}
	key := newToolCardKey(1, "step-1", ran).String()
	if got := a.sources["tool-args:"+key].text; got != command {
		t.Errorf("the card must show the whole command, got %q", got)
	}
	if got := a.sources["tool:"+key].text; got != "ok\n" {
		t.Errorf("the raw output repeats the status line: %q", got)
	}

	// A command that is still running, or never ran, has no output info.
	running := hitl.ToolCard{CallID: "c2", CallSeq: 6, ToolName: "shell", Status: "running", Arguments: `{"command":"ls"}`}
	if got := sectionTitles(a, &h, running); !slices.Equal(got, []string{"FULL COMMAND"}) {
		t.Errorf("running: sections %q", got)
	}
	rejected := hitl.ToolCard{CallID: "c3", CallSeq: 7, ToolName: "shell", Status: "rejected", Arguments: `{"command":"ls"}`, ReviewerVerdict: "reject", ReviewerReason: "No.", Output: "Rejected."}
	if got := sectionTitles(a, &h, rejected); !slices.Equal(got, []string{"FULL COMMAND", "REVIEWER • REJECT", "RAW OUTPUT"}) {
		t.Errorf("rejected: sections %q", got)
	}

	// Silence is stated rather than left for the reader to wonder about.
	silent := hitl.ToolCard{CallID: "c4", CallSeq: 8, ToolName: "shell", Status: "done", Executed: true, Arguments: `{"command":"true"}`, Output: "exit_code: 0 | duration_ms: 0\n"}
	if got := sectionTitles(a, &h, silent); !slices.Equal(got, []string{"FULL COMMAND", "OUTPUT INFO", "RAW OUTPUT"}) || !containsLabel(h.labels(), "The command printed nothing.") {
		t.Errorf("silent: sections %q, labels=%q", got, h.labels())
	}

	// A command cannot hide characters that change how it reads.
	hidden := hitl.ToolCard{CallID: "c5", CallSeq: 9, ToolName: "shell", Status: "running", Arguments: `{"command":"rm \u202etxt.exe"}`}
	sectionTitles(a, &h, hidden)
	if got := a.sources["tool-args:"+newToolCardKey(1, "step-1", hidden).String()].text; strings.ContainsRune(got, 0x202e) || !strings.Contains(got, "202E") {
		t.Errorf("a bidi override must be shown as an escape, got %q", got)
	}
}
