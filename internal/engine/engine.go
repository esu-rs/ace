package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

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
	reviewerTrimBlockSize      = 64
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
	mu    sync.Mutex
	cond  *sync.Cond
	queue []Event
	outCh chan Event
}

func newEventSubscriber() *eventSubscriber {
	s := &eventSubscriber{
		queue: make([]Event, 0, subscriberSoftQueueCap),
		outCh: make(chan Event, subscriberSoftQueueCap),
	}
	s.cond = sync.NewCond(&s.mu)
	go s.pump()
	return s
}

func (s *eventSubscriber) enqueue(ev Event) {
	s.mu.Lock()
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
				// Queue holds only critical/notice events; skip this redundant snapshot.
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

func (s *eventSubscriber) pump() {
	for {
		s.mu.Lock()
		for len(s.queue) == 0 {
			s.cond.Wait()
		}
		ev := s.queue[0]
		s.queue[0] = Event{}
		s.queue = s.queue[1:]
		s.mu.Unlock()

		s.outCh <- ev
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
	Runner         *shell.Runner
	Reviewer       *reviewer.Reviewer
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

type tlsReply struct {
	Approve    bool
	AllowTLS12 bool
}

type clarifyBookmark struct {
	TurnID       int
	StepID       string
	CardCallID   string
	CardTitle    string
	WatermarkSeq int64
}

// Engine owns the core turn loop, tool execution, reviewer gate, compaction,
// timing accounting, and HITL board state with zero GUI dependencies.
type Engine struct {
	cfg          Config
	systemPrompt string
	tools        []provider.ToolDefinition

	emitMu sync.Mutex // serializes snapshot/telemetry publication order across goroutines

	mu              sync.Mutex
	board           *hitl.Board
	telemetry       Telemetry
	tlsManualSet    bool
	turnCounter     int
	busy            bool
	turnCancel      context.CancelFunc
	idleDone        chan struct{}
	steering        []queuedSteering
	subscribers     []*eventSubscriber
	lastBoardEmit   time.Time
	pendingApproval *ApprovalPrompt
	approvalCh      chan approvalReply
	pendingDecision *hitl.DecisionCard
	decisionCh      chan decisionReply
	pendingTLS      *TLSDowngradePrompt
	tlsCh           chan tlsReply
	tlsPolicy       provider.TLSDowngradePolicy
	lastClarify     *clarifyBookmark

	// Wall-clock accounting excluding human-blocked intervals.
	wallAccum      time.Duration
	wallSegmentOn  bool
	wallSegmentAt  time.Time
	consecutiveRej int

	// Rolling 1,000-token main-model generation throughput (TPS) tracker.
	tpsWindow      []tpsSample
	inFlightActive bool
	inFlightStart  time.Time
	inFlightBytes  int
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
	if cfg.Reviewer == nil {
		cfg.Reviewer = reviewer.New(cfg.Client, cfg.ReviewerModel, cfg.ReviewerEffort, cfg.WorkspaceDir, cfg.HarnessDir, cfg.Runner.Env())
	}

	board := hitl.NewBoard()
	maxTurnID := 0
	viewAttachParts := make(map[string]session.ContentPart)
	for _, rec := range cfg.Store.Records() {
		if rec.TurnID > maxTurnID {
			maxTurnID = rec.TurnID
		}
		if rec.Kind == session.RecordItem && rec.Item != nil &&
			rec.Item.Kind == session.KindToolResult && rec.Item.ToolName == "view_attachment" && rec.Item.CallID != "" {
			for _, att := range rec.Item.Attachments {
				if att.Kind == session.PartImage && att.DataBase64 != "" {
					viewAttachParts[rec.Item.CallID] = att
					break
				}
			}
		}
		if rec.Kind == session.RecordBoardSnapshot && len(rec.BoardSnap) > 0 {
			var restored hitl.Board
			if json.Unmarshal(rec.BoardSnap, &restored) == nil {
				board = restored.Clone()
			}
		}
	}
	if len(viewAttachParts) > 0 {
		for _, tb := range board.Turns {
			if tb == nil {
				continue
			}
			for _, st := range tb.Steps {
				if st == nil {
					continue
				}
				for i := range st.Tools {
					tc := &st.Tools[i]
					if tc.ToolName == "view_attachment" && len(tc.ImageBytes) == 0 {
						if part, ok := viewAttachParts[tc.CallID]; ok {
							if raw, err := base64.StdEncoding.DecodeString(part.DataBase64); err == nil && len(raw) > 0 {
								tc.ImageMIME = part.MIMEType
								tc.ImageBytes = raw
								tc.ImageFilename = part.Filename
							}
						}
					}
				}
			}
		}
	}

	e := &Engine{
		cfg:          cfg,
		systemPrompt: BuildSystemPrompt(cfg.WorkspaceDir, cfg.Runner.Env()),
		tools:        ToolDefinitions(),
		board:        board,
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
			Phase:                "idle",
		},
	}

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

// Subscribe returns a buffered event channel receiving state updates in strict FIFO order.
func (e *Engine) Subscribe() <-chan Event {
	sub := newEventSubscriber()
	e.mu.Lock()
	e.subscribers = append(e.subscribers, sub)
	e.mu.Unlock()
	return sub.outCh
}

// Snapshot returns deep copies of the current board and telemetry.
func (e *Engine) Snapshot() (*hitl.Board, Telemetry, *ApprovalPrompt, *hitl.DecisionCard, *TLSDowngradePrompt) {
	e.mu.Lock()
	defer e.mu.Unlock()

	boardCopy := e.cloneBoardLocked()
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
	var tlsP *TLSDowngradePrompt
	if e.pendingTLS != nil {
		cp := *e.pendingTLS
		tlsP = &cp
	}
	return boardCopy, tel, app, dec, tlsP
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
	e.mu.Unlock()

	return e.launchReservedTurn(nextTurnID, text, attCopy, idleCh)
}

func (e *Engine) launchReservedTurn(turnID int, text string, attachments []session.ContentPart, idleCh chan struct{}) error {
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
		e.mu.Lock()
		e.busy = false
		e.idleDone = nil
		e.telemetry.Busy = false
		e.telemetry.Phase = "idle"
		e.steering = nil
		e.telemetry.SteeringQueued = 0
		e.mu.Unlock()
		close(idleCh)
		e.emitTelemetry()
		return err
	}

	displayReq := text
	if displayReq == "" && len(attachments) > 0 {
		displayReq = fmt.Sprintf("[%d attachment(s)]", len(attachments))
	}

	ctx, cancel := context.WithCancel(context.Background())
	e.mu.Lock()
	e.turnCounter = turnID
	e.consecutiveRej = 0
	e.lastClarify = nil
	e.telemetry.Busy = true
	e.telemetry.Phase = "thinking"
	e.board.StartTurn(turnID, displayReq)
	e.startWallLocked()
	e.turnCancel = cancel
	stepID := e.board.ActiveStepID
	e.mu.Unlock()

	e.emit(Event{Kind: EventTurnStarted, TurnID: turnID, StepID: stepID})
	e.emitBoard(true)
	e.emitTelemetry()

	go e.runTurn(ctx, turnID)
	return nil
}

// ResolveApproval answers a pending reviewer ask_human escalation.
func (e *Engine) ResolveApproval(callID string, allow bool, feedback string) {
	e.mu.Lock()
	ch := e.approvalCh
	if e.pendingApproval == nil || (callID != "" && e.pendingApproval.CallID != callID) || ch == nil {
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()

	select {
	case ch <- approvalReply{Allow: allow, Feedback: strings.TrimSpace(feedback)}:
	default:
	}
}

// SubmitDecision commits the human's decision for a blocking decision_prompt.
func (e *Engine) SubmitDecision(callID string, answers map[string]any, note string) {
	clonedAnswers := hitl.CloneAnyMap(answers)
	e.mu.Lock()
	ch := e.decisionCh
	if e.pendingDecision == nil || (callID != "" && e.pendingDecision.CallID != callID) || ch == nil {
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()

	select {
	case ch <- decisionReply{Clarification: false, Answers: clonedAnswers, Note: strings.TrimSpace(note)}:
	default:
	}
}

// AskDecisionClarification sends a pre-decision clarifying question without
// committing a final decision.
func (e *Engine) AskDecisionClarification(callID string, question string, draftAnswers map[string]any) {
	question = strings.TrimSpace(question)
	if question == "" {
		return
	}
	clonedDraft := hitl.CloneAnyMap(draftAnswers)
	e.mu.Lock()
	ch := e.decisionCh
	if e.pendingDecision == nil || (callID != "" && e.pendingDecision.CallID != callID) || ch == nil {
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()

	select {
	case ch <- decisionReply{Clarification: true, Question: question, Answers: clonedDraft}:
	default:
	}
}

// ResolveTLSDowngrade answers a TLS 1.3 / PQC downgrade confirmation prompt.
func (e *Engine) ResolveTLSDowngrade(approve bool, allowTLS12 bool) {
	e.mu.Lock()
	ch := e.tlsCh
	if e.pendingTLS == nil || ch == nil {
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()

	select {
	case ch <- tlsReply{Approve: approve, AllowTLS12: allowTLS12}:
	default:
	}
}

// RequestManualCompact triggers an immediate compaction checkpoint when idle.
func (e *Engine) RequestManualCompact(focusHint string) error {
	e.mu.Lock()
	if e.busy {
		e.mu.Unlock()
		return errors.New("cannot start manual compaction while a turn is active")
	}
	e.busy = true
	e.idleDone = make(chan struct{})
	e.telemetry.Busy = true
	e.telemetry.Phase = "compacting"
	turnID := e.turnCounter
	stepID := e.board.ActiveStepID
	curTokens := e.telemetry.CurrentInputTokens
	e.startWallLocked()
	ctx, cancel := context.WithCancel(context.Background())
	e.turnCancel = cancel
	e.mu.Unlock()

	e.emitTelemetry()

	go func() {
		canceled := false
		hadErr := false
		defer func() {
			e.finishTurnState(canceled, hadErr)
		}()

		out, err := e.runCompactionWithTLS(ctx, compaction.Options{
			Model:        e.cfg.MainModel,
			Effort:       e.cfg.MainEffort,
			SystemPrompt: e.systemPrompt,
			Tools:        e.tools,
			CurrentInput: curTokens,
			FocusHint:    focusHint,
			TurnID:       turnID,
			StepID:       stepID,
			OnUsage:      e.recordMainUsage,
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
		e.mu.Lock()
		e.telemetry.CurrentInputTokens = out.Checkpoint.AfterTokens
		if st := e.board.ActiveStep(); st != nil {
			st.AppendNarration(hitl.NarrationEntry{
				Kind: "compaction",
				Text: fmt.Sprintf("Compacted context (%s): %d -> %d tokens (up to seq %d).", out.Checkpoint.Tier, out.Checkpoint.BeforeTokens, out.Checkpoint.AfterTokens, out.Checkpoint.UpToSeq),
			})
		}
		e.mu.Unlock()
		e.emitBoard(false)
		e.emitTelemetry()
	}()
	return nil
}

// ReadSpillPage lazily reads a paginated line slice from a permanent spilled
// shell log without exposing ~/.ace_harness filesystem paths directly to UI code.
func (e *Engine) ReadSpillPage(callID string, startLine, maxLines int) (session.HistoryResult, error) {
	return e.cfg.Store.QueryHistory(session.HistoryQuery{
		View:      session.ViewSpill,
		CallID:    callID,
		StartLine: startLine,
		MaxLines:  maxLines,
	})
}

// ValidateAttachmentFile enforces the protected ~/.ace_harness boundary (paths,
// symlinks, junctions, and hardlinks) and regular-file checks for user-picked
// composer attachments in the GUI.
func (e *Engine) ValidateAttachmentFile(rawPath string, info os.FileInfo) error {
	if p := strings.TrimSpace(rawPath); p != "" {
		canonical, realTarget, err := resolveWorkspacePath(e.cfg.WorkspaceDir, p)
		if err != nil {
			return err
		}
		if e.isHarnessProtectedPath(p, canonical, realTarget) {
			return errors.New("access to protected ~/.ace_harness directory is prohibited")
		}
	}
	if info != nil {
		if config.ReferencesHarnessFile(e.cfg.HarnessDir, info) {
			return errors.New("access to protected ~/.ace_harness file is prohibited")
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

// WaitIdle blocks until any active turn or compaction finishes teardown (e.g.,
// process-tree termination and flushing cancel records) or timeout expires.
func (e *Engine) WaitIdle(timeout time.Duration) bool {
	e.mu.Lock()
	if !e.busy || e.idleDone == nil {
		e.mu.Unlock()
		return true
	}
	ch := e.idleDone
	e.mu.Unlock()

	if timeout <= 0 {
		<-ch
		return true
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-ch:
		return true
	case <-t.C:
		return false
	}
}

// runTurn executes the unbounded step loop for one user request until the
// model finishes with no remaining tool calls and no queued steering, or Cancel.
func (e *Engine) runTurn(ctx context.Context, turnID int) {
	canceled := false
	hadErr := false
	defer func() {
		e.finishTurnState(canceled, hadErr)
	}()

	var lastFinalAssistantText string

	for {
		if ctx.Err() != nil {
			canceled = true
			return
		}

		// Automatic 400k compaction check at clean step boundary.
		e.mu.Lock()
		curIn := e.telemetry.CurrentInputTokens
		e.mu.Unlock()
		if curIn >= compaction.AutoCompactThreshold {
			e.setPhase("compacting")
			out, err := e.runCompactionWithTLS(ctx, compaction.Options{
				Model:        e.cfg.MainModel,
				Effort:       e.cfg.MainEffort,
				SystemPrompt: e.systemPrompt,
				Tools:        e.tools,
				CurrentInput: curIn,
				TurnID:       turnID,
				StepID:       e.activeStepID(),
				OnUsage:      e.recordMainUsage,
			})
			if err != nil {
				if ctx.Err() != nil {
					canceled = true
					return
				}
				hadErr = true
				e.recordError(turnID, e.activeStepID(), fmt.Errorf("autocompact failed: %w", err))
				return
			}
			e.mu.Lock()
			e.telemetry.CurrentInputTokens = out.Checkpoint.AfterTokens
			if st := e.board.ActiveStep(); st != nil {
				st.AppendNarration(hitl.NarrationEntry{
					Kind: "compaction",
					Text: fmt.Sprintf("Auto-compacted (%s): %d -> %d tokens (up to seq %d).", out.Checkpoint.Tier, out.Checkpoint.BeforeTokens, out.Checkpoint.AfterTokens, out.Checkpoint.UpToSeq),
				})
			}
			e.mu.Unlock()
			e.emitBoard(false)
			e.emitTelemetry()
		}

		// Stream one model step (with TLS downgrade confirmation handling).
		e.setPhase("thinking")
		items, stepErr := e.streamModelStepWithTLS(ctx, turnID)
		if stepErr != nil {
			if ctx.Err() != nil {
				canceled = true
				return
			}
			hadErr = true
			e.recordError(turnID, e.activeStepID(), stepErr)
			return
		}

		// Commit finalized items from this model response cleanly. If a mid-batch
		// disk write fails after persisting any KindToolCall, immediately write
		// paired synthetic error results so Store never retains an unpaired call.
		var toolCalls []session.Item
		for _, it := range items {
			if _, err := e.cfg.Store.AppendItem(turnID, e.activeStepID(), it); err != nil {
				if len(toolCalls) > 0 {
					e.appendSyntheticToolErrors(turnID, toolCalls, "Aborted: session log write failure.")
				}
				hadErr = true
				e.recordError(turnID, e.activeStepID(), fmt.Errorf("persist item: %w", err))
				return
			}
			switch it.Kind {
			case session.KindMessage:
				if it.Role == session.RoleAssistant {
					if t := strings.TrimSpace(it.TextContent()); t != "" {
						lastFinalAssistantText = t
					}
				}
			case session.KindToolCall:
				toolCalls = append(toolCalls, it)
			}
		}

		if len(toolCalls) == 0 {
			// Check mid-turn steering queue before finishing the turn.
			if e.drainSteering(turnID) {
				continue
			}
			// Always finalize the Left-pane Finished step as TaskDone (including when
			// the model already transitioned active_step_id="finished" via update_board).
			e.mu.Lock()
			// Re-check steering atomically under e.mu before marking the turn finished.
			if len(e.steering) > 0 {
				e.mu.Unlock()
				if e.drainSteering(turnID) {
					continue
				}
				e.mu.Lock()
			}
			summary := lastFinalAssistantText
			if fin := e.board.Step(turnID, hitl.FinishedStepID); fin != nil && fin.FinishedSummary != "" {
				summary = ""
			}
			e.board.MarkTurnFinished(summary, nil)
			snapRaw, snapErr := e.board.CloneJSON()
			activeID := e.board.ActiveStepID
			e.mu.Unlock()

			if snapErr == nil {
				_, _ = e.cfg.Store.AppendBoardSnapshot(turnID, activeID, snapRaw)
			}
			e.emitBoard(true)
			e.emit(Event{Kind: EventTurnFinished, TurnID: turnID, StepID: hitl.FinishedStepID})
			return
		}

		// Execute all emitted tool calls strictly SEQUENTIALLY, preserving the
		// hard invariant that EVERY finalized ToolCallItem receives a paired
		// ToolResultItem even on cancel, rejection, or write failure.
		for i, tc := range toolCalls {
			if ctx.Err() != nil {
				e.appendCanceledRemaining(turnID, toolCalls[i:])
				canceled = true
				return
			}
			resItem, toolCanceled := e.executeToolCall(ctx, turnID, tc)
			if _, err := e.cfg.Store.AppendItem(turnID, e.activeStepID(), resItem); err != nil {
				// Retry with a compact attachment-free error result so tc stays paired.
				_, _ = e.cfg.Store.AppendItem(turnID, e.activeStepID(), session.Item{
					Kind:       session.KindToolResult,
					CallID:     tc.CallID,
					ToolName:   tc.ToolName,
					OutputText: fmt.Sprintf("error persisting tool result: %v", err),
					IsError:    true,
				})
				if i+1 < len(toolCalls) {
					e.appendSyntheticToolErrors(turnID, toolCalls[i+1:], "Skipped due to earlier session log write failure.")
				}
				hadErr = true
				e.recordError(turnID, e.activeStepID(), fmt.Errorf("persist tool result: %w", err))
				return
			}
			if toolCanceled || ctx.Err() != nil {
				if i+1 < len(toolCalls) {
					e.appendCanceledRemaining(turnID, toolCalls[i+1:])
				}
				canceled = true
				return
			}
		}

		// Inject any user steering queued while tools ran, safely after all tool results.
		e.drainSteering(turnID)
	}
}

func (e *Engine) streamModelStepWithTLS(ctx context.Context, turnID int) ([]session.Item, error) {
	for {
		req := provider.Request{
			Model:                     e.cfg.MainModel,
			Effort:                    e.cfg.MainEffort,
			Input:                     e.cfg.Store.ActiveContext(e.systemPrompt),
			Tools:                     e.tools,
			IncludeEncryptedReasoning: true,
		}
		t0 := time.Now()
		ch, err := e.cfg.Client.StreamResponse(ctx, req)
		if err != nil {
			var tlsErr *provider.TLSDowngradeError
			if errors.As(err, &tlsErr) {
				if e.awaitTLSApproval(ctx, tlsErr) {
					continue
				}
				return nil, tlsErr
			}
			return nil, err
		}

		genStart := t0
		e.mu.Lock()
		e.inFlightActive = true
		e.inFlightStart = genStart
		e.inFlightBytes = 0
		e.mu.Unlock()

		var (
			items       []session.Item
			streamErr   error
			stepUsage   *provider.Usage
			textIndex   = -1
			reasonIndex = -1
		)
		for ev := range ch {
			switch ev.Type {
			case provider.EventReasoningDelta:
				e.mu.Lock()
				e.inFlightBytes += len(ev.Delta)
				if st := e.board.ActiveStep(); st != nil {
					if reasonIndex < 0 || reasonIndex >= len(st.Narrations) {
						reasonIndex = st.AppendNarration(hitl.NarrationEntry{Kind: "reasoning", Text: ev.Delta})
					} else {
						st.Narrations[reasonIndex].Text += ev.Delta
					}
				}
				e.mu.Unlock()
				e.emitBoardThrottled()

			case provider.EventTextDelta:
				e.mu.Lock()
				e.inFlightBytes += len(ev.Delta)
				if st := e.board.ActiveStep(); st != nil {
					if textIndex < 0 || textIndex >= len(st.Narrations) {
						textIndex = st.AppendNarration(hitl.NarrationEntry{Kind: "narration", Text: ev.Delta})
					} else {
						st.Narrations[textIndex].Text += ev.Delta
					}
				}
				e.mu.Unlock()
				e.emitBoardThrottled()

			case provider.EventToolCallDelta:
				if ev.Delta != "" {
					e.mu.Lock()
					e.inFlightBytes += len(ev.Delta)
					e.mu.Unlock()
				}

			case provider.EventItemDone:
				if ev.Item != nil {
					items = append(items, *ev.Item)
					switch ev.Item.Kind {
					case session.KindMessage:
						if textIndex < 0 {
							if txt := strings.TrimSpace(ev.Item.TextContent()); txt != "" {
								e.mu.Lock()
								if st := e.board.ActiveStep(); st != nil {
									st.AppendNarration(hitl.NarrationEntry{Kind: "narration", Text: txt})
								}
								e.mu.Unlock()
							}
						}
						textIndex = -1
						e.emitBoard(false)
					case session.KindReasoning:
						if reasonIndex < 0 {
							summary := strings.TrimSpace(ev.Item.ReasoningText)
							if summary == "" && len(ev.Item.Summary) > 0 {
								summary = strings.TrimSpace(strings.Join(ev.Item.Summary, "\n\n"))
							}
							if summary != "" {
								e.mu.Lock()
								if st := e.board.ActiveStep(); st != nil {
									st.AppendNarration(hitl.NarrationEntry{Kind: "reasoning", Text: summary})
								}
								e.mu.Unlock()
							}
						}
						reasonIndex = -1
						e.emitBoard(false)
					}
				}

			case provider.EventRetrying:
				// Exclude transient retry backoff waits from generation TPS accounting.
				nextStart := time.Now().Add(ev.RetryAfter)
				genStart = nextStart
				e.mu.Lock()
				e.inFlightStart = nextStart
				e.inFlightBytes = 0
				e.mu.Unlock()
				msg := fmt.Sprintf("Transient provider error (%v); retrying attempt %d in %s...", ev.Err, ev.Attempt, ev.RetryAfter.Round(time.Millisecond))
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
					e.mu.Lock()
					e.telemetry.CurrentInputTokens = ev.Usage.InputTokens
					e.mu.Unlock()
					e.emitTelemetry()
				}
				if ev.Type == provider.EventIncomplete {
					e.appendNotice(turnID, fmt.Sprintf("Model response ended incomplete (%s).", ev.IncompleteReason))
				}

			case provider.EventFailed:
				streamErr = ev.Err
			}
		}
		elapsed := time.Since(t0)
		genElapsed := time.Since(genStart)
		if genElapsed <= 0 {
			genElapsed = elapsed
		}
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

		if streamErr != nil {
			var tlsErr *provider.TLSDowngradeError
			if errors.As(streamErr, &tlsErr) {
				if e.awaitTLSApproval(ctx, tlsErr) {
					continue
				}
				return nil, tlsErr
			}
			return nil, streamErr
		}
		return items, nil
	}
}

func (e *Engine) executeToolCall(ctx context.Context, turnID int, tc session.Item) (session.Item, bool) {
	switch tc.ToolName {
	case "shell":
		return e.runReviewedShell(ctx, turnID, tc)
	case "view_attachment":
		return e.runReviewedViewAttachment(ctx, turnID, tc)
	case "session_history":
		return e.runSessionHistory(turnID, tc), false
	case "compact_context":
		return e.runAgentCompact(ctx, turnID, tc)
	case "update_board":
		return e.runUpdateBoard(turnID, tc), false
	case "present_visual":
		return e.runPresentVisual(turnID, tc), false
	case "decision_prompt":
		return e.runDecisionPrompt(ctx, turnID, tc)
	default:
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   tc.ToolName,
			OutputText: fmt.Sprintf("error: unknown tool %q", tc.ToolName),
			IsError:    true,
		}, false
	}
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
	realPath = resolveSymlinksBestEffort(canonical)
	return canonical, realPath, nil
}

func resolveSymlinksBestEffort(cleanPath string) string {
	if resolved, err := filepath.EvalSymlinks(cleanPath); err == nil {
		return filepath.Clean(resolved)
	}
	// Walk up existing ancestor components so a symlinked parent directory is
	// still resolved even if the leaf does not exist yet.
	cur := cleanPath
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleanPath
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			out := resolved
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return filepath.Clean(out)
		}
	}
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

func (e *Engine) runReviewedShell(ctx context.Context, turnID int, tc session.Item) (session.Item, bool) {
	var args struct {
		Command        string `json:"command"`
		CWD            string `json:"cwd"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "shell",
			OutputText: fmt.Sprintf("invalid shell arguments: %v", err),
			IsError:    true,
		}, false
	}
	if strings.TrimSpace(args.Command) == "" {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "shell",
			OutputText: "invalid shell arguments: command must not be empty",
			IsError:    true,
		}, false
	}
	if args.TimeoutSeconds < 0 || args.TimeoutSeconds > maxShellTimeoutSeconds {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "shell",
			OutputText: fmt.Sprintf("invalid shell arguments: timeout_seconds must be between 1 and %d", maxShellTimeoutSeconds),
			IsError:    true,
		}, false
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
			return session.Item{
				Kind:       session.KindToolResult,
				CallID:     tc.CallID,
				ToolName:   "shell",
				OutputText: fmt.Sprintf("invalid shell cwd: %v", pathErr),
				IsError:    true,
			}, false
		}
	}

	e.upsertToolCard(hitl.ToolCard{
		CallID:    tc.CallID,
		ToolName:  "shell",
		Arguments: tc.Arguments,
		Summary:   oneLine(args.Command, 96),
		Status:    "reviewing",
	})

	if e.isHarnessProtectedPath(cwd, realCWD) {
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) {
			c.Status = "rejected"
			c.ReviewerVerdict = "reject"
			c.ReviewerReason = "Protected ~/.ace_harness directory cannot be used as shell cwd."
		})
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "shell",
			OutputText: "Blocked: shell cwd inside ~/.ace_harness is strictly prohibited.",
			IsError:    true,
		}, false
	}

	prop := reviewer.Proposal{
		ToolName:    "shell",
		CallID:      tc.CallID,
		Command:     args.Command,
		CWD:         cwd,
		ResolvedCWD: realCWD,
		TimeoutSec:  args.TimeoutSeconds,
	}
	allowed, denyText, canceled := e.gateWithReviewer(ctx, turnID, prop)
	if canceled {
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "canceled" })
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "shell",
			OutputText: "Canceled by user before execution.",
			IsError:    true,
		}, true
	}
	if !allowed {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "shell",
			OutputText: denyText,
			IsError:    true,
		}, false
	}

	// Re-resolve symlinks right before execution to defeat post-approval TOCTOU swaps.
	latestRealCWD := resolveSymlinksBestEffort(cwd)
	if e.isHarnessProtectedPath(cwd, latestRealCWD) {
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) {
			c.Status = "rejected"
			c.ReviewerVerdict = "reject"
			c.ReviewerReason = "Protected ~/.ace_harness directory cannot be used as shell cwd."
		})
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "shell",
			OutputText: "Blocked: shell cwd inside ~/.ace_harness is strictly prohibited.",
			IsError:    true,
		}, false
	}

	e.setPhase("running shell")
	e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "running" })

	res := e.cfg.Runner.Run(ctx, shell.Request{
		CallID:  tc.CallID,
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
		c.Truncated = res.Truncated
		c.HasSpill = res.SpillPath != ""
		c.Output = res.FormattedText
	})

	return session.Item{
		Kind:       session.KindToolResult,
		CallID:     tc.CallID,
		ToolName:   "shell",
		OutputText: res.FormattedText,
		IsError:    res.ExitCode != 0 || res.TimedOut || res.Canceled,
		Truncated:  res.Truncated,
		SpillPath:  res.SpillPath,
		TotalBytes: res.TotalBytes,
		TotalLines: res.TotalLines,
	}, res.Canceled
}

func (e *Engine) isHarnessProtectedPath(paths ...string) bool {
	if strings.TrimSpace(e.cfg.HarnessDir) == "" {
		return false
	}
	for _, p := range paths {
		if p != "" && config.IsInsideHarnessDir(e.cfg.HarnessDir, p) {
			return true
		}
	}
	return false
}

func (e *Engine) runReviewedViewAttachment(ctx context.Context, turnID int, tc session.Item) (session.Item, bool) {
	var args struct {
		Path   string `json:"path"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: fmt.Sprintf("invalid view_attachment arguments: %v", err),
			IsError:    true,
		}, false
	}
	if strings.TrimSpace(args.Path) == "" {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: "invalid view_attachment arguments: path must not be empty",
			IsError:    true,
		}, false
	}
	detail := strings.TrimSpace(args.Detail)
	switch detail {
	case "", "auto", "low", "high":
	default:
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: fmt.Sprintf("invalid view_attachment detail %q (expected auto, low, or high)", args.Detail),
			IsError:    true,
		}, false
	}

	target, realTarget, pathErr := resolveWorkspacePath(e.cfg.WorkspaceDir, args.Path)
	if pathErr != nil {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: fmt.Sprintf("invalid view_attachment path: %v", pathErr),
			IsError:    true,
		}, false
	}

	e.upsertToolCard(hitl.ToolCard{
		CallID:    tc.CallID,
		ToolName:  "view_attachment",
		Arguments: tc.Arguments,
		Summary:   "view " + args.Path,
		Status:    "reviewing",
	})

	// Absolute hard guard: never allow view_attachment to read ~/.ace_harness
	// (whether by path, symlink, or hardlink to any file inside ~/.ace_harness).
	if e.isHarnessProtectedPath(target, realTarget) {
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) {
			c.Status = "rejected"
			c.ReviewerVerdict = "reject"
			c.ReviewerReason = "Protected ~/.ace_harness directory cannot be accessed by view_attachment."
		})
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: "Blocked: access to ~/.ace_harness is strictly prohibited. Use session_history for session records.",
			IsError:    true,
		}, false
	}

	// Pre-stat before review to reject directories, FIFOs/pipes/devices (which
	// could block os.Open indefinitely), and hardlinks into ~/.ace_harness, and to
	// pin file identity against post-approval TOCTOU swaps.
	preInfo, preErr := os.Stat(realTarget)
	if preErr != nil {
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "error"; c.Output = preErr.Error() })
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: fmt.Sprintf("error inspecting attachment %q: %v", target, preErr),
			IsError:    true,
		}, false
	}
	if config.ReferencesHarnessFile(e.cfg.HarnessDir, preInfo) {
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) {
			c.Status = "rejected"
			c.ReviewerVerdict = "reject"
			c.ReviewerReason = "Protected ~/.ace_harness file cannot be accessed via hardlink."
		})
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: "Blocked: access to ~/.ace_harness is strictly prohibited.",
			IsError:    true,
		}, false
	}
	if preInfo.IsDir() || !preInfo.Mode().IsRegular() {
		msg := fmt.Sprintf("attachment path %q must be a regular file", target)
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "error"; c.Output = msg })
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: msg,
			IsError:    true,
		}, false
	}
	if preInfo.Size() > maxAttachmentBytes {
		msg := fmt.Sprintf("attachment %q is %d bytes, exceeding %d byte limit", target, preInfo.Size(), maxAttachmentBytes)
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "error"; c.Output = msg })
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: msg,
			IsError:    true,
		}, false
	}

	allowed, denyText, canceled := e.gateWithReviewer(ctx, turnID, reviewer.Proposal{
		ToolName:         "view_attachment",
		CallID:           tc.CallID,
		FilePath:         target,
		ResolvedFilePath: realTarget,
		Detail:           detail,
	})
	if canceled || ctx.Err() != nil {
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "canceled" })
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: "Canceled by user.",
			IsError:    true,
		}, true
	}
	if !allowed {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: denyText,
			IsError:    true,
		}, false
	}

	// Re-verify protected harness boundary and file identity on the opened file
	// descriptor itself to defeat post-approval TOCTOU symlink/file swaps.
	postRealTarget := resolveSymlinksBestEffort(target)
	if e.isHarnessProtectedPath(target, postRealTarget) {
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) {
			c.Status = "rejected"
			c.ReviewerVerdict = "reject"
			c.ReviewerReason = "Protected ~/.ace_harness directory cannot be accessed by view_attachment."
		})
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: "Blocked: access to ~/.ace_harness is strictly prohibited. Use session_history for session records.",
			IsError:    true,
		}, false
	}

	f, err := os.Open(postRealTarget)
	if err != nil {
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "error"; c.Output = err.Error() })
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: fmt.Sprintf("error opening attachment %q: %v", target, err),
			IsError:    true,
		}, false
	}
	var closeOnce sync.Once
	closeFile := func() {
		closeOnce.Do(func() { _ = f.Close() })
	}
	defer closeFile()
	stopCancel := context.AfterFunc(ctx, closeFile)
	defer stopCancel()

	info, err := f.Stat()
	if err != nil {
		if ctx.Err() != nil {
			e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "canceled" })
			return session.Item{
				Kind:       session.KindToolResult,
				CallID:     tc.CallID,
				ToolName:   "view_attachment",
				OutputText: "Canceled by user.",
				IsError:    true,
			}, true
		}
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "error"; c.Output = err.Error() })
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: fmt.Sprintf("error inspecting attachment %q: %v", target, err),
			IsError:    true,
		}, false
	}
	if config.ReferencesHarnessFile(e.cfg.HarnessDir, info) {
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) {
			c.Status = "rejected"
			c.ReviewerVerdict = "reject"
			c.ReviewerReason = "Protected ~/.ace_harness file cannot be accessed by view_attachment."
		})
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: "Blocked: access to ~/.ace_harness is strictly prohibited.",
			IsError:    true,
		}, false
	}
	if !info.Mode().IsRegular() {
		msg := fmt.Sprintf("attachment path %q must be a regular file", target)
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "error"; c.Output = msg })
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: msg,
			IsError:    true,
		}, false
	}
	if !os.SameFile(preInfo, info) {
		msg := fmt.Sprintf("Blocked: attachment %q changed on disk after review approval (TOCTOU mismatch).", target)
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) {
			c.Status = "rejected"
			c.ReviewerVerdict = "reject"
			c.ReviewerReason = msg
		})
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: msg,
			IsError:    true,
		}, false
	}
	if info.Size() > maxAttachmentBytes {
		msg := fmt.Sprintf("attachment %q is %d bytes, exceeding %d byte limit", target, info.Size(), maxAttachmentBytes)
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "error"; c.Output = msg })
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: msg,
			IsError:    true,
		}, false
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxAttachmentBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "canceled" })
			return session.Item{
				Kind:       session.KindToolResult,
				CallID:     tc.CallID,
				ToolName:   "view_attachment",
				OutputText: "Canceled by user.",
				IsError:    true,
			}, true
		}
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "error"; c.Output = err.Error() })
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: fmt.Sprintf("error reading attachment %q: %v", target, err),
			IsError:    true,
		}, false
	}
	if len(raw) > maxAttachmentBytes {
		msg := fmt.Sprintf("attachment %q exceeds %d byte limit", target, maxAttachmentBytes)
		e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) { c.Status = "error"; c.Output = msg })
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "view_attachment",
			OutputText: msg,
			IsError:    true,
		}, false
	}

	mime := sniffMIME(target, raw)
	partKind := session.PartFile
	if strings.HasPrefix(mime, "image/") && !strings.EqualFold(mime, "image/svg+xml") {
		partKind = session.PartImage
	}
	part := session.ContentPart{
		Kind:       partKind,
		MIMEType:   mime,
		DataBase64: base64.StdEncoding.EncodeToString(raw),
		Filename:   filepath.Base(target),
		Detail:     detail,
	}
	outText := fmt.Sprintf("Loaded attachment %s (%s, %d bytes).", filepath.Base(target), mime, len(raw))
	e.updateToolCard(tc.CallID, func(c *hitl.ToolCard) {
		c.Status = "done"
		c.Output = outText
		if partKind == session.PartImage {
			c.ImageMIME = mime
			c.ImageBytes = raw
			c.ImageFilename = filepath.Base(target)
		}
	})
	return session.Item{
		Kind:        session.KindToolResult,
		CallID:      tc.CallID,
		ToolName:    "view_attachment",
		OutputText:  outText,
		Attachments: []session.ContentPart{part},
		TotalBytes:  len(raw),
	}, false
}

func boundReviewerTranscript(top []session.TopLevelEntry) []session.TopLevelEntry {
	totalBytes := 0
	for _, entry := range top {
		totalBytes += len(entry.Text)
	}
	if totalBytes <= maxReviewerTranscriptBytes || len(top) <= 2 {
		return top
	}
	// Quantize prefix trimming in blocks of reviewerTrimBlockSize while keeping
	// top[0] (the initial user goal) so reviewer prompt cache stays stable across
	// dozens of calls even in marathon sessions.
	startIdx := 1
	curBytes := len(top[0].Text)
	for i := len(top) - 1; i >= 1; i-- {
		if curBytes+len(top[i].Text) > maxReviewerTranscriptBytes {
			startIdx = i + 1
			break
		}
		curBytes += len(top[i].Text)
	}
	if startIdx > 1 {
		quantized := ((startIdx - 1 + reviewerTrimBlockSize - 1) / reviewerTrimBlockSize) * reviewerTrimBlockSize
		if 1+quantized < len(top) {
			startIdx = 1 + quantized
		}
	}
	out := make([]session.TopLevelEntry, 0, 1+(len(top)-startIdx))
	out = append(out, top[0])
	out = append(out, top[startIdx:]...)
	return out
}

func (e *Engine) gateWithReviewer(ctx context.Context, turnID int, prop reviewer.Proposal) (allowed bool, denyText string, canceled bool) {
	e.setPhase("reviewing " + prop.ToolName)
	top := boundReviewerTranscript(e.cfg.Store.TopLevelTranscript())

	var dec reviewer.Decision
	for {
		revStart := time.Now()
		var err error
		dec, err = e.cfg.Reviewer.Review(ctx, top, prop)
		elapsed := time.Since(revStart)
		if err != nil {
			e.recordReviewerUsage(dec.Usage, elapsed)
			var tlsErr *provider.TLSDowngradeError
			if errors.As(err, &tlsErr) {
				if e.awaitTLSApproval(ctx, tlsErr) {
					continue
				}
				if ctx.Err() != nil {
					return false, "", true
				}
				e.updateToolCard(prop.CallID, func(c *hitl.ToolCard) {
					c.Status = "denied"
					c.ReviewerVerdict = "denied"
					c.ReviewerReason = "TLS downgrade not approved."
				})
				return false, "Blocked: TLS downgrade not approved.", false
			}
			if ctx.Err() != nil {
				return false, "", true
			}
			dec = reviewer.Decision{
				Verdict:    reviewer.VerdictAskHuman,
				Reason:     fmt.Sprintf("Fail-closed escalation: %v", err),
				FailClosed: true,
			}
		} else {
			e.recordReviewerUsage(dec.Usage, dec.Duration)
		}
		break
	}

	// Escalate to ask_human if consecutive auto-rejects hit cap (3).
	effectiveVerdict := dec.Verdict
	if dec.Verdict == reviewer.VerdictAllow {
		e.mu.Lock()
		e.consecutiveRej = 0
		e.mu.Unlock()
	} else if dec.Verdict == reviewer.VerdictReject {
		e.mu.Lock()
		e.consecutiveRej++
		hitCap := e.consecutiveRej >= reviewer.MaxConsecutiveAutoRejects
		e.mu.Unlock()
		if hitCap {
			effectiveVerdict = reviewer.VerdictAskHuman
			dec.Reason = fmt.Sprintf("Escalated after %d consecutive auto-rejects: %s", reviewer.MaxConsecutiveAutoRejects, dec.Reason)
		}
	}

	// Record AuditReviewer after computing effectiveVerdict so escalated verdicts
	// match what was enforced and presented to the human.
	loggedDec := dec
	loggedDec.Verdict = effectiveVerdict
	detailRaw, _ := json.Marshal(loggedDec)
	_, _ = e.cfg.Store.AppendAudit(turnID, e.activeStepID(), session.AuditRecord{
		Kind:    session.AuditReviewer,
		CallID:  prop.CallID,
		Summary: fmt.Sprintf("%s: %s", effectiveVerdict, dec.Reason),
		Detail:  detailRaw,
	})

	e.updateToolCard(prop.CallID, func(c *hitl.ToolCard) {
		c.ReviewerVerdict = string(effectiveVerdict)
		c.ReviewerReason = dec.Reason
		c.ReviewerSuggestedFix = dec.SuggestedFix
		c.FailClosed = dec.FailClosed
	})

	switch effectiveVerdict {
	case reviewer.VerdictAllow:
		return true, "", false

	case reviewer.VerdictReject:
		e.updateToolCard(prop.CallID, func(c *hitl.ToolCard) { c.Status = "rejected" })
		msg := fmt.Sprintf("Reviewer rejected %s call: %s", prop.ToolName, dec.Reason)
		if dec.SuggestedFix != "" {
			msg += "\nSuggested fix: " + dec.SuggestedFix
		}
		return false, msg, false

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
			CallID:           prop.CallID,
			ToolName:         prop.ToolName,
			Command:          prop.Command,
			CWD:              displayCWD,
			ResolvedCWD:      prop.ResolvedCWD,
			FilePath:         displayPath,
			ResolvedFilePath: prop.ResolvedFilePath,
			Reason:           dec.Reason,
			SuggestedFix:     dec.SuggestedFix,
			FailClosed:       dec.FailClosed,
		}
		reply, ok := e.awaitHumanApproval(ctx, prompt)
		if !ok {
			return false, "", true
		}
		// Reset consecutive auto-reject counter after any human judgment (allow or deny).
		e.mu.Lock()
		e.consecutiveRej = 0
		e.mu.Unlock()

		auditDetail, _ := json.Marshal(reply)
		_, _ = e.cfg.Store.AppendAudit(turnID, e.activeStepID(), session.AuditRecord{
			Kind:    session.AuditHumanApproval,
			CallID:  prop.CallID,
			Summary: fmt.Sprintf("allow=%v", reply.Allow),
			Detail:  auditDetail,
		})
		if reply.Allow {
			return true, "", false
		}
		e.updateToolCard(prop.CallID, func(c *hitl.ToolCard) { c.Status = "denied" })
		msg := "Denied by user."
		if reply.Feedback != "" {
			msg += " User feedback: " + reply.Feedback
		}
		return false, msg, false
	}
}

func (e *Engine) runSessionHistory(turnID int, tc session.Item) session.Item {
	var q session.HistoryQuery
	if err := json.Unmarshal([]byte(tc.Arguments), &q); err != nil {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "session_history",
			OutputText: fmt.Sprintf("invalid session_history arguments: %v", err),
			IsError:    true,
		}
	}
	if q.Limit > 200 {
		q.Limit = 200
	}
	if q.MaxLines > 500 {
		q.MaxLines = 500
	}
	if q.MaxBytes > 0 && q.MaxBytes < 1000 {
		q.MaxBytes = 1000
	}
	res, err := e.cfg.Store.QueryHistory(q)
	if err != nil {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "session_history",
			OutputText: fmt.Sprintf("session_history error: %v", err),
			IsError:    true,
		}
	}
	raw, _ := json.MarshalIndent(res, "", "  ")
	return session.Item{
		Kind:       session.KindToolResult,
		CallID:     tc.CallID,
		ToolName:   "session_history",
		OutputText: string(raw),
	}
}

func (e *Engine) runAgentCompact(ctx context.Context, turnID int, tc session.Item) (session.Item, bool) {
	var plan compaction.Plan
	if err := json.Unmarshal([]byte(tc.Arguments), &plan); err != nil {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "compact_context",
			OutputText: fmt.Sprintf("invalid compact_context plan: %v", err),
			IsError:    true,
		}, false
	}

	e.mu.Lock()
	curIn := e.telemetry.CurrentInputTokens
	e.mu.Unlock()

	var (
		committed   bool
		afterTokens int
		cp          session.CompactionCheckpoint
		err         error
	)
	for {
		t0 := time.Now()
		committed, afterTokens, _, cp, err = compaction.VerifyAndCommitAgentPlan(ctx, e.cfg.Client, e.cfg.Store, compaction.Options{
			Model:        e.cfg.MainModel,
			Effort:       e.cfg.MainEffort,
			SystemPrompt: e.systemPrompt,
			Tools:        e.tools,
			CurrentInput: curIn,
			TurnID:       turnID,
			StepID:       e.activeStepID(),
			OnUsage:      e.recordMainUsage,
		}, plan)
		e.addMainTime(time.Since(t0))

		if err != nil {
			var tlsErr *provider.TLSDowngradeError
			if errors.As(err, &tlsErr) {
				if e.awaitTLSApproval(ctx, tlsErr) {
					continue
				}
			}
		}
		break
	}

	if err != nil {
		if ctx.Err() != nil {
			return session.Item{
				Kind:       session.KindToolResult,
				CallID:     tc.CallID,
				ToolName:   "compact_context",
				OutputText: "Canceled during compaction.",
				IsError:    true,
			}, true
		}
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "compact_context",
			OutputText: fmt.Sprintf("compaction failed: %v", err),
			IsError:    true,
		}, false
	}

	if !committed {
		return session.Item{
			Kind:     session.KindToolResult,
			CallID:   tc.CallID,
			ToolName: "compact_context",
			OutputText: fmt.Sprintf(
				"Compaction rejected: compacted context measured %d tokens, exceeding target maximum of %d tokens. Trim further and call compact_context again.",
				afterTokens, compaction.TargetMaxTokens,
			),
			IsError: true,
		}, false
	}

	e.mu.Lock()
	e.telemetry.CurrentInputTokens = afterTokens
	if st := e.board.ActiveStep(); st != nil {
		st.AppendNarration(hitl.NarrationEntry{
			Kind: "compaction",
			Text: fmt.Sprintf("Agent compacted context (%s): %d -> %d tokens (up to seq %d).", cp.Tier, cp.BeforeTokens, cp.AfterTokens, cp.UpToSeq),
		})
	}
	e.mu.Unlock()
	e.emitBoard(false)
	e.emitTelemetry()

	return session.Item{
		Kind:       session.KindToolResult,
		CallID:     tc.CallID,
		ToolName:   "compact_context",
		OutputText: fmt.Sprintf("Compacted successfully up to seq %d. New exact input token count: %d (target <= %d).", cp.UpToSeq, afterTokens, compaction.TargetMaxTokens),
	}, false
}

func (e *Engine) runUpdateBoard(turnID int, tc session.Item) session.Item {
	var upd hitl.BoardUpdate
	if err := json.Unmarshal([]byte(tc.Arguments), &upd); err != nil {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "update_board",
			OutputText: fmt.Sprintf("invalid update_board arguments: %v", err),
			IsError:    true,
		}
	}

	e.mu.Lock()
	flipped, err := e.board.ApplyUpdate(upd)
	var snapRaw json.RawMessage
	var snapErr error
	if err == nil {
		snapRaw, snapErr = e.board.CloneJSON()
	}
	activeID := e.board.ActiveStepID
	e.mu.Unlock()

	if err != nil {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "update_board",
			OutputText: fmt.Sprintf("update_board error: %v", err),
			IsError:    true,
		}
	}
	if snapErr == nil {
		_, _ = e.cfg.Store.AppendBoardSnapshot(turnID, activeID, snapRaw)
	}

	e.emitBoard(flipped)
	return session.Item{
		Kind:       session.KindToolResult,
		CallID:     tc.CallID,
		ToolName:   "update_board",
		OutputText: fmt.Sprintf("Board updated. Active step: %s.", activeID),
	}
}

func (e *Engine) runPresentVisual(turnID int, tc session.Item) session.Item {
	var panel hitl.VisualPanel
	if err := json.Unmarshal([]byte(tc.Arguments), &panel); err != nil {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "present_visual",
			OutputText: fmt.Sprintf("invalid present_visual JSON: %v", err),
			IsError:    true,
		}
	}
	if err := hitl.ValidateVisualPanel(&panel); err != nil {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "present_visual",
			OutputText: fmt.Sprintf("visual validation error: %v", err),
			IsError:    true,
		}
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
		OutputText: fmt.Sprintf("Rendered visual panel %q (%s) in the active Middle pane.", panel.Title, panel.ID),
	}
}

func (e *Engine) maxStoreSeq() int64 {
	recs := e.cfg.Store.Records()
	if len(recs) == 0 {
		return 0
	}
	return recs[len(recs)-1].Seq
}

func (e *Engine) assistantReplyAfterSeq(turnID int, watermarkSeq int64) string {
	var parts []string
	for _, rec := range e.cfg.Store.Records() {
		if rec.Seq <= watermarkSeq || rec.TurnID != turnID || rec.Kind != session.RecordItem || rec.Item == nil {
			continue
		}
		if rec.Item.Kind == session.KindMessage && rec.Item.Role == session.RoleAssistant {
			if txt := strings.TrimSpace(rec.Item.TextContent()); txt != "" {
				parts = append(parts, txt)
			}
		}
	}
	return strings.Join(parts, "\n\n")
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

func (e *Engine) runDecisionPrompt(ctx context.Context, turnID int, tc session.Item) (session.Item, bool) {
	var spec hitl.DecisionSpec
	if err := json.Unmarshal([]byte(tc.Arguments), &spec); err != nil {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "decision_prompt",
			OutputText: fmt.Sprintf("invalid decision_prompt JSON: %v", err),
			IsError:    true,
		}, false
	}
	if err := hitl.ValidateDecisionSpec(&spec); err != nil {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "decision_prompt",
			OutputText: fmt.Sprintf("decision_prompt validation error: %v", err),
			IsError:    true,
		}, false
	}

	card := &hitl.DecisionCard{
		CallID:  tc.CallID,
		Spec:    spec,
		Pending: true,
	}

	// Reconcile pre-decision Q&A history strictly using the clarification sequence
	// watermark (so earlier unrelated narrations are never hijacked and Q&A
	// survives step transitions via update_board).
	e.mu.Lock()
	bm := e.lastClarify
	e.mu.Unlock()

	var latestAnswer string
	if bm != nil && bm.TurnID == turnID {
		latestAnswer = e.assistantReplyAfterSeq(turnID, bm.WatermarkSeq)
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
				if !d.Submitted && (d.CallID == bm.CardCallID || d.Spec.Title == spec.Title) {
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
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "decision_prompt",
			OutputText: "Canceled by user before deciding.",
			IsError:    true,
		}, true
	}

	if reply.Clarification {
		watermark := e.maxStoreSeq()
		e.mu.Lock()
		curStepID := activeStepID
		if e.board.ActiveStepID != "" {
			curStepID = e.board.ActiveStepID
		}
		e.lastClarify = &clarifyBookmark{
			TurnID:       turnID,
			StepID:       curStepID,
			CardCallID:   tc.CallID,
			CardTitle:    spec.Title,
			WatermarkSeq: watermark,
		}
		e.mu.Unlock()

		e.updateDecisionCard(tc.CallID, func(c *hitl.DecisionCard) {
			c.Pending = false
			c.Answers = hitl.CloneAnyMap(reply.Answers)
			c.QA = append(c.QA, hitl.QAPair{Question: reply.Question})
		})
		payload, err := json.Marshal(map[string]any{
			"status":           "clarification_requested",
			"question":         reply.Question,
			"draft_selections": reply.Answers,
			"instruction":      "The human asked a clarifying question before deciding. Answer clearly (you may run read-only shell checks if needed), then re-invoke decision_prompt so they can submit their decision.",
		})
		if err != nil {
			payload, _ = json.Marshal(map[string]any{
				"status":      "clarification_requested",
				"question":    reply.Question,
				"instruction": "The human asked a clarifying question before deciding. Answer clearly, then re-invoke decision_prompt.",
			})
		}
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "decision_prompt",
			OutputText: string(payload),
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
	payload, err := json.Marshal(map[string]any{
		"status":  "decided",
		"answers": reply.Answers,
		"note":    reply.Note,
	})
	if err != nil {
		return session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   "decision_prompt",
			OutputText: fmt.Sprintf("error serializing decision answers: %v", err),
			IsError:    true,
		}, false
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
	}, false
}

// --- Human blocking gates (pause wall-clock while waiting!) ---

func (e *Engine) awaitHumanApproval(ctx context.Context, prompt *ApprovalPrompt) (approvalReply, bool) {
	ch := make(chan approvalReply, 1)
	storedCopy := *prompt
	e.mu.Lock()
	e.pauseWallLocked()
	e.telemetry.WaitingForHuman = true
	e.telemetry.Phase = "awaiting approval"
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
		e.telemetry.WaitingForHuman = false
		e.resumeWallLocked()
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
	e.pauseWallLocked()
	e.telemetry.WaitingForHuman = true
	e.telemetry.Phase = "awaiting decision"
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
		e.telemetry.WaitingForHuman = false
		e.resumeWallLocked()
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

func (e *Engine) awaitTLSApproval(ctx context.Context, tlsErr *provider.TLSDowngradeError) bool {
	ch := make(chan tlsReply, 1)
	storedPrompt := TLSDowngradePrompt{
		Observed: tlsErr.Observed,
		Reason:   tlsErr.Reason,
	}
	e.mu.Lock()
	e.pauseWallLocked()
	e.telemetry.WaitingForHuman = true
	e.telemetry.Phase = "awaiting TLS approval"
	e.pendingTLS = &storedPrompt
	e.tlsCh = ch
	turnID := e.turnCounter
	stepID := e.board.ActiveStepID
	e.mu.Unlock()

	emitPrompt := storedPrompt
	e.emit(Event{Kind: EventTLSDowngrade, TLSDowngrade: &emitPrompt})
	e.emitTelemetry()

	defer func() {
		e.mu.Lock()
		e.pendingTLS = nil
		e.tlsCh = nil
		e.telemetry.WaitingForHuman = false
		e.resumeWallLocked()
		e.mu.Unlock()
		e.emit(Event{Kind: EventTLSDowngradeCleared})
		e.emitTelemetry()
	}()

	select {
	case rep := <-ch:
		needsTLS12 := tlsErr.Observed.Version != 0 && tlsErr.Observed.Version < 0x0304
		approved := rep.Approve && (!needsTLS12 || rep.AllowTLS12)
		detailRaw, _ := json.Marshal(map[string]any{
			"observed":    tlsErr.Observed,
			"reason":      tlsErr.Reason,
			"approved":    approved,
			"allow_tls12": needsTLS12 && rep.AllowTLS12,
		})
		_, _ = e.cfg.Store.AppendAudit(turnID, stepID, session.AuditRecord{
			Kind:    session.AuditTLS,
			Summary: fmt.Sprintf("approved=%v observed=%s/%s", approved, tlsErr.Observed.VersionName, tlsErr.Observed.CurveName),
			Detail:  detailRaw,
		})
		if !approved {
			return false
		}
		e.mu.Lock()
		e.tlsPolicy.AllowNonPQC = true
		if needsTLS12 && rep.AllowTLS12 {
			e.tlsPolicy.AllowTLS12 = true
		}
		pol := e.tlsPolicy
		e.mu.Unlock()
		e.cfg.Client.SetTLSDowngradePolicy(pol)
		return true
	case <-ctx.Done():
		return false
	}
}

func (e *Engine) runCompactionWithTLS(ctx context.Context, opts compaction.Options) (compaction.Outcome, error) {
	for {
		t0 := time.Now()
		out, err := compaction.RunAutoOrManual(ctx, e.cfg.Client, e.cfg.Store, opts)
		e.addMainTime(time.Since(t0))
		if err != nil {
			var tlsErr *provider.TLSDowngradeError
			if errors.As(err, &tlsErr) {
				if e.awaitTLSApproval(ctx, tlsErr) {
					continue
				}
			}
			return compaction.Outcome{}, err
		}
		return out, nil
	}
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
	if st := e.cfg.Client.LastTLSStatus(); (st.Version != 0 || st.VersionName != "") && !e.tlsManualSet {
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

func (e *Engine) finishTurnState(canceled bool, hadErr bool) {
	e.mu.Lock()
	e.pauseWallLocked()

	// If this operation (such as manual compaction or a completed turn) finished
	// cleanly and user input arrived in e.steering right before teardown, launch
	// the queued turn immediately instead of stranding e.steering in idle state!
	if !canceled && !hadErr && len(e.steering) > 0 {
		first := e.steering[0]
		e.steering = e.steering[1:]
		e.telemetry.SteeringQueued = len(e.steering)
		prevDone := e.idleDone
		nextIdle := make(chan struct{})
		e.idleDone = nextIdle
		e.turnCancel = nil
		nextTurnID := e.turnCounter + 1
		e.mu.Unlock()

		if prevDone != nil {
			close(prevDone)
		}
		if err := e.launchReservedTurn(nextTurnID, first.Text, first.Attachments, nextIdle); err != nil {
			e.recordError(nextTurnID, "step-1", err)
		}
		return
	}

	droppedSteering := 0
	if (canceled || hadErr) && len(e.steering) > 0 {
		droppedSteering = len(e.steering)
		e.steering = nil
		e.telemetry.SteeringQueued = 0
	}

	e.busy = false
	e.turnCancel = nil
	doneCh := e.idleDone
	e.idleDone = nil
	e.telemetry.Busy = false
	e.telemetry.WaitingForHuman = false
	e.telemetry.Phase = "idle"
	turnID := e.turnCounter
	stepID := e.board.ActiveStepID
	e.mu.Unlock()

	if droppedSteering > 0 {
		e.appendNotice(turnID, fmt.Sprintf("Cleared %d queued steering message(s) after turn interruption.", droppedSteering))
	}
	if canceled {
		_, _ = e.cfg.Store.AppendAudit(turnID, stepID, session.AuditRecord{
			Kind:    session.AuditCancel,
			Summary: "Turn canceled by user",
		})
		e.appendNotice(turnID, "Turn canceled by user.")
		e.emit(Event{Kind: EventTurnCanceled, TurnID: turnID, StepID: stepID})
	}
	e.emitTelemetry()
	if doneCh != nil {
		close(doneCh)
	}
}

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
			e.recordError(turnID, stepID, fmt.Errorf("persist steering input: %w", err))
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

func (e *Engine) appendCanceledRemaining(turnID int, remaining []session.Item) {
	e.appendSyntheticToolErrors(turnID, remaining, "Skipped: turn canceled by user.")
}

func (e *Engine) appendSyntheticToolErrors(turnID int, remaining []session.Item, msg string) {
	for _, tc := range remaining {
		_, _ = e.cfg.Store.AppendItem(turnID, e.activeStepID(), session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   tc.ToolName,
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

func (e *Engine) cloneBoardLocked() *hitl.Board {
	return e.board.Clone()
}

func (e *Engine) emitBoard(flipped bool) {
	e.emitMu.Lock()
	e.mu.Lock()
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

func (e *Engine) emitBoardThrottled() {
	e.emitMu.Lock()
	e.mu.Lock()
	if time.Since(e.lastBoardEmit) < deltaBoardEmitMinGap {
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
		cp.Board = ev.Board.Clone()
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
	if ev.TLSDowngrade != nil {
		tlsP := *ev.TLSDowngrade
		cp.TLSDowngrade = &tlsP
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
	for i, sub := range subs {
		out := ev
		if i > 0 {
			out = cloneEventForSubscriber(ev)
		}
		sub.enqueue(out)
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

func sniffMIME(path string, raw []byte) string {
	detected := ""
	if len(raw) > 0 {
		detected = http.DetectContentType(raw)
		if semi := strings.IndexByte(detected, ';'); semi >= 0 {
			detected = strings.TrimSpace(detected[:semi])
		}
		switch detected {
		case "image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf":
			return detected
		}
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".pdf":
		return "application/pdf"
	case ".svg":
		return "image/svg+xml"
	}
	if detected != "" {
		return detected
	}
	return "application/octet-stream"
}
