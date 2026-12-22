package ui

import (
	"fmt"
	"image"
	"slices"
	"testing"
	"time"

	"gioui.org/layout"

	"github.com/esu-rs/ace/internal/compaction"
	"github.com/esu-rs/ace/internal/engine"
	"github.com/esu-rs/ace/internal/session"
)

const (
	keep      = session.CompactKeep
	summarize = session.CompactSummarize
	drop      = session.CompactDrop
)

func compactionItems() []compaction.ProgressItem {
	items := []compaction.ProgressItem{{FromSeq: 1, ToSeq: 9, Bytes: 4000}}
	for seq := int64(10); seq < 20; seq++ {
		items = append(items, compaction.ProgressItem{FromSeq: seq, ToSeq: seq, Bytes: 1000})
	}
	return items
}

func TestItemFates(t *testing.T) {
	items := compactionItems()[:6] // the checkpoint 1–9, then 10 to 14
	for _, c := range []struct {
		name  string
		spans []compaction.Span
		want  []session.CompactionAction
	}{
		{"no spans", nil, []session.CompactionAction{"", "", "", "", "", ""}},
		{"in order", []compaction.Span{{FromSeq: 1, ToSeq: 9, Action: summarize}, {FromSeq: 11, ToSeq: 12, Action: drop}, {FromSeq: 14, ToSeq: 99, Action: compaction.Untouched}},
			[]session.CompactionAction{summarize, "", drop, drop, "", compaction.Untouched}},
		{"the narrowest wins, whatever the order", []compaction.Span{{FromSeq: 12, ToSeq: 12, Action: keep}, {FromSeq: 1, ToSeq: 14, Action: drop}},
			[]session.CompactionAction{drop, drop, drop, keep, drop, drop}},
		{"the last wins a tie", []compaction.Span{{FromSeq: 10, ToSeq: 11, Action: drop}, {FromSeq: 11, ToSeq: 12, Action: keep}},
			[]session.CompactionAction{"", drop, keep, keep, "", ""}},
		{"outside the context", []compaction.Span{{FromSeq: 50, ToSeq: 60, Action: drop}}, []session.CompactionAction{"", "", "", "", "", ""}},
	} {
		if got := itemFates(items, c.spans); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestTokenBarsShowOnlyMeasuredSizes(t *testing.T) {
	rows := func(p *compaction.Progress) []string {
		var out []string
		for _, b := range tokenBars(p) {
			out = append(out, fmt.Sprintf("%s: %s", b.label, b.value))
		}
		return out
	}
	p := &compaction.Progress{Stage: compaction.StageWrite, Method: compaction.MethodPlan, Attempt: 1, TargetTokens: 100_000}
	if got := rows(p); len(got) != 0 {
		t.Fatalf("nothing has been measured, got %q", got)
	}
	p.BeforeTokens = 412_345
	p.Stage = compaction.StageMeasure
	if got, want := rows(p), []string{"Before: 412,345 tokens", "Plan 1: measuring…"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	p.Candidates = []compaction.Candidate{{Method: compaction.MethodPlan, Attempt: 1, Tokens: 130_000}}
	if got, want := rows(p), []string{"Before: 412,345 tokens", "Plan 1: 130,000 tokens, over target"}; !slices.Equal(got, want) {
		t.Fatalf("a measured candidate is no longer being measured: got %q, want %q", got, want)
	}
	p.Method, p.Attempt = compaction.MethodSummary, 1
	p.Candidates = append(p.Candidates, compaction.Candidate{Method: compaction.MethodPlan, Attempt: 2, OverWindow: true})
	if got, want := rows(p), []string{"Before: 412,345 tokens", "Plan 1: 130,000 tokens, over target", "Plan 2: over the context window", "Summary 1: measuring…"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	p.Candidates = append(p.Candidates, compaction.Candidate{Method: compaction.MethodSummary, Attempt: 1, Tokens: 42_000, Fits: true})
	if got := rows(p); got[len(got)-1] != "Summary 1: 42,000 tokens, fits" {
		t.Fatalf("got %q", got)
	}
}

func TestCompactionCardFollowsTheProgress(t *testing.T) {
	a := newTestEnv(t, noopClient{}).app
	var h paneHarness
	h.now = time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	started := h.now
	show := func(p compaction.Progress) []string {
		p.Started, p.TargetTokens, p.BeforeTokens, p.Items = started, 100_000, 400_000, compactionItems()
		a.handleEngineEvent(engine.Event{Kind: engine.EventTelemetry, Telemetry: &engine.Telemetry{Busy: true, CompactionProgress: &p}})
		for range 90 {
			h.render(image.Pt(1380, 860), a.layoutRoot)
		}
		if _, ok := h.router.WakeupTime(); !ok {
			t.Fatal("a visible card must keep animating")
		}
		return renderedLabels(&h.router)
	}
	expect := func(labels []string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !containsLabel(labels, w) {
				t.Errorf("the card must show %q, labels=%q", w, labels)
			}
		}
	}

	p := compaction.Progress{Stage: compaction.StageWrite, Method: compaction.MethodPlan, Attempt: 1, Attempts: 3, Detail: "Planning what to keep."}
	expect(show(p), "COMPACTING CONTEXT", "attempt 1 of 3", "Planning what to keep.", "Waiting for the model's first output", "11 items not decided yet (14.0 KB)", "400,000 tokens")
	p.ReasoningBytes = 2100
	expect(show(p), "Reasoning: 2.1 KB so far")
	p.WrittenBytes, p.Draft = 512, true
	p.Spans = []compaction.Span{{FromSeq: 1, ToSeq: 9, Action: summarize, Note: "The user asked for tests.", Items: 1, Bytes: 4000}}
	expect(show(p), "Writing the plan: 512 B so far, 1 span", "seq 1–9", "The user asked for tests.", "1 item, 4.0 KB", "1 item summarized (4.0 KB)", "10 items not decided yet (10.0 KB)")
	if a.compaction.settled != 0 {
		t.Fatal("a plan that is still being written must not take effect in the map")
	}

	// Applied, the plan shows in full, one screenful after another.
	p.Stage, p.Draft = compaction.StageMeasure, false
	p.Spans = nil
	for seq := int64(10); seq < 20; seq++ {
		p.Spans = append(p.Spans, compaction.Span{FromSeq: seq, ToSeq: seq, Action: drop, Note: fmt.Sprintf("Note %d", seq), Items: 1, Bytes: 1000})
	}
	first := show(p)
	expect(first, "Waiting for the provider's exact token count of the compacted context", "measuring…", "10 items dropped (10.0 KB)")
	last := show(p)
	expect(last, "Note 19")
	if a.compaction.settled != 1 || containsLabel(last, "Note 10") {
		t.Fatalf("the list must move on to its end, settled=%v, scroll=%v", a.compaction.settled, a.compaction.scroll)
	}

	a.handleEngineEvent(engine.Event{Kind: engine.EventTelemetry, Telemetry: &engine.Telemetry{Busy: true}})
	h.render(image.Pt(1380, 860), a.layoutRoot)
	if containsLabel(renderedLabels(&h.router), "COMPACTING CONTEXT") {
		t.Fatal("the card must go once the compaction ends")
	}
}

func TestCompactionStagesMarkTheCurrentOne(t *testing.T) {
	a := newVisualTestApp()
	var h frameHarness
	for _, c := range []struct {
		method compaction.Method
		stage  compaction.Stage
		want   []string
		done   int // how many stages have a check mark
	}{
		{compaction.MethodPlan, compaction.StageWrite, []string{"Plan", "Apply", "Measure", "Save"}, 0},
		{compaction.MethodSummary, compaction.StageMeasure, []string{"Summarize", "Apply", "Measure", "Save"}, 2},
		{compaction.MethodModelFree, compaction.StageApply, []string{"Apply", "Measure", "Save"}, 0},
		{compaction.MethodAgent, compaction.StageCommit, []string{"Apply", "Measure", "Save"}, 2},
	} {
		h.render(func(gtx layout.Context) layout.Dimensions {
			return a.compactionStages(gtx, &compaction.Progress{Method: c.method, Stage: c.stage})
		}, nil)
		var names []string
		done := 0
		for _, l := range h.labels() {
			if l == "✓" {
				done++
			} else {
				names = append(names, l)
			}
		}
		if !slices.Equal(names, c.want) || done != c.done {
			t.Errorf("%s at %s: stages %q with %d done, want %q with %d", c.method, c.stage, names, done, c.want, c.done)
		}
	}
}

func TestFormatCounts(t *testing.T) {
	for n, want := range map[int]string{0: "0", 999: "999", 1000: "1,000", 123456: "123,456", 1234567: "1,234,567"} {
		if got := formatCount(n); got != want {
			t.Errorf("formatCount(%d) = %q, want %q", n, got, want)
		}
	}
	for n, want := range map[int]string{0: "0 B", 999: "999 B", 1000: "1.0 KB", 2_345_000: "2.3 MB"} {
		if got := formatBytes(n); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", n, got, want)
		}
	}
	if plural(1, "item") != "1 item" || plural(0, "item") != "0 items" || plural(1200, "span") != "1,200 spans" {
		t.Error("plural is wrong")
	}
}
