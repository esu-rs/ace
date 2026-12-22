package compaction

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/esu-rs/ace/internal/session"
)

// Stage is what a running compaction is doing now.
type Stage string

const (
	StageWrite   Stage = "write"   // the model is writing a plan or a summary
	StageApply   Stage = "apply"   // the compacted context is being built
	StageMeasure Stage = "measure" // the provider is counting the result's input tokens
	StageCommit  Stage = "commit"  // the checkpoint is being saved
)

// Method is how the attempt in progress compacts the context.
type Method string

const (
	MethodPlan      Method = "plan"       // a plan the model writes for this compaction
	MethodAgent     Method = "agent"      // the plan of the agent's compact_context call
	MethodSummary   Method = "summary"    // one summary of everything, written by the model
	MethodModelFree Method = "model_free" // fixed rules, without a model call
)

// Untouched is the action of a Span that stays in the context as it is
// because it is after the compacted part. It appears only in Progress.
const Untouched session.CompactionAction = "untouched"

// Progress is a snapshot of a running compaction for display. It holds only
// what is known at that point: sizes are byte counts of the session's items,
// token counts come from the provider, and nothing is estimated. Its slices
// are shared between snapshots and must not be modified.
type Progress struct {
	Started  time.Time `json:"started"`
	Stage    Stage     `json:"stage"`
	Method   Method    `json:"method"`
	Detail   string    `json:"detail"` // what this attempt does and why it is needed
	Attempt  int       `json:"attempt"`
	Attempts int       `json:"attempts"` // most attempts that Method makes

	BeforeTokens int `json:"before_tokens,omitempty"` // 0 when unknown
	TargetTokens int `json:"target_tokens"`

	// Items is the active context in order, starting with the previous
	// checkpoint if there is one.
	Items []ProgressItem `json:"items,omitempty"`
	// Spans says what happens to Items. With Draft set, it holds the ops the
	// model has written so far, in the order written, which can overlap (the
	// narrowest one wins) and leave items uncovered. Otherwise it is the
	// result of applying the plan and covers every item once.
	Spans []Span `json:"spans,omitempty"`
	Draft bool   `json:"draft,omitempty"`

	// ReasoningBytes and WrittenBytes count what the model has streamed for
	// this attempt, and Excerpt is the end of the summary it is writing.
	ReasoningBytes int    `json:"reasoning_bytes,omitempty"`
	WrittenBytes   int    `json:"written_bytes,omitempty"`
	Excerpt        string `json:"excerpt,omitempty"`

	// Candidates are the compacted contexts measured so far.
	Candidates []Candidate `json:"candidates,omitempty"`
}

// ProgressItem is one item of the context being compacted.
type ProgressItem struct {
	FromSeq int64  `json:"from_seq"`
	ToSeq   int64  `json:"to_seq"` // differs from FromSeq only for the previous checkpoint
	Label   string `json:"label"`
	Bytes   int    `json:"bytes"`
}

// Span is a run of items that share one fate.
type Span struct {
	FromSeq int64                    `json:"from_seq"`
	ToSeq   int64                    `json:"to_seq"`
	Action  session.CompactionAction `json:"action"`
	Note    string                   `json:"note,omitempty"` // the tombstone's note or the start of the summary
	Items   int                      `json:"items"`
	Bytes   int                      `json:"bytes"`
}

// Candidate is a compacted context that the provider measured.
type Candidate struct {
	Method     Method `json:"method"`
	Attempt    int    `json:"attempt"`
	Tokens     int    `json:"tokens,omitempty"`
	OverWindow bool   `json:"over_window,omitempty"` // too large for the model, so Tokens is unknown
	Fits       bool   `json:"fits,omitempty"`
}

const (
	// streamInterval is the least time between two updates while the model
	// is writing.
	streamInterval = 100 * time.Millisecond
	// excerptRunes is the length of Progress.Excerpt.
	excerptRunes = 600
	// spanNoteRunes is the longest Span.Note.
	spanNoteRunes = 200
)

// tracker publishes the Progress of one compaction. Without a callback, its
// methods do nothing.
type tracker struct {
	publish  func(Progress)
	p        Progress
	streamed time.Time // when stream last published
}

// newTracker returns the tracker for compacting the active context of store.
func newTracker(opts Options, store *session.Store) *tracker {
	t := &tracker{publish: opts.OnProgress}
	if t.publish == nil {
		return t
	}
	t.p.Started = time.Now()
	t.p.BeforeTokens = opts.CurrentInput
	t.p.TargetTokens = TargetMaxTokens
	if prevCP, _ := store.LastCompaction(); prevCP != nil {
		size, _ := checkpointSize(prevCP)
		t.p.Items = append(t.p.Items, ProgressItem{FromSeq: 1, ToSeq: prevCP.UpToSeq, Label: "previous checkpoint", Bytes: size})
	}
	for _, m := range store.BuildActiveManifest() {
		t.p.Items = append(t.p.Items, ProgressItem{FromSeq: m.Seq, ToSeq: m.Seq, Label: itemLabel(m), Bytes: m.Bytes})
	}
	return t
}

// itemLabel names the kind of item m describes.
func itemLabel(m session.ManifestEntry) string {
	switch m.Kind {
	case session.KindMessage:
		return string(m.Role) + " message"
	case session.KindToolCall:
		return m.Tool + " call"
	case session.KindToolResult:
		return m.Tool + " result"
	case session.KindServerTool:
		return m.Tool
	default:
		return string(m.Kind)
	}
}

// begin starts an attempt.
func (t *tracker) begin(stage Stage, method Method, attempt, attempts int, detail string) {
	if t.publish == nil {
		return
	}
	p := &t.p
	p.Stage, p.Method, p.Attempt, p.Attempts, p.Detail = stage, method, attempt, attempts, detail
	p.Spans, p.Draft = nil, false
	p.ReasoningBytes, p.WrittenBytes, p.Excerpt = 0, 0, ""
	t.streamed = time.Time{}
	t.publish(*p)
}

// stage moves the current attempt to stage s.
func (t *tracker) stage(s Stage) {
	if t.publish == nil {
		return
	}
	t.p.Stage = s
	t.publish(t.p)
}

// stream reports what the model has streamed for the current attempt so far:
// the number of reasoning bytes and the text of its answer.
func (t *tracker) stream(reasoningBytes int, text string) {
	if t.publish == nil || time.Since(t.streamed) < streamInterval {
		return
	}
	t.streamed = time.Now()
	t.p.ReasoningBytes, t.p.WrittenBytes = reasoningBytes, len(text)
	if t.p.Method == MethodPlan {
		ops := partialOps(text)
		spans := make([]Span, 0, len(ops))
		for _, op := range ops {
			spans = append(spans, opSpan(op.FromSeq, op.ToSeq, op))
		}
		t.p.Spans, t.p.Draft = t.sized(spans), true
	} else {
		t.p.Excerpt = lastRunes(text, excerptRunes)
	}
	t.publish(t.p)
}

// spans reports what the current attempt does to the items through upToSeq;
// the items after it stay as they are.
func (t *tracker) spans(spans []Span, upToSeq int64) {
	if t.publish == nil {
		return
	}
	if n := len(t.p.Items); n > 0 && t.p.Items[n-1].ToSeq > upToSeq {
		i := slices.IndexFunc(t.p.Items, func(it ProgressItem) bool { return it.FromSeq > upToSeq })
		if i >= 0 {
			spans = append(slices.Clip(spans), Span{FromSeq: t.p.Items[i].FromSeq, ToSeq: t.p.Items[n-1].ToSeq, Action: Untouched})
		}
	}
	t.p.Spans, t.p.Draft = t.sized(spans), false
	t.publish(t.p)
}

// sized returns spans with the number and size of the items each one covers.
func (t *tracker) sized(spans []Span) []Span {
	out := slices.Clone(spans)
	for i := range out {
		sp := &out[i]
		first, _ := slices.BinarySearchFunc(t.p.Items, sp.FromSeq, func(it ProgressItem, seq int64) int {
			if it.ToSeq < seq {
				return -1
			}
			return 1
		})
		for _, it := range t.p.Items[first:] {
			if it.FromSeq > sp.ToSeq {
				break
			}
			// The previous checkpoint's size belongs to a span only if the
			// span covers all of it.
			if it.FromSeq >= sp.FromSeq && it.ToSeq <= sp.ToSeq {
				sp.Items++
				sp.Bytes += it.Bytes
			}
		}
	}
	return out
}

// measured reports the provider's token count of the current candidate.
func (t *tracker) measured(tokens int) {
	t.candidate(Candidate{Tokens: tokens, Fits: tokens <= TargetMaxTokens})
}

// overWindow reports that the current candidate is too large to measure.
func (t *tracker) overWindow() {
	t.candidate(Candidate{OverWindow: true})
}

func (t *tracker) candidate(c Candidate) {
	if t.publish == nil {
		return
	}
	c.Method, c.Attempt = t.p.Method, t.p.Attempt
	t.p.Candidates = append(slices.Clip(t.p.Candidates), c)
	t.publish(t.p)
}

// opSpan returns the span from..to as op treats it.
func opSpan(from, to int64, op session.CompactionOp) Span {
	note := op.Note
	if op.Action == session.CompactSummarize {
		note = op.Summary
	}
	note = strings.Join(strings.Fields(note), " ")
	if utf8.RuneCountInString(note) > spanNoteRunes {
		note = string([]rune(note)[:spanNoteRunes]) + "…"
	}
	return Span{FromSeq: from, ToSeq: to, Action: op.Action, Note: note}
}

// appendSpan adds the span from..to, which op decides, to spans; it must
// directly follow the last one in the active context. If that one has the same
// action and note, appendSpan extends it instead.
func appendSpan(spans []Span, from, to int64, op session.CompactionOp) []Span {
	sp := opSpan(from, to, op)
	if n := len(spans); n > 0 && spans[n-1].Action == sp.Action && spans[n-1].Note == sp.Note {
		spans[n-1].ToSeq = to
		return spans
	}
	return append(spans, sp)
}

// partialOps returns the ops that are complete in text, a compaction plan
// that the model may still be writing.
func partialOps(text string) []session.CompactionOp {
	start := strings.IndexByte(text, '{')
	if start < 0 {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(text[start:]))
	if _, err := dec.Token(); err != nil {
		return nil
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil
		}
		if key != "ops" {
			var skip json.RawMessage
			if dec.Decode(&skip) != nil {
				return nil
			}
			continue
		}
		if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
			return nil
		}
		var ops []session.CompactionOp
		for dec.More() {
			var op session.CompactionOp
			if dec.Decode(&op) != nil {
				break
			}
			ops = append(ops, op)
		}
		return ops
	}
	return nil
}

// lastRunes returns the last n runes of s.
func lastRunes(s string, n int) string {
	i := len(s)
	for ; n > 0 && i > 0; n-- {
		_, size := utf8.DecodeLastRuneInString(s[:i])
		i -= size
	}
	return s[i:]
}

// checkpointSize returns the size of the items cp carries in the context and
// the number of attachments among them.
func checkpointSize(cp *session.CompactionCheckpoint) (bytes, attachments int) {
	for _, it := range cp.MaterializedItems {
		bytes += len(it.TextContent())
		for _, p := range it.Parts {
			if p.Kind != session.PartText {
				bytes += len(p.DataBase64)
				attachments++
			}
		}
	}
	return bytes, attachments
}

// retryDetail describes the attempt that follows a failure.
func retryDetail(what, cause string) string {
	return fmt.Sprintf("%s: %s.", what, strings.TrimSuffix(cause, "."))
}
