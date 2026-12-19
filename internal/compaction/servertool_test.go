package compaction

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
)

const fetchItemRaw = `{"id":"st_f","type":"openrouter:web_fetch","status":"completed","url":"https://example.com","title":"Example Domain","content":"Example Domain\n\nThis domain is for examples.","httpStatus":200}`

func seedServerToolSession(t *testing.T) *session.Store {
	t.Helper()
	store, err := session.Create(t.TempDir(), "sess-comp-server-tools")
	if err != nil {
		t.Fatal(err)
	}
	text := func(role session.Role, s string) session.Item {
		return session.Item{Kind: session.KindMessage, Role: role, Parts: []session.ContentPart{{Kind: session.PartText, Text: s}}}
	}
	// Turn 1 is seqs 1-3 (with the fetch at seq 2), turn 2 seqs 4-5.
	for _, it := range []session.Item{
		text(session.RoleUser, "Read example.com"),
		{Kind: session.KindServerTool, CallID: "st_f", ToolName: session.ServerToolWebFetch, RawItem: json.RawMessage(fetchItemRaw)},
		text(session.RoleAssistant, "It is a placeholder domain."),
	} {
		if _, err := store.AppendItem(1, "s1", it); err != nil {
			t.Fatal(err)
		}
	}
	for _, it := range []session.Item{text(session.RoleUser, "Thanks"), text(session.RoleAssistant, "You're welcome.")} {
		if _, err := store.AppendItem(2, "s2", it); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

func materializedText(items []session.Item) string {
	var b strings.Builder
	for _, it := range items {
		b.WriteString(it.TextContent())
		b.WriteByte('\n')
	}
	return b.String()
}

func TestServerToolItemsAreKeptAsTextOrPrunedAsToolTraffic(t *testing.T) {
	store := seedServerToolSession(t)

	kept, upTo, err := MaterializePlan(store, Plan{DefaultAction: "tier1_prune_tools", Ops: []session.CompactionOp{{Action: session.CompactKeep, FromSeq: 2, ToSeq: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	if upTo < 2 || upTo >= 5 {
		t.Fatalf("expected the fetch compacted and the newest response (seq 5) kept, got upTo=%d", upTo)
	}
	for _, it := range kept {
		if it.Kind != session.KindMessage {
			t.Fatalf("a kept server tool item must become a plain message, got %s", it.Kind)
		}
	}
	all := materializedText(kept)
	if !strings.Contains(all, "[Kept verbatim | turn 1 seq 2 | server tool openrouter:web_fetch]") || !strings.Contains(all, "This domain is for examples.") {
		t.Fatalf("expected the fetched page kept as text:\n%s", all)
	}

	pruned, _, err := MaterializePlan(store, Plan{DefaultAction: "tier1_prune_tools"})
	if err != nil {
		t.Fatal(err)
	}
	all = materializedText(pruned)
	if strings.Contains(all, "This domain is for examples.") || !strings.Contains(all, "[Dropped seq 2: tool/reasoning traffic pruned (Tier 1)]") {
		t.Fatalf("expected Tier 1 to prune the server tool item:\n%s", all)
	}
	if !isAssistantStepItem(session.Item{Kind: session.KindServerTool}) {
		t.Fatal("a server tool item is part of the assistant's response")
	}
}

func TestCompactionSendsServerToolsWithoutRunningThem(t *testing.T) {
	store := seedSession(t)
	planJSON, _ := json.Marshal(Plan{DefaultAction: "tier1_prune_tools", Reason: "prune"})
	fp := &scriptedProvider{
		streamReplies: []string{string(planJSON)},
		probeCounts:   []int{45_000},
	}
	serverTools := provider.DefaultServerTools()
	if _, err := RunAutoOrManual(context.Background(), fp, store, Options{
		Model:        "test/main",
		Effort:       "high",
		SystemPrompt: "You are ace.",
		ServerTools:  serverTools,
		CurrentInput: 405_000,
		TurnID:       1,
		StepID:       "s1",
	}); err != nil {
		t.Fatalf("RunAutoOrManual failed: %v", err)
	}
	// Server tools alone still count as tools: the request keeps their
	// definitions for the prompt cache, with tool_choice none.
	if len(fp.lastReqs) != 1 || fp.lastReqs[0].DisableTools || len(fp.lastReqs[0].ServerTools) != len(serverTools) || fp.lastReqs[0].ToolChoice != "none" {
		t.Fatalf("expected the compaction request to carry the server tools with tool_choice none, got %+v", fp.lastReqs)
	}
	if len(fp.lastProbeReqs) == 0 || len(fp.lastProbeReqs[0].ServerTools) != len(serverTools) {
		t.Fatalf("expected the verification probe to measure with the server tools, got %+v", fp.lastProbeReqs)
	}
}
