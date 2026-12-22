package compaction

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
)

// itemProvider replies to each stream request with the next list of items.
type itemProvider struct {
	scriptedProvider
	replies [][]session.Item
}

func (p *itemProvider) StreamResponse(_ context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
	idx := p.streamCalls
	p.streamCalls++
	p.lastReqs = append(p.lastReqs, req)
	ch := make(chan provider.StreamEvent, 16)
	defer close(ch)
	if idx < len(p.replies) {
		for _, it := range p.replies[idx] {
			if it.Kind == session.KindToolCall {
				ch <- provider.StreamEvent{Type: provider.EventToolCallDelta, CallID: it.CallID, ToolName: it.ToolName, Delta: it.Arguments}
			}
			ch <- provider.StreamEvent{Type: provider.EventItemDone, Item: &it}
		}
	}
	ch <- provider.StreamEvent{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: 1000, OutputTokens: 10}}
	return ch, nil
}

func toolCall(id, name, args string) session.Item {
	return session.Item{Kind: session.KindToolCall, CallID: id, ToolName: name, Arguments: args}
}

func planOptions() Options {
	object := json.RawMessage(`{"type":"object"}`)
	return Options{
		Model: "test/main", Effort: "high", SystemPrompt: "You are ace.", TurnID: 1, StepID: "s1", CurrentInput: 405_000,
		Tools: []provider.ToolDefinition{{Name: "shell", Parameters: object}, {Name: planTool, Parameters: object}},
	}
}

const (
	planArgs    = `{"default_action":"tier1_prune_tools","reason":"prune","ops":[{"action":"summarize","from_seq":2,"to_seq":4,"summary":"read the log"}]}`
	badPlanArgs = `{"ops":[{"action":"drop","from_seq":900,"to_seq":901}]}`
)

// The plan request offers the tools exactly as a normal step does, and the
// plan is accepted as a compact_context call or as JSON text.
func TestPlanIsAcceptedAsToolCallOrText(t *testing.T) {
	message := func(text string) session.Item {
		return session.Item{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: text}}}
	}
	for name, reply := range map[string][]session.Item{
		"tool call":             {{Kind: session.KindReasoning, ReasoningText: "Thinking."}, toolCall("c1", planTool, planArgs)},
		"tool call after text":  {message("Compacting now."), toolCall("c1", planTool, planArgs)},
		"tool call among calls": {toolCall("c0", "shell", `{"command":"ls"}`), toolCall("c1", planTool, planArgs)},
		"JSON text":             {message(planArgs)},
		"fenced JSON text":      {message("```json\n" + planArgs + "\n```")},
	} {
		t.Run(name, func(t *testing.T) {
			p := &itemProvider{replies: [][]session.Item{reply}}
			opts := planOptions()
			var draft []Span
			opts.OnProgress = func(pr Progress) {
				if pr.Draft && len(pr.Spans) > 0 {
					draft = pr.Spans
				}
			}
			out, err := RunAutoOrManual(context.Background(), p, seedSession(t), opts)
			if err != nil {
				t.Fatal(err)
			}
			if out.UsedFallback || out.Checkpoint.Retries != 0 || len(out.Checkpoint.Ops) != 1 {
				t.Fatalf("expected the first plan to be applied, got %+v", out)
			}
			if len(p.lastReqs) != 1 {
				t.Fatalf("expected one model request, got %d", len(p.lastReqs))
			}
			req := p.lastReqs[0]
			if len(req.Tools) != 2 || req.ToolChoice != "" || req.DisableTools || req.JSONSchema != nil || !req.IncludeEncryptedReasoning {
				t.Fatalf("the plan request must match a normal step's, got %+v", req)
			}
			if strings.HasPrefix(name, "tool call") && (len(draft) != 1 || draft[0].FromSeq != 2 || draft[0].ToSeq != 4) {
				t.Fatalf("expected the streamed arguments to show as a draft plan, got %+v", draft)
			}
		})
	}
}

// A reply without a usable plan is sent back. Every tool call in it gets a
// result, right after the reply's own items, so the next request is valid.
func TestUnusablePlanReplyIsSentBack(t *testing.T) {
	good := []session.Item{toolCall("good", planTool, planArgs)}
	reasoning := session.Item{Kind: session.KindReasoning, ReasoningText: "Let me look first."}
	for _, tc := range []struct {
		name     string
		reply    []session.Item
		wantText string
	}{
		{"another tool", []session.Item{reasoning, toolCall("c1", "shell", `{}`), toolCall("c2", "shell", `{}`)}, "the model called shell instead of compact_context"},
		{"invalid plan", []session.Item{reasoning, toolCall("c1", planTool, badPlanArgs)}, "Correct that and send the whole plan again"},
		{"invalid JSON", []session.Item{toolCall("c1", planTool, `{"ops":`)}, "the plan is not valid JSON for the schema"},
		{"empty reply", nil, "the model returned an empty reply"},
		{"reasoning only", []session.Item{reasoning}, "the model returned an empty reply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &itemProvider{replies: [][]session.Item{tc.reply, good}}
			out, err := RunAutoOrManual(context.Background(), p, seedSession(t), planOptions())
			if err != nil {
				t.Fatal(err)
			}
			if out.UsedFallback || out.Checkpoint.Retries != 1 {
				t.Fatalf("expected the second plan to be applied, got %+v", out)
			}
			added := p.lastReqs[1].Input[len(p.lastReqs[0].Input):]
			calls := compactionReply{items: tc.reply}.toolCalls()
			if len(calls) == 0 {
				if len(added) != 1 || added[0].Role != session.RoleUser || !strings.Contains(added[0].TextContent(), tc.wantText) {
					t.Fatalf("expected one user message with the reason, got %+v", added)
				}
				return
			}
			if len(added) != len(tc.reply)+len(calls) {
				t.Fatalf("expected the reply and one result per call, got %+v", added)
			}
			for i, call := range calls {
				res := added[len(tc.reply)+i]
				if res.Kind != session.KindToolResult || res.CallID != call.CallID || !res.IsError || !strings.Contains(res.OutputText, tc.wantText) {
					t.Fatalf("expected an error result for %s, got %+v", call.CallID, res)
				}
			}
		})
	}
}

// A provider that rejects the tools is asked for JSON without them.
func TestPlanRequestRejectedWithToolsIsRetriedWithoutThem(t *testing.T) {
	p := &scriptedProvider{
		streamErrs:    []error{&provider.APIError{StatusCode: 400, Message: "tools unsupported"}, nil},
		streamReplies: []string{"", planArgs},
	}
	out, err := RunAutoOrManual(context.Background(), p, seedSession(t), planOptions())
	if err != nil || out.UsedFallback || out.Checkpoint.Retries != 0 {
		t.Fatalf("expected the plan to be applied, got %+v, %v", out, err)
	}
	if len(p.lastReqs) != 2 || !p.lastReqs[1].DisableTools || p.lastReqs[1].JSONSchema == nil {
		t.Fatalf("expected a second request with a schema and no tools, got %+v", p.lastReqs)
	}
}

// The prompt names the span that ops can cover, so that the model doesn't have
// to find out from a rejected plan that its newest response is left alone.
func TestPlanRequestNamesTheCompactableSpan(t *testing.T) {
	store := seedSession(t)
	_, upTo, err := MaterializePlan(store, Plan{})
	if err != nil {
		t.Fatal(err)
	}
	p := &itemProvider{replies: [][]session.Item{{toolCall("c1", planTool, planArgs)}}}
	if _, err := RunAutoOrManual(context.Background(), p, store, planOptions()); err != nil {
		t.Fatal(err)
	}
	input := p.lastReqs[0].Input
	prompt := input[len(input)-1].TextContent()
	want := fmt.Sprintf("ops can cover seq 1..%d; what follows (your newest response and its tool results, up to seq %d) stays as it is", upTo, upTo+1)
	if !strings.Contains(prompt, want) {
		t.Errorf("the plan request should say %q:\n%s", want, prompt)
	}
}
