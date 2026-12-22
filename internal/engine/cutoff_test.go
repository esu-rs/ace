package engine

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
)

// stopWhenStreaming submits input and cancels the turn once text, the last
// thing its response streams, is on the board.
func stopWhenStreaming(t *testing.T, eng *Engine, input, text string) {
	t.Helper()
	if err := eng.SubmitUserInput(input, nil); err != nil {
		t.Fatal(err)
	}
	streamed := func() bool {
		board, _, _, _ := eng.Snapshot()
		st := board.ActiveStep()
		return st != nil && slices.ContainsFunc(st.Narrations, func(n hitl.NarrationEntry) bool { return n.Text == text })
	}
	for deadline := time.Now().Add(10 * time.Second); !streamed(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the response never streamed that far")
		}
	}
	eng.Cancel()
	if !eng.WaitIdle(10 * time.Second) {
		t.Fatal("the turn did not stop")
	}
}

// itemsOf describes the items of the log, one string each.
func itemsOf(store *session.Store) []string {
	var out []string
	for _, rec := range store.Records() {
		if rec.Kind != session.RecordItem {
			continue
		}
		switch it := rec.Item; it.Kind {
		case session.KindMessage:
			out = append(out, string(it.Role)+": "+it.TextContent())
		case session.KindToolResult:
			out = append(out, "result "+it.CallID+": "+it.OutputText)
		default:
			out = append(out, string(it.Kind)+" "+it.CallID)
		}
	}
	return out
}

// A stopped response stays in the context as far as the user saw it, followed
// by a note that is neither the user's nor the model's.
func TestStoppedResponseIsKept(t *testing.T) {
	mp := &scriptedProvider{steps: []scriptedStep{
		{items: []session.Item{
			{Kind: session.KindReasoning, ReasoningText: "A finished thought.", ReasoningID: "r1"},
			*serverItem("st_1", searchDoneRaw),
			say("I searched the docs."),
		}, cutText: "The answer is that", hang: true},
		{items: []session.Item{say("Going on.")}},
	}}
	eng, store, _ := newScriptedEngine(t, mp)
	stopWhenStreaming(t, eng, "look it up", "The answer is that")

	want := []string{
		"user: look it up",
		"reasoning ",
		"server_tool st_1",
		"assistant: I searched the docs.",
		"assistant: The answer is that",
		"user: [Harness note] The user stopped you here. Whatever you had not finished, such as a sentence or a command, was cut short.",
	}
	if got := itemsOf(store); !slices.Equal(got, want) {
		t.Fatalf("log after the stop:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// The reviewer and session_history tell the note from the user's words.
	top := store.TopLevelTranscript()
	if note := top[len(top)-1]; note.Via != session.ViaHarnessNote || !strings.HasPrefix(note.Text, "The user stopped you here.") {
		t.Errorf("transcript entry of the note = %+v", note)
	}
	res, err := store.QueryHistory(session.HistoryQuery{View: session.ViewUserOnly})
	if err != nil || len(res.Entries) != 1 || res.Entries[0].Text != "look it up" {
		t.Errorf("user_only must hold only the user's words, got %+v, %v", res.Entries, err)
	}

	runTurnAndWait(t, eng, "go on")
	if got := itemsOf(store); !slices.Equal(got[len(want):], []string{"user: go on", "assistant: Going on."}) {
		t.Errorf("the next turn should follow the note, got %q", got[len(want):])
	}
}

// Calls that were finished when the response stopped never run, but each one
// is answered, so the next request is valid.
func TestStoppedResponsePairsItsCalls(t *testing.T) {
	mp := &scriptedProvider{steps: []scriptedStep{{
		items: []session.Item{call("a", "shell", map[string]any{"command": "echo a"}), call("b", "shell", map[string]any{"command": "echo b"})},
		hang:  true,
	}}}
	eng, store, _ := newScriptedEngine(t, mp)
	stopWhenStreaming(t, eng, "run both", "unfinished thought")

	res := resultsByCallID(store)
	for _, id := range []string{"a", "b"} {
		if r := res[id]; !r.IsError || r.OutputText != notRunCanceled || r.CallSeq == 0 {
			t.Errorf("call %s: got %+v, want it paired as not run", id, r)
		}
	}
	if mp.reviewCalls != 0 {
		t.Errorf("a call from a stopped response was reviewed %d times", mp.reviewCalls)
	}
}

// A response that an error cuts off is kept too, and the note says what
// happened. Without anything to keep, there is no note.
func TestResponseCutOffByAnErrorIsKept(t *testing.T) {
	cut := errors.New("stream interrupted mid-response: connection reset")
	mp := &scriptedProvider{steps: []scriptedStep{
		{items: []session.Item{call("a", "shell", map[string]any{"command": "echo a"})}, cutText: "Half a", cutErr: cut},
		{cutErr: cut},
		{err: &provider.APIError{StatusCode: 502, Message: "bad gateway"}},
	}}
	eng, store, _ := newScriptedEngine(t, mp)
	runTurnAndWait(t, eng, "one")
	want := []string{
		"user: one",
		"tool_call a",
		"assistant: Half a",
		"result a: Not run: an error cut off the response before ace could run this call.",
		"user: [Harness note] An error cut off your response here (stream interrupted mid-response: connection reset). Whatever you had not finished is missing.",
	}
	if got := itemsOf(store); !slices.Equal(got, want) {
		t.Fatalf("log after the error:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	runTurnAndWait(t, eng, "two")
	runTurnAndWait(t, eng, "three")
	if got := itemsOf(store)[len(want):]; !slices.Equal(got, []string{"user: two", "user: three"}) {
		t.Errorf("responses that brought nothing must leave nothing behind, got %q", got)
	}
}
