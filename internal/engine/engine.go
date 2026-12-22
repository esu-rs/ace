package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/esu-rs/ace/internal/compaction"
	"github.com/esu-rs/ace/internal/config"
	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/reviewer"
	"github.com/esu-rs/ace/internal/session"
	"github.com/esu-rs/ace/internal/shell"
)

const (
	maxAttachmentBytes         = 20 * 1000 * 1000 // 20 MB
	maxShellTimeoutSeconds     = 600
	deltaBoardEmitMinGap       = 33 * time.Millisecond
	subscriberSoftQueueCap     = 128
	subscriberHardQueueCap     = 512
	maxReviewerTranscriptBytes = 256_000
	// reviewerTrimStep is the step in which what is left out of an over-long
	// reviewer transcript grows, in bytes.
	reviewerTrimStep = 32_000
	// reviewerNoteBytes is room for the note on what was left out.
	reviewerNoteBytes = 300
	// RollingTPSWindowTokens bounds the rolling main-model output TPS window to
	// the most recent 1,000 generated tokens (with proportional trimming on the
	// oldest sample so single bursts > 1,000 tokens preserve their exact rate).
	RollingTPSWindowTokens = 1000.0
)

type tpsSample struct {
	tokens float64
	secs   float64
}

// eventSubscriber decouples non-blocking engine event publishing from consumer
// channel reads via an internal mutex-guarded FIFO queue and dedicated pump
// goroutine. This guarantees strict FIFO delivery order (zero drain-and-refill
// reordering races) while coalescing replaceable snapshot/telemetry updates
// under backpressure and never dropping critical lifecycle or blocking-gate events.
type eventSubscriber struct {
	mu     sync.Mutex
	cond   *sync.Cond
	queue  []Event
	outCh  chan Event
	closed bool
	done   chan struct{}
}

func newEventSubscriber() *eventSubscriber {
	s := &eventSubscriber{
		queue: make([]Event, 0, subscriberSoftQueueCap),
		outCh: make(chan Event, subscriberSoftQueueCap),
		done:  make(chan struct{}),
	}
	s.cond = sync.NewCond(&s.mu)
	go s.pump()
	return s
}

func (s *eventSubscriber) enqueue(ev Event) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if len(s.queue) >= subscriberSoftQueueCap {
		// First try to evict/coalesce an older replaceable Snapshot or Telemetry event.
		evicted := false
		for i, old := range s.queue {
			if isReplaceableEvent(old.Kind) {
				s.queue = append(s.queue[:i], s.queue[i+1:]...)
				evicted = true
				break
			}
		}
		if !evicted {
			if isReplaceableEvent(ev.Kind) {
				// The queue is full of critical/notice events. Drop this snapshot or
				// telemetry update even though it is the newest state; the next one
				// supersedes it, and consumers can always call Snapshot().
				s.mu.Unlock()
				return
			}
			// If flooded past hard cap, evict the oldest non-gate EventNotice before anything critical.
			if len(s.queue) >= subscriberHardQueueCap {
				for i, old := range s.queue {
					if old.Kind == EventNotice {
						s.queue = append(s.queue[:i], s.queue[i+1:]...)
						break
					}
				}
			}
		}
	}
	s.queue = append(s.queue, ev)
	s.cond.Signal()
	s.mu.Unlock()
}

func (s *eventSubscriber) close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.done)
		s.cond.Broadcast()
	}
	s.mu.Unlock()
}

func (s *eventSubscriber) pump() {
	defer close(s.outCh)
	for {
		s.mu.Lock()
		for len(s.queue) == 0 && !s.closed {
			s.cond.Wait()
		}
		if s.closed {
			s.queue = nil
			s.mu.Unlock()
			return
		}
		ev := s.queue[0]
		s.queue[0] = Event{}
		s.queue = s.queue[1:]
		s.mu.Unlock()

		select {
		case s.outCh <- ev:
		case <-s.done:
			return
		}
	}
}

// Config configures one headless ace core engine instance.
type Config struct {
	WorkspaceDir   string
	HarnessDir     string
	MainModel      string
	MainEffort     string
	ReviewerModel  string
	ReviewerEffort string
	Client         provider.Client
	Store          *session.Store
	// Runner runs shell commands; nil creates one for WorkspaceDir. New points
	// its scratch directory into the session directory either way.
	Runner   *shell.Runner
	Reviewer *reviewer.Reviewer
}

type queuedSteering struct {
	Text        string
	Attachments []session.ContentPart
}

type approvalReply struct {
	Allow    bool
	Feedback string
}

type decisionReply struct {
	Clarification bool
	Question      string
	Answers       map[string]any
	Note          string
}

type clarifyBookmark struct {
	TurnID       int
	StepID       string
	CardCallID   string
	WatermarkSeq int64
}

// Engine owns the core turn loop, tool execution, reviewer gate, compaction,
// timing accounting, and HITL board state with zero GUI dependencies.
type Engine struct {
	cfg          Config
	systemPrompt string
	tools        []provider.ToolDefinition
	serverTools  []provider.ServerTool
	// acceptsImages reports whether the main model accepts images. The first
	// call can take a few seconds.
	acceptsImages func() bool

	emitMu sync.Mutex // serializes snapshot/telemetry publication order across goroutines

	mu              sync.Mutex
	board           *hitl.Board
	sharedTurns     map[*hitl.TurnBoard]*hitl.TurnBoard // copies of earlier turns that published boards share (see cloneBoardLocked)
	telemetry       Telemetry
	tlsManualSet    bool
	turnCounter     int
	busy            bool
	shuttingDown    bool
	turnCancel      context.CancelFunc
	idleDone        chan struct{}
	steering        []queuedSteering
	subscribers     []*eventSubscriber
	lastBoardEmit   time.Time
	pendingApproval *ApprovalPrompt
	approvalCh      chan approvalReply
	pendingDecision *hitl.DecisionCard
	decisionCh      chan decisionReply
	lastClarify     *clarifyBookmark

	// Wall-clock accounting excluding human-blocked intervals.
	wallAccum     time.Duration
	wallSegmentOn bool
	wallSegmentAt time.Time

	// Rolling 1,000-token main-model generation throughput (TPS) tracker.
	tpsWindow      []tpsSample
	inFlightActive bool
	inFlightStart  time.Time
	inFlightBytes  int

	// boardFlushTimer publishes the latest board once a throttled emit was
	// skipped, so the final delta of a burst is never left unpublished.
	boardFlushTimer *time.Timer
}

// opKind distinguishes what a reserved busy period is doing, so teardown can
// report cancellation and failure accurately.
type opKind int

const (
	opTurn opKind = iota
	opManualCompact
)

// toolOutcome tells the turn loop how a tool call ended.
type toolOutcome int

const (
	// toolDone: the call ran. Its result may still report a failure from the
	// command itself (nonzero exit, timeout); later calls in the batch run.
	toolDone toolOutcome = iota
	// toolStopBatch: the call did not do its job (reviewer reject, human deny,
	// invalid arguments, harness error) or needs the model's attention first
	// (decision clarification), so the remaining calls in the batch are skipped.
	toolStopBatch
	// toolCanceled: the user canceled; the turn ends.
	toolCanceled
)

// pendingCall is a persisted tool call awaiting execution.
type pendingCall struct {
	item session.Item
	seq  int64 // seq of the call's tool_call record
}

// gateResult is the outcome of the reviewer gate (and any human approval).
type gateResult struct {
	allowed  bool
	canceled bool
	// denyText is the tool result text sent to the model when !allowed.
	denyText string
	// approvalNote is feedback the human typed while approving; it is passed
	// on to the model with the tool result.
	approvalNote string
	// humanText records the human's approval-prompt input for the reviewer
	// transcript (session.Item.HumanText); empty when no human was involved.
	humanText string
}

// New constructs an Engine wired to store, provider, shell runner, and reviewer.
func New(cfg Config) (*Engine, error) {
	if cfg.Client == nil {
		return nil, errors.New("provider client must not be nil")
	}
	if cfg.Store == nil {
		return nil, errors.New("session store must not be nil")
	}
	if cfg.HarnessDir != "" && cfg.WorkspaceDir != "" && config.IsInsideHarnessDir(cfg.HarnessDir, cfg.WorkspaceDir) {
		return nil, fmt.Errorf("workspace directory %q must not reside inside protected harness directory %q", cfg.WorkspaceDir, cfg.HarnessDir)
	}
	if cfg.Runner == nil {
		cfg.Runner = shell.NewRunner(cfg.WorkspaceDir, cfg.Store.WriteSpill)
	}
	// Large Unix scripts run from short-lived files in this private,
	// session-owned directory instead of a shared temp directory.
	cfg.Runner.SetScratchDir(filepath.Join(cfg.Store.Dir(), "scratch"))
	if cfg.Reviewer == nil {
		cfg.Reviewer = reviewer.New(cfg.Client, cfg.ReviewerModel, cfg.ReviewerEffort, cfg.WorkspaceDir, cfg.HarnessDir, cfg.Runner.Env())
	}

	board, maxTurnID := restoreBoardFromStore(cfg.Store)

	e := &Engine{
		cfg:          cfg,
		systemPrompt: BuildSystemPrompt(cfg.WorkspaceDir, cfg.HarnessDir, cfg.Runner.Env()),
		tools:        ToolDefinitions(),
		serverTools:  provider.DefaultServerTools(),
		board:        board,
		sharedTurns:  make(map[*hitl.TurnBoard]*hitl.TurnBoard),
		turnCounter:  maxTurnID,
		telemetry: Telemetry{
			MainModel:            cfg.MainModel,
			MainEffort:           cfg.MainEffort,
			ReviewerModel:        cfg.ReviewerModel,
			ReviewerEffort:       cfg.ReviewerEffort,
			WorkspaceDir:         cfg.WorkspaceDir,
			SessionID:            cfg.Store.SessionID(),
			AutoCompactThreshold: compaction.AutoCompactThreshold,
			TLSStatus:            cfg.Client.LastTLSStatus(),
			ShellWarning:         cfg.Runner.Env().Warning,
			Phase:                "idle",
		},
	}
	e.acceptsImages = sync.OnceValue(e.lookUpImageSupport)

	meta, _ := json.Marshal(map[string]any{
		"main_model":      cfg.MainModel,
		"main_effort":     cfg.MainEffort,
		"reviewer_model":  cfg.ReviewerModel,
		"reviewer_effort": cfg.ReviewerEffort,
		"workspace_dir":   cfg.WorkspaceDir,
		"shell":           cfg.Runner.Env().ShellName,
	})
	_, _ = cfg.Store.AppendAudit(0, "", session.AuditRecord{
		Kind:    session.AuditSessionStart,
		Summary: "Session started",
		Detail:  meta,
	})

	return e, nil
}

// restoreBoardFromStore rebuilds the board from the newest board snapshot of
// each turn and refills what snapshots leave out: tool-card output text and
// view_attachment images, taken from the paired tool-result records, and
// server-tool card output, taken from the server-tool records.
func restoreBoardFromStore(store *session.Store) (*hitl.Board, int) {
	snaps := store.LatestBoardSnapshots()
	payloads := make([]json.RawMessage, 0, len(snaps))
	for _, rec := range snaps {
		payloads = append(payloads, rec.BoardSnap)
	}
	board := hitl.RestoreBoard(payloads)

	type turnCall struct {
		turn   int
		callID string
	}
	maxTurnID := 0
	resultsByCallSeq := make(map[int64]*session.Item)
	resultsByCallID := make(map[string]*session.Item) // newest result per ID, for cards from logs without call_seq
	serverCallsBySeq := make(map[int64]*session.Item)
	serverCalls := make(map[turnCall][]*session.Item)
	for _, rec := range store.Records() {
		if rec.TurnID > maxTurnID {
			maxTurnID = rec.TurnID
		}
		if rec.Kind != session.RecordItem || rec.Item == nil {
			continue
		}
		switch rec.Item.Kind {
		case session.KindToolResult:
			if rec.Item.CallSeq > 0 {
				resultsByCallSeq[rec.Item.CallSeq] = rec.Item
			}
			if rec.Item.CallID != "" {
				resultsByCallID[rec.Item.CallID] = rec.Item
			}
		case session.KindServerTool:
			serverCallsBySeq[rec.Seq] = rec.Item
			key := turnCall{rec.TurnID, rec.Item.CallID}
			serverCalls[key] = append(serverCalls[key], rec.Item)
		}
	}
	for _, tb := range board.Turns {
		if tb == nil {
			continue
		}
		// Walk steps in task order so legacy server-tool cards without CallSeq
		// pair chronologically when a provider reused item IDs within a turn.
		seenStep := make(map[string]bool, len(tb.Steps))
		orderedSteps := make([]*hitl.StepSnapshot, 0, len(tb.Steps))
		for _, task := range tb.Tasks {
			if st := tb.Steps[task.ID]; st != nil && !seenStep[task.ID] {
				seenStep[task.ID] = true
				orderedSteps = append(orderedSteps, st)
			}
		}
		for id, st := range tb.Steps {
			if st != nil && !seenStep[id] {
				orderedSteps = append(orderedSteps, st)
			}
		}
		for _, st := range orderedSteps {
			for i := range st.Tools {
				tc := &st.Tools[i]
				if tc.ServerSide {
					var it *session.Item
					if tc.CallSeq > 0 {
						it = serverCallsBySeq[tc.CallSeq]
					}
					if it == nil && tc.CallSeq == 0 {
						key := turnCall{tb.TurnID, tc.CallID}
						if q := serverCalls[key]; len(q) > 0 {
							it = q[0]
							serverCalls[key] = q[1:]
						}
					}
					if it != nil && tc.Output == "" {
						tc.Output = serverToolCardOutput(session.ParseServerToolCall(*it))
					}
					continue
				}
				res := resultsByCallSeq[tc.CallSeq]
				if res == nil && tc.CallSeq == 0 {
					res = resultsByCallID[tc.CallID]
				}
				if res == nil {
					continue
				}
				if tc.Output == "" {
					tc.Output = strings.TrimPrefix(res.OutputText, approvalNotePrefix(tc.ToolName, tc.ApprovalNote))
				}
				if tc.ToolName == "view_attachment" && len(tc.ImageBytes) == 0 {
					for _, att := range res.Attachments {
						if att.Kind != session.PartImage || att.DataBase64 == "" {
							continue
						}
						if raw, err := base64.StdEncoding.DecodeString(att.DataBase64); err == nil && len(raw) > 0 {
							tc.ImageMIME = att.MIMEType
							tc.ImageBytes = raw
							tc.ImageFilename = att.Filename
						}
						break
					}
				}
			}
		}
	}
	return board, maxTurnID
}

// Subscribe returns a buffered event channel receiving state updates in strict FIFO order.
// Call Unsubscribe when done (or Shutdown the engine) to release the subscriber goroutine.
func (e *Engine) Subscribe() <-chan Event {
	e.mu.Lock()
	if e.shuttingDown && !e.busy {
		e.mu.Unlock()
		ch := make(chan Event)
		close(ch)
		return ch
	}
	sub := newEventSubscriber()
	e.subscribers = append(e.subscribers, sub)
	e.mu.Unlock()
	return sub.outCh
}

// Unsubscribe detaches a channel returned by Subscribe and terminates its pump goroutine.
func (e *Engine) Unsubscribe(ch <-chan Event) {
	if ch == nil {
		return
	}
	var target *eventSubscriber
	e.mu.Lock()
	for i, sub := range e.subscribers {
		if sub.outCh == ch {
			target = sub
			e.subscribers = append(e.subscribers[:i], e.subscribers[i+1:]...)
			break
		}
	}
	e.mu.Unlock()
	if target != nil {
		target.close()
	}
}

func (e *Engine) closeSubscribers() {
	e.mu.Lock()
	subs := e.subscribers
	e.subscribers = nil
	e.mu.Unlock()
	for _, sub := range subs {
		sub.close()
	}
}

// Snapshot returns deep copies of the current board and telemetry.
func (e *Engine) Snapshot() (*hitl.Board, Telemetry, *ApprovalPrompt, *hitl.DecisionCard) {
	e.mu.Lock()
	defer e.mu.Unlock()

	boardCopy := e.board.Clone()
	tel := e.snapshotTelemetryLocked()

	var app *ApprovalPrompt
	if e.pendingApproval != nil {
		cp := *e.pendingApproval
		app = &cp
	}
	var dec *hitl.DecisionCard
	if e.pendingDecision != nil {
		cp := hitl.CloneDecisionCard(*e.pendingDecision)
		dec = &cp
	}
	return boardCopy, tel, app, dec
}

// Telemetry returns a lightweight snapshot of live operational metrics
// (including live wall-clock duration) without cloning the entire board.
func (e *Engine) Telemetry() Telemetry {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.snapshotTelemetryLocked()
}

// UpdateTLSStatus records verified TLS state from the provider handshake callback.
func (e *Engine) UpdateTLSStatus(st provider.TLSStatus) {
	e.mu.Lock()
	e.telemetry.TLSStatus = st
	e.tlsManualSet = true
	e.mu.Unlock()
	e.emitTelemetry()
}

// SubmitUserInput starts a new turn if idle, or queues mid-turn steering if active.
func (e *Engine) SubmitUserInput(text string, attachments []session.ContentPart) error {
	text = strings.TrimSpace(text)
	if text == "" && len(attachments) == 0 {
		return errors.New("input must not be empty")
	}
	attCopy := append([]session.ContentPart(nil), attachments...)

	e.mu.Lock()
	if e.shuttingDown {
		e.mu.Unlock()
		return errors.New("engine is shutting down")
	}
	if e.busy {
		e.steering = append(e.steering, queuedSteering{Text: text, Attachments: attCopy})
		e.telemetry.SteeringQueued = len(e.steering)
		e.mu.Unlock()
		e.emitTelemetry()
		return nil
	}

	e.busy = true
	idleCh := make(chan struct{})
	e.idleDone = idleCh
	nextTurnID := e.turnCounter + 1
	// The cancel func is installed while reserving, before anything slow
	// happens, so a Cancel pressed during launch is never lost.
	ctx, cancel := context.WithCancel(context.Background())
	e.turnCancel = cancel
	e.mu.Unlock()

	return e.launchReservedTurn(ctx, cancel, nextTurnID, text, attCopy, idleCh)
}

// launchReservedTurn persists the user message and starts runTurn. The caller
// has already set e.busy, e.idleDone = idleCh, and e.turnCancel = cancel.
func (e *Engine) launchReservedTurn(ctx context.Context, cancel context.CancelFunc, turnID int, text string, attachments []session.ContentPart, idleCh chan struct{}) error {
	parts := make([]session.ContentPart, 0, len(attachments)+1)
	if text != "" {
		parts = append(parts, session.ContentPart{Kind: session.PartText, Text: text})
	}
	parts = append(parts, attachments...)
	if _, err := e.cfg.Store.AppendItem(turnID, "step-1", session.Item{
		Kind:  session.KindMessage,
		Role:  session.RoleUser,
		Parts: parts,
	}); err != nil {
		cancel()
		e.mu.Lock()
		e.busy = false
		e.idleDone = nil
		e.turnCancel = nil
		e.telemetry.Busy = false
		e.telemetry.Phase = "idle"
		dropped := len(e.steering)
		e.steering = nil
		e.telemetry.SteeringQueued = 0
		lastTurn := e.turnCounter
		shuttingDown := e.shuttingDown
		e.mu.Unlock()
		if dropped > 0 {
			e.appendNotice(lastTurn, fmt.Sprintf("Could not save your message to the session log, so it was not sent; %d message(s) queued after it were discarded too.", dropped))
		}
		e.emitTelemetry()
		if shuttingDown {
			e.closeSubscribers()
		}
		close(idleCh)
		return fmt.Errorf("save message to session log: %w", err)
	}

	displayReq := text
	if displayReq == "" && len(attachments) > 0 {
		displayReq = fmt.Sprintf("[%d attachment(s)]", len(attachments))
	}

	e.mu.Lock()
	e.turnCounter = turnID
	e.lastClarify = nil
	e.telemetry.Busy = true
	e.telemetry.Phase = "thinking"
	e.board.StartTurn(turnID, displayReq)
	e.startWallLocked()
	stepID := e.board.ActiveStepID
	e.mu.Unlock()

	e.emit(Event{Kind: EventTurnStarted, TurnID: turnID, StepID: stepID})
	e.emitBoard(true)
	e.emitTelemetry()

	go e.runTurn(ctx, turnID)
	return nil
}

// ResolveApproval answers a pending reviewer ask_human escalation. callSeq is
// the prompt's CallSeq; unlike call IDs, which a provider can reuse, it
// identifies one call, so a late answer never reaches a later prompt.
func (e *Engine) ResolveApproval(callSeq int64, allow bool, feedback string) {
	e.mu.Lock()
	ch := e.approvalCh
	if e.pendingApproval == nil || e.pendingApproval.CallSeq != callSeq || ch == nil {
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()

	select {
	case ch <- approvalReply{Allow: allow, Feedback: strings.TrimSpace(feedback)}:
	default:
	}
}

// SubmitDecision commits the human's decision for the blocking decision_prompt
// whose card has callSeq as its CallSeq.
func (e *Engine) SubmitDecision(callSeq int64, answers map[string]any, note string) {
	clonedAnswers := hitl.CloneAnyMap(answers)
	e.mu.Lock()
	ch := e.decisionCh
	if e.pendingDecision == nil || e.pendingDecision.CallSeq != callSeq || ch == nil {
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()

	select {
	case ch <- decisionReply{Clarification: false, Answers: clonedAnswers, Note: strings.TrimSpace(note)}:
	default:
	}
}

// AskDecisionClarification sends a clarifying question about the decision_prompt
// whose card has callSeq as its CallSeq, without committing a decision.
func (e *Engine) AskDecisionClarification(callSeq int64, question string, draftAnswers map[string]any) {
	question = strings.TrimSpace(question)
	if question == "" {
		return
	}
	clonedDraft := hitl.CloneAnyMap(draftAnswers)
	e.mu.Lock()
	ch := e.decisionCh
	if e.pendingDecision == nil || e.pendingDecision.CallSeq != callSeq || ch == nil {
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()

	select {
	case ch <- decisionReply{Clarification: true, Question: question, Answers: clonedDraft}:
	default:
	}
}

// RequestManualCompact triggers an immediate compaction checkpoint when idle.
func (e *Engine) RequestManualCompact(focusHint string) error {
	e.mu.Lock()
	if e.shuttingDown {
		e.mu.Unlock()
		return errors.New("engine is shutting down")
	}
	if e.busy {
		e.mu.Unlock()
		return errors.New("cannot start manual compaction while a turn is active")
	}
	e.busy = true
	e.idleDone = make(chan struct{})
	e.telemetry.Busy = true
	e.telemetry.Phase = "compacting"
	e.telemetry.ManualCompaction = true
	turnID := e.turnCounter
	stepID := e.board.ActiveStepID
	curTokens := e.knownInputTokensLocked()
	e.startWallLocked()
	ctx, cancel := context.WithCancel(context.Background())
	e.turnCancel = cancel
	e.mu.Unlock()

	e.emitTelemetry()

	go func() {
		canceled := false
		hadErr := false
		defer func() {
			e.finishTurnState(ctx, opManualCompact, canceled, hadErr)
		}()

		out, err := e.runCompaction(ctx, compaction.Options{
			Model:        e.cfg.MainModel,
			Effort:       e.cfg.MainEffort,
			SystemPrompt: e.systemPrompt,
			Tools:        e.tools,
			ServerTools:  e.serverTools,
			CurrentInput: curTokens,
			FocusHint:    focusHint,
			TurnID:       turnID,
			StepID:       stepID,
			OnUsage:      e.recordMainUsage,
			OnProgress:   e.recordCompactionProgress,
		})
		if err != nil {
			if ctx.Err() != nil {
				canceled = true
				return
			}
			hadErr = true
			e.recordError(turnID, stepID, fmt.Errorf("manual compaction failed: %w", err))
			return
		}
		e.noteCompaction("Compacted context", out.Checkpoint)
	}()
	return nil
}

// noteCompaction records a committed checkpoint in telemetry and on the board.
func (e *Engine) noteCompaction(label string, cp session.CompactionCheckpoint) {
	before := "unknown"
	if cp.BeforeTokens > 0 {
		before = fmt.Sprintf("%d", cp.BeforeTokens)
	}
	text := fmt.Sprintf("%s (%s): %s -> %d input tokens; history through seq %d is now compacted.", label, cp.Tier, before, cp.AfterTokens, cp.UpToSeq)
	e.mu.Lock()
	e.telemetry.CurrentInputTokens = cp.AfterTokens
	e.telemetry.InputTokensUpperBound = false
	if st := e.board.ActiveStep(); st != nil {
		st.AppendNarration(hitl.NarrationEntry{Kind: "compaction", Text: text})
	}
	e.mu.Unlock()
	e.emitBoard(false)
	e.emitTelemetry()
}

// ReadSpillPage reads one page of a shell call's full saved output without
// exposing ~/.ace_harness paths to UI code. callSeq is the seq of the
// tool_call (or tool_result) record and identifies the call exactly; when it
// is 0, callID is used and must match exactly one saved output. startByte
// continues a line longer than one page (see HistoryResult.NextStartByte).
func (e *Engine) ReadSpillPage(callSeq int64, callID string, startLine, startByte, maxLines int) (session.HistoryResult, error) {
	q := session.HistoryQuery{
		View:      session.ViewSpill,
		StartLine: startLine,
		StartByte: startByte,
		MaxLines:  maxLines,
	}
	if callSeq > 0 {
		q.Seq = callSeq
	} else {
		q.CallID = callID
	}
	return e.cfg.Store.QueryHistory(q)
}

// HarnessDir returns the protected ~/.ace_harness directory this engine
// guards.
func (e *Engine) HarnessDir() string {
	return e.cfg.HarnessDir
}

// ValidateAttachmentFile enforces the protected ~/.ace_harness boundary (paths,
// symlinks, junctions, and hardlinks) and regular-file checks for user-picked
// composer attachments in the GUI.
func (e *Engine) ValidateAttachmentFile(rawPath string, info os.FileInfo) error {
	return e.ValidateAttachmentOpenFile(rawPath, nil, info)
}

// ValidateAttachmentOpenFile enforces the protected ~/.ace_harness boundary
// using an already-opened *os.File when available so single-link local files
// skip walking ~/.ace_harness without losing TOCTOU or hardlink protection.
func (e *Engine) ValidateAttachmentOpenFile(rawPath string, f *os.File, info os.FileInfo) error {
	if p := strings.TrimSpace(rawPath); p != "" {
		canonical, realTarget, err := resolveWorkspacePath(e.cfg.WorkspaceDir, p)
		if err != nil {
			return err
		}
		if e.isHarnessProtectedPath(p, canonical, realTarget) {
			return errors.New("access to protected ~/.ace_harness directory is prohibited")
		}
	}
	if info != nil || f != nil {
		if config.ReferencesHarnessOpenFile(e.cfg.HarnessDir, f, info) {
			return errors.New("access to protected ~/.ace_harness file is prohibited")
		}
		if info == nil && f != nil {
			var err error
			info, err = f.Stat()
			if err != nil {
				return err
			}
		}
		if info.IsDir() || !info.Mode().IsRegular() {
			return errors.New("selected attachment must be a regular file")
		}
	}
	return nil
}

// Cancel aborts the active model stream, reviewer call, running shell tree, or
// pending human gate cleanly while keeping the session transcript valid.
func (e *Engine) Cancel() {
	e.mu.Lock()
	cancel := e.turnCancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Shutdown cancels active work, prevents new or queued turns from launching,
// drops any queued messages, and closes event subscribers once idle.
func (e *Engine) Shutdown() {
	e.mu.Lock()
	e.shuttingDown = true
	e.steering = nil
	e.telemetry.SteeringQueued = 0
	cancel := e.turnCancel
	idle := !e.busy
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if idle {
		e.closeSubscribers()
	}
}

// WaitIdle blocks until any active turn or compaction (including chained
// queued turns) finishes teardown or timeout expires.
func (e *Engine) WaitIdle(timeout time.Duration) bool {
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	for {
		e.mu.Lock()
		if !e.busy || e.idleDone == nil {
			e.mu.Unlock()
			return true
		}
		ch := e.idleDone
		e.mu.Unlock()

		if timeout <= 0 {
			<-ch
			continue
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return false
		}
		t := time.NewTimer(rem)
		select {
		case <-ch:
			t.Stop()
		case <-t.C:
			return false
		}
	}
}

// runTurn runs the step loop for one user request until the model answers
// without tool calls and no steering is queued, or until Cancel.
func (e *Engine) runTurn(ctx context.Context, turnID int) {
	canceled := false
	hadErr := false
	defer func() {
		e.finishTurnState(ctx, opTurn, canceled, hadErr)
	}()

	// contextRetried is set after compacting because the provider rejected a
	// request as too long; a second rejection in a row ends the turn.
	contextRetried := false
	// emptyRetried is set after asking again because the model returned
	// nothing; a second empty reply in a row ends the turn.
	emptyRetried := false

	for {
		if ctx.Err() != nil {
			canceled = true
			return
		}

		// Automatic compaction at a clean step boundary.
		e.mu.Lock()
		curIn := e.telemetry.CurrentInputTokens
		upperBound := e.telemetry.InputTokensUpperBound
		e.mu.Unlock()
		needCompact := curIn >= compaction.AutoCompactThreshold
		if needCompact && upperBound {
			// After server tools ran, curIn adds up every inner step of the
			// response; measure the context itself before compacting it. If the
			// probe fails, compact on the upper bound, reporting the size as
			// unknown.
			exact, ok := e.measureActiveContext(ctx)
			if ctx.Err() != nil {
				canceled = true
				return
			}
			curIn = exact
			needCompact = !ok || exact >= compaction.AutoCompactThreshold
		}
		if needCompact {
			if err := e.compactInTurn(ctx, turnID, curIn, "Auto-compacted"); err != nil {
				if ctx.Err() != nil {
					canceled = true
					return
				}
				hadErr = true
				e.recordError(turnID, e.activeStepID(), fmt.Errorf("automatic compaction failed: %w", err))
				return
			}
		}

		step, stepErr := e.streamModelStep(ctx, turnID)
		if stepErr != nil {
			if ctx.Err() != nil {
				canceled = true
				e.savePartialResponse(turnID, step, notRunCanceled)
				return
			}
			if provider.IsContextLengthError(stepErr) && !contextRetried {
				contextRetried = true
				e.appendNotice(turnID, "The provider rejected the request because the context is larger than the model's context window. Compacting the context, then retrying once.")
				if err := e.compactInTurn(ctx, turnID, 0, "Compacted after a context-length error"); err != nil {
					if ctx.Err() != nil {
						canceled = true
						return
					}
					hadErr = true
					e.recordError(turnID, e.activeStepID(), fmt.Errorf("the request exceeded the model's context window (%v), and compaction failed: %w", stepErr, err))
					return
				}
				continue
			}
			if provider.IsRequestRejectedError(stepErr) && !provider.IsContextLengthError(stepErr) && e.contextHasImage() {
				stepErr = fmt.Errorf("%w. An image in the context may be the cause; if so, press Compact, which takes out what the provider rejects, and send your message again", stepErr)
			}
			hadErr = true
			if e.savePartialResponse(turnID, step, "Not run: an error cut off the response before ace could run this call.") {
				e.appendHarnessNote(turnID, fmt.Sprintf("An error cut off your response here (%s). Whatever you had not finished is missing.", oneLine(stepErr.Error(), 300)))
			}
			e.recordError(turnID, e.activeStepID(), stepErr)
			return
		}
		contextRetried = false

		calls, responseText, err := e.saveResponse(turnID, step)
		if err != nil {
			hadErr = true
			e.recordError(turnID, e.activeStepID(), err)
			return
		}

		if len(calls) == 0 {
			if e.drainSteering(turnID) {
				emptyRetried = false
				continue
			}
			if len(responseText) == 0 && !step.cutOff && !e.turnHasFinishedSummary(turnID) {
				if !emptyRetried {
					emptyRetried = true
					e.appendNotice(turnID, "The model returned an empty reply; asking it once more.")
					continue
				}
				e.appendNotice(turnID, "The model returned an empty reply again, so this turn ends without an answer. Send a message to continue.")
			}
			e.mu.Lock()
			// Steering that arrived after the drain above starts another step
			// instead of being left behind a finished turn.
			if len(e.steering) > 0 {
				e.mu.Unlock()
				if e.drainSteering(turnID) {
					continue
				}
				e.mu.Lock()
			}
			// The Finished summary falls back to this final response's text
			// only; text from earlier steps would be stale commentary.
			summary := strings.Join(responseText, "\n\n")
			if fin := e.board.Step(turnID, hitl.FinishedStepID); fin != nil && fin.FinishedSummary != "" {
				summary = ""
			}
			e.board.MarkTurnFinished(summary, nil)
			snap, snapOK := e.board.SnapshotTurn(turnID)
			activeID := e.board.ActiveStepID
			e.mu.Unlock()

			e.persistBoardSnapshot(turnID, activeID, snap, snapOK)
			e.emitBoard(true)
			e.emit(Event{Kind: EventTurnFinished, TurnID: turnID, StepID: hitl.FinishedStepID})
			return
		}

		emptyRetried = false

		// Run the calls one at a time, in order. Every persisted call gets a
		// paired result, including on cancel, a stopped batch, or a write
		// failure.
		for i, call := range calls {
			if ctx.Err() != nil {
				e.appendCanceledRemaining(turnID, calls[i:])
				canceled = true
				return
			}
			resItem, outcome := e.executeToolCall(ctx, turnID, call)
			resItem.CallSeq = call.seq
			if _, err := e.cfg.Store.AppendItem(turnID, e.activeStepID(), resItem); err != nil {
				// Retry with a small attachment-free result so the call stays paired.
				_, _ = e.cfg.Store.AppendItem(turnID, e.activeStepID(), session.Item{
					Kind:       session.KindToolResult,
					CallID:     call.item.CallID,
					CallSeq:    call.seq,
					ToolName:   call.item.ToolName,
					OutputText: fmt.Sprintf("error: the tool ran, but its result could not be saved to the session log: %v", err),
					IsError:    true,
				})
				if i+1 < len(calls) {
					e.appendSyntheticToolErrors(turnID, calls[i+1:], "Not run: the session log could not be written.")
				}
				hadErr = true
				e.recordError(turnID, e.activeStepID(), fmt.Errorf("save tool result to the session log: %w", err))
				return
			}
			if outcome == toolCanceled || ctx.Err() != nil {
				if i+1 < len(calls) {
					e.appendCanceledRemaining(turnID, calls[i+1:])
				}
				canceled = true
				return
			}
			if outcome == toolStopBatch && i+1 < len(calls) {
				e.appendSyntheticToolErrors(turnID, calls[i+1:], fmt.Sprintf(
					"Not run: the earlier %s call in this batch (call_seq %d) stopped the batch; see its result. Issue this call again if it is still needed.",
					call.item.ToolName, call.seq))
				break
			}
		}

		// Steering queued while tools ran goes in after all tool results.
		e.drainSteering(turnID)
	}
}

// saveResponse writes a response's items to the session log. It returns its
// tool calls, each of which then needs a paired result, and the text of its
// messages. If a write fails, the calls already written get an error result,
// so the log never holds an unanswered call.
func (e *Engine) saveResponse(turnID int, step modelStep) (calls []pendingCall, text []string, err error) {
	for idx, it := range step.items {
		rec, err := e.cfg.Store.AppendItem(turnID, e.activeStepID(), it)
		if err != nil {
			e.appendSyntheticToolErrors(turnID, calls, "Not run: the session log could not be written.")
			return nil, nil, fmt.Errorf("save model output to the session log: %w", err)
		}
		switch it.Kind {
		case session.KindMessage:
			if it.Role == session.RoleAssistant {
				if t := strings.TrimSpace(it.TextContent()); t != "" {
					text = append(text, t)
				}
			}
		case session.KindToolCall:
			calls = append(calls, pendingCall{item: it, seq: rec.Seq})
		case session.KindServerTool:
			if ref, ok := step.serverCards[idx]; ok {
				e.assignServerToolCallSeq(ref, rec.Seq)
			}
		}
	}
	return calls, text, nil
}

// savePartialResponse keeps what a response had produced when it was stopped
// or failed: the text shown so far and every finished item. Its tool calls
// never run, so each gets the result notRun. It reports whether there was
// anything but reasoning, which is of no use without what it led to.
func (e *Engine) savePartialResponse(turnID int, step modelStep, notRun string) bool {
	calls, text, err := e.saveResponse(turnID, step)
	if err != nil {
		e.recordError(turnID, e.activeStepID(), err)
		return false
	}
	e.appendSyntheticToolErrors(turnID, calls, notRun)
	return len(calls) > 0 || len(text) > 0 || len(step.serverCards) > 0
}

// appendHarnessNote tells the model something that neither it nor the user
// said.
func (e *Engine) appendHarnessNote(turnID int, text string) {
	if _, err := e.cfg.Store.AppendItem(turnID, e.activeStepID(), session.NewHarnessNote(text)); err != nil {
		e.recordError(turnID, e.activeStepID(), fmt.Errorf("save a note for the model to the session log: %w", err))
	}
}

// contextHasImage reports whether the active context holds an image.
func (e *Engine) contextHasImage() bool {
	isImage := func(p session.ContentPart) bool { return p.Kind == session.PartImage }
	return slices.ContainsFunc(e.cfg.Store.ActiveContext(""), func(it session.Item) bool {
		return slices.ContainsFunc(it.Parts, isImage) || slices.ContainsFunc(it.Attachments, isImage)
	})
}

// compactInTurn runs automatic compaction during a turn. curIn is the last
// measured input size, or 0 when it is unknown.
func (e *Engine) compactInTurn(ctx context.Context, turnID int, curIn int, label string) error {
	e.setPhase("compacting")
	out, err := e.runCompaction(ctx, compaction.Options{
		Model:        e.cfg.MainModel,
		Effort:       e.cfg.MainEffort,
		SystemPrompt: e.systemPrompt,
		Tools:        e.tools,
		ServerTools:  e.serverTools,
		CurrentInput: curIn,
		TurnID:       turnID,
		StepID:       e.activeStepID(),
		OnUsage:      e.recordMainUsage,
		OnProgress:   e.recordCompactionProgress,
	})
	if err != nil {
		return err
	}
	e.noteCompaction(label, out.Checkpoint)
	return nil
}

// persistBoardSnapshot writes one turn's board state to the session log. A
// failed write only affects the board shown after a restart, so it becomes a
// notice rather than ending the turn.
func (e *Engine) persistBoardSnapshot(turnID int, stepID string, snap hitl.TurnSnapshot, ok bool) {
	if !ok {
		return
	}
	raw, err := json.Marshal(snap)
	if err == nil {
		_, err = e.cfg.Store.AppendBoardSnapshot(turnID, stepID, raw)
	}
	if err != nil {
		e.appendNotice(turnID, fmt.Sprintf("Could not save the board state to the session log (%v); the board shown after a restart may be out of date.", err))
	}
}

// serverCardRef identifies one server-tool card created during a response so
// repeated provider item IDs across responses never overwrite an earlier card.
type serverCardRef struct {
	step  *hitl.StepSnapshot
	order int
}

// modelStep is one model response.
type modelStep struct {
	items []session.Item
	// serverCards maps the index of each KindServerTool item in items to its
	// board card.
	serverCards map[int]serverCardRef
	cutOff      bool // the response ended early; a notice already says so
}

// turnHasFinishedSummary reports whether the model already wrote turnID's
// Finished summary, after which it may end the turn without another message.
func (e *Engine) turnHasFinishedSummary(turnID int) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	fin := e.board.Step(turnID, hitl.FinishedStepID)
	return fin != nil && fin.FinishedSummary != ""
}

// streamModelStep streams one model response, showing it as it arrives. If the
// response is stopped or fails partway, it returns, along with the error, what
// is worth keeping of it: the finished items and the text shown so far, but
// not unfinished reasoning or calls.
func (e *Engine) streamModelStep(ctx context.Context, turnID int) (modelStep, error) {
	e.setPhase("thinking")
	req := provider.Request{
		Model:                     e.cfg.MainModel,
		Effort:                    e.cfg.MainEffort,
		Input:                     e.cfg.Store.ActiveContext(e.systemPrompt),
		Tools:                     e.tools,
		ServerTools:               e.serverTools,
		IncludeEncryptedReasoning: true,
	}
	t0 := time.Now()
	ch, err := e.cfg.Client.StreamResponse(ctx, req)
	if err != nil {
		return modelStep{}, err
	}

	// genStart is the arrival of the first streamed delta, so throughput
	// excludes time to first token and retry backoff.
	var genStart time.Time
	markGenerating := func(n int) {
		e.mu.Lock()
		if genStart.IsZero() {
			genStart = time.Now()
			e.inFlightStart = genStart
		}
		e.inFlightBytes += n
		e.mu.Unlock()
	}
	e.mu.Lock()
	e.inFlightActive = true
	e.inFlightBytes = 0
	e.mu.Unlock()

	type reasonRef struct {
		step  *hitl.StepSnapshot
		index int
	}
	var (
		items     []session.Item
		streamErr error
		stepUsage *provider.Usage
		cutOff    bool
		// ranServerTools is set once the response runs a server tool; its
		// input_tokens then add up the input of every inner step.
		ranServerTools bool
		// inFlightServerCards tracks running server-tool cards started in
		// this response (keyed by item ID), and serverCardByItem maps each
		// finished KindServerTool index in items to its board card so
		// CallSeq can be recorded after persistence.
		inFlightServerCards = make(map[string]serverCardRef)
		serverCardByItem    = make(map[int]serverCardRef)
		// Board narrations being streamed into; the step is recorded too,
		// so an index is never applied to a different step. Each builder
		// holds its narration's text, so a delta is appended in amortized
		// constant time instead of copying the whole text. pendingReasons
		// queues unfinalized reasoning traces in FIFO order so deferred
		// KindReasoning items emitted at response.completed match each
		// trace in order.
		textStep       *hitl.StepSnapshot
		textIndex      = -1
		textBuf        strings.Builder
		pendingReasons []reasonRef
		reasonBuf      strings.Builder
		// unfinishedText is the text streamed so far of a message whose
		// finished item has not arrived.
		unfinishedText strings.Builder
	)
	activeReasonLocked := func() (reasonRef, bool) {
		if len(pendingReasons) == 0 {
			return reasonRef{}, false
		}
		r := pendingReasons[len(pendingReasons)-1]
		if r.step == nil || r.index < 0 || r.index >= len(r.step.Narrations) || !r.step.Narrations[r.index].Streaming {
			return reasonRef{}, false
		}
		return r, true
	}
	// endReasoningLocked marks the trace being streamed into as complete
	// and reports whether it was still marked streaming.
	endReasoningLocked := func() bool {
		r, ok := activeReasonLocked()
		if !ok {
			return false
		}
		r.step.Narrations[r.index].Streaming = false
		return true
	}
	for ev := range ch {
		switch ev.Type {
		case provider.EventReasoningDelta:
			markGenerating(len(ev.Delta))
			e.mu.Lock()
			if st := e.board.ActiveStep(); st != nil {
				r, ok := activeReasonLocked()
				if !ok || r.step != st {
					endReasoningLocked()
					reasonBuf.Reset()
					idx := st.AppendNarration(hitl.NarrationEntry{Kind: "reasoning", Streaming: true})
					r = reasonRef{step: st, index: idx}
					pendingReasons = append(pendingReasons, r)
				}
				reasonBuf.WriteString(ev.Delta)
				st.Narrations[r.index].Text = reasonBuf.String()
			}
			e.mu.Unlock()
			e.emitBoardThrottled()

		case provider.EventTextDelta:
			markGenerating(len(ev.Delta))
			unfinishedText.WriteString(ev.Delta)
			e.mu.Lock()
			endReasoningLocked()
			if st := e.board.ActiveStep(); st != nil {
				if st != textStep || textIndex < 0 || textIndex >= len(st.Narrations) {
					textStep = st
					textBuf.Reset()
					textIndex = st.AppendNarration(hitl.NarrationEntry{Kind: "narration"})
				}
				textBuf.WriteString(ev.Delta)
				st.Narrations[textIndex].Text = textBuf.String()
			}
			e.mu.Unlock()
			e.emitBoardThrottled()

		case provider.EventToolCallDelta:
			if ev.Delta != "" {
				markGenerating(len(ev.Delta))
			}
			e.mu.Lock()
			ended := endReasoningLocked()
			e.mu.Unlock()
			if ended {
				e.emitBoardThrottled()
			}

		case provider.EventServerToolStarted:
			if ev.Item != nil {
				ranServerTools = true
				e.mu.Lock()
				endReasoningLocked()
				e.mu.Unlock()
				e.showServerToolCall(*ev.Item, false, inFlightServerCards)
			}

		case provider.EventItemDone:
			if ev.Item == nil {
				continue
			}
			itemIdx := len(items)
			items = append(items, *ev.Item)
			switch ev.Item.Kind {
			case session.KindServerTool:
				ranServerTools = true
				e.mu.Lock()
				endReasoningLocked()
				e.mu.Unlock()
				if ref, ok := e.showServerToolCall(*ev.Item, true, inFlightServerCards); ok {
					serverCardByItem[itemIdx] = ref
				}
			case session.KindMessage:
				unfinishedText.Reset()
				e.mu.Lock()
				endReasoningLocked()
				if textIndex < 0 {
					if txt := strings.TrimSpace(ev.Item.TextContent()); txt != "" {
						if st := e.board.ActiveStep(); st != nil {
							st.AppendNarration(hitl.NarrationEntry{Kind: "narration", Text: txt})
						}
					}
				}
				e.mu.Unlock()
				textStep, textIndex = nil, -1
				e.emitBoard(false)
			case session.KindToolCall:
				e.mu.Lock()
				ended := endReasoningLocked()
				e.mu.Unlock()
				if ended {
					e.emitBoard(false)
				}
			case session.KindReasoning:
				// The finished item is authoritative: streamed summary parts
				// arrive without separators, so replace the streamed text.
				// When the item has both a summary and raw reasoning text,
				// both were streamed; keep the stream unless nothing arrived.
				summary := strings.TrimSpace(strings.Join(ev.Item.Summary, "\n\n"))
				rawText := strings.TrimSpace(ev.Item.ReasoningText)
				e.mu.Lock()
				if summary == "" && rawText == "" {
					// An encrypted-only reasoning item carries no display
					// text. Stop any live streaming indicator without
					// consuming a pending slot, so an earlier silent
					// reasoning item delivered at response.completed or
					// response.incomplete cannot steal a later streamed
					// trace's slot.
					ended := endReasoningLocked()
					e.mu.Unlock()
					if ended {
						e.emitBoard(false)
					}
					break
				}
				var ref reasonRef
				hasPending := len(pendingReasons) > 0
				if hasPending {
					ref = pendingReasons[0]
					pendingReasons = pendingReasons[1:]
				}
				var final string
				switch {
				case rawText == "":
					final = summary
				case summary == "":
					final = rawText
				case !hasPending:
					final = summary
				}
				changed := false
				if hasPending && ref.step != nil && ref.index >= 0 && ref.index < len(ref.step.Narrations) &&
					ref.step.Narrations[ref.index].Kind == "reasoning" {
					if final != "" {
						ref.step.Narrations[ref.index].Text = final
					}
					ref.step.Narrations[ref.index].Streaming = false
					changed = true
				} else if final != "" {
					if st := e.board.ActiveStep(); st != nil {
						st.AppendNarration(hitl.NarrationEntry{Kind: "reasoning", Text: final})
						changed = true
					}
				}
				e.mu.Unlock()
				if changed {
					e.emitBoard(false)
				}
			}

		case provider.EventRetrying:
			// Retries happen only before anything was emitted; restart the
			// throughput measurement for the next attempt.
			e.mu.Lock()
			genStart = time.Time{}
			e.inFlightBytes = 0
			e.mu.Unlock()
			msg := fmt.Sprintf("Temporary provider error (%v); retry %d in %s.", ev.Err, ev.Attempt, ev.RetryAfter.Round(time.Millisecond))
			_, _ = e.cfg.Store.AppendAudit(turnID, e.activeStepID(), session.AuditRecord{
				Kind:    session.AuditRetry,
				Summary: msg,
			})
			e.appendNotice(turnID, msg)

		case provider.EventCompleted, provider.EventIncomplete:
			if ev.Usage != nil {
				uCopy := *ev.Usage
				stepUsage = &uCopy
				e.recordMainUsage(*ev.Usage)
				if ev.Usage.InputTokens > 0 {
					e.mu.Lock()
					e.telemetry.CurrentInputTokens = ev.Usage.InputTokens
					e.telemetry.InputTokensUpperBound = ranServerTools
					e.mu.Unlock()
				}
				e.emitTelemetry()
			}
			if ev.Type == provider.EventIncomplete {
				cutOff = true
				reason := ev.IncompleteReason
				if reason == "" {
					reason = "no reason given"
				}
				e.appendNotice(turnID, fmt.Sprintf("The model's response was cut off (%s); anything after the cutoff is missing.", reason))
			}

		case provider.EventFailed:
			streamErr = ev.Err
		}
	}
	// A trace cut off by a failed or canceled response is not streaming
	// anymore either.
	e.mu.Lock()
	cutTrace := endReasoningLocked()
	e.mu.Unlock()
	if cutTrace {
		e.emitBoard(false)
	}
	elapsed := time.Since(t0)
	e.mu.Lock()
	genElapsed := elapsed
	if !genStart.IsZero() {
		genElapsed = time.Since(genStart)
	}
	e.mu.Unlock()
	if streamErr == nil && ctx.Err() != nil {
		streamErr = ctx.Err()
	}
	e.mu.Lock()
	e.inFlightActive = false
	e.inFlightBytes = 0
	if streamErr == nil && stepUsage != nil && stepUsage.OutputTokens > 0 && genElapsed > 0 {
		e.recordRollingTPSLocked(stepUsage.OutputTokens, genElapsed)
	}
	e.mu.Unlock()
	e.addMainTime(elapsed)

	// Settle any server-tool card still marked running after the stream
	// closed (whether due to cancel, failure, or an incomplete response).
	if streamErr != nil && ctx.Err() != nil {
		e.settleServerToolCards("canceled")
	} else {
		e.settleServerToolCards("error")
	}
	step := modelStep{items: items, serverCards: serverCardByItem, cutOff: cutOff}
	if streamErr != nil && strings.TrimSpace(unfinishedText.String()) != "" {
		step.items = append(step.items, session.Item{
			Kind:  session.KindMessage,
			Role:  session.RoleAssistant,
			Parts: []session.ContentPart{{Kind: session.PartText, Text: unfinishedText.String()}},
		})
	}
	return step, streamErr
}

// executeToolCall runs one tool call and reports how the batch should
// continue. A shell command that ran counts as done even when it failed
// (nonzero exit or timeout); any other error result stops the batch, and so
// does every decision_prompt, because calls batched after it were chosen
// before the human answered.
func (e *Engine) executeToolCall(ctx context.Context, turnID int, call pendingCall) (session.Item, toolOutcome) {
	tc := call.item
	var (
		res      session.Item
		canceled bool
	)
	switch tc.ToolName {
	case "shell":
		return e.runReviewedShell(ctx, turnID, call)
	case "view_attachment":
		res, canceled = e.runReviewedViewAttachment(ctx, turnID, call)
	case "session_history":
		res = e.runSessionHistory(tc)
	case "compact_context":
		res, canceled = e.runAgentCompact(ctx, turnID, tc)
	case "update_board":
		res = e.runUpdateBoard(turnID, tc)
	case "present_visual":
		res = e.runPresentVisual(turnID, call)
	case "decision_prompt":
		res, canceled = e.runDecisionPrompt(ctx, turnID, call)
		if !canceled {
			return res, toolStopBatch
		}
	default:
		res = toolError(tc, fmt.Sprintf("error: unknown tool %q. Available tools: shell, view_attachment, session_history, compact_context, update_board, present_visual, decision_prompt.", tc.ToolName))
	}
	switch {
	case canceled:
		return res, toolCanceled
	case res.IsError:
		return res, toolStopBatch
	default:
		return res, toolDone
	}
}

// toolError builds an error result for tc.
func toolError(tc session.Item, text string) session.Item {
	return session.Item{
		Kind:       session.KindToolResult,
		CallID:     tc.CallID,
		ToolName:   tc.ToolName,
		OutputText: text,
		IsError:    true,
	}
}

// shellArgs are the arguments of the shell tool.
type shellArgs struct {
	Command        string `json:"command"`
	CWD            string `json:"cwd"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

// viewAttachmentArgs are the arguments of the view_attachment tool.
type viewAttachmentArgs struct {
	Path   string `json:"path"`
	Detail string `json:"detail"`
}

// decodeToolArgs strictly decodes a tool call's JSON arguments into v,
// rejecting unknown fields and trailing data so a misspelled argument is
// reported instead of silently ignored.
func decodeToolArgs(raw string, v any) error {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("arguments must be a JSON object")
		}
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected data after the JSON object")
	}
	return nil
}

func resolveWorkspacePath(workspaceDir, rawPath string) (canonical string, realPath string, err error) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", "", errors.New("path must not be empty")
	}
	if runtime.GOOS == "windows" {
		norm := strings.ReplaceAll(p, "/", `\`)
		if strings.HasPrefix(norm, `\\.\`) {
			return "", "", fmt.Errorf("Windows device namespace path %q is not permitted", rawPath)
		}
		if strings.HasPrefix(norm, `\\?\`) {
			rest := norm[4:]
			isDrive := len(rest) >= 3 && ((rest[0] >= 'A' && rest[0] <= 'Z') || (rest[0] >= 'a' && rest[0] <= 'z')) && rest[1] == ':' && rest[2] == '\\'
			isUNC := len(rest) >= 4 && strings.EqualFold(rest[:4], `UNC\`)
			if !isDrive && !isUNC {
				return "", "", fmt.Errorf("Windows extended device path %q is not permitted", rawPath)
			}
		}
		vol := filepath.VolumeName(p)
		if vol != "" && !filepath.IsAbs(p) {
			return "", "", fmt.Errorf("Windows drive-relative path %q is not permitted; use an absolute path or workspace-relative path", rawPath)
		}
		if vol == "" && (strings.HasPrefix(p, `\`) || strings.HasPrefix(p, `/`)) {
			if wsVol := filepath.VolumeName(workspaceDir); wsVol != "" {
				p = wsVol + p
			}
		}
		base := filepath.Base(p)
		stem := base
		if dot := strings.IndexByte(stem, '.'); dot >= 0 {
			stem = stem[:dot]
		}
		if isWindowsReservedDevice(stem) {
			return "", "", fmt.Errorf("Windows reserved device name %q is not permitted", rawPath)
		}
	}
	if !filepath.IsAbs(p) {
		if strings.TrimSpace(workspaceDir) != "" {
			p = filepath.Join(workspaceDir, p)
		} else if abs, absErr := filepath.Abs(p); absErr == nil {
			p = abs
		}
	}
	canonical = filepath.Clean(p)
	realPath = config.ResolveRealPath(canonical)
	return canonical, realPath, nil
}

func isWindowsReservedDevice(stem string) bool {
	switch strings.ToUpper(strings.TrimSpace(stem)) {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$",
		"COM0", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT0", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}

func (e *Engine) runReviewedShell(ctx context.Context, turnID int, call pendingCall) (session.Item, toolOutcome) {
	tc := call.item
	var args shellArgs
	if err := decodeToolArgs(tc.Arguments, &args); err != nil {
		return toolError(tc, fmt.Sprintf("invalid shell arguments: %v", err)), toolStopBatch
	}
	if strings.TrimSpace(args.Command) == "" {
		return toolError(tc, "invalid shell arguments: command must not be empty"), toolStopBatch
	}
	if args.TimeoutSeconds < 0 || args.TimeoutSeconds > maxShellTimeoutSeconds {
		return toolError(tc, fmt.Sprintf("invalid shell arguments: timeout_seconds must be between 1 and %d; omit it for the default of %d", maxShellTimeoutSeconds, int(shell.DefaultTimeout/time.Second))), toolStopBatch
	}

	rawCWD := strings.TrimSpace(args.CWD)
	if rawCWD == "" {
		rawCWD = e.cfg.WorkspaceDir
	}
	cwd := rawCWD
	realCWD := rawCWD
	if rawCWD != "" {
		var pathErr error
		cwd, realCWD, pathErr = resolveWorkspacePath(e.cfg.WorkspaceDir, rawCWD)
		if pathErr != nil {
			return toolError(tc, fmt.Sprintf("invalid shell cwd: %v", pathErr)), toolStopBatch
		}
	}

	e.upsertToolCard(hitl.ToolCard{
		CallID:    tc.CallID,
		CallSeq:   call.seq,
		ToolName:  "shell",
		Arguments: tc.Arguments,
		Summary:   oneLine(args.Command, 96),
		Status:    "reviewing",
	})

	blockHarnessCWD := func() (session.Item, toolOutcome) {
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) {
			c.Status = "rejected"
			c.ReviewerVerdict = "reject"
			c.ReviewerReason = "The protected ~/.ace_harness directory cannot be the shell's working directory."
		})
		return toolError(tc, "Blocked: the shell's working directory must not be inside ~/.ace_harness. Use session_history to read session records."), toolStopBatch
	}
	if e.isHarnessProtectedPath(cwd, realCWD) {
		return blockHarnessCWD()
	}

	gate := e.gateWithReviewer(ctx, turnID, reviewer.Proposal{
		ToolName:    "shell",
		CallID:      tc.CallID,
		CallSeq:     call.seq,
		Command:     args.Command,
		CWD:         cwd,
		ResolvedCWD: realCWD,
		TimeoutSec:  args.TimeoutSeconds,
	})
	if gate.canceled {
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "canceled" })
		return toolError(tc, "Canceled by the user before the command ran."), toolCanceled
	}
	if !gate.allowed {
		res := toolError(tc, gate.denyText)
		res.HumanText = gate.humanText
		return res, toolStopBatch
	}

	// Re-resolve symlinks right before execution to defeat post-approval TOCTOU swaps.
	if e.isHarnessProtectedPath(cwd, config.ResolveRealPath(cwd)) {
		return blockHarnessCWD()
	}

	e.setPhase("running shell")
	e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) {
		c.Status = "running"
		c.Executed = true
	})

	res := e.cfg.Runner.Run(ctx, shell.Request{
		CallID:  tc.CallID,
		CallSeq: call.seq,
		Command: args.Command,
		CWD:     cwd,
		Timeout: time.Duration(args.TimeoutSeconds) * time.Second,
		OnOutput: func(chunk string) {
			e.updateToolCardThrottled(tc.CallID, func(c *hitl.ToolCard) {
				if len(c.Output) < 64_000 {
					c.Output += chunk
				}
			})
		},
	})

	status := "done"
	if res.Canceled {
		status = "canceled"
	} else if res.ExitCode != 0 || res.TimedOut {
		status = "error"
	}
	e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) {
		c.Status = status
		c.ExitCode = res.ExitCode
		c.TimedOut = res.TimedOut
		c.DurationMillis = res.Duration.Milliseconds()
		c.Truncated = res.Truncated
		c.HasSpill = res.SpillPath != ""
		c.ApprovalNote = gate.approvalNote
		c.Output = res.FormattedText
	})

	item := session.Item{
		Kind:       session.KindToolResult,
		CallID:     tc.CallID,
		ToolName:   "shell",
		OutputText: approvalNotePrefix("shell", gate.approvalNote) + res.FormattedText,
		IsError:    res.ExitCode != 0 || res.TimedOut || res.Canceled,
		Truncated:  res.Truncated,
		SpillPath:  res.SpillPath,
		TotalBytes: res.TotalBytes,
		TotalLines: res.TotalLines,
		HumanText:  gate.humanText,
	}
	if res.Canceled {
		return item, toolCanceled
	}
	return item, toolDone
}

// approvalNotePrefix returns the text that puts the note the user wrote when
// approving a call to tool in front of the call's result, for the model. It is
// empty without a note.
func approvalNotePrefix(tool, note string) string {
	if note == "" {
		return ""
	}
	approved := "this command"
	if tool == "view_attachment" {
		approved = "viewing this file"
	}
	return "Note from the user, who approved " + approved + ": " + note + "\n\n"
}

func (e *Engine) isHarnessProtectedPath(paths ...string) bool {
	if strings.TrimSpace(e.cfg.HarnessDir) == "" {
		return false
	}
	for i, p := range paths {
		if p == "" {
			continue
		}
		dup := false
		for j := 0; j < i; j++ {
			if paths[j] == p {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		if config.IsInsideHarnessDir(e.cfg.HarnessDir, p) {
			return true
		}
	}
	return false
}

// imageGuidance is returned when view_attachment is asked to open anything but
// a PNG or JPEG image.
const imageGuidance = "view_attachment opens only PNG and JPEG images (it checks the content, not the name). " +
	"If how it looks could matter (another kind of image, or the figures, layout, or scans in a PDF, slide deck, or other document), render what you need to PNG in a temporary directory with a tool that is already installed, then view that. " +
	"If the text is clearly enough, read or extract the text with the shell instead."

func (e *Engine) runReviewedViewAttachment(ctx context.Context, turnID int, call pendingCall) (session.Item, bool) {
	tc := call.item
	var args viewAttachmentArgs
	if err := decodeToolArgs(tc.Arguments, &args); err != nil {
		return toolError(tc, fmt.Sprintf("invalid view_attachment arguments: %v", err)), false
	}
	if strings.TrimSpace(args.Path) == "" {
		return toolError(tc, "invalid view_attachment arguments: path must not be empty"), false
	}
	detail := strings.TrimSpace(args.Detail)
	switch detail {
	case "", "auto", "low", "high":
	default:
		return toolError(tc, fmt.Sprintf("invalid view_attachment detail %q (expected auto, low, or high)", args.Detail)), false
	}
	if !e.acceptsImages() {
		return toolError(tc, fmt.Sprintf("view_attachment cannot be used: the model running this session (%s) does not accept images. Get what you need from the file as text with the shell tool, or ask the user.", e.cfg.MainModel)), false
	}

	target, realTarget, pathErr := resolveWorkspacePath(e.cfg.WorkspaceDir, args.Path)
	if pathErr != nil {
		return toolError(tc, fmt.Sprintf("invalid view_attachment path: %v", pathErr)), false
	}

	e.upsertToolCard(hitl.ToolCard{
		CallID:    tc.CallID,
		CallSeq:   call.seq,
		ToolName:  "view_attachment",
		Arguments: tc.Arguments,
		Summary:   "view " + args.Path,
		Status:    "reviewing",
	})

	// fail marks the card as failed and returns an error result.
	fail := func(msg string) (session.Item, bool) {
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "error"; c.Output = msg })
		return toolError(tc, msg), false
	}
	// block rejects access to the protected harness directory.
	block := func(reason string) (session.Item, bool) {
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) {
			c.Status = "rejected"
			c.ReviewerVerdict = "reject"
			c.ReviewerReason = reason
		})
		return toolError(tc, "Blocked: files in ~/.ace_harness cannot be viewed. Use session_history to read session records."), false
	}
	canceledResult := func() (session.Item, bool) {
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "canceled" })
		return toolError(tc, "Canceled by the user."), true
	}

	// Never read ~/.ace_harness, whether by path, symlink, or hardlink.
	if e.isHarnessProtectedPath(target, realTarget) {
		return block("The protected ~/.ace_harness directory cannot be read by view_attachment.")
	}

	// Stat before review to reject directories, FIFOs, pipes, and devices
	// (which could block os.Open indefinitely) and to pin the file's identity
	// against a swap after approval. Hardlinks and junctions were checked by
	// isHarnessProtectedPath above and are re-verified on the open handle below.
	preInfo, preErr := os.Stat(realTarget)
	if preErr != nil {
		return fail(fmt.Sprintf("error inspecting %q: %v", target, preErr))
	}
	if !preInfo.Mode().IsRegular() {
		return fail(fmt.Sprintf("%q is not a regular file", target))
	}
	if preInfo.Size() > maxAttachmentBytes {
		return fail(fmt.Sprintf("%q is %d bytes, over the %d-byte limit", target, preInfo.Size(), maxAttachmentBytes))
	}

	gate := e.gateWithReviewer(ctx, turnID, reviewer.Proposal{
		ToolName:         "view_attachment",
		CallID:           tc.CallID,
		CallSeq:          call.seq,
		FilePath:         target,
		ResolvedFilePath: realTarget,
		Detail:           detail,
	})
	if gate.canceled || ctx.Err() != nil {
		return canceledResult()
	}
	if !gate.allowed {
		res := toolError(tc, gate.denyText)
		res.HumanText = gate.humanText
		return res, false
	}

	// Re-check the harness boundary, regular-file status, and identity on the
	// opened file itself, defeating symlink, FIFO, or file swaps after approval.
	postRealTarget := config.ResolveRealPath(target)
	if e.isHarnessProtectedPath(target, postRealTarget) {
		return block("The protected ~/.ace_harness directory cannot be read by view_attachment.")
	}
	postPreInfo, err := os.Stat(postRealTarget)
	if err != nil {
		return fail(fmt.Sprintf("error inspecting %q: %v", target, err))
	}
	if !postPreInfo.Mode().IsRegular() {
		return fail(fmt.Sprintf("%q is not a regular file", target))
	}

	f, err := openRegularFileNoBlock(postRealTarget)
	if err != nil {
		return fail(fmt.Sprintf("error opening %q: %v", target, err))
	}
	var closeOnce sync.Once
	closeFile := func() {
		closeOnce.Do(func() { _ = f.Close() })
	}
	defer closeFile()

	info, err := f.Stat()
	if err != nil {
		return fail(fmt.Sprintf("error inspecting %q: %v", target, err))
	}
	if config.ReferencesHarnessOpenFile(e.cfg.HarnessDir, f, info) {
		return block("A hardlink to a protected ~/.ace_harness file cannot be read.")
	}
	if !info.Mode().IsRegular() {
		return fail(fmt.Sprintf("%q is not a regular file", target))
	}
	if !os.SameFile(preInfo, info) {
		msg := fmt.Sprintf("Blocked: %q changed on disk after it was approved, so it was not read.", target)
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) {
			c.Status = "rejected"
			c.ReviewerVerdict = "reject"
			c.ReviewerReason = msg
		})
		return toolError(tc, msg), false
	}
	if info.Size() > maxAttachmentBytes {
		return fail(fmt.Sprintf("%q is %d bytes, over the %d-byte limit", target, info.Size(), maxAttachmentBytes))
	}

	if ctx.Err() != nil {
		return canceledResult()
	}
	stopCancel := context.AfterFunc(ctx, closeFile)
	defer stopCancel()

	raw, err := io.ReadAll(io.LimitReader(f, maxAttachmentBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return canceledResult()
		}
		return fail(fmt.Sprintf("error reading %q: %v", target, err))
	}
	if len(raw) > maxAttachmentBytes {
		return fail(fmt.Sprintf("%q is over the %d-byte limit", target, maxAttachmentBytes))
	}

	img, err := e.PrepareImage(raw)
	if errors.Is(err, ErrNotImage) {
		return fail(fmt.Sprintf("%q is not a PNG or JPEG image. %s", target, imageGuidance))
	}
	if err != nil {
		return fail(fmt.Sprintf("cannot load %q: %v", target, err))
	}
	name := filepath.Base(target)
	part := img.Part(name)
	part.Detail = detail
	loaded := fmt.Sprintf("Loaded image %s (%s, %dx%d pixels, %d bytes).", name, img.FileMIMEType, img.FileWidth, img.FileHeight, len(raw))
	if img.Changed {
		loaded += fmt.Sprintf(" You see it as %s at %dx%d pixels, %d bytes; the file is unchanged.", img.MIMEType, img.Width, img.Height, len(img.Data))
	}
	e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) {
		c.Status = "done"
		c.ApprovalNote = gate.approvalNote
		c.Output = loaded
		c.ImageMIME = img.MIMEType
		c.ImageBytes = img.Data
		c.ImageFilename = name
	})
	return session.Item{
		Kind:        session.KindToolResult,
		CallID:      tc.CallID,
		ToolName:    "view_attachment",
		OutputText:  approvalNotePrefix("view_attachment", gate.approvalNote) + loaded,
		Attachments: []session.ContentPart{part},
		TotalBytes:  len(raw),
		HumanText:   gate.humanText,
	}, false
}

func trimReviewerEntry(entry session.TopLevelEntry, maxBytes int) session.TopLevelEntry {
	if maxBytes <= 0 || len(entry.Text) <= maxBytes {
		return entry
	}
	const marker = reviewer.TruncationMarker
	if maxBytes <= len(marker)+16 {
		end := maxBytes
		for step := 0; end > 0 && step < utf8.UTFMax-1 && !utf8.RuneStart(entry.Text[end]); step++ {
			end--
		}
		entry.Text = entry.Text[:end]
		return entry
	}
	avail := maxBytes - len(marker)
	headMax := avail / 2
	tailMax := avail - headMax

	headEnd := headMax
	for step := 0; headEnd > 0 && step < utf8.UTFMax-1 && !utf8.RuneStart(entry.Text[headEnd]); step++ {
		headEnd--
	}
	tailStart := len(entry.Text) - tailMax
	for step := 0; tailStart < len(entry.Text) && step < utf8.UTFMax-1 && !utf8.RuneStart(entry.Text[tailStart]); step++ {
		tailStart++
	}
	entry.Text = entry.Text[:headEnd] + marker + entry.Text[tailStart:]
	return entry
}

// boundReviewerTranscript fits the transcript into maxReviewerTranscriptBytes.
// It first cuts the middle out of very long entries. It then leaves out the
// agent's oldest messages and, only if that is not enough, the human's oldest
// ones, with a note on how many are missing. The first entry (the human's
// initial request), the one that opens the current turn, and the newest one
// always stay.
//
// What is left out grows in steps of reviewerTrimStep bytes, so the result
// keeps the same beginning, and with it the reviewer's prompt cache, over many
// calls.
func boundReviewerTranscript(top []session.TopLevelEntry) []session.TopLevelEntry {
	total := 0
	for _, entry := range top {
		total += len(entry.Text)
	}
	if total <= maxReviewerTranscriptBytes {
		return top
	}

	const budget = maxReviewerTranscriptBytes - reviewerNoteBytes
	kept := slices.Clone(top)
	total = 0
	for i := range kept {
		// The three entries that always stay fit the budget together.
		limit := budget / 4
		if i == 0 {
			limit = budget / 2
		}
		kept[i] = trimReviewerEntry(kept[i], limit)
		total += len(kept[i].Text)
	}
	newest := len(kept) - 1
	opening := newest
	for opening > 0 && kept[opening-1].TurnID == kept[newest].TurnID {
		opening--
	}

	over := total - budget
	omitted := make(map[session.Role]int)
	leaveOut := make([]bool, len(kept))
	for _, role := range []session.Role{session.RoleAssistant, session.RoleUser} {
		if over <= 0 {
			break
		}
		goal := (over + reviewerTrimStep - 1) / reviewerTrimStep * reviewerTrimStep
		for i, entry := range kept {
			if goal <= 0 {
				break
			}
			if i == 0 || i == opening || i == newest || entry.Role != role || entry.Via == session.ViaHarnessNote {
				continue
			}
			leaveOut[i] = true
			omitted[role]++
			goal -= len(entry.Text)
			over -= len(entry.Text)
		}
	}
	if len(omitted) == 0 {
		return kept
	}
	out := make([]session.TopLevelEntry, 0, len(kept)+1)
	for i, entry := range kept {
		if !leaveOut[i] {
			out = append(out, entry)
		}
		if i == 0 {
			out = append(out, session.TopLevelEntry{
				Role: session.RoleUser,
				Via:  session.ViaHarnessNote,
				Text: fmt.Sprintf("To fit the review budget, %d of the agent's messages and %d of the human's messages were left out of the conversation that follows, oldest first.", omitted[session.RoleAssistant], omitted[session.RoleUser]),
			})
		}
	}
	return out
}

func (e *Engine) gateWithReviewer(ctx context.Context, turnID int, prop reviewer.Proposal) gateResult {
	e.setPhase("reviewing " + prop.ToolName)
	top := boundReviewerTranscript(e.cfg.Store.TopLevelTranscript())

	revStart := time.Now()
	dec, err := e.cfg.Reviewer.Review(ctx, top, prop)
	if err != nil {
		e.recordReviewerUsage(dec.Usage, time.Since(revStart))
		if ctx.Err() != nil {
			return gateResult{canceled: true}
		}
		dec = reviewer.Decision{
			Verdict:    reviewer.VerdictAskHuman,
			Reason:     fmt.Sprintf("The reviewer failed (%v), so this call needs your approval.", err),
			FailClosed: true,
		}
	} else {
		e.recordReviewerUsage(dec.Usage, dec.Duration)
	}

	detailRaw, _ := json.Marshal(dec)
	_, _ = e.cfg.Store.AppendAudit(turnID, e.activeStepID(), session.AuditRecord{
		Kind:    session.AuditReviewer,
		CallID:  prop.CallID,
		Summary: fmt.Sprintf("%s: %s", dec.Verdict, dec.Reason),
		Detail:  detailRaw,
	})

	e.updateToolCard(prop.CallID, func(c *hitl.ToolCard) {
		c.ReviewerVerdict = string(dec.Verdict)
		c.ReviewerReason = dec.Reason
		c.ReviewerSuggestedFix = dec.SuggestedFix
		c.FailClosed = dec.FailClosed
	})

	switch dec.Verdict {
	case reviewer.VerdictAllow:
		return gateResult{allowed: true}

	case reviewer.VerdictReject:
		e.updateToolCard(prop.CallID, func(c *hitl.ToolCard) { c.Status = "rejected" })
		msg := fmt.Sprintf("The automated reviewer (not the user) rejected this %s call: %s", prop.ToolName, dec.Reason)
		if dec.SuggestedFix != "" {
			msg += "\nSuggested fix: " + dec.SuggestedFix
		}
		return gateResult{denyText: msg}

	default: // ask_human
		e.updateToolCard(prop.CallID, func(c *hitl.ToolCard) { c.Status = "awaiting_approval" })
		displayCWD := prop.CWD
		if prop.ResolvedCWD != "" && prop.ResolvedCWD != prop.CWD {
			displayCWD = fmt.Sprintf("%s (resolves to %s)", prop.CWD, prop.ResolvedCWD)
		}
		displayPath := prop.FilePath
		if prop.ResolvedFilePath != "" && prop.ResolvedFilePath != prop.FilePath {
			displayPath = fmt.Sprintf("%s (resolves to %s)", prop.FilePath, prop.ResolvedFilePath)
		}
		prompt := &ApprovalPrompt{
			CallID:       prop.CallID,
			CallSeq:      prop.CallSeq,
			ToolName:     prop.ToolName,
			Command:      prop.Command,
			CWD:          displayCWD,
			FilePath:     displayPath,
			Reason:       dec.Reason,
			SuggestedFix: dec.SuggestedFix,
			FailClosed:   dec.FailClosed,
		}
		reply, ok := e.awaitHumanApproval(ctx, prompt)
		if !ok {
			return gateResult{canceled: true}
		}

		auditDetail, _ := json.Marshal(map[string]any{"allow": reply.Allow, "feedback": reply.Feedback})
		_, _ = e.cfg.Store.AppendAudit(turnID, e.activeStepID(), session.AuditRecord{
			Kind:    session.AuditHumanApproval,
			CallID:  prop.CallID,
			Summary: fmt.Sprintf("allow=%v", reply.Allow),
			Detail:  auditDetail,
		})

		target := oneLine(prop.Command, 300)
		if prop.ToolName == "view_attachment" {
			target = oneLine(prop.FilePath, 300)
		}
		if reply.Allow {
			res := gateResult{
				allowed:      true,
				approvalNote: reply.Feedback,
				humanText:    fmt.Sprintf("Approved the proposed %s call.\nProposed target (untrusted agent text): %q", prop.ToolName, target),
			}
			if reply.Feedback != "" {
				res.humanText += "\nHuman note: " + reply.Feedback
			}
			return res
		}
		e.updateToolCard(prop.CallID, func(c *hitl.ToolCard) { c.Status = "denied" })
		msg := "The user denied this call."
		human := fmt.Sprintf("Denied the proposed %s call.\nProposed target (untrusted agent text): %q", prop.ToolName, target)
		if reply.Feedback != "" {
			msg += " Their feedback: " + reply.Feedback
			human += "\nHuman feedback: " + reply.Feedback
		} else {
			msg += " Don't look for another way to the same effect; change course, or ask them."
		}
		return gateResult{denyText: msg, humanText: human}
	}
}

func (e *Engine) runSessionHistory(tc session.Item) session.Item {
	var q session.HistoryQuery
	if err := decodeToolArgs(tc.Arguments, &q); err != nil {
		return toolError(tc, fmt.Sprintf("invalid session_history arguments: %v", err))
	}
	if q.Limit > 200 {
		q.Limit = 200
	}
	if q.MaxLines > 500 {
		q.MaxLines = 500
	}
	res, err := e.cfg.Store.QueryHistory(q)
	if err != nil {
		return toolError(tc, fmt.Sprintf("session_history error: %v", err))
	}
	return session.Item{
		Kind:       session.KindToolResult,
		CallID:     tc.CallID,
		ToolName:   "session_history",
		OutputText: session.RenderHistoryResult(res),
	}
}

func (e *Engine) runAgentCompact(ctx context.Context, turnID int, tc session.Item) (session.Item, bool) {
	var plan compaction.Plan
	if err := decodeToolArgs(tc.Arguments, &plan); err != nil {
		return toolError(tc, fmt.Sprintf("invalid compact_context plan: %v", err)), false
	}

	e.mu.Lock()
	curIn := e.knownInputTokensLocked()
	e.mu.Unlock()

	e.setPhase("compacting")
	defer e.clearCompactionProgress()
	t0 := time.Now()
	committed, afterTokens, _, cp, err := compaction.VerifyAndCommitAgentPlan(ctx, e.cfg.Client, e.cfg.Store, compaction.Options{
		Model:        e.cfg.MainModel,
		Effort:       e.cfg.MainEffort,
		SystemPrompt: e.systemPrompt,
		Tools:        e.tools,
		ServerTools:  e.serverTools,
		CurrentInput: curIn,
		TurnID:       turnID,
		StepID:       e.activeStepID(),
		OnUsage:      e.recordMainUsage,
		OnProgress:   e.recordCompactionProgress,
	}, plan)
	e.addMainTime(time.Since(t0))
	if err != nil {
		if ctx.Err() != nil {
			return toolError(tc, "Canceled by the user during compaction; nothing was compacted."), true
		}
		return toolError(tc, fmt.Sprintf("compaction failed; nothing was compacted: %v", err)), false
	}

	if !committed {
		tailNote := ""
		if active := e.cfg.Store.ActiveSequencedItems(); len(active) > 0 {
			if _, upToSeq, mErr := compaction.MaterializePlan(e.cfg.Store, plan); mErr == nil {
				if lastSeq := active[len(active)-1].Seq; upToSeq < lastSeq {
					firstUncompacted := upToSeq + 1
					for _, si := range active {
						if si.Seq > upToSeq {
							firstUncompacted = si.Seq
							break
						}
					}
					if plan.KeepRecentTurns > 0 {
						tailNote = fmt.Sprintf(" Note: seq %d..%d stayed uncompacted (keep_recent_turns=%d); lower keep_recent_turns or drop more spans.", firstUncompacted, lastSeq, plan.KeepRecentTurns)
					} else {
						tailNote = fmt.Sprintf(" Note: seq %d..%d stayed uncompacted (active response/tail); if that tail alone exceeds the target, finish this step so automatic compaction can compact the full session.", firstUncompacted, lastSeq)
					}
				}
			}
		}
		if afterTokens < 0 {
			return toolError(tc, fmt.Sprintf(
				"Compaction not applied: the compacted context still exceeded the model's context window (above the %d-token target). Drop or summarize much more and call compact_context again.%s",
				compaction.TargetMaxTokens, tailNote,
			)), false
		}
		return toolError(tc, fmt.Sprintf(
			"Compaction not applied: the compacted context would be %d input tokens, over the %d-token target. Drop or summarize more spans and call compact_context again.%s",
			afterTokens, compaction.TargetMaxTokens, tailNote,
		)), false
	}

	e.noteCompaction("Agent compacted context", cp)
	return session.Item{
		Kind:     session.KindToolResult,
		CallID:   tc.CallID,
		ToolName: "compact_context",
		OutputText: fmt.Sprintf("Compacted history through seq %d. Input is now %d tokens (target <= %d).\nApplied: %s\nOriginals remain available through session_history.",
			cp.UpToSeq, afterTokens, compaction.TargetMaxTokens, describePlan(plan)),
	}, false
}

// describePlan summarizes a compaction plan for the tool result.
func describePlan(plan compaction.Plan) string {
	var parts []string
	if plan.Preset != "" {
		parts = append(parts, "preset "+plan.Preset)
	}
	if plan.DefaultAction != "" {
		parts = append(parts, "default action "+plan.DefaultAction)
	} else if plan.Preset == "tier2_full" {
		parts = append(parts, "default action drop")
	} else {
		parts = append(parts, "default action tier1_prune_tools")
	}
	if plan.KeepRecentTurns > 0 {
		parts = append(parts, fmt.Sprintf("last %d turn(s) left untouched", plan.KeepRecentTurns))
	}
	if plan.DropPreviousCheckpoint || plan.Preset == "tier2_full" {
		parts = append(parts, "previous checkpoint replaced")
	}
	for _, op := range plan.Ops {
		span := fmt.Sprintf("%d", op.FromSeq)
		if op.ToSeq != op.FromSeq {
			span = fmt.Sprintf("%d..%d", op.FromSeq, op.ToSeq)
		}
		parts = append(parts, fmt.Sprintf("%s %s", op.Action, span))
	}
	return strings.Join(parts, "; ")
}

func (e *Engine) runUpdateBoard(turnID int, tc session.Item) session.Item {
	var upd hitl.BoardUpdate
	if err := decodeToolArgs(tc.Arguments, &upd); err != nil {
		return toolError(tc, fmt.Sprintf("invalid update_board arguments: %v", err))
	}
	requested := make(map[string]bool, len(upd.Tasks))
	for _, t := range upd.Tasks {
		requested[strings.TrimSpace(t.ID)] = true
	}

	e.mu.Lock()
	flipped, err := e.board.ApplyUpdate(upd)
	var (
		snap   hitl.TurnSnapshot
		snapOK bool
		tasks  []hitl.TaskItem
		review string
	)
	if err == nil {
		snap, snapOK = e.board.SnapshotTurn(turnID)
		if tb := e.board.CurrentTurn(); tb != nil {
			tasks = append(tasks, tb.Tasks...)
			if flipped {
				review = reviewBoard(tb, e.board.LiveThoughts, len(upd.UpsertThoughts)+len(upd.RemoveThoughts) > 0)
			}
		}
	}
	activeID := e.board.ActiveStepID
	e.mu.Unlock()

	if err != nil {
		return toolError(tc, fmt.Sprintf("update_board error (the board was not changed): %v", err))
	}
	e.persistBoardSnapshot(turnID, activeID, snap, snapOK)
	e.emitBoard(flipped)

	var b strings.Builder
	fmt.Fprintf(&b, "Board updated. Active step: %s.", activeID)
	if len(upd.Tasks) > 0 && len(tasks) > 0 {
		b.WriteString(" Tasks now:")
		for _, t := range tasks {
			fmt.Fprintf(&b, "\n- %s (%s): %s", t.ID, t.Status, t.Title)
			if !requested[t.ID] && t.ID != hitl.FinishedStepID {
				b.WriteString(" [kept although omitted from your list, because it holds recorded work]")
			}
		}
	}
	b.WriteString(review)
	return session.Item{
		Kind:       session.KindToolResult,
		CallID:     tc.CallID,
		ToolName:   "update_board",
		OutputText: b.String(),
	}
}

// reviewBoard is what the model reads after it moved to another step: the
// Carried Thoughts that are still open, and what it seems to have forgotten.
// thoughtsChanged reports whether the same update changed any thought.
func reviewBoard(tb *hitl.TurnBoard, thoughts []hitl.CarriedThought, thoughtsChanged bool) string {
	var open, pending []string
	for _, th := range thoughts {
		if th.Status == hitl.ThoughtOpen {
			open = append(open, fmt.Sprintf("%s (%s)", th.ID, th.Kind))
		}
	}
	worked, finished := false, false
	for _, t := range tb.Tasks {
		st := tb.Steps[t.ID]
		worked = worked || (st != nil && len(st.Tools) > 0)
		switch {
		case t.ID == hitl.FinishedStepID:
			finished = t.Status == hitl.TaskActive
		case t.Status == hitl.TaskPending:
			pending = append(pending, t.ID)
		}
	}

	var b strings.Builder
	switch {
	case len(open) > 0:
		fmt.Fprintf(&b, "\nOpen Carried Thoughts: %s.", strings.Join(open, ", "))
		if !thoughtsChanged {
			b.WriteString(" Settle any that the last step answered, and add what it taught you.")
		}
	case len(thoughts) == 0 && worked:
		b.WriteString("\nThere are no Carried Thoughts for this request yet. Record what you have assumed, found, or left open.")
	}
	if finished && len(pending) > 0 {
		fmt.Fprintf(&b, "\nThese steps are still pending: %s. Mark each one done or skipped.", strings.Join(pending, ", "))
	}
	return b.String()
}

func (e *Engine) runPresentVisual(turnID int, call pendingCall) session.Item {
	tc := call.item
	var panel hitl.VisualPanel
	if err := decodeToolArgs(tc.Arguments, &panel); err != nil {
		return toolError(tc, fmt.Sprintf("invalid present_visual arguments: %v", err))
	}
	// Without an id, each call gets its own panel instead of replacing the
	// previous id-less panel.
	if strings.TrimSpace(panel.ID) == "" {
		panel.ID = fmt.Sprintf("visual-%d", call.seq)
	}
	if err := hitl.ValidateVisualPanel(&panel); err != nil {
		return toolError(tc, fmt.Sprintf("present_visual validation error (nothing was shown): %v", err))
	}

	e.mu.Lock()
	if st := e.board.ActiveStep(); st != nil {
		st.UpsertVisual(panel)
	}
	e.mu.Unlock()

	raw, _ := json.Marshal(panel)
	_, _ = e.cfg.Store.AppendAudit(turnID, e.activeStepID(), session.AuditRecord{
		Kind:    session.AuditVisual,
		CallID:  tc.CallID,
		Summary: panel.Title,
		Detail:  raw,
	})
	e.emitBoard(false)

	return session.Item{
		Kind:       session.KindToolResult,
		CallID:     tc.CallID,
		ToolName:   "present_visual",
		OutputText: fmt.Sprintf("Showing visual panel %q (id %q) in the current step. Call present_visual again with this id to update it in place.", panel.Title, panel.ID),
	}
}

func filterDraftAnswersForSpec(draft map[string]any, spec hitl.DecisionSpec) map[string]any {
	if len(draft) == 0 {
		return nil
	}
	validQ := make(map[string]bool, len(spec.Questions))
	for _, q := range spec.Questions {
		validQ[q.ID] = true
	}
	out := make(map[string]any, len(draft))
	for k, v := range draft {
		if validQ[k] || (k == "_visual_state" && spec.Visual != nil) {
			out[k] = v
		}
	}
	return hitl.CloneAnyMap(out)
}

// describeDecision renders the human's submitted decision as readable text
// (question prompts and option labels rather than IDs) for the reviewer's
// transcript, sanitizing agent-authored titles, prompts, and labels to single
// lines so they cannot forge control headers or human notes.
func describeDecision(spec hitl.DecisionSpec, answers map[string]any, note string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Decided %q (labels below are agent-authored).", oneLine(spec.Title, 200))
	for _, q := range spec.Questions {
		v, ok := answers[q.ID]
		if !ok {
			continue
		}
		fmt.Fprintf(&b, "\n- %s: %s", oneLine(q.Prompt, 300), describeAnswer(q, v))
	}
	if note != "" {
		fmt.Fprintf(&b, "\nNote: %s", note)
	}
	return b.String()
}

func describeAnswer(q hitl.DecisionQuestion, v any) string {
	label := func(id string) string {
		for _, o := range q.Options {
			if o.ID == id {
				return oneLine(o.Label, 200)
			}
		}
		return oneLine(id, 200)
	}
	switch x := v.(type) {
	case string:
		if len(q.Options) > 0 {
			return label(x)
		}
		// Typed or accepted by the human, so the reviewer sees all of it.
		return strings.Join(strings.Fields(x), " ")
	case []string:
		out := make([]string, len(x))
		for i, id := range x {
			out[i] = label(id)
		}
		return strings.Join(out, ", ")
	case []any:
		out := make([]string, 0, len(x))
		for _, el := range x {
			if s, ok := el.(string); ok {
				out = append(out, label(s))
			} else {
				out = append(out, oneLine(fmt.Sprint(el), 200))
			}
		}
		return strings.Join(out, ", ")
	case float64:
		s := strconv.FormatFloat(x, 'g', -1, 64)
		if q.Unit != "" {
			s += " " + oneLine(q.Unit, 40)
		}
		return s
	default:
		raw, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(raw)
	}
}

func (e *Engine) runDecisionPrompt(ctx context.Context, turnID int, call pendingCall) (session.Item, bool) {
	tc := call.item
	var spec hitl.DecisionSpec
	if err := decodeToolArgs(tc.Arguments, &spec); err != nil {
		return toolError(tc, fmt.Sprintf("invalid decision_prompt arguments: %v", err)), false
	}
	if err := hitl.ValidateDecisionSpec(&spec); err != nil {
		return toolError(tc, fmt.Sprintf("decision_prompt validation error (nothing was shown): %v", err)), false
	}

	card := &hitl.DecisionCard{
		CallID:  tc.CallID,
		CallSeq: call.seq,
		Spec:    spec,
		Pending: true,
	}

	// Carry the clarifying Q&A of an earlier presentation of this decision,
	// matched through the clarification bookmark so unrelated narration is
	// never picked up and the Q&A survives step changes made by update_board.
	e.mu.Lock()
	bm := e.lastClarify
	e.mu.Unlock()

	var latestAnswer string
	if bm != nil && bm.TurnID == turnID {
		latestAnswer = strings.Join(e.cfg.Store.AssistantTextAfter(turnID, bm.WatermarkSeq), "\n\n")
	}

	e.mu.Lock()
	activeSt := e.board.ActiveStep()
	activeStepID := e.board.ActiveStepID
	matchedExisting := false

	if bm != nil && bm.TurnID == turnID && activeSt != nil {
		var prevStep *hitl.StepSnapshot
		matchIdx := -1
		findMatch := func(st *hitl.StepSnapshot) int {
			if st == nil {
				return -1
			}
			for i := len(st.Decisions) - 1; i >= 0; i-- {
				d := st.Decisions[i]
				if d.Submitted {
					continue
				}
				sameTopic := d.Spec.Title == spec.Title || sharesDecisionQuestionID(d.Spec, spec)
				if sameTopic && (d.CallID == bm.CardCallID || d.Spec.Title == spec.Title) {
					return i
				}
			}
			return -1
		}
		if tb := e.board.CurrentTurn(); tb != nil {
			if idx := findMatch(tb.Steps[bm.StepID]); idx >= 0 {
				prevStep = tb.Steps[bm.StepID]
				matchIdx = idx
			} else {
				for _, task := range tb.Tasks {
					if idx := findMatch(tb.Steps[task.ID]); idx >= 0 {
						prevStep = tb.Steps[task.ID]
						matchIdx = idx
						break
					}
				}
			}
		}
		if prevStep != nil && matchIdx >= 0 {
			prev := hitl.CloneDecisionCard(prevStep.Decisions[matchIdx])
			qa := prev.QA
			if len(qa) > 0 && qa[len(qa)-1].Answer == "" && latestAnswer != "" {
				qa[len(qa)-1].Answer = latestAnswer
			}
			card.QA = qa
			card.Answers = filterDraftAnswersForSpec(prev.Answers, spec)
			card.Order = activeSt.AllocOrder()
			if prevStep == activeSt {
				activeSt.Decisions[matchIdx] = hitl.CloneDecisionCard(*card)
			} else {
				prevStep.Decisions = append(prevStep.Decisions[:matchIdx], prevStep.Decisions[matchIdx+1:]...)
				activeSt.Decisions = append(activeSt.Decisions, hitl.CloneDecisionCard(*card))
			}
			matchedExisting = true
			e.lastClarify = nil
		}
	}
	if !matchedExisting && activeSt != nil {
		card.Order = activeSt.AllocOrder()
		activeSt.Decisions = append(activeSt.Decisions, hitl.CloneDecisionCard(*card))
	}
	e.mu.Unlock()

	reply, ok := e.awaitHumanDecision(ctx, card)
	if !ok {
		e.updateDecisionCard(tc.CallID, func(c *hitl.DecisionCard) { c.Pending = false })
		return toolError(tc, "Canceled by the user before deciding."), true
	}

	if reply.Clarification {
		// The watermark is taken before this result is saved, so the answer
		// collected later is exactly the assistant text after it.
		watermark := e.cfg.Store.LastSeq()
		e.mu.Lock()
		curStepID := activeStepID
		if e.board.ActiveStepID != "" {
			curStepID = e.board.ActiveStepID
		}
		e.lastClarify = &clarifyBookmark{
			TurnID:       turnID,
			StepID:       curStepID,
			CardCallID:   tc.CallID,
			WatermarkSeq: watermark,
		}
		e.mu.Unlock()

		e.updateDecisionCard(tc.CallID, func(c *hitl.DecisionCard) {
			c.Pending = false
			c.Answers = hitl.CloneAnyMap(reply.Answers)
			c.QA = append(c.QA, hitl.QAPair{Question: reply.Question})
		})
		payload, err := session.EncodeJSON(map[string]any{
			"status":           "clarification_requested",
			"question":         reply.Question,
			"draft_selections": reply.Answers,
			"instruction":      "The user asked a clarifying question before deciding. Answer it clearly in your reply (read-only checks are fine if you need facts), then call decision_prompt again so they can decide; their Q&A and draft selections carry over.",
		})
		if err != nil {
			payload, _ = session.EncodeJSON(map[string]any{
				"status":      "clarification_requested",
				"question":    reply.Question,
				"instruction": "The user asked a clarifying question before deciding. Answer it clearly in your reply, then call decision_prompt again.",
			})
		}
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "decision_prompt",
			OutputText: string(payload),
			HumanText:  fmt.Sprintf("Asked a clarifying question about %q before deciding: %s", spec.Title, reply.Question),
		}, false
	}

	e.mu.Lock()
	e.lastClarify = nil
	e.mu.Unlock()

	e.updateDecisionCard(tc.CallID, func(c *hitl.DecisionCard) {
		c.Pending = false
		c.Submitted = true
		c.Answers = hitl.CloneAnyMap(reply.Answers)
		c.Note = reply.Note
	})
	payload, err := session.EncodeJSON(map[string]any{
		"status":  "decided",
		"answers": reply.Answers,
		"note":    reply.Note,
	})
	if err != nil {
		return toolError(tc, fmt.Sprintf("error serializing the decision: %v", err)), false
	}
	_, _ = e.cfg.Store.AppendAudit(turnID, e.activeStepID(), session.AuditRecord{
		Kind:    session.AuditDecision,
		CallID:  tc.CallID,
		Summary: spec.Title,
		Detail:  payload,
	})
	return session.Item{
		Kind:       session.KindToolResult,
		CallID:     tc.CallID,
		ToolName:   "decision_prompt",
		OutputText: string(payload),
		HumanText:  describeDecision(spec, reply.Answers, reply.Note),
	}, false
}

// --- Human blocking gates (wall-clock time pauses while waiting) ---

// enterHumanWaitLocked pauses wall-clock accounting and shows phase; it
// returns the phase to restore when the wait ends.
func (e *Engine) enterHumanWaitLocked(phase string) string {
	prev := e.telemetry.Phase
	e.pauseWallLocked()
	e.telemetry.WaitingForHuman = true
	e.telemetry.Phase = phase
	return prev
}

// leaveHumanWaitLocked undoes enterHumanWaitLocked.
func (e *Engine) leaveHumanWaitLocked(prevPhase string) {
	e.telemetry.WaitingForHuman = false
	if e.busy {
		e.telemetry.Phase = prevPhase
	}
	e.resumeWallLocked()
}

func (e *Engine) awaitHumanApproval(ctx context.Context, prompt *ApprovalPrompt) (approvalReply, bool) {
	ch := make(chan approvalReply, 1)
	storedCopy := *prompt
	e.mu.Lock()
	prevPhase := e.enterHumanWaitLocked("awaiting approval")
	e.pendingApproval = &storedCopy
	e.approvalCh = ch
	e.mu.Unlock()

	emitCopy := *prompt
	e.emit(Event{Kind: EventApprovalRequested, Approval: &emitCopy})
	e.emitTelemetry()

	defer func() {
		e.mu.Lock()
		e.pendingApproval = nil
		e.approvalCh = nil
		e.leaveHumanWaitLocked(prevPhase)
		e.mu.Unlock()
		e.emit(Event{Kind: EventApprovalCleared})
		e.emitTelemetry()
	}()

	select {
	case rep := <-ch:
		return rep, true
	case <-ctx.Done():
		return approvalReply{}, false
	}
}

func (e *Engine) awaitHumanDecision(ctx context.Context, card *hitl.DecisionCard) (decisionReply, bool) {
	ch := make(chan decisionReply, 1)
	e.mu.Lock()
	prevPhase := e.enterHumanWaitLocked("awaiting decision")
	cardCopy := hitl.CloneDecisionCard(*card)
	e.pendingDecision = &cardCopy
	e.decisionCh = ch
	e.mu.Unlock()

	emitCopy := hitl.CloneDecisionCard(cardCopy)
	e.emit(Event{Kind: EventDecisionRequested, Decision: &emitCopy})
	e.emitBoard(false)
	e.emitTelemetry()

	defer func() {
		e.mu.Lock()
		e.pendingDecision = nil
		e.decisionCh = nil
		e.leaveHumanWaitLocked(prevPhase)
		e.mu.Unlock()
		e.emit(Event{Kind: EventDecisionCleared})
		e.emitBoard(false)
		e.emitTelemetry()
	}()

	select {
	case rep := <-ch:
		return rep, true
	case <-ctx.Done():
		return decisionReply{}, false
	}
}

// runCompaction compacts the context, publishing its progress and time.
func (e *Engine) runCompaction(ctx context.Context, opts compaction.Options) (compaction.Outcome, error) {
	defer e.clearCompactionProgress()
	t0 := time.Now()
	defer func() { e.addMainTime(time.Since(t0)) }()
	return compaction.RunAutoOrManual(ctx, e.cfg.Client, e.cfg.Store, opts)
}

// --- Internal state & timing helpers ---

func (e *Engine) startWallLocked() {
	e.wallSegmentOn = true
	e.wallSegmentAt = time.Now()
}

func (e *Engine) pauseWallLocked() {
	if e.wallSegmentOn {
		e.wallAccum += time.Since(e.wallSegmentAt)
		e.wallSegmentOn = false
	}
}

func (e *Engine) resumeWallLocked() {
	if e.busy && !e.wallSegmentOn {
		e.wallSegmentOn = true
		e.wallSegmentAt = time.Now()
	}
}

func (e *Engine) recordRollingTPSLocked(outputTokens int, dur time.Duration) {
	secs := dur.Seconds()
	if outputTokens <= 0 || secs <= 0 {
		return
	}
	e.tpsWindow = appendTPSWithCap(e.tpsWindow, float64(outputTokens), secs, RollingTPSWindowTokens)
	e.telemetry.TokensPerSec = computeWindowTPS(e.tpsWindow)
}

func appendTPSWithCap(samples []tpsSample, tok, secs, capTokens float64) []tpsSample {
	if tok <= 0 || secs <= 0 {
		return samples
	}
	samples = append(samples, tpsSample{tokens: tok, secs: secs})
	total := 0.0
	for _, s := range samples {
		total += s.tokens
	}
	for total > capTokens && len(samples) > 0 {
		excess := total - capTokens
		head := samples[0]
		if head.tokens <= excess+1e-9 {
			samples = samples[1:]
			total -= head.tokens
		} else {
			keepRatio := (head.tokens - excess) / head.tokens
			samples[0].tokens = head.tokens - excess
			samples[0].secs = head.secs * keepRatio
			break
		}
	}
	return samples
}

func computeWindowTPS(samples []tpsSample) float64 {
	var totTok, totSec float64
	for _, s := range samples {
		totTok += s.tokens
		totSec += s.secs
	}
	if totTok <= 0 || totSec < 1e-3 {
		return 0
	}
	return totTok / totSec
}

func (e *Engine) snapshotTelemetryLocked() Telemetry {
	tel := e.telemetry
	if st := e.cfg.Client.LastTLSStatus(); st != (provider.TLSStatus{}) && !e.tlsManualSet {
		tel.TLSStatus = st
	}
	tel.WallClockTime = e.wallAccum
	if e.wallSegmentOn {
		tel.WallClockTime += time.Since(e.wallSegmentAt)
	}
	if e.inFlightActive && e.inFlightBytes > 0 {
		if elapsed := time.Since(e.inFlightStart).Seconds(); elapsed >= 0.2 {
			estTok := float64(e.inFlightBytes) / 4.0
			if estTok < 1 {
				estTok = 1
			}
			tmp := make([]tpsSample, len(e.tpsWindow), len(e.tpsWindow)+1)
			copy(tmp, e.tpsWindow)
			tmp = appendTPSWithCap(tmp, estTok, elapsed, RollingTPSWindowTokens)
			tel.TokensPerSec = computeWindowTPS(tmp)
		}
	} else {
		tel.TokensPerSec = computeWindowTPS(e.tpsWindow)
	}
	return tel
}

// finishTurnState ends a busy period (a turn or a manual compaction). If
// input was queued meanwhile, it starts the next turn instead of going idle.
//
// Steering queued during a turn runs only if the turn completed; a Cancel
// pressed after the turn's last cancellation check (ctx is done although
// canceled is false) still discards it. Input typed during a manual
// compaction is a new request rather than steering, so it runs however the
// compaction ended.
func (e *Engine) finishTurnState(ctx context.Context, op opKind, canceled bool, hadErr bool) {
	lateCancel := !canceled && ctx.Err() != nil
	e.mu.Lock()
	e.pauseWallLocked()
	e.telemetry.ManualCompaction = false
	turnID := e.turnCounter
	stepID := e.board.ActiveStepID
	launchQueued := op == opManualCompact || (!canceled && !lateCancel && !hadErr)
	var dropped int
	if !launchQueued {
		dropped = len(e.steering)
		e.steering = nil
		e.telemetry.SteeringQueued = 0
	}
	e.mu.Unlock()

	if dropped > 0 {
		e.appendNotice(turnID, fmt.Sprintf("Discarded %d queued message(s) because the turn did not complete; send them again if they still apply.", dropped))
	}
	switch {
	case canceled && op == opManualCompact:
		_, _ = e.cfg.Store.AppendAudit(turnID, stepID, session.AuditRecord{
			Kind:    session.AuditCancel,
			Summary: "Manual compaction canceled by user",
		})
		e.appendNotice(turnID, "Compaction canceled; the context was not changed.")
	case canceled:
		_, _ = e.cfg.Store.AppendAudit(turnID, stepID, session.AuditRecord{
			Kind:    session.AuditCancel,
			Summary: "Turn canceled by user",
		})
		e.appendHarnessNote(turnID, "The user stopped you here. Whatever you had not finished, such as a sentence or a command, was cut short.")
		e.appendNotice(turnID, "Turn canceled by user.")
		e.emit(Event{Kind: EventTurnCanceled, TurnID: turnID, StepID: stepID})
	}

	e.mu.Lock()
	// Re-check late cancellation and shutdown under e.mu so a Cancel() or
	// Shutdown() arriving during the unlocked audit/notice window above is
	// never lost by launching a queued turn.
	lateCancelNow := op == opTurn && (canceled || hadErr || ctx.Err() != nil)
	if e.shuttingDown || lateCancelNow {
		if len(e.steering) > 0 {
			droppedLate := len(e.steering)
			e.steering = nil
			e.telemetry.SteeringQueued = 0
			if !e.shuttingDown && droppedLate > 0 {
				e.mu.Unlock()
				e.appendNotice(turnID, fmt.Sprintf("Discarded %d queued message(s) because the turn did not complete; send them again if they still apply.", droppedLate))
				e.mu.Lock()
			}
		}
	}
	// Anything queued now is either the kept queue or input submitted after
	// the discard above (while the engine was still busy); both start a turn
	// rather than being stranded in an idle engine, keeping the same idleDone
	// channel open so WaitIdle never returns prematurely mid-handoff.
	if !e.shuttingDown && len(e.steering) > 0 {
		first := e.steering[0]
		e.steering = e.steering[1:]
		e.telemetry.SteeringQueued = len(e.steering)
		idleCh := e.idleDone
		if idleCh == nil {
			idleCh = make(chan struct{})
			e.idleDone = idleCh
		}
		// Install the next turn's cancel func now, so a Cancel pressed while it
		// launches applies to it.
		nextCtx, nextCancel := context.WithCancel(context.Background())
		e.turnCancel = nextCancel
		nextTurnID := e.turnCounter + 1
		e.mu.Unlock()

		if err := e.launchReservedTurn(nextCtx, nextCancel, nextTurnID, first.Text, first.Attachments, idleCh); err != nil {
			e.recordError(e.currentTurnID(), e.activeStepID(), err)
		}
		return
	}

	if e.boardFlushTimer != nil {
		e.boardFlushTimer.Stop()
		e.boardFlushTimer = nil
	}
	e.busy = false
	e.turnCancel = nil
	doneCh := e.idleDone
	e.idleDone = nil
	e.telemetry.Busy = false
	e.telemetry.WaitingForHuman = false
	e.telemetry.Phase = "idle"
	shuttingDown := e.shuttingDown
	e.mu.Unlock()

	e.emitTelemetry()
	if shuttingDown {
		e.closeSubscribers()
	}
	if doneCh != nil {
		close(doneCh)
	}
}

func sharesDecisionQuestionID(a, b hitl.DecisionSpec) bool {
	if len(a.Questions) == 0 || len(b.Questions) == 0 {
		return false
	}
	ids := make(map[string]bool, len(a.Questions))
	for _, q := range a.Questions {
		ids[q.ID] = true
	}
	for _, q := range b.Questions {
		if ids[q.ID] {
			return true
		}
	}
	return false
}

// drainSteering appends queued steering messages to the turn as user
// messages. It reports whether any were saved.
func (e *Engine) drainSteering(turnID int) bool {
	e.mu.Lock()
	if len(e.steering) == 0 {
		e.mu.Unlock()
		return false
	}
	batch := e.steering
	e.steering = nil
	e.telemetry.SteeringQueued = 0
	stepID := e.board.ActiveStepID
	e.mu.Unlock()

	persisted := 0
	for _, s := range batch {
		parts := make([]session.ContentPart, 0, len(s.Attachments)+1)
		if s.Text != "" {
			parts = append(parts, session.ContentPart{Kind: session.PartText, Text: s.Text})
		}
		parts = append(parts, s.Attachments...)
		if _, err := e.cfg.Store.AppendItem(turnID, stepID, session.Item{
			Kind:  session.KindMessage,
			Role:  session.RoleUser,
			Parts: parts,
		}); err != nil {
			e.recordError(turnID, stepID, fmt.Errorf("could not save a queued message to the session log, so the model will not see it: %w", err))
			continue
		}
		persisted++
		display := s.Text
		if display == "" && len(s.Attachments) > 0 {
			display = fmt.Sprintf("[%d attachment(s)]", len(s.Attachments))
		}
		e.appendNotice(turnID, "User steering: "+display)
	}
	e.emitTelemetry()
	return persisted > 0
}

// notRunCanceled is the result of a call that a Cancel kept from running.
const notRunCanceled = "Not run: the user canceled the turn."

func (e *Engine) appendCanceledRemaining(turnID int, remaining []pendingCall) {
	e.appendSyntheticToolErrors(turnID, remaining, notRunCanceled)
}

// appendSyntheticToolErrors pairs each call with an error result explaining
// why it did not run.
func (e *Engine) appendSyntheticToolErrors(turnID int, remaining []pendingCall, msg string) {
	for _, call := range remaining {
		_, _ = e.cfg.Store.AppendItem(turnID, e.activeStepID(), session.Item{
			Kind:       session.KindToolResult,
			CallID:     call.item.CallID,
			CallSeq:    call.seq,
			ToolName:   call.item.ToolName,
			OutputText: msg,
			IsError:    true,
		})
	}
}

func (e *Engine) recordMainUsage(u provider.Usage) {
	e.mu.Lock()
	e.telemetry.CachedTokens += u.CachedTokens
	e.telemetry.TotalOutputTokens += u.OutputTokens
	e.telemetry.TotalReasoningTokens += u.ReasoningTokens
	e.telemetry.TotalCostUSD += u.CostUSD
	e.mu.Unlock()

	raw, _ := json.Marshal(u)
	_, _ = e.cfg.Store.AppendAudit(e.currentTurnID(), e.activeStepID(), session.AuditRecord{
		Kind:    session.AuditUsage,
		Summary: fmt.Sprintf("main in=%d cached=%d out=%d cost=$%.4f", u.InputTokens, u.CachedTokens, u.OutputTokens, u.CostUSD),
		Detail:  raw,
	})
}

func (e *Engine) recordReviewerUsage(u provider.Usage, dur time.Duration) {
	e.mu.Lock()
	e.telemetry.ReviewerModelTime += dur
	e.telemetry.CachedTokens += u.CachedTokens
	e.telemetry.TotalOutputTokens += u.OutputTokens
	e.telemetry.TotalReasoningTokens += u.ReasoningTokens
	e.telemetry.TotalCostUSD += u.CostUSD
	e.mu.Unlock()
	e.emitTelemetry()
}

func (e *Engine) addMainTime(d time.Duration) {
	e.mu.Lock()
	e.telemetry.MainModelTime += d
	e.mu.Unlock()
	e.emitTelemetry()
}

func (e *Engine) setPhase(phase string) {
	e.mu.Lock()
	e.telemetry.Phase = phase
	e.mu.Unlock()
	e.emitTelemetry()
}

// recordCompactionProgress publishes the state of the running compaction.
func (e *Engine) recordCompactionProgress(progress compaction.Progress) {
	e.mu.Lock()
	e.telemetry.CompactionProgress = &progress
	e.mu.Unlock()
	e.emitTelemetry()
}

// clearCompactionProgress reports that no compaction is running.
func (e *Engine) clearCompactionProgress() {
	e.mu.Lock()
	e.telemetry.CompactionProgress = nil
	e.mu.Unlock()
	e.emitTelemetry()
}

func (e *Engine) activeStepID() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.board.ActiveStepID
}

func (e *Engine) currentTurnID() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.turnCounter
}

func (e *Engine) upsertToolCard(card hitl.ToolCard) {
	e.mu.Lock()
	if st := e.board.ActiveStep(); st != nil {
		st.AppendTool(card)
	}
	e.mu.Unlock()
	e.emitBoard(false)
}

// serverToolCardContentBytes caps the fetched page text shown on a
// server-tool card; the model receives the whole page.
const serverToolCardContentBytes = 8_000

// serverToolCardOutput renders a server-tool call for its tool card.
func serverToolCardOutput(call session.ServerToolCall) string {
	return call.Text(serverToolCardContentBytes)
}

// showServerToolCall adds or updates the tool card of a server-tool call in
// the active step, matching only an in-progress card started during the
// current response (tracked in inFlight) so a provider reusing item IDs such
// as "st_tmp_1" across responses never overwrites an earlier call. done is
// false while OpenRouter is still running the call.
func (e *Engine) showServerToolCall(it session.Item, done bool, inFlight map[string]serverCardRef) (serverCardRef, bool) {
	call := session.ParseServerToolCall(it)
	var (
		ref serverCardRef
		ok  bool
	)
	e.mu.Lock()
	if st := e.board.ActiveStep(); st != nil {
		idx := -1
		if existing, tracked := inFlight[it.CallID]; tracked && existing.step == st {
			for i := len(st.Tools) - 1; i >= 0; i-- {
				if st.Tools[i].ServerSide && st.Tools[i].Order == existing.order && st.Tools[i].CallID == it.CallID {
					idx = i
					break
				}
			}
		}
		if idx < 0 {
			st.AppendTool(hitl.ToolCard{CallID: it.CallID, ToolName: it.ToolName, ServerSide: true})
			idx = len(st.Tools) - 1
		}
		c := &st.Tools[idx]
		c.ToolName = it.ToolName
		c.Summary = call.Summary()
		c.Arguments = call.Arguments()
		switch {
		case call.Failed():
			c.Status = "error"
		case done && call.Status != "in_progress":
			c.Status = "done"
		default:
			c.Status = "running"
		}
		if done {
			c.Output = serverToolCardOutput(call)
		}
		if done && c.Status != "running" {
			delete(inFlight, it.CallID)
		} else {
			inFlight[it.CallID] = serverCardRef{step: st, order: c.Order}
		}
		ref = serverCardRef{step: st, order: c.Order}
		ok = true
	}
	e.mu.Unlock()
	e.emitBoard(false)
	return ref, ok
}

// assignServerToolCallSeq records the persisted session-log seq on a
// server-tool card so board restoration pairs each card with its exact log
// record even when item IDs repeat within a turn.
func (e *Engine) assignServerToolCallSeq(ref serverCardRef, seq int64) {
	if ref.step == nil || seq <= 0 {
		return
	}
	e.mu.Lock()
	for i := len(ref.step.Tools) - 1; i >= 0; i-- {
		if ref.step.Tools[i].ServerSide && ref.step.Tools[i].Order == ref.order {
			ref.step.Tools[i].CallSeq = seq
			break
		}
	}
	e.mu.Unlock()
}

// settleServerToolCards gives status to the active step's server-tool cards
// that are still running when their response ended early.
func (e *Engine) settleServerToolCards(status string) {
	changed := false
	e.mu.Lock()
	if st := e.board.ActiveStep(); st != nil {
		for i := range st.Tools {
			if st.Tools[i].ServerSide && st.Tools[i].Status == "running" {
				st.Tools[i].Status = status
				changed = true
			}
		}
	}
	e.mu.Unlock()
	if changed {
		e.emitBoard(false)
	}
}

// serverToolDisplayName names a server tool type for notices.
func serverToolDisplayName(toolType string) string {
	switch toolType {
	case session.ServerToolWebSearch:
		return "Web search"
	case session.ServerToolWebFetch:
		return "Web fetch"
	case session.ServerToolDatetime:
		return "The date and time tool"
	default:
		return fmt.Sprintf("The server tool %q", toolType)
	}
}

// NoteServerToolBlocked tells the user that the OpenRouter workspace's server
// tool policy blocks a server tool, which the provider client then leaves out
// for the rest of the session. It may be called from any goroutine.
func (e *Engine) NoteServerToolBlocked(toolType string) {
	e.appendNotice(e.currentTurnID(), fmt.Sprintf(
		"%s is turned off by this OpenRouter workspace's server tool policy, so ace continues without it for this session. A workspace admin can allow it on the workspace's Server Tools page.",
		serverToolDisplayName(toolType)))
}

// RecordLateUsage adds the cost of a request whose stream ended without
// reporting usage (it was canceled or failed), which the provider client
// looked up afterwards. It may be called from any goroutine.
func (e *Engine) RecordLateUsage(u provider.Usage) {
	if u.CostUSD <= 0 {
		return
	}
	e.mu.Lock()
	e.telemetry.CachedTokens += u.CachedTokens
	e.telemetry.TotalOutputTokens += u.OutputTokens
	e.telemetry.TotalReasoningTokens += u.ReasoningTokens
	e.telemetry.TotalCostUSD += u.CostUSD
	e.mu.Unlock()

	raw, _ := json.Marshal(u)
	_, _ = e.cfg.Store.AppendAudit(e.currentTurnID(), e.activeStepID(), session.AuditRecord{
		Kind:    session.AuditUsage,
		Summary: fmt.Sprintf("late cost=$%.4f for a request that ended without reporting usage", u.CostUSD),
		Detail:  raw,
	})
	e.emitTelemetry()
}

// measureActiveContext probes the exact input size of the next main-model
// request and records it in telemetry. ok is false if the probe failed (the
// caller then falls back to compacting on the upper bound).
func (e *Engine) measureActiveContext(ctx context.Context) (tokens int, ok bool) {
	e.setPhase("measuring context")
	t0 := time.Now()
	u, err := e.cfg.Client.ProbeInputTokens(ctx, provider.Request{
		Model:       e.cfg.MainModel,
		Effort:      e.cfg.MainEffort,
		Input:       e.cfg.Store.ActiveContext(e.systemPrompt),
		Tools:       e.tools,
		ServerTools: e.serverTools,
	})
	e.addMainTime(time.Since(t0))
	if u != (provider.Usage{}) {
		e.recordMainUsage(u)
	}
	if err != nil || u.InputTokens <= 0 {
		return 0, false
	}
	e.mu.Lock()
	e.telemetry.CurrentInputTokens = u.InputTokens
	e.telemetry.InputTokensUpperBound = false
	e.mu.Unlock()
	e.emitTelemetry()
	return u.InputTokens, true
}

// knownInputTokensLocked returns the measured context size for compaction to
// report, or 0 when only an upper bound is known.
func (e *Engine) knownInputTokensLocked() int {
	if e.telemetry.InputTokensUpperBound {
		return 0
	}
	return e.telemetry.CurrentInputTokens
}

func (e *Engine) updateToolCard(callID string, fn func(*hitl.ToolCard)) {
	e.mu.Lock()
	if st := e.board.ActiveStep(); st != nil {
		for i := len(st.Tools) - 1; i >= 0; i-- {
			if st.Tools[i].CallID == callID {
				fn(&st.Tools[i])
				break
			}
		}
	}
	e.mu.Unlock()
	e.emitBoard(false)
}

func (e *Engine) updateToolCardThrottled(callID string, fn func(*hitl.ToolCard)) {
	e.mu.Lock()
	if st := e.board.ActiveStep(); st != nil {
		for i := len(st.Tools) - 1; i >= 0; i-- {
			if st.Tools[i].CallID == callID {
				fn(&st.Tools[i])
				break
			}
		}
	}
	e.mu.Unlock()
	e.emitBoardThrottled()
}

func (e *Engine) updateDecisionCard(callID string, fn func(*hitl.DecisionCard)) {
	e.mu.Lock()
	if st := e.board.ActiveStep(); st != nil {
		for i := len(st.Decisions) - 1; i >= 0; i-- {
			if st.Decisions[i].CallID == callID {
				fn(&st.Decisions[i])
				break
			}
		}
	}
	e.mu.Unlock()
	e.emitBoard(false)
}

func (e *Engine) appendNotice(turnID int, msg string) {
	e.mu.Lock()
	if st := e.board.ActiveStep(); st != nil {
		st.AppendNarration(hitl.NarrationEntry{Kind: "notice", Text: msg})
	}
	e.mu.Unlock()
	e.emitBoard(false)
	e.emit(Event{Kind: EventNotice, TurnID: turnID, Message: msg})
}

func (e *Engine) recordError(turnID int, stepID string, err error) {
	_, _ = e.cfg.Store.AppendAudit(turnID, stepID, session.AuditRecord{
		Kind:    session.AuditError,
		Summary: err.Error(),
	})
	e.appendNotice(turnID, "Error: "+err.Error())
	e.emit(Event{Kind: EventError, TurnID: turnID, StepID: stepID, Err: err, Message: err.Error()})
}

// cloneBoardLocked copies the board for publishing. The engine changes only
// the current turn, so each earlier turn is copied once and the copy is
// shared by every later published board (which subscribers treat as
// read-only); only the current turn is copied on every call.
func (e *Engine) cloneBoardLocked() *hitl.Board {
	return e.board.CloneShared(e.sharedTurns)
}

func (e *Engine) emitBoard(flipped bool) {
	e.emitMu.Lock()
	e.mu.Lock()
	if e.boardFlushTimer != nil {
		e.boardFlushTimer.Stop()
		e.boardFlushTimer = nil
	}
	bCopy := e.cloneBoardLocked()
	turnID := e.turnCounter
	stepID := e.board.ActiveStepID
	e.lastBoardEmit = time.Now()
	e.mu.Unlock()

	kind := EventSnapshot
	if flipped {
		kind = EventStepFlipped
	}
	e.publishLocked(Event{Kind: kind, TurnID: turnID, StepID: stepID, Board: bCopy})
	e.emitMu.Unlock()
}

// emitBoardThrottled publishes the board at most once per
// deltaBoardEmitMinGap. A skipped update schedules one trailing publish, so
// the last change of a burst (such as a command's final output line before
// it goes quiet) is never left unpublished.
func (e *Engine) emitBoardThrottled() {
	e.emitMu.Lock()
	e.mu.Lock()
	if wait := deltaBoardEmitMinGap - time.Since(e.lastBoardEmit); wait > 0 {
		if e.boardFlushTimer == nil {
			e.boardFlushTimer = time.AfterFunc(wait, func() {
				e.mu.Lock()
				e.boardFlushTimer = nil
				e.mu.Unlock()
				e.emitBoard(false)
			})
		}
		e.mu.Unlock()
		e.emitMu.Unlock()
		return
	}
	bCopy := e.cloneBoardLocked()
	turnID := e.turnCounter
	stepID := e.board.ActiveStepID
	e.lastBoardEmit = time.Now()
	e.mu.Unlock()

	e.publishLocked(Event{Kind: EventSnapshot, TurnID: turnID, StepID: stepID, Board: bCopy})
	e.emitMu.Unlock()
}

func (e *Engine) emitTelemetry() {
	e.emitMu.Lock()
	e.mu.Lock()
	tel := e.snapshotTelemetryLocked()
	e.mu.Unlock()
	e.publishLocked(Event{Kind: EventTelemetry, Telemetry: &tel})
	e.emitMu.Unlock()
}

func isReplaceableEvent(kind EventKind) bool {
	return kind == EventSnapshot || kind == EventTelemetry
}

func cloneEventForSubscriber(ev Event) Event {
	cp := ev
	if ev.Board != nil {
		// Earlier turns of a published board are already shared, read-only
		// copies; only its current turn needs a copy per subscriber.
		cp.Board = ev.Board.CloneShared(nil)
	}
	if ev.Telemetry != nil {
		t := *ev.Telemetry
		cp.Telemetry = &t
	}
	if ev.Approval != nil {
		a := *ev.Approval
		cp.Approval = &a
	}
	if ev.Decision != nil {
		d := hitl.CloneDecisionCard(*ev.Decision)
		cp.Decision = &d
	}
	return cp
}

func (e *Engine) emit(ev Event) {
	e.emitMu.Lock()
	e.publishLocked(ev)
	e.emitMu.Unlock()
}

func (e *Engine) publishLocked(ev Event) {
	e.mu.Lock()
	subs := append([]*eventSubscriber(nil), e.subscribers...)
	e.mu.Unlock()
	if len(subs) == 0 {
		return
	}
	// Make every copy before enqueueing anything: once the original is
	// enqueued, its consumer may mutate it while a later copy is being made.
	outs := make([]Event, len(subs))
	outs[0] = ev
	for i := 1; i < len(subs); i++ {
		outs[i] = cloneEventForSubscriber(ev)
	}
	for i, sub := range subs {
		sub.enqueue(outs[i])
	}
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}
