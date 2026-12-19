package hitl

import (
	"encoding/json"
	"testing"
)

func mustBoardJSON(t *testing.T, b *Board) string {
	t.Helper()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestCloneSharedCopiesTheCurrentTurnAndSharesEarlierOnes(t *testing.T) {
	b := NewBoard()
	b.StartTurn(1, "first")
	b.ActiveStep().AppendTool(ToolCard{CallID: "c1", ToolName: "shell", Status: "done", Output: "one"})
	b.StartTurn(2, "second")
	b.ActiveStep().AppendTool(ToolCard{CallID: "c2", ToolName: "shell", Status: "running"})

	cache := make(map[*TurnBoard]*TurnBoard)
	first := b.CloneShared(cache)
	second := b.CloneShared(cache)
	if got, want := mustBoardJSON(t, first), mustBoardJSON(t, b.Clone()); got != want {
		t.Fatalf("CloneShared differs from Clone:\n%s\n%s", got, want)
	}
	if first.Turns[0] == b.Turns[0] {
		t.Fatal("with a cache, earlier turns must be copies, not the source's own turns")
	}
	if first.Turns[0] != second.Turns[0] || len(cache) != 1 {
		t.Fatalf("an earlier turn must be copied once and shared (cache size %d)", len(cache))
	}
	if first.Turns[1] == second.Turns[1] || first.Turns[1] == b.Turns[1] {
		t.Fatal("the current turn must be deep-copied on every call")
	}

	// Changing the current turn does not reach published snapshots.
	b.ActiveStep().Tools[0].Status = "done"
	b.ActiveStep().AppendTool(ToolCard{CallID: "c3", ToolName: "shell"})
	if tools := first.Step(2, "step-1").Tools; len(tools) != 1 || tools[0].Status != "running" {
		t.Fatalf("a published snapshot changed with the board: %+v", tools)
	}
	if third := b.CloneShared(cache); len(third.Step(2, "step-1").Tools) != 2 || third.Turns[0] != first.Turns[0] {
		t.Fatal("a new snapshot must see the current turn's changes and keep sharing earlier turns")
	}

	// A nil cache shares the source's earlier turns, for re-cloning a
	// published snapshot.
	again := first.CloneShared(nil)
	if again.Turns[0] != first.Turns[0] || again.Turns[1] == first.Turns[1] {
		t.Fatal("a nil cache must share earlier turns and copy the current one")
	}
	if mustBoardJSON(t, again) != mustBoardJSON(t, first) {
		t.Fatal("re-cloning changed the snapshot")
	}

	var nilBoard *Board
	if got := nilBoard.CloneShared(cache); got == nil || len(got.Turns) != 0 {
		t.Fatalf("a nil board must clone to an empty board, got %+v", got)
	}
}
