package compaction

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
)

// textOnlyProvider rejects every request that carries an image, as OpenRouter
// does when no provider of the model accepts images.
type textOnlyProvider struct {
	scriptedProvider
	rejection error
}

func (p *textOnlyProvider) check(items []session.Item) error {
	for _, it := range items {
		for _, part := range append(append([]session.ContentPart(nil), it.Parts...), it.Attachments...) {
			if part.Kind == session.PartImage {
				return p.rejection
			}
		}
	}
	return nil
}

func (p *textOnlyProvider) StreamResponse(ctx context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
	if err := p.check(req.Input); err != nil {
		p.streamCalls++
		ch := make(chan provider.StreamEvent, 1)
		ch <- provider.StreamEvent{Type: provider.EventFailed, Err: err}
		close(ch)
		return ch, nil
	}
	return p.scriptedProvider.StreamResponse(ctx, req)
}

func (p *textOnlyProvider) ProbeInputTokens(ctx context.Context, req provider.Request) (provider.Usage, error) {
	if err := p.check(req.Input); err != nil {
		p.probeCalls++
		return provider.Usage{}, err
	}
	return p.scriptedProvider.ProbeInputTokens(ctx, req)
}

func noImageSupport() error {
	return &provider.APIError{StatusCode: 404, Message: "No endpoints found that support image input"}
}

var testImage = session.ContentPart{Kind: session.PartImage, MIMEType: "image/png", DataBase64: "iVBORw0KGgo="}

func TestCompactionRecoversFromARejectedToolImage(t *testing.T) {
	store := seedSession(t) // seq 1..5
	for _, it := range []session.Item{
		{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Look at the logo."}}},
		{Kind: session.KindToolCall, CallID: "c9", ToolName: "view_attachment", Arguments: `{"path":"logo.png"}`},
		{Kind: session.KindToolResult, CallID: "c9", ToolName: "view_attachment", OutputText: "Loaded logo.png", Attachments: []session.ContentPart{testImage}},
		{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Never mind the logo."}}},
	} {
		if _, err := store.AppendItem(2, "s2", it); err != nil {
			t.Fatal(err)
		}
	}
	fp := &textOnlyProvider{rejection: noImageSupport()}
	out, err := RunAutoOrManual(context.Background(), fp, store, Options{Model: "m", SystemPrompt: "S", TurnID: 2, StepID: "s2"})
	if err != nil {
		t.Fatalf("compaction must recover a session whose context the provider rejects: %v", err)
	}
	if !out.UsedFallback || !strings.Contains(out.Checkpoint.Reason, "No endpoints found that support image input") {
		t.Fatalf("expected a model-free checkpoint that records the rejection, got %+v", out.Checkpoint)
	}
	if err := fp.check(store.ActiveContext("S")); err != nil {
		t.Fatal("the rejected image is still in the active context")
	}
}

func TestCompactionRecoversFromARejectedUserImage(t *testing.T) {
	store := seedSession(t)
	if _, err := store.AppendItem(2, "s2", session.Item{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{
		{Kind: session.PartText, Text: "What is this?"}, testImage,
	}}); err != nil {
		t.Fatal(err)
	}
	fp := &textOnlyProvider{rejection: noImageSupport()}
	if _, err := RunAutoOrManual(context.Background(), fp, store, Options{Model: "m", SystemPrompt: "S", TurnID: 2, StepID: "s2"}); err != nil {
		t.Fatalf("compaction must recover a session whose context the provider rejects: %v", err)
	}
	if err := fp.check(store.ActiveContext("S")); err != nil {
		t.Fatal("the rejected image is still in the active context")
	}
}

func TestEmptySummaryIsNotCommitted(t *testing.T) {
	store := seedSession(t)
	// Every plan and the summary come back empty.
	fp := &scriptedProvider{}
	out, err := RunAutoOrManual(context.Background(), fp, store, Options{Model: "m", SystemPrompt: "S", TurnID: 1, StepID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Checkpoint.Tier != "tier1_prune_tools" || !strings.Contains(out.Checkpoint.Reason, "empty summary") {
		t.Fatalf("expected a model-free checkpoint that records the empty summary, got %+v", out.Checkpoint)
	}
	if !strings.Contains(joinedText(store.ActiveContext("S")), "Design spec v1") {
		t.Fatal("the user's message is gone from the context")
	}
	for i, req := range fp.lastReqs {
		for _, it := range req.Input {
			if it.Kind == session.KindMessage && it.TextContent() == "" {
				t.Errorf("call %d sends an empty %s message", i+1, it.Role)
			}
		}
	}
}

func TestAccountErrorsDoNotDropContext(t *testing.T) {
	for _, apiErr := range []*provider.APIError{
		{StatusCode: 401, Message: "User not found."},
		{StatusCode: 402, Message: "Insufficient credits."},
		{StatusCode: 403, Message: "Key limit exceeded."},
		{StatusCode: 200, ErrorType: "authentication", ErrorCode: "server_error", Message: "Invalid credentials"},
		{StatusCode: 503, Message: "Overloaded", Retryable: true},
	} {
		store := seedSession(t)
		fp := &scriptedProvider{streamErrs: []error{apiErr, apiErr, apiErr}}
		_, err := RunAutoOrManual(context.Background(), fp, store, Options{Model: "m", SystemPrompt: "S", TurnID: 1, StepID: "s1"})
		var got *provider.APIError
		if !errors.As(err, &got) {
			t.Errorf("%v: expected compaction to fail with the provider's error, got %v", apiErr, err)
		}
		if cp, _ := store.LastCompaction(); cp != nil {
			t.Errorf("%v: nothing may be dropped, got checkpoint %+v", apiErr, cp)
		}
	}
}

// Claude, for one, rejects a strict schema that limits a number's range.
func TestPlanSchemaUsesNoNumericLimits(t *testing.T) {
	var schema any
	if err := json.Unmarshal(compactionPlanSchema, &schema); err != nil {
		t.Fatal(err)
	}
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for _, k := range []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf"} {
				if _, ok := v[k]; ok {
					t.Errorf("the plan schema uses %q: %v", k, v)
				}
			}
			for _, child := range v {
				walk(child)
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		}
	}
	walk(schema)
}
