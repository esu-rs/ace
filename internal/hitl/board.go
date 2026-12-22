package hitl

import (
	"encoding/json"
	"fmt"
	"strings"
)

// TaskStatus tracks a task item in the Left pane map/timeline.
type TaskStatus string

const (
	TaskPending TaskStatus = "pending"
	TaskActive  TaskStatus = "active"
	TaskDone    TaskStatus = "done"
	TaskSkipped TaskStatus = "skipped"
)

const FinishedStepID = "finished"

// TaskItem is one row in a request's Left-pane task list.
type TaskItem struct {
	ID          string     `json:"id"`
	Title       string     `json:"title"`
	Description string     `json:"description,omitempty"`
	Status      TaskStatus `json:"status"`
}

// ThoughtKind categorizes an entry in the Right pane (Carried Thoughts).
type ThoughtKind string

const (
	ThoughtQuestion   ThoughtKind = "question"
	ThoughtAssumption ThoughtKind = "assumption"
	ThoughtLead       ThoughtKind = "lead"
	ThoughtIdea       ThoughtKind = "idea"
	ThoughtRisk       ThoughtKind = "risk"
	ThoughtFinding    ThoughtKind = "finding"
)

// ThoughtStatus tracks the lifecycle of a carried thought.
type ThoughtStatus string

const (
	ThoughtOpen     ThoughtStatus = "open"
	ThoughtResolved ThoughtStatus = "resolved"
	ThoughtDropped  ThoughtStatus = "dropped"
)

// CarriedThought is one item in the Right-pane live mental-model board.
type CarriedThought struct {
	ID     string        `json:"id"`
	Kind   ThoughtKind   `json:"kind"`
	Text   string        `json:"text"`
	Status ThoughtStatus `json:"status"`
	Note   string        `json:"note,omitempty"`
}

// NarrationEntry captures one transparent update or collapsible reasoning block
// inside a step's Middle pane.
type NarrationEntry struct {
	Kind  string `json:"kind"` // "narration" | "reasoning" | "notice" | "compaction"
	Text  string `json:"text"`
	Order int    `json:"order,omitempty"`
	// Streaming marks a reasoning trace that the model is still streaming.
	// It is live state for the UI and is never saved.
	Streaming bool `json:"-"`
}

// ToolCard summarizes a tool invocation inside a step's Middle pane.
type ToolCard struct {
	CallID string `json:"call_id"`
	// CallSeq is the session-log seq of this card's tool-call record; it is
	// unique even when the provider reuses CallID across turns.
	CallSeq              int64  `json:"call_seq,omitempty"`
	ToolName             string `json:"tool_name"`
	Arguments            string `json:"arguments"`
	Summary              string `json:"summary"`
	Status               string `json:"status"` // reviewing | awaiting_approval | running | done | rejected | denied | canceled | error
	ReviewerVerdict      string `json:"reviewer_verdict,omitempty"`
	ReviewerReason       string `json:"reviewer_reason,omitempty"`
	ReviewerSuggestedFix string `json:"reviewer_suggested_fix,omitempty"`
	FailClosed           bool   `json:"fail_closed,omitempty"`
	ApprovalNote         string `json:"approval_note,omitempty"` // what the user wrote when approving the call
	ExitCode             int    `json:"exit_code,omitempty"`
	TimedOut             bool   `json:"timed_out,omitempty"`
	DurationMillis       int64  `json:"duration_ms,omitempty"`
	Executed             bool   `json:"executed,omitempty"`
	Truncated            bool   `json:"truncated,omitempty"`
	HasSpill             bool   `json:"has_spill,omitempty"`
	ServerSide           bool   `json:"server_side,omitempty"` // an OpenRouter server tool, run during the response without the reviewer
	Output               string `json:"output,omitempty"`
	Order                int    `json:"order,omitempty"`
	ImageMIME            string `json:"-"`
	ImageBytes           []byte `json:"-"`
	ImageFilename        string `json:"-"`
}

// QAPair records one pre-decision clarifying question and answer inside a decision card.
type QAPair struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

// DecisionCard tracks a blocking decision_prompt rendered inside a step's Middle pane.
type DecisionCard struct {
	CallID    string         `json:"call_id"`
	CallSeq   int64          `json:"call_seq,omitempty"`
	Spec      DecisionSpec   `json:"spec"`
	QA        []QAPair       `json:"qa,omitempty"`
	Pending   bool           `json:"pending"`
	Submitted bool           `json:"submitted"`
	Answers   map[string]any `json:"answers,omitempty"`
	Note      string         `json:"note,omitempty"`
	Order     int            `json:"order,omitempty"`
}

// StepSnapshot holds all Middle-pane and Right-pane state bound to one step
// for live rendering and immutable time-travel inspection.
type StepSnapshot struct {
	TurnID           int              `json:"turn_id"`
	StepID           string           `json:"step_id"`
	Title            string           `json:"title"`
	Description      string           `json:"description,omitempty"`
	Status           TaskStatus       `json:"status"`
	NextOrder        int              `json:"next_order,omitempty"`
	Narrations       []NarrationEntry `json:"narrations,omitempty"`
	Tools            []ToolCard       `json:"tools,omitempty"`
	Visuals          []VisualPanel    `json:"visuals,omitempty"`
	Decisions        []DecisionCard   `json:"decisions,omitempty"`
	FinishedSummary  string           `json:"finished_summary,omitempty"`
	FinishedQuiz     *QuizSpec        `json:"finished_quiz,omitempty"`
	ThoughtsSnapshot []CarriedThought `json:"thoughts_snapshot,omitempty"`
}

// AllocOrder returns the next strictly increasing 1-based chronological sequence
// number within this step across narrations, visuals, tools, and decisions.
func (s *StepSnapshot) AllocOrder() int {
	if max := s.maxItemOrder(); s.NextOrder < max {
		s.NextOrder = max
	}
	s.NextOrder++
	return s.NextOrder
}

// AppendNarration appends n with a fresh chronological Order and returns its index in s.Narrations.
func (s *StepSnapshot) AppendNarration(n NarrationEntry) int {
	n.Order = s.AllocOrder()
	s.Narrations = append(s.Narrations, n)
	return len(s.Narrations) - 1
}

// AppendTool appends card with a fresh chronological Order.
func (s *StepSnapshot) AppendTool(card ToolCard) {
	card.Order = s.AllocOrder()
	s.Tools = append(s.Tools, card)
}

// UpsertVisual updates an existing VisualPanel with the same ID in place (preserving
// its chronological Order) or appends a new VisualPanel at the end of the timeline.
func (s *StepSnapshot) UpsertVisual(panel VisualPanel) {
	for i := range s.Visuals {
		if s.Visuals[i].ID == panel.ID {
			if s.Visuals[i].Order > 0 {
				panel.Order = s.Visuals[i].Order
			} else {
				panel.Order = s.AllocOrder()
			}
			s.Visuals[i] = panel
			return
		}
	}
	panel.Order = s.AllocOrder()
	s.Visuals = append(s.Visuals, panel)
}

func (s *StepSnapshot) maxItemOrder() int {
	max := 0
	for _, n := range s.Narrations {
		if n.Order > max {
			max = n.Order
		}
	}
	for _, v := range s.Visuals {
		if v.Order > max {
			max = v.Order
		}
	}
	for _, tc := range s.Tools {
		if tc.Order > max {
			max = tc.Order
		}
	}
	for _, dc := range s.Decisions {
		if dc.Order > max {
			max = dc.Order
		}
	}
	return max
}

func ensurePositiveOrders(s *StepSnapshot) int {
	cur := s.maxItemOrder()
	assign := func(ord *int) {
		if *ord <= 0 {
			cur++
			*ord = cur
		}
	}
	for i := range s.Narrations {
		assign(&s.Narrations[i].Order)
	}
	for i := range s.Visuals {
		assign(&s.Visuals[i].Order)
	}
	for i := range s.Tools {
		assign(&s.Tools[i].Order)
	}
	for i := range s.Decisions {
		assign(&s.Decisions[i].Order)
	}
	if s.NextOrder < cur {
		s.NextOrder = cur
	}
	return s.NextOrder
}

func prependMigratedStep(dst, src *StepSnapshot) {
	if dst == nil || src == nil {
		return
	}
	hasSrcItems := len(src.Narrations) > 0 || len(src.Tools) > 0 || len(src.Visuals) > 0 || len(src.Decisions) > 0
	if hasSrcItems {
		srcCopy := *src
		srcCopy.Narrations = append([]NarrationEntry(nil), src.Narrations...)
		srcCopy.Tools = append([]ToolCard(nil), src.Tools...)
		if len(src.Visuals) > 0 {
			srcCopy.Visuals = make([]VisualPanel, len(src.Visuals))
			for vi, vp := range src.Visuals {
				srcCopy.Visuals[vi] = cloneVisualPanel(vp)
			}
		}
		if len(src.Decisions) > 0 {
			srcCopy.Decisions = make([]DecisionCard, len(src.Decisions))
			for di, dc := range src.Decisions {
				srcCopy.Decisions[di] = cloneDecisionCard(dc)
			}
		}
		srcMax := ensurePositiveOrders(&srcCopy)

		hasDstItems := len(dst.Narrations) > 0 || len(dst.Tools) > 0 || len(dst.Visuals) > 0 || len(dst.Decisions) > 0
		if hasDstItems && srcMax > 0 {
			_ = ensurePositiveOrders(dst)
			for i := range dst.Narrations {
				dst.Narrations[i].Order += srcMax
			}
			for i := range dst.Visuals {
				dst.Visuals[i].Order += srcMax
			}
			for i := range dst.Tools {
				dst.Tools[i].Order += srcMax
			}
			for i := range dst.Decisions {
				dst.Decisions[i].Order += srcMax
			}
		}

		if len(srcCopy.Narrations) > 0 {
			dst.Narrations = append(srcCopy.Narrations, dst.Narrations...)
		}
		if len(srcCopy.Tools) > 0 {
			dst.Tools = append(srcCopy.Tools, dst.Tools...)
		}
		if len(srcCopy.Visuals) > 0 {
			dst.Visuals = append(srcCopy.Visuals, dst.Visuals...)
		}
		if len(srcCopy.Decisions) > 0 {
			dst.Decisions = append(srcCopy.Decisions, dst.Decisions...)
		}
		if max := dst.maxItemOrder(); dst.NextOrder < max {
			dst.NextOrder = max
		}
	}
	if len(dst.ThoughtsSnapshot) == 0 && len(src.ThoughtsSnapshot) > 0 {
		dst.ThoughtsSnapshot = cloneThoughts(src.ThoughtsSnapshot)
	}
}

// TurnBoard groups all tasks and step snapshots belonging to one user request.
type TurnBoard struct {
	TurnID          int                      `json:"turn_id"`
	UserRequest     string                   `json:"user_request"`
	Tasks           []TaskItem               `json:"tasks"`
	Steps           map[string]*StepSnapshot `json:"steps"`
	FinishedAliasID string                   `json:"finished_alias_id,omitempty"`
}

// BoardUpdate is the payload accepted by the update_board tool.
type BoardUpdate struct {
	Tasks           []TaskItem       `json:"tasks,omitempty"`
	ActiveStepID    string           `json:"active_step_id,omitempty"`
	UpsertThoughts  []CarriedThought `json:"upsert_thoughts,omitempty"`
	RemoveThoughts  []string         `json:"remove_thoughts,omitempty"`
	FinishedSummary string           `json:"finished_summary,omitempty"`
	FinishedQuiz    *QuizSpec        `json:"finished_quiz,omitempty"`
}

// Board manages the complete multi-turn Left/Middle/Right state and time-travel snapshots.
type Board struct {
	Turns        []*TurnBoard     `json:"turns"`
	ActiveTurnID int              `json:"active_turn_id"`
	ActiveStepID string           `json:"active_step_id"`
	LiveThoughts []CarriedThought `json:"live_thoughts"`
}

// NewBoard creates an empty workspace board.
func NewBoard() *Board {
	return &Board{}
}

// StartTurn begins a new user request, clearing the live Right pane (while
// preserving all prior step snapshots verbatim) and creating an initial default
// task + terminal Finished entry.
func (b *Board) StartTurn(turnID int, userRequest string) *TurnBoard {
	// Clear carried thoughts upon each new request; historical step snapshots keep theirs.
	b.LiveThoughts = nil

	initStep := TaskItem{
		ID:          "step-1",
		Title:       "Understand request & plan",
		Description: "Analyze workspace context and establish the execution plan.",
		Status:      TaskActive,
	}
	finStep := TaskItem{
		ID:          FinishedStepID,
		Title:       "Finished",
		Description: "Summary and optional comprehension check.",
		Status:      TaskPending,
	}

	tb := &TurnBoard{
		TurnID:      turnID,
		UserRequest: userRequest,
		Tasks:       []TaskItem{initStep, finStep},
		Steps: map[string]*StepSnapshot{
			initStep.ID: {
				TurnID:      turnID,
				StepID:      initStep.ID,
				Title:       initStep.Title,
				Description: initStep.Description,
				Status:      TaskActive,
			},
			finStep.ID: {
				TurnID:      turnID,
				StepID:      finStep.ID,
				Title:       finStep.Title,
				Description: finStep.Description,
				Status:      TaskPending,
			},
		},
	}
	b.Turns = append(b.Turns, tb)
	b.ActiveTurnID = turnID
	b.ActiveStepID = initStep.ID
	return tb
}

// CurrentTurn returns the active TurnBoard, if any.
func (b *Board) CurrentTurn() *TurnBoard {
	for i := len(b.Turns) - 1; i >= 0; i-- {
		if b.Turns[i].TurnID == b.ActiveTurnID {
			return b.Turns[i]
		}
	}
	if len(b.Turns) > 0 {
		return b.Turns[len(b.Turns)-1]
	}
	return nil
}

// Step returns the StepSnapshot for (turnID, stepID), if found.
func (b *Board) Step(turnID int, stepID string) *StepSnapshot {
	for _, tb := range b.Turns {
		if tb.TurnID == turnID {
			return tb.Steps[stepID]
		}
	}
	return nil
}

// ActiveStep returns the currently live StepSnapshot.
func (b *Board) ActiveStep() *StepSnapshot {
	return b.Step(b.ActiveTurnID, b.ActiveStepID)
}

// ApplyUpdate applies an update_board tool call to the active turn, enforcing
// that the Finished terminator always sits at the bottom and snapshotting the
// Right pane across step transitions.
func (b *Board) ApplyUpdate(upd BoardUpdate) (stepFlipped bool, err error) {
	tb := b.CurrentTurn()
	if tb == nil {
		return false, fmt.Errorf("no active turn to update")
	}

	plan, err := validateBoardUpdate(tb, upd)
	if err != nil {
		return false, err
	}

	prevActive := b.ActiveStepID
	if prev := tb.Steps[prevActive]; prev != nil {
		prev.ThoughtsSnapshot = cloneThoughts(b.LiveThoughts)
	}

	b.applyCarriedThoughts(upd.RemoveThoughts, upd.UpsertThoughts)
	if len(plan.tasks) > 0 {
		b.reconcileTasks(tb, prevActive, plan)
	}
	b.applyActiveTransition(tb, prevActive, plan.requestedActive, upd.FinishedSummary, plan.validatedQuiz)

	if cur := tb.Steps[b.ActiveStepID]; cur != nil {
		cur.ThoughtsSnapshot = cloneThoughts(b.LiveThoughts)
	}
	return b.ActiveStepID != prevActive, nil
}

type validatedBoardUpdate struct {
	tasks            []TaskItem
	seenIDs          map[string]bool
	newFinishedAlias string
	reusedOldAlias   bool
	requestedActive  string
	validatedQuiz    *QuizSpec
}

// validateBoardUpdate validates and canonicalizes upd without mutating Board
// or the caller's slices so a rejected update leaves state untouched.
func validateBoardUpdate(tb *TurnBoard, upd BoardUpdate) (validatedBoardUpdate, error) {
	var out validatedBoardUpdate
	if len(upd.Tasks) > 0 {
		out.tasks = make([]TaskItem, len(upd.Tasks))
		copy(out.tasks, upd.Tasks)
	}

	hasExplicitFinishedID := false
	for i := range out.tasks {
		id := strings.TrimSpace(out.tasks[i].ID)
		if id == "" {
			return out, fmt.Errorf("tasks[%d].id must not be empty", i)
		}
		if !strings.EqualFold(id, FinishedStepID) && strings.TrimSpace(out.tasks[i].Title) == "" {
			return out, fmt.Errorf("tasks[%d] (%q) title must not be empty", i, id)
		}
		switch out.tasks[i].Status {
		case "", TaskPending, TaskActive, TaskDone, TaskSkipped:
		default:
			return out, fmt.Errorf("tasks[%d] (%q) has invalid status %q (expected pending, active, done, or skipped)", i, id, out.tasks[i].Status)
		}
		if strings.EqualFold(id, FinishedStepID) {
			hasExplicitFinishedID = true
			out.tasks[i].ID = FinishedStepID
			if strings.TrimSpace(out.tasks[i].Title) == "" || strings.EqualFold(strings.TrimSpace(out.tasks[i].Title), FinishedStepID) {
				out.tasks[i].Title = "Finished"
			}
		}
	}

	// Reject duplicate IDs before canonicalizing a trailing "finished"/"finish"
	// row, so a duplicate ID on the trailing row is never masked and cannot
	// hijack an existing task's ID as FinishedAliasID.
	out.seenIDs = make(map[string]bool, len(out.tasks))
	for i := range out.tasks {
		id := strings.TrimSpace(out.tasks[i].ID)
		if out.seenIDs[id] {
			return out, fmt.Errorf("tasks[%d] repeats id %q; every task id must be unique", i, id)
		}
		out.seenIDs[id] = true
	}

	// Canonicalize a trailing task titled/identified as "finished" or "finish"
	// into FinishedStepID unless that ID already belongs to a done/worked step.
	if len(out.tasks) > 0 && !hasExplicitFinishedID {
		last := &out.tasks[len(out.tasks)-1]
		candID := strings.TrimSpace(last.ID)
		candTitle := strings.TrimSpace(last.Title)
		if strings.EqualFold(candTitle, FinishedStepID) ||
			strings.EqualFold(candTitle, "finish") ||
			strings.EqualFold(candID, "finish") {
			lockedNonFinished := false
			for _, existing := range tb.Tasks {
				if existing.ID == candID && existing.ID != FinishedStepID &&
					(existing.Status == TaskDone || stepHasWork(tb.Steps[existing.ID])) {
					lockedNonFinished = true
					break
				}
			}
			if !lockedNonFinished {
				out.newFinishedAlias = candID
				delete(out.seenIDs, candID)
				out.seenIDs[FinishedStepID] = true
				last.ID = FinishedStepID
				last.Title = "Finished"
			}
		}
	}

	for i, th := range upd.UpsertThoughts {
		id := strings.TrimSpace(th.ID)
		if id == "" || strings.TrimSpace(th.Text) == "" {
			return out, fmt.Errorf("upsert_thoughts[%d] requires non-empty id and text", i)
		}
		switch th.Kind {
		case "", ThoughtQuestion, ThoughtAssumption, ThoughtLead, ThoughtIdea, ThoughtRisk, ThoughtFinding:
		default:
			return out, fmt.Errorf("upsert_thoughts[%d] (%q) has invalid kind %q (expected question, assumption, lead, idea, risk, or finding)", i, id, th.Kind)
		}
		switch th.Status {
		case "", ThoughtOpen, ThoughtResolved, ThoughtDropped:
		default:
			return out, fmt.Errorf("upsert_thoughts[%d] (%q) has invalid status %q (expected open, resolved, or dropped)", i, id, th.Status)
		}
	}

	if upd.FinishedQuiz != nil {
		qCopy := cloneQuizSpec(*upd.FinishedQuiz)
		if err := ValidateQuizSpec(&qCopy); err != nil {
			return out, fmt.Errorf("invalid finished_quiz: %w", err)
		}
		out.validatedQuiz = &qCopy
	}

	if tb.FinishedAliasID != "" {
		for _, t := range out.tasks {
			tid := strings.TrimSpace(t.ID)
			if tid == tb.FinishedAliasID && !strings.EqualFold(tid, FinishedStepID) {
				out.reusedOldAlias = true
				break
			}
		}
	}

	requestedActive := strings.TrimSpace(upd.ActiveStepID)
	if strings.EqualFold(requestedActive, FinishedStepID) ||
		(out.newFinishedAlias != "" && requestedActive == out.newFinishedAlias) ||
		(!out.reusedOldAlias && tb.FinishedAliasID != "" && requestedActive == tb.FinishedAliasID) {
		requestedActive = FinishedStepID
	}
	if requestedActive != "" && requestedActive != FinishedStepID {
		if len(out.tasks) == 0 {
			if _, ok := tb.Steps[requestedActive]; !ok {
				return out, fmt.Errorf("active_step_id %q does not match any step (current steps: %s)", upd.ActiveStepID, taskIDs(tb.Tasks))
			}
		} else {
			found := false
			for _, t := range out.tasks {
				if strings.TrimSpace(t.ID) == requestedActive {
					found = true
					break
				}
			}
			if !found {
				for _, existing := range tb.Tasks {
					if existing.Status == TaskDone && existing.ID == requestedActive {
						found = true
						break
					}
				}
			}
			if !found {
				return out, fmt.Errorf("active_step_id %q does not match any task in tasks (%s)", upd.ActiveStepID, taskIDs(out.tasks))
			}
			for _, t := range out.tasks {
				if strings.TrimSpace(t.ID) == requestedActive && t.Status == TaskDone {
					return out, fmt.Errorf("active_step_id %q is marked done in tasks; a step cannot be both done and active", upd.ActiveStepID)
				}
			}
		}
		if st := tb.Steps[requestedActive]; st != nil && st.Status == TaskDone {
			return out, fmt.Errorf("step %q is already done and its record is locked; add a new task to continue that work", upd.ActiveStepID)
		}
	}
	out.requestedActive = requestedActive
	return out, nil
}

func taskIDs(tasks []TaskItem) string {
	ids := make([]string, len(tasks))
	for i, t := range tasks {
		ids[i] = strings.TrimSpace(t.ID)
	}
	return strings.Join(ids, ", ")
}

func (b *Board) applyCarriedThoughts(removeIDs []string, upserts []CarriedThought) {
	if len(removeIDs) > 0 {
		removeSet := make(map[string]bool, len(removeIDs))
		for _, id := range removeIDs {
			removeSet[strings.TrimSpace(id)] = true
		}
		kept := b.LiveThoughts[:0]
		for _, th := range b.LiveThoughts {
			if !removeSet[th.ID] {
				kept = append(kept, th)
			}
		}
		b.LiveThoughts = kept
	}
	for _, th := range upserts {
		th.ID = strings.TrimSpace(th.ID)
		th.Text = strings.TrimSpace(th.Text)
		if th.ID == "" || th.Text == "" {
			continue
		}
		if th.Kind == "" {
			th.Kind = ThoughtLead
		}
		if th.Status == "" {
			th.Status = ThoughtOpen
		}
		updated := false
		for i := range b.LiveThoughts {
			if b.LiveThoughts[i].ID == th.ID {
				b.LiveThoughts[i] = th
				updated = true
				break
			}
		}
		if !updated {
			b.LiveThoughts = append(b.LiveThoughts, th)
		}
	}
}

func (b *Board) reconcileTasks(tb *TurnBoard, prevActive string, plan validatedBoardUpdate) {
	if plan.newFinishedAlias != "" {
		tb.FinishedAliasID = plan.newFinishedAlias
	} else if plan.reusedOldAlias {
		tb.FinishedAliasID = ""
	}
	doneLocked := make(map[string]TaskItem)
	for _, existing := range tb.Tasks {
		if existing.Status == TaskDone && existing.ID != FinishedStepID {
			doneLocked[existing.ID] = existing
		}
	}

	var nextTasks []TaskItem
	seen := make(map[string]bool)
	var finishedTask *TaskItem

	// Keep omitted done or worked steps (except outgoing prevActive, whose work
	// migrates below) so recorded work is never discarded.
	for _, existing := range tb.Tasks {
		if existing.ID == FinishedStepID || plan.seenIDs[existing.ID] {
			continue
		}
		keep := existing.Status == TaskDone || (existing.ID != prevActive && stepHasWork(tb.Steps[existing.ID]))
		if !keep {
			continue
		}
		if existing.Status != TaskDone {
			existing.Status = TaskSkipped
		}
		nextTasks = append(nextTasks, existing)
		seen[existing.ID] = true
	}

	for _, t := range plan.tasks {
		t.ID = strings.TrimSpace(t.ID)
		if t.ID == "" || seen[t.ID] {
			continue
		}
		if t.Status == "" {
			t.Status = TaskPending
		}
		if strings.EqualFold(t.ID, FinishedStepID) {
			t.ID = FinishedStepID
			if strings.TrimSpace(t.Title) == "" || strings.EqualFold(strings.TrimSpace(t.Title), FinishedStepID) {
				t.Title = "Finished"
			}
			cp := t
			finishedTask = &cp
			continue
		}
		if locked, isLocked := doneLocked[t.ID]; isLocked {
			t = locked
		}
		seen[t.ID] = true
		nextTasks = append(nextTasks, t)
	}

	if finishedTask == nil {
		ft := TaskItem{
			ID:          FinishedStepID,
			Title:       "Finished",
			Description: "Summary and optional comprehension check.",
			Status:      TaskPending,
		}
		if existingFin, ok := tb.Steps[FinishedStepID]; ok {
			ft.Status = existingFin.Status
			if existingFin.Description != "" {
				ft.Description = existingFin.Description
			}
		}
		finishedTask = &ft
	}
	nextTasks = append(nextTasks, *finishedTask)
	tb.Tasks = nextTasks

	inTasks := make(map[string]bool, len(tb.Tasks))
	for _, t := range tb.Tasks {
		inTasks[t.ID] = true
		snap, ok := tb.Steps[t.ID]
		if !ok {
			snap = &StepSnapshot{TurnID: tb.TurnID, StepID: t.ID}
			tb.Steps[t.ID] = snap
		}
		if snap.Status != TaskDone || t.ID == FinishedStepID {
			snap.Title = t.Title
			snap.Description = t.Description
			snap.Status = t.Status
		}
	}

	// Pick the incoming active step before migrating any replaced placeholder step.
	targetActive := pickTargetActiveStep(tb, inTasks, b.ActiveStepID, plan.requestedActive)
	b.ActiveStepID = targetActive

	if !inTasks[prevActive] {
		migrateTarget := targetActive
		for _, t := range tb.Tasks {
			if t.ID != FinishedStepID && t.Status == TaskDone {
				if _, wasLocked := doneLocked[t.ID]; !wasLocked {
					migrateTarget = t.ID
					break
				}
			}
		}
		if migrateTarget != prevActive {
			if oldSnap := tb.Steps[prevActive]; oldSnap != nil {
				if targetSnap := tb.Steps[migrateTarget]; targetSnap != nil {
					prependMigratedStep(targetSnap, oldSnap)
				}
			}
		}
	}
	for stepID := range tb.Steps {
		if !inTasks[stepID] {
			delete(tb.Steps, stepID)
		}
	}
}

func pickTargetActiveStep(tb *TurnBoard, inTasks map[string]bool, currentActive, requestedActive string) string {
	if requestedActive != "" && inTasks[requestedActive] {
		return requestedActive
	}
	for _, t := range tb.Tasks {
		if t.Status == TaskActive {
			return t.ID
		}
	}
	st := tb.Steps[currentActive]
	if inTasks[currentActive] && (st == nil || (st.Status != TaskDone && st.Status != TaskSkipped)) {
		return currentActive
	}
	for _, t := range tb.Tasks {
		if t.Status != TaskDone && t.Status != TaskSkipped {
			return t.ID
		}
	}
	if len(tb.Tasks) > 0 {
		return tb.Tasks[len(tb.Tasks)-1].ID
	}
	return currentActive
}

func (b *Board) applyActiveTransition(tb *TurnBoard, prevActive, requestedActive, finishedSummary string, validatedQuiz *QuizSpec) {
	newActive := requestedActive
	if newActive == "" {
		for _, t := range tb.Tasks {
			if t.Status == TaskActive {
				newActive = t.ID
				break
			}
		}
		if newActive == "" && b.ActiveStepID != "" {
			if cur := tb.Steps[b.ActiveStepID]; cur != nil && cur.Status == TaskPending {
				newActive = b.ActiveStepID
			}
		}
	}
	reopenedFinished := false
	if newActive != "" {
		if _, exists := tb.Steps[newActive]; exists {
			b.ActiveStepID = newActive
			for i := range tb.Tasks {
				id := tb.Tasks[i].ID
				if id == newActive {
					if tb.Tasks[i].Status != TaskDone {
						tb.Tasks[i].Status = TaskActive
					}
					if s := tb.Steps[newActive]; s != nil && s.Status != TaskDone {
						s.Status = TaskActive
					}
				} else if tb.Tasks[i].Status == TaskActive || (id == FinishedStepID && tb.Tasks[i].Status == TaskDone) {
					nextStatus := TaskPending
					if id == prevActive && id != FinishedStepID {
						nextStatus = TaskDone
					}
					if id == FinishedStepID {
						reopenedFinished = true
					}
					tb.Tasks[i].Status = nextStatus
					if s := tb.Steps[id]; s != nil {
						s.Status = nextStatus
					}
				}
			}
		}
	}

	if (prevActive == FinishedStepID || reopenedFinished) && b.ActiveStepID != FinishedStepID {
		if fin := tb.Steps[FinishedStepID]; fin != nil {
			fin.FinishedSummary = ""
			fin.FinishedQuiz = nil
		}
	}
	if finishedSummary != "" || validatedQuiz != nil {
		if fin := tb.Steps[FinishedStepID]; fin != nil {
			if finishedSummary != "" {
				fin.FinishedSummary = finishedSummary
			}
			if validatedQuiz != nil {
				fin.FinishedQuiz = validatedQuiz
			}
		}
	}
}

// MarkTurnFinished transitions the active turn cleanly to the Finished step.
func (b *Board) MarkTurnFinished(summary string, quiz *QuizSpec) {
	tb := b.CurrentTurn()
	if tb == nil {
		return
	}
	if cur := tb.Steps[b.ActiveStepID]; cur != nil {
		cur.ThoughtsSnapshot = cloneThoughts(b.LiveThoughts)
	}
	for i := range tb.Tasks {
		if tb.Tasks[i].ID == FinishedStepID {
			tb.Tasks[i].Status = TaskDone
		} else if tb.Tasks[i].Status == TaskActive {
			tb.Tasks[i].Status = TaskDone
		}
		if s := tb.Steps[tb.Tasks[i].ID]; s != nil {
			s.Status = tb.Tasks[i].Status
		}
	}
	if fin := tb.Steps[FinishedStepID]; fin != nil {
		fin.Status = TaskDone
		if strings.TrimSpace(summary) != "" {
			fin.FinishedSummary = summary
		}
		if quiz != nil {
			qCopy := cloneQuizSpec(*quiz)
			fin.FinishedQuiz = &qCopy
		}
		fin.ThoughtsSnapshot = cloneThoughts(b.LiveThoughts)
	}
	b.ActiveStepID = FinishedStepID
}

// Clone returns a deep copy of Board without a JSON round trip, so streaming
// deltas can snapshot cheaply. The one shared field is ToolCard.ImageBytes:
// image bytes are never modified after a card is created, so copies alias them.
func (b *Board) Clone() *Board {
	if b == nil {
		return NewBoard()
	}
	cp := &Board{
		ActiveTurnID: b.ActiveTurnID,
		ActiveStepID: b.ActiveStepID,
		LiveThoughts: cloneThoughts(b.LiveThoughts),
	}
	if len(b.Turns) > 0 {
		cp.Turns = make([]*TurnBoard, len(b.Turns))
		for i, tb := range b.Turns {
			cp.Turns[i] = cloneTurn(tb)
		}
	}
	return cp
}

// CloneShared is Clone for publishing frequent snapshots of a board that only
// ever changes its current turn (see CurrentTurn): it deep-copies the current
// turn and shares a copy of every other turn across snapshots. cache maps each
// such turn of b to its shared copy and is filled on first use, so an earlier
// turn is copied once rather than on every call. With a nil cache, the other
// turns of b itself are shared, which suits re-cloning a board that
// CloneShared returned. Shared turns must be treated as read-only.
func (b *Board) CloneShared(cache map[*TurnBoard]*TurnBoard) *Board {
	if b == nil {
		return NewBoard()
	}
	cp := &Board{
		ActiveTurnID: b.ActiveTurnID,
		ActiveStepID: b.ActiveStepID,
		LiveThoughts: cloneThoughts(b.LiveThoughts),
	}
	if len(b.Turns) == 0 {
		return cp
	}
	cur := b.CurrentTurn()
	cp.Turns = make([]*TurnBoard, len(b.Turns))
	for i, tb := range b.Turns {
		switch {
		case tb == nil || tb == cur:
			cp.Turns[i] = cloneTurn(tb)
		case cache == nil:
			cp.Turns[i] = tb
		default:
			shared, ok := cache[tb]
			if !ok {
				shared = cloneTurn(tb)
				cache[tb] = shared
			}
			cp.Turns[i] = shared
		}
	}
	return cp
}

func cloneTurn(tb *TurnBoard) *TurnBoard {
	if tb == nil {
		return nil
	}
	tCopy := &TurnBoard{
		TurnID:          tb.TurnID,
		UserRequest:     tb.UserRequest,
		Tasks:           append([]TaskItem(nil), tb.Tasks...),
		Steps:           make(map[string]*StepSnapshot, len(tb.Steps)),
		FinishedAliasID: tb.FinishedAliasID,
	}
	for k, st := range tb.Steps {
		if st == nil {
			continue
		}
		sCopy := *st
		if len(st.Narrations) > 0 {
			sCopy.Narrations = append([]NarrationEntry(nil), st.Narrations...)
		}
		if len(st.Tools) > 0 {
			sCopy.Tools = append([]ToolCard(nil), st.Tools...)
		}
		if len(st.Visuals) > 0 {
			sCopy.Visuals = make([]VisualPanel, len(st.Visuals))
			for vi, vp := range st.Visuals {
				sCopy.Visuals[vi] = cloneVisualPanel(vp)
			}
		}
		if len(st.Decisions) > 0 {
			sCopy.Decisions = make([]DecisionCard, len(st.Decisions))
			for di, dc := range st.Decisions {
				sCopy.Decisions[di] = cloneDecisionCard(dc)
			}
		}
		if st.FinishedQuiz != nil {
			qCopy := cloneQuizSpec(*st.FinishedQuiz)
			sCopy.FinishedQuiz = &qCopy
		}
		sCopy.ThoughtsSnapshot = cloneThoughts(st.ThoughtsSnapshot)
		tCopy.Steps[k] = &sCopy
	}
	return tCopy
}

// TurnSnapshot is the board state persisted to the session log after each
// update_board call and when a turn finishes: one turn plus the board-level
// fields. Tool-card Output is left empty because the paired tool-result
// record in the log holds that text; restore it from there.
type TurnSnapshot struct {
	Turn         *TurnBoard       `json:"turn"`
	ActiveTurnID int              `json:"active_turn_id"`
	ActiveStepID string           `json:"active_step_id"`
	LiveThoughts []CarriedThought `json:"live_thoughts"`
}

// SnapshotTurn deep-copies turnID and the board-level fields, clearing
// tool-card Output and image bytes. It is cheap enough to call under the
// caller's lock; marshal the result after releasing it.
func (b *Board) SnapshotTurn(turnID int) (TurnSnapshot, bool) {
	for _, tb := range b.Turns {
		if tb == nil || tb.TurnID != turnID {
			continue
		}
		turn := cloneTurn(tb)
		for _, st := range turn.Steps {
			for i := range st.Tools {
				st.Tools[i].Output = ""
				st.Tools[i].ImageMIME = ""
				st.Tools[i].ImageBytes = nil
				st.Tools[i].ImageFilename = ""
			}
		}
		return TurnSnapshot{
			Turn:         turn,
			ActiveTurnID: b.ActiveTurnID,
			ActiveStepID: b.ActiveStepID,
			LiveThoughts: cloneThoughts(b.LiveThoughts),
		}, true
	}
	return TurnSnapshot{}, false
}

// RestoreBoard rebuilds a Board from persisted snapshot payloads in log order.
// It accepts per-turn TurnSnapshot payloads and legacy whole-Board payloads; a
// later snapshot of a turn replaces an earlier one. Payloads that do not parse
// are skipped. Tool-card Output and images are not restored here.
func RestoreBoard(snaps []json.RawMessage) *Board {
	b := NewBoard()
	byTurn := make(map[int]int)
	for _, raw := range snaps {
		var probe struct {
			Turn  *TurnBoard      `json:"turn"`
			Turns json.RawMessage `json:"turns"`
		}
		if json.Unmarshal(raw, &probe) != nil {
			continue
		}
		switch {
		case probe.Turn != nil:
			var ts TurnSnapshot
			if json.Unmarshal(raw, &ts) != nil || ts.Turn == nil {
				continue
			}
			if ts.Turn.Steps == nil {
				ts.Turn.Steps = make(map[string]*StepSnapshot)
			}
			if idx, ok := byTurn[ts.Turn.TurnID]; ok {
				b.Turns[idx] = ts.Turn
			} else {
				byTurn[ts.Turn.TurnID] = len(b.Turns)
				b.Turns = append(b.Turns, ts.Turn)
			}
			b.ActiveTurnID = ts.ActiveTurnID
			b.ActiveStepID = ts.ActiveStepID
			b.LiveThoughts = ts.LiveThoughts
		case len(probe.Turns) > 0:
			var full Board
			if json.Unmarshal(raw, &full) != nil {
				continue
			}
			b = full.Clone()
			byTurn = make(map[int]int)
			for i, tb := range b.Turns {
				if tb != nil {
					byTurn[tb.TurnID] = i
				}
			}
		}
	}
	return b
}

func cloneVisualPanel(vp VisualPanel) VisualPanel {
	out := vp
	if vp.State != nil {
		out.State = cloneAnyMap(vp.State)
	}
	if vp.Computed != nil {
		out.Computed = make(map[string]string, len(vp.Computed))
		for k, v := range vp.Computed {
			out.Computed[k] = v
		}
	}
	out.Root = cloneUINode(vp.Root)
	return out
}

func cloneUINode(n UINode) UINode {
	out := n
	if len(n.Options) > 0 {
		out.Options = append([]Option(nil), n.Options...)
	}
	if len(n.Columns) > 0 {
		out.Columns = append([]string(nil), n.Columns...)
	}
	if len(n.Rows) > 0 {
		out.Rows = make([][]string, len(n.Rows))
		for i, r := range n.Rows {
			out.Rows[i] = append([]string(nil), r...)
		}
	}
	if len(n.DiffLines) > 0 {
		out.DiffLines = append([]string(nil), n.DiffLines...)
	}
	if n.Graph != nil {
		g := *n.Graph
		g.Nodes = append([]GraphNode(nil), g.Nodes...)
		g.Edges = append([]GraphEdge(nil), g.Edges...)
		out.Graph = &g
	}
	if n.Plot != nil {
		p := *n.Plot
		p.Series = make([]PlotSeries, len(p.Series))
		for i, s := range n.Plot.Series {
			sCopy := s
			sCopy.Points = append([]PlotPoint(nil), s.Points...)
			p.Series[i] = sCopy
		}
		out.Plot = &p
	}
	if n.Canvas != nil {
		c := *n.Canvas
		c.Shapes = make([]CanvasShape, len(c.Shapes))
		for i, sh := range n.Canvas.Shapes {
			shCopy := sh
			shCopy.Points = append([][2]float64(nil), sh.Points...)
			c.Shapes[i] = shCopy
		}
		out.Canvas = &c
	}
	if len(n.Children) > 0 {
		out.Children = make([]UINode, len(n.Children))
		for i, ch := range n.Children {
			out.Children[i] = cloneUINode(ch)
		}
	}
	return out
}

// CloneDecisionCard returns a deep copy of dc without JSON round-trip type loss.
func CloneDecisionCard(dc DecisionCard) DecisionCard {
	return cloneDecisionCard(dc)
}

func cloneDecisionCard(dc DecisionCard) DecisionCard {
	out := dc
	if len(dc.QA) > 0 {
		out.QA = append([]QAPair(nil), dc.QA...)
	}
	if dc.Answers != nil {
		out.Answers = cloneAnyMap(dc.Answers)
	}
	if dc.Spec.Visual != nil {
		v := cloneVisualPanel(*dc.Spec.Visual)
		out.Spec.Visual = &v
	}
	if len(dc.Spec.Questions) > 0 {
		out.Spec.Questions = make([]DecisionQuestion, len(dc.Spec.Questions))
		for i, q := range dc.Spec.Questions {
			qCopy := q
			qCopy.Options = append([]Option(nil), q.Options...)
			qCopy.Default = cloneAnyValue(q.Default)
			out.Spec.Questions[i] = qCopy
		}
	}
	return out
}

func cloneQuizSpec(q QuizSpec) QuizSpec {
	out := q
	if len(q.Questions) > 0 {
		out.Questions = make([]QuizQuestion, len(q.Questions))
		for i, qq := range q.Questions {
			qqCopy := qq
			qqCopy.Options = append([]Option(nil), qq.Options...)
			out.Questions[i] = qqCopy
		}
	}
	return out
}

// CloneAnyMap returns a recursive deep copy of a JSON-like state/answers map.
func CloneAnyMap(m map[string]any) map[string]any {
	return cloneAnyMap(m)
}

func cloneAnyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneAnyValue(v)
	}
	return out
}

func cloneAnyValue(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		return cloneAnyMap(tv)
	case map[string]bool:
		mb := make(map[string]bool, len(tv))
		for mk, mv := range tv {
			mb[mk] = mv
		}
		return mb
	case []string:
		return append([]string(nil), tv...)
	case []float64:
		return append([]float64(nil), tv...)
	case []any:
		cp := make([]any, len(tv))
		for i, elem := range tv {
			cp[i] = cloneAnyValue(elem)
		}
		return cp
	default:
		return v
	}
}

// CloneJSON serializes the whole Board, every turn included. Session logging
// uses the smaller per-turn SnapshotTurn instead.
func (b *Board) CloneJSON() (json.RawMessage, error) {
	raw, err := json.Marshal(b)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func stepHasWork(st *StepSnapshot) bool {
	return st != nil && (len(st.Narrations) > 0 || len(st.Tools) > 0 || len(st.Visuals) > 0 || len(st.Decisions) > 0)
}

func cloneThoughts(in []CarriedThought) []CarriedThought {
	if len(in) == 0 {
		return nil
	}
	out := make([]CarriedThought, len(in))
	copy(out, in)
	return out
}
