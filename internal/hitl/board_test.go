package hitl

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

func turnWork(tb *TurnBoard) int {
	n := 0
	for _, st := range tb.Steps {
		if st != nil {
			n += len(st.Narrations) + len(st.Tools) + len(st.Visuals) + len(st.Decisions)
		}
	}
	return n
}

func taskByID(tb *TurnBoard, id string) (TaskItem, bool) {
	for _, t := range tb.Tasks {
		if t.ID == id {
			return t, true
		}
	}
	return TaskItem{}, false
}

func TestApplyUpdateKeepsOmittedStepsThatHoldWork(t *testing.T) {
	b := NewBoard()
	b.StartTurn(1, "req")
	if _, err := b.ApplyUpdate(BoardUpdate{Tasks: []TaskItem{
		{ID: "a", Title: "A", Status: TaskActive},
		{ID: "b", Title: "B", Status: TaskPending},
		{ID: "c", Title: "C", Status: TaskPending},
	}}); err != nil {
		t.Fatal(err)
	}
	// Work recorded on b, which the model then marks pending again and later drops.
	if _, err := b.ApplyUpdate(BoardUpdate{ActiveStepID: "b"}); err != nil {
		t.Fatal(err)
	}
	b.ActiveStep().AppendNarration(NarrationEntry{Kind: "narration", Text: "work on b"})
	if _, err := b.ApplyUpdate(BoardUpdate{
		Tasks:        []TaskItem{{ID: "a", Title: "A", Status: TaskDone}, {ID: "b", Title: "B", Status: TaskPending}, {ID: "c", Title: "C", Status: TaskActive}},
		ActiveStepID: "c",
	}); err != nil {
		t.Fatal(err)
	}
	before := turnWork(b.CurrentTurn())
	if _, err := b.ApplyUpdate(BoardUpdate{Tasks: []TaskItem{{ID: "c", Title: "C", Status: TaskActive}, {ID: "d", Title: "D", Status: TaskPending}}}); err != nil {
		t.Fatal(err)
	}
	tb := b.CurrentTurn()
	if got := turnWork(tb); got != before {
		t.Fatalf("work count changed from %d to %d after omitting step b", before, got)
	}
	bt, ok := taskByID(tb, "b")
	if !ok || bt.Status != TaskSkipped || tb.Steps["b"] == nil || tb.Steps["b"].Status != TaskSkipped {
		t.Fatalf("omitted step b with work should be kept as skipped, tasks=%+v", tb.Tasks)
	}
	if _, ok := taskByID(tb, "a"); !ok {
		t.Fatalf("omitted done step a must be kept, tasks=%+v", tb.Tasks)
	}
	// A skipped step may be resumed.
	if _, err := b.ApplyUpdate(BoardUpdate{ActiveStepID: "b"}); err != nil {
		t.Fatalf("resuming skipped step b: %v", err)
	}
	if b.ActiveStepID != "b" || tb.Steps["b"].Status != TaskActive {
		t.Fatalf("expected b active after resume, active=%q status=%q", b.ActiveStepID, tb.Steps["b"].Status)
	}
}

func TestApplyUpdateRejectsDuplicateIDsAndDoneActivation(t *testing.T) {
	b := NewBoard()
	b.StartTurn(1, "req")
	if _, err := b.ApplyUpdate(BoardUpdate{Tasks: []TaskItem{{ID: "x", Title: "X"}, {ID: " x ", Title: "X again"}}}); err == nil || !strings.Contains(err.Error(), "repeats id") {
		t.Fatalf("expected duplicate task id error, got %v", err)
	}
	if _, err := b.ApplyUpdate(BoardUpdate{Tasks: []TaskItem{{ID: "x", Title: "X", Status: TaskDone}, {ID: "y", Title: "Y"}}, ActiveStepID: "x"}); err == nil {
		t.Fatal("expected error when a task is both done and requested active")
	}
	if _, err := b.ApplyUpdate(BoardUpdate{Tasks: []TaskItem{{ID: "x", Title: "X", Status: TaskActive}, {ID: "y", Title: "Y"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ApplyUpdate(BoardUpdate{ActiveStepID: "y"}); err != nil {
		t.Fatal(err)
	}
	snap, _ := json.Marshal(b)
	if _, err := b.ApplyUpdate(BoardUpdate{ActiveStepID: "x"}); err == nil || !strings.Contains(err.Error(), "already done") {
		t.Fatalf("expected activating done step x to fail, got %v", err)
	}
	after, _ := json.Marshal(b)
	if string(snap) != string(after) {
		t.Fatal("rejected update mutated the board")
	}
}

func TestApplyUpdateTrimsRemoveThoughtIDs(t *testing.T) {
	b := NewBoard()
	b.StartTurn(1, "req")
	if _, err := b.ApplyUpdate(BoardUpdate{UpsertThoughts: []CarriedThought{{ID: "q1", Text: "why?"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ApplyUpdate(BoardUpdate{RemoveThoughts: []string{" q1 "}}); err != nil {
		t.Fatal(err)
	}
	if len(b.LiveThoughts) != 0 {
		t.Fatalf("expected thought removed by padded id, got %+v", b.LiveThoughts)
	}
}

func TestApplyUpdateAcceptsFindingThoughts(t *testing.T) {
	b := NewBoard()
	b.StartTurn(1, "req")
	if _, err := b.ApplyUpdate(BoardUpdate{UpsertThoughts: []CarriedThought{{
		ID: "finding-1", Kind: ThoughtFinding, Text: "The test confirms the behavior.", Status: ThoughtOpen,
	}}}); err != nil {
		t.Fatalf("finding thought was rejected: %v", err)
	}
	if got := b.LiveThoughts; len(got) != 1 || got[0].Kind != ThoughtFinding {
		t.Fatalf("finding thought not retained: %+v", got)
	}
}

func TestLeavingFinishedReopensItAndDropsStaleSummary(t *testing.T) {
	b := NewBoard()
	b.StartTurn(1, "req")
	if _, err := b.ApplyUpdate(BoardUpdate{Tasks: []TaskItem{{ID: "a", Title: "A", Status: TaskActive}, {ID: "b", Title: "B"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ApplyUpdate(BoardUpdate{ActiveStepID: FinishedStepID, FinishedSummary: "early summary"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ApplyUpdate(BoardUpdate{ActiveStepID: "b"}); err != nil {
		t.Fatal(err)
	}
	tb := b.CurrentTurn()
	fin := tb.Steps[FinishedStepID]
	ft, _ := taskByID(tb, FinishedStepID)
	if fin.Status != TaskPending || ft.Status != TaskPending {
		t.Fatalf("Finished should be pending again after work resumed, step=%q task=%q", fin.Status, ft.Status)
	}
	if fin.FinishedSummary != "" {
		t.Fatalf("stale Finished summary kept: %q", fin.FinishedSummary)
	}
	if tb.Tasks[len(tb.Tasks)-1].ID != FinishedStepID {
		t.Fatalf("Finished must stay last, tasks=%+v", tb.Tasks)
	}
}

func TestSnapshotTurnLeavesOutOutputAndImages(t *testing.T) {
	b := NewBoard()
	b.StartTurn(1, "first")
	b.ActiveStep().AppendTool(ToolCard{CallID: "c1", CallSeq: 2, ToolName: "shell", Output: "big output", ImageBytes: []byte{1, 2}})
	b.MarkTurnFinished("one done", nil)
	snap1, ok := b.SnapshotTurn(1)
	if !ok {
		t.Fatal("SnapshotTurn(1) not found")
	}
	tool := snap1.Turn.Steps["step-1"].Tools[0]
	if tool.Output != "" || tool.ImageBytes != nil || tool.CallSeq != 2 {
		t.Fatalf("snapshot should drop output/images and keep call_seq: %+v", tool)
	}
	if b.Step(1, "step-1").Tools[0].Output != "big output" {
		t.Fatal("SnapshotTurn mutated the live board")
	}
	if snap1.ActiveTurnID != 1 || snap1.ActiveStepID != FinishedStepID || snap1.Turn.Steps[FinishedStepID].FinishedSummary != "one done" {
		t.Fatalf("snapshot lacks the turn's state: %+v", snap1)
	}
	if _, ok := b.SnapshotTurn(2); ok {
		t.Fatal("there is no turn 2 to snapshot")
	}
}

// A quiz belongs to the end of the task. Some models fill in finished_quiz in
// every update, with nothing or with placeholders, and must neither be stopped
// by that nor have it shown to the user.
func TestFinishedQuizCountsOnlyAtTheEnd(t *testing.T) {
	const (
		start = `"tasks":[{"id":"a","title":"A","status":"active"},{"id":"finished","title":"Finished"}],"active_step_id":"a"`
		// All but the last were sent by a model in the middle of a task.
		blank       = `{"title":"","intro":"","questions":[{"id":"q1","prompt":"","options":[{"id":"o1","label":"a","description":""}],"correct_id":"o1","explanation":""}]}`
		half        = `{"title":"","intro":"","questions":[{"id":"q-empty","prompt":"placeholder","options":[{"id":"o1","label":"opt","description":"d"}],"correct_id":"o1","explanation":"e"}]}`
		placeholder = `{"title":"placeholder","intro":"placeholder","questions":[{"id":"q1","prompt":"p","options":[{"id":"o1","label":"l","description":"d"}],"correct_id":"o1","explanation":"e"}]}`
		noQuestions = `{"title":"Check","questions":[]}`
	)
	apply := func(t *testing.T, b *Board, raw string) error {
		t.Helper()
		var upd BoardUpdate
		if err := json.Unmarshal([]byte(raw), &upd); err != nil {
			t.Fatal(err)
		}
		_, err := b.ApplyUpdate(upd)
		return err
	}
	newBoard := func(t *testing.T) *Board {
		b := NewBoard()
		b.StartTurn(1, "req")
		if err := apply(t, b, "{"+start+"}"); err != nil {
			t.Fatal(err)
		}
		return b
	}

	for _, quiz := range []string{blank, half, placeholder, noQuestions, `{}`} {
		b := NewBoard()
		b.StartTurn(1, "req")
		if err := apply(t, b, "{"+start+`,"finished_summary":"","finished_quiz":`+quiz+"}"); err != nil {
			t.Errorf("a quiz in the middle of the task must not stop the update: %v (quiz %s)", err, quiz)
		}
		if err := apply(t, b, `{"active_step_id":"finished","finished_summary":"All done."}`); err != nil {
			t.Fatal(err)
		}
		if fin := b.Step(1, FinishedStepID); b.ActiveStepID != FinishedStepID || fin.FinishedSummary != "All done." || fin.FinishedQuiz != nil {
			t.Errorf("the finished step should have the summary and no quiz, got %+v (quiz %s)", fin, quiz)
		}
	}

	for name, end := range map[string]string{
		"active_step_id": `"active_step_id":"finished"`,
		"task status":    `"tasks":[{"id":"a","title":"A","status":"done"},{"id":"finished","title":"Finished","status":"active"}]`,
		"summary only":   `"finished_summary":"All done."`,
	} {
		t.Run(name, func(t *testing.T) {
			b := newBoard(t)
			if err := apply(t, b, "{"+end+`,"finished_quiz":`+blank+"}"); err != nil {
				t.Fatalf("a blank quiz is no quiz: %v", err)
			}
			if q := b.Step(1, FinishedStepID).FinishedQuiz; q != nil {
				t.Fatalf("a blank quiz was kept: %+v", q)
			}
			b = newBoard(t)
			for _, quiz := range []string{half, noQuestions} {
				before, _ := json.Marshal(b)
				if err := apply(t, b, "{"+end+`,"finished_quiz":`+quiz+"}"); err == nil || !strings.Contains(err.Error(), "finished_quiz") {
					t.Errorf("a half-filled quiz at the end should be rejected, got %v (quiz %s)", err, quiz)
				}
				if after, _ := json.Marshal(b); string(after) != string(before) {
					t.Errorf("the rejected update changed the board:\n%s\n%s", before, after)
				}
			}
			good := strings.ReplaceAll(placeholder, "placeholder", "Check")
			if err := apply(t, b, "{"+end+`,"finished_quiz":`+good+"}"); err != nil {
				t.Fatal(err)
			}
			if q := b.Step(1, FinishedStepID).FinishedQuiz; q == nil || q.Title != "Check" {
				t.Fatalf("the quiz sent at the end should be kept, got %+v", q)
			}
		})
	}

	if err := apply(t, newBoard(t), `{"active_step_id":"nope","finished_quiz":`+placeholder+"}"); err == nil || !strings.Contains(err.Error(), "active_step_id") {
		t.Errorf("an update that is wrong for another reason must still be rejected, got %v", err)
	}
}

// TestApplyUpdateNeverLosesWork drives random update sequences and checks the
// invariants every update must keep: recorded work is never lost, Finished is
// last, task ids are unique, the active step exists, and a rejected update
// leaves the board unchanged.
func TestApplyUpdateNeverLosesWork(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	ids := []string{"t1", "t2", "t3", "t4", "t5", "finished", "finish"}
	statuses := []TaskStatus{"", TaskPending, TaskActive, TaskDone, TaskSkipped}
	successes, failures := 0, 0
	for run := 0; run < 300; run++ {
		b := NewBoard()
		b.StartTurn(1, "req")
		added := 0
		for step := 0; step < 25; step++ {
			if st := b.ActiveStep(); st != nil && rng.Intn(2) == 0 {
				st.AppendNarration(NarrationEntry{Kind: "narration", Text: fmt.Sprintf("w%d", step)})
				added++
			}
			var upd BoardUpdate
			if rng.Intn(3) > 0 {
				n := 1 + rng.Intn(5)
				for i := 0; i < n; i++ {
					id := ids[rng.Intn(len(ids))]
					upd.Tasks = append(upd.Tasks, TaskItem{ID: id, Title: "T " + id, Status: statuses[rng.Intn(len(statuses))]})
				}
			}
			if rng.Intn(2) == 0 {
				upd.ActiveStepID = ids[rng.Intn(len(ids))]
			}
			before, _ := json.Marshal(b)
			if _, err := b.ApplyUpdate(upd); err != nil {
				after, _ := json.Marshal(b)
				if string(before) != string(after) {
					t.Fatalf("run %d step %d: rejected update %+v mutated the board", run, step, upd)
				}
				failures++
				continue
			}
			successes++
			tb := b.CurrentTurn()
			if got := turnWork(tb); got != added {
				t.Fatalf("run %d step %d: work count %d, want %d after update %+v", run, step, got, added, upd)
			}
			if tb.Tasks[len(tb.Tasks)-1].ID != FinishedStepID {
				t.Fatalf("run %d step %d: Finished not last: %+v", run, step, tb.Tasks)
			}
			seen := map[string]bool{}
			for _, task := range tb.Tasks {
				if seen[task.ID] {
					t.Fatalf("run %d step %d: duplicate task id %q", run, step, task.ID)
				}
				seen[task.ID] = true
				if tb.Steps[task.ID] == nil {
					t.Fatalf("run %d step %d: task %q has no step", run, step, task.ID)
				}
			}
			if tb.Steps[b.ActiveStepID] == nil {
				t.Fatalf("run %d step %d: active step %q missing", run, step, b.ActiveStepID)
			}
			for id, st := range tb.Steps {
				if !seen[id] && stepHasWork(st) {
					t.Fatalf("run %d step %d: step %q holds work but is not in tasks", run, step, id)
				}
			}
		}
	}
	if successes < 2000 || failures < 200 {
		t.Fatalf("random updates did not exercise both paths enough: %d accepted, %d rejected", successes, failures)
	}
}

func TestApplyUpdateReopensDoneFinishedAndRejectsTrailingDuplicateID(t *testing.T) {
	b := NewBoard()
	b.StartTurn(1, "req")
	if _, err := b.ApplyUpdate(BoardUpdate{Tasks: []TaskItem{{ID: "a", Title: "A", Status: TaskActive}, {ID: "b", Title: "B"}}}); err != nil {
		t.Fatal(err)
	}
	// MarkTurnFinished sets Finished.Status = TaskDone; moving back to step b must reopen Finished to TaskPending.
	b.MarkTurnFinished("all done", nil)
	if _, err := b.ApplyUpdate(BoardUpdate{ActiveStepID: "b"}); err != nil {
		t.Fatal(err)
	}
	tb := b.CurrentTurn()
	ft, _ := taskByID(tb, FinishedStepID)
	if ft.Status != TaskPending || tb.Steps[FinishedStepID].Status != TaskPending || tb.Steps[FinishedStepID].FinishedSummary != "" {
		t.Fatalf("expected Finished reopened to pending with summary cleared, task=%+v step=%+v", ft, tb.Steps[FinishedStepID])
	}

	// Trailing task titled "Finish" that reuses an earlier task's ID must be rejected as duplicate, not aliased.
	if _, err := b.ApplyUpdate(BoardUpdate{Tasks: []TaskItem{
		{ID: "b", Title: "B", Status: TaskActive},
		{ID: "b", Title: "Finish", Status: TaskPending},
	}}); err == nil || !strings.Contains(err.Error(), "repeats id") {
		t.Fatalf("expected duplicate trailing id to be rejected, got %v", err)
	}
}

func TestApplyUpdateTrailingFinishDoesNotDeleteDoneOrWorkedStep(t *testing.T) {
	// Variant A: existing TaskDone step titled "Finish" placed last without explicit "finished".
	b := NewBoard()
	b.StartTurn(1, "req")
	if _, err := b.ApplyUpdate(BoardUpdate{Tasks: []TaskItem{
		{ID: "t1", Title: "Start", Status: TaskActive},
		{ID: "t2", Title: "Finish", Status: TaskPending},
		{ID: FinishedStepID, Title: "Finished", Status: TaskPending},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ApplyUpdate(BoardUpdate{ActiveStepID: "t2"}); err != nil {
		t.Fatal(err)
	}
	b.ActiveStep().AppendNarration(NarrationEntry{Kind: "narration", Text: "done work on t2"})
	if _, err := b.ApplyUpdate(BoardUpdate{Tasks: []TaskItem{
		{ID: "t1", Title: "Start", Status: TaskDone},
		{ID: "t2", Title: "Finish", Status: TaskDone},
		{ID: "t3", Title: "Follow-up", Status: TaskActive},
		{ID: FinishedStepID, Title: "Finished", Status: TaskPending},
	}, ActiveStepID: "t3"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ApplyUpdate(BoardUpdate{Tasks: []TaskItem{
		{ID: "t3", Title: "Follow-up", Status: TaskActive},
		{ID: "t2", Title: "Finish", Status: TaskDone},
	}}); err != nil {
		t.Fatal(err)
	}
	tb := b.CurrentTurn()
	if st := tb.Steps["t2"]; st == nil || len(st.Narrations) != 1 || st.Status != TaskDone {
		t.Fatalf("done step t2 titled Finish must not be hijacked or deleted: %+v", st)
	}
	if tb.Tasks[len(tb.Tasks)-1].ID != FinishedStepID {
		t.Fatalf("Finished must still sit last, tasks=%+v", tb.Tasks)
	}

	// Variant B: existing non-done, non-prevActive step holding recorded work reused on trailing "Finished" row.
	b2 := NewBoard()
	b2.StartTurn(1, "req")
	if _, err := b2.ApplyUpdate(BoardUpdate{Tasks: []TaskItem{
		{ID: "a", Title: "A", Status: TaskActive},
		{ID: "b", Title: "B", Status: TaskPending},
		{ID: "c", Title: "C", Status: TaskPending},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b2.ApplyUpdate(BoardUpdate{ActiveStepID: "b"}); err != nil {
		t.Fatal(err)
	}
	b2.ActiveStep().AppendNarration(NarrationEntry{Kind: "narration", Text: "recorded work on b"})
	if _, err := b2.ApplyUpdate(BoardUpdate{
		Tasks:        []TaskItem{{ID: "a", Title: "A", Status: TaskDone}, {ID: "b", Title: "B", Status: TaskPending}, {ID: "c", Title: "C", Status: TaskActive}},
		ActiveStepID: "c",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b2.ApplyUpdate(BoardUpdate{Tasks: []TaskItem{
		{ID: "c", Title: "C", Status: TaskActive},
		{ID: "b", Title: "Finished", Status: TaskPending},
	}}); err != nil {
		t.Fatal(err)
	}
	tb2 := b2.CurrentTurn()
	if st := tb2.Steps["b"]; st == nil || len(st.Narrations) != 1 {
		t.Fatalf("worked step b must not be deleted when reused on a trailing Finished row: %+v", st)
	}
	if tb2.Tasks[len(tb2.Tasks)-1].ID != FinishedStepID {
		t.Fatalf("Finished must still sit last, tasks=%+v", tb2.Tasks)
	}
}

// Moving on marks the step that is left as done, unless the same update gives it
// another status, so that a blocked step need not pass for a finished one.
func TestLeftStepKeepsTheStatusItIsGiven(t *testing.T) {
	for _, status := range []TaskStatus{TaskSkipped, TaskPending} {
		b := NewBoard()
		b.StartTurn(1, "request")
		tasks := func(first TaskStatus) []TaskItem {
			return []TaskItem{{ID: "deploy", Title: "Deploy", Status: first}, {ID: "report", Title: "Report", Status: TaskPending}, {ID: FinishedStepID, Title: "Finished", Status: TaskPending}}
		}
		if _, err := b.ApplyUpdate(BoardUpdate{Tasks: tasks(TaskActive), ActiveStepID: "deploy"}); err != nil {
			t.Fatal(err)
		}
		if _, err := b.ApplyUpdate(BoardUpdate{Tasks: tasks(status), ActiveStepID: "report"}); err != nil {
			t.Fatal(err)
		}
		if got := b.Step(1, "deploy").Status; got != status || b.ActiveStepID != "report" {
			t.Errorf("the step left as %s became %s, and %s is active", status, got, b.ActiveStepID)
		}
	}
}
