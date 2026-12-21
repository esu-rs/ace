package ui

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"gioui.org/app"
	"gioui.org/f32"
	"gioui.org/font"
	"gioui.org/gesture"
	"gioui.org/io/event"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/io/transfer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/esu-rs/ace/internal/compaction"
	"github.com/esu-rs/ace/internal/config"
	"github.com/esu-rs/ace/internal/engine"
	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/session"
	"github.com/esu-rs/ace/internal/ui/fonts"
)

const (
	spillPageLines        = 200
	maxComposerAttachByte = 20 * 1000 * 1000 // 20 MB
	maxURIListBytes       = 64 * 1024
	maxInlineImageDim     = 8192
	maxInlineImagePixels  = 25_000_000 // 25 MP decompression-bomb guard (~100 MB RGBA max)
	maxInlinePreviewDp    = 300
	maxLocalImageBytes    = 20 * 1000 * 1000 // 20 MB

	// maxPreviewSide bounds the long side, in pixels, of decoded image
	// previews; larger images are downscaled with a Catmull-Rom filter.
	maxPreviewSide = 2048
	// previewCacheBudget bounds the decoded RGBA pixel bytes held by the
	// preview LRU cache.
	previewCacheBudget = 256 << 20
	// failedPreviewCost is the nominal LRU cost of a cached failure, so the
	// cache also bounds how many failures it remembers.
	failedPreviewCost = 1 << 10
	// maxConcurrentDecodes bounds simultaneous background image decodes and
	// therefore their peak transient memory.
	maxConcurrentDecodes = 2
	// localImageRecheckInterval is the minimum time between background
	// re-stats of a displayed local Markdown image, which pick up changes on
	// disk without touching the filesystem on every frame.
	localImageRecheckInterval = 2 * time.Second
	// reasoningAnchorBytes is how much leading text of a reasoning trace is
	// remembered when it is expanded (see layoutNarrationBlock).
	reasoningAnchorBytes = 64
)

// toolCardKey identifies one tool card across frames. A card with a call seq
// (the seq of its tool_call record, unique within the session) is keyed by it
// alone, so its state survives the step's items being renumbered. Older cards
// without one are keyed by turn, step, step-scoped Order, and call ID, since
// call IDs alone can repeat across turns.
type toolCardKey struct {
	callSeq int64
	turn    int
	step    string
	order   int
	callID  string
}

func newToolCardKey(turnID int, stepID string, tc hitl.ToolCard) toolCardKey {
	// Server-tool cards appear while streaming before their session-log seq is
	// assigned, so keep them keyed by step position to avoid collapsing an
	// expanded card when the response finishes.
	if tc.CallSeq > 0 && !tc.ServerSide {
		return toolCardKey{callSeq: tc.CallSeq}
	}
	return toolCardKey{turn: turnID, step: stepID, order: tc.Order, callID: tc.CallID}
}

func (k toolCardKey) String() string {
	if k.callSeq > 0 {
		return fmt.Sprintf("seq:%d", k.callSeq)
	}
	return fmt.Sprintf("%d:%q:%d:%q", k.turn, k.step, k.order, k.callID)
}

// narrationKey identifies one narration block across frames by its step and
// step-scoped chronological Order, which (unlike its slice index) does not
// change when entries are inserted before it. Legacy entries without an Order
// fall back to their slice index.
type narrationKey struct {
	turn  int
	step  string
	order int
	index int
}

func (k narrationKey) String() string {
	return fmt.Sprintf("%d:%q:%d:%d", k.turn, k.step, k.order, k.index)
}

// decisionOptionKey identifies one option button of a decision question.
// Struct keys avoid the collisions that joining IDs with a separator causes
// when the IDs themselves contain that separator.
type decisionOptionKey struct {
	question string
	option   string
}

// quizQuestionKey identifies one comprehension-quiz question of a turn.
type quizQuestionKey struct {
	turn     int
	question string
}

// quizOptionKey identifies one option button of a comprehension-quiz question.
type quizOptionKey struct {
	turn     int
	question string
	option   string
}

// spillPos is a position in a spilled log: a 1-based line and a byte offset
// into that line (nonzero only when resuming a line longer than one page).
type spillPos struct {
	line int
	byte int
}

// spillNav is the paging action that produced a spill page request.
type spillNav uint8

const (
	spillFirst spillNav = iota
	spillNext
	spillPrev
)

// spillViewState holds the paged view of one tool card's spilled log. It is
// owned by the UI goroutine; background page reads publish through postUI.
type spillViewState struct {
	active     bool
	loading    bool
	reqGen     uint64
	text       string
	startLine  int
	endLine    int
	totalLines int
	totalBytes int
	hasMore    bool
	err        string
	// pageStarts records where every page loaded so far began, ending with
	// the current page. Pages are capped by bytes as well as lines (and a long
	// line can span pages), so Prev must return to a recorded start rather
	// than step back a fixed number of lines.
	pageStarts []spillPos
	// next is where the page after the current one begins.
	next       spillPos
	loadBtn    widget.Clickable
	prevBtn    widget.Clickable
	nextBtn    widget.Clickable
	previewBtn widget.Clickable
}

// localImageKey identifies one on-disk version of a local image file.
type localImageKey struct {
	path    string
	modTime int64 // UnixNano
	size    int64
}

// localImageRef tracks the file a Markdown image destination resolves to.
// It is owned by the UI goroutine.
type localImageRef struct {
	key       localImageKey
	info      os.FileInfo // stat of the file version key names, once validated
	err       string
	checking  bool
	checkedAt time.Time
}

// App renders ace's 4-panel HITL Gio interface strictly decoupled from core logic.
type App struct {
	eng    *engine.Engine
	th     *material.Theme
	win    *app.Window
	picker *filePicker

	// workspaceDir resolves relative local Markdown image paths; harnessDir
	// is the protected ~/.ace_harness directory those images may never read.
	workspaceDir string
	harnessDir   string

	// submitUserInput sends composer input to the engine.
	submitUserInput func(text string, attachments []session.ContentPart) error
	// openExternal hands a validated link to the operating system (openURL);
	// tests replace it so no real handler is launched.
	openExternal func(rawURL string) error
	// redraw requests a new frame from any goroutine; it is a no-op until
	// Run attaches a window.
	redraw func()

	// uiQueue holds results published by background workers, applied on the
	// UI goroutine at the start of the next frame (see postUI).
	uiQueueMu sync.Mutex
	uiQueue   []func()

	mu                   sync.Mutex
	board                *hitl.Board
	telemetry            engine.Telemetry
	pendingApproval      *engine.ApprovalPrompt
	pendingDecision      *hitl.DecisionCard
	pendingTLS           *engine.TLSDowngradePrompt
	pendingAttachments   []session.ContentPart
	pendingAttachmentIDs []uint64
	nextAttachID         uint64
	pickingFile          bool
	pickCancel           context.CancelFunc
	attachLoading        int
	attachErrs           []string
	submitErr            string
	linkErr              string
	lastErr              string

	// Live-follow vs. time-travel snapshot navigation & per-pane smooth scrolling.
	followLive         bool
	selectedTurnID     int
	selectedStepID     string
	lastRenderedTurnID int
	lastRenderedStepID string
	collapsedTurns     map[int]bool
	middlePinnedBottom bool
	leftPinnedBottom   bool
	rightPinnedBottom  bool
	middleWheelTag     struct{}
	leftWheelTag       struct{}
	rightWheelTag      struct{}
	middleWheelRemPx   float64
	leftWheelRemPx     float64
	rightWheelRemPx    float64
	lastMiddleScrollAt time.Time
	lastLeftScrollAt   time.Time
	lastRightScrollAt  time.Time
	scrollBottomBtn    widget.Clickable
	// middleHeights caches the measured height of each Middle-pane block, by
	// index, at list width middleHeightsW (0 means not measured yet); the
	// Middle scrollbar maps scroll positions in pixels through it.
	middleHeights  []int
	middleHeightsW int
	middleBar      middleScrollbar
	// middleMeasureOps receives the discarded drawing of measureMiddleBlocks.
	middleMeasureOps op.Ops
	// stickyBtn is the header kept at the top of the Middle pane for the
	// expanded block whose own header is scrolled out of view; clicking it
	// runs stickyCollapse, which collapses block stickyIndex.
	stickyBtn      widget.Clickable
	stickyCollapse func()
	stickyIndex    int

	// Interactive widget state caches (UI thread only).
	leftList        widget.List
	middleList      layout.List
	rightList       widget.List
	attachChipsList widget.List
	composer        widget.Editor
	submitting      bool // a submitComposer send is in flight
	attachBtn       widget.Clickable
	attachDelClicks map[uint64]*widget.Clickable
	sendBtn         widget.Clickable
	cancelBtn       widget.Clickable
	compactBtn      widget.Clickable
	jumpLiveBtn     widget.Clickable
	stepClicks      map[string]*widget.Clickable
	turnClicks      map[int]*widget.Clickable
	toolExpanded    map[toolCardKey]bool
	toolToggleClick map[toolCardKey]*widget.Clickable
	toolSpillViews  map[toolCardKey]*spillViewState
	// reasonToggled records the user's last expand or collapse choice for a
	// reasoning trace (see reasoningMode).
	reasonToggled   map[narrationKey]reasonToggle
	reasonClick     map[narrationKey]*widget.Clickable
	requestViews    map[int]*requestView
	copyClicks      map[string]*widget.Clickable
	selectables     map[string]*widget.Selectable
	mdCache         map[string]cachedMarkdown
	composerDropTag struct{}

	// widgetLastUse records the frame (counted by widgetFrame) in which each
	// copyClicks and selectables entry was last laid out; see sweepWidgetState.
	widgetFrame   uint64
	widgetLastUse map[widgetUseKey]uint64

	// Decoded image previews (tool cards and local Markdown images).
	previews    *previewCache
	decodeSlots chan struct{}
	localImages map[string]*localImageRef

	// Blocking card controls.
	approveBtn            widget.Clickable
	denyBtn               widget.Clickable
	approvalNoteEd        widget.Editor
	tlsApproveBtn         widget.Clickable
	tlsAbortBtn           widget.Clickable
	decisionAskEd         widget.Editor
	decisionAskBtn        widget.Clickable
	decisionNoteEd        widget.Editor
	decisionSubBtn        widget.Clickable
	decisionAnswers       map[string]any
	decisionClicks        map[decisionOptionKey]*widget.Clickable
	decisionSliders       map[string]*widget.Float
	decisionEditors       map[string]*widget.Editor
	activeApprovalCallID  string
	activeApprovalPtr     *engine.ApprovalPrompt
	submittedApprovalPtr  *engine.ApprovalPrompt
	activeDecCallID       string
	activeDecTitle        string
	activeDecPtr          *hitl.DecisionCard
	submittedDecPtr       *hitl.DecisionCard
	lastScrolledPromptKey string

	// Optional Finished comprehension quiz state.
	quizExpanded  map[int]bool
	quizToggleBtn map[int]*widget.Clickable
	quizPicked    map[quizQuestionKey]string
	quizOptClicks map[quizOptionKey]*widget.Clickable
	panelRuntimes map[string]*panelRuntime
}

// NewApp constructs a Gio UI controller attached to eng.
func NewApp(eng *engine.Engine) *App {
	b, tel, appP, decP, tlsP := eng.Snapshot()
	// The protected harness directory the engine guards; the UI consults it
	// only for local Markdown images.
	harnessDir := eng.HarnessDir()
	return &App{
		eng:                eng,
		th:                 newAceTheme(),
		workspaceDir:       tel.WorkspaceDir,
		harnessDir:         harnessDir,
		submitUserInput:    eng.SubmitUserInput,
		openExternal:       openURL,
		redraw:             func() {},
		board:              b,
		telemetry:          tel,
		pendingApproval:    appP,
		pendingDecision:    decP,
		pendingTLS:         tlsP,
		followLive:         true,
		middlePinnedBottom: true,
		leftPinnedBottom:   true,
		rightPinnedBottom:  true,
		collapsedTurns:     make(map[int]bool),
		leftList:           widget.List{List: layout.List{Axis: layout.Vertical}},
		middleList:         layout.List{Axis: layout.Vertical},
		rightList:          widget.List{List: layout.List{Axis: layout.Vertical}},
		attachChipsList:    widget.List{List: layout.List{Axis: layout.Horizontal}},
		composer:           widget.Editor{Submit: true},
		attachDelClicks:    make(map[uint64]*widget.Clickable),
		stepClicks:         make(map[string]*widget.Clickable),
		turnClicks:         make(map[int]*widget.Clickable),
		toolExpanded:       make(map[toolCardKey]bool),
		toolToggleClick:    make(map[toolCardKey]*widget.Clickable),
		toolSpillViews:     make(map[toolCardKey]*spillViewState),
		reasonToggled:      make(map[narrationKey]reasonToggle),
		reasonClick:        make(map[narrationKey]*widget.Clickable),
		requestViews:       make(map[int]*requestView),
		copyClicks:         make(map[string]*widget.Clickable),
		selectables:        make(map[string]*widget.Selectable),
		mdCache:            make(map[string]cachedMarkdown),
		previews:           newPreviewCache(previewCacheBudget),
		decodeSlots:        make(chan struct{}, maxConcurrentDecodes),
		localImages:        make(map[string]*localImageRef),
		decisionAnswers:    make(map[string]any),
		decisionClicks:     make(map[decisionOptionKey]*widget.Clickable),
		decisionSliders:    make(map[string]*widget.Float),
		decisionEditors:    make(map[string]*widget.Editor),
		quizExpanded:       make(map[int]bool),
		quizToggleBtn:      make(map[int]*widget.Clickable),
		quizPicked:         make(map[quizQuestionKey]string),
		quizOptClicks:      make(map[quizOptionKey]*widget.Clickable),
		panelRuntimes:      make(map[string]*panelRuntime),
	}
}

// mdTheme returns th with the Markdown hooks attached: clicked http, https,
// and mailto links open with the system handler (see openLink), and local
// images are loaded through markdownLocalImage. Remote images are never
// loaded; the renderer does not pass them to the Image hook.
func (a *App) mdTheme(th mdThemeOpts) mdThemeOpts {
	th.OpenLink = a.openLink
	th.Image = a.markdownImage
	return th
}

// markdownImage adapts markdownLocalImage to the Markdown renderer's Image
// hook. It runs on the UI goroutine.
func (a *App) markdownImage(dest string) MarkdownImage {
	imgOp, size, ready, failed, errMsg := a.markdownLocalImage(dest)
	return MarkdownImage{Ready: ready, Failed: failed, Err: errMsg, Op: imgOp, Size: size}
}

// requestRedraw asks for a new frame. It is safe to call from any goroutine.
func (a *App) requestRedraw() {
	a.mu.Lock()
	fn := a.redraw
	a.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// postUI queues fn to run on the UI goroutine at the start of the next frame.
// Background workers publish results this way so UI-owned state is never
// shared across goroutines. If redraw is true a new frame is requested;
// otherwise fn runs with the next frame drawn for any other reason.
func (a *App) postUI(fn func(), redraw bool) {
	a.uiQueueMu.Lock()
	a.uiQueue = append(a.uiQueue, fn)
	a.uiQueueMu.Unlock()
	if redraw {
		a.requestRedraw()
	}
}

// runUIQueue applies results queued by postUI. It must run on the UI goroutine.
func (a *App) runUIQueue() {
	a.uiQueueMu.Lock()
	queued := a.uiQueue
	a.uiQueue = nil
	a.uiQueueMu.Unlock()
	for _, fn := range queued {
		fn()
	}
}

// Run opens the foreground Gio window and pumps engine events until closed.
func (a *App) Run(w *app.Window) error {
	a.win = w
	a.mu.Lock()
	a.redraw = w.Invalidate
	a.mu.Unlock()
	a.picker = newFilePicker()
	icon := newWindowIcon(w)

	w.Option(
		app.Title("ace"),
		app.Size(unit.Dp(1380), unit.Dp(860)),
	)

	events := a.eng.Subscribe()
	defer a.eng.Unsubscribe(events)

	// Re-snapshot after subscribing so no engine event emitted between NewApp
	// and Run can be missed.
	b, tel, appP, decP, tlsP := a.eng.Snapshot()
	a.mu.Lock()
	a.board = b
	a.telemetry = tel
	a.pendingApproval = appP
	a.pendingDecision = decP
	a.pendingTLS = tlsP
	a.mu.Unlock()

	stopPump := make(chan struct{})
	defer close(stopPump)

	// Event pump + 1s timer ticker for live wall-clock display.
	go func() {
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case ev, ok := <-events:
				if !ok {
					return
				}
				a.handleEngineEvent(ev)
				w.Invalidate()
			case <-ticker.C:
				tel := a.eng.Telemetry()
				a.mu.Lock()
				a.telemetry = tel
				needsDraw := tel.Busy || a.pendingApproval != nil || a.pendingDecision != nil || a.pendingTLS != nil
				a.mu.Unlock()
				if needsDraw {
					w.Invalidate()
				}
			case <-stopPump:
				return
			}
		}
	}()

	var ops op.Ops
	for {
		evt := w.Event()
		a.picker.listenEvents(evt)
		icon.listenEvents(evt)
		switch e := evt.(type) {
		case app.DestroyEvent:
			// Close a portal file chooser that is still open for this window.
			a.mu.Lock()
			cancelPick := a.pickCancel
			a.mu.Unlock()
			if cancelPick != nil {
				cancelPick()
			}
			a.eng.Cancel()
			return e.Err
		case app.FrameEvent:
			gtx := app.NewContext(&ops, e)
			a.layoutRoot(gtx)
			e.Frame(gtx.Ops)
		}
	}
}

func (a *App) handleEngineEvent(ev engine.Event) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if ev.Board != nil {
		a.board = ev.Board
	}
	if ev.Telemetry != nil {
		a.telemetry = *ev.Telemetry
	}
	switch ev.Kind {
	case engine.EventTurnStarted:
		a.lastErr = ""
		a.linkErr = ""
	case engine.EventError:
		if ev.Err != nil {
			a.lastErr = ev.Err.Error()
		} else if ev.Message != "" {
			a.lastErr = ev.Message
		}
	case engine.EventApprovalRequested:
		a.pendingApproval = ev.Approval
	case engine.EventApprovalCleared:
		a.pendingApproval = nil
	case engine.EventDecisionRequested:
		a.pendingDecision = ev.Decision
	case engine.EventDecisionCleared:
		a.pendingDecision = nil
	case engine.EventTLSDowngrade:
		a.pendingTLS = ev.TLSDowngrade
	case engine.EventTLSDowngradeCleared:
		a.pendingTLS = nil
	}
	// Note: followLive, selectedTurnID, and selectedStepID are strictly owned by
	// the UI frame goroutine; layoutRoot syncs selection from a.board whenever
	// followLive is true, avoiding any data race with this background event pump.
}

func (a *App) layoutRoot(gtx layout.Context) layout.Dimensions {
	// Apply results published by background workers (spill pages, decoded
	// images, local image checks) before laying out anything that reads them.
	a.runUIQueue()

	a.widgetFrame++
	if a.widgetFrame%widgetSweepInterval == 0 {
		a.sweepWidgetState()
	}

	// Background fill.
	fillRect(gtx, gtx.Constraints.Max, uiPalette.Bg)

	// Snapshot shared state cleanly for this frame.
	a.mu.Lock()
	board := a.board
	tel := a.telemetry
	appP := a.pendingApproval
	decP := a.pendingDecision
	tlsP := a.pendingTLS
	a.mu.Unlock()

	// Process "Jump to live" before laying out Left/Middle/Right panes so all
	// three panes update consistently on the exact same frame.
	if a.jumpLiveBtn.Clicked(gtx) && board != nil {
		a.selectStep(board.ActiveTurnID, board.ActiveStepID, true)
		a.middlePinnedBottom = true
		a.middleWheelRemPx = 0
		gtx.Execute(op.InvalidateCmd{})
	}

	if board != nil && (a.selectedStepID == "" || a.followLive) {
		a.selectStep(board.ActiveTurnID, board.ActiveStepID, a.followLive)
	} else if board != nil && len(board.Turns) > 0 && board.Step(a.selectedTurnID, a.selectedStepID) == nil {
		// If a previously clicked placeholder/pending step was replaced in ApplyUpdate,
		// snap cleanly back to the active live step rather than showing a blank state.
		a.selectStep(board.ActiveTurnID, board.ActiveStepID, true)
		a.middlePinnedBottom = true
		a.middleWheelRemPx = 0
	} else {
		a.selectStep(a.selectedTurnID, a.selectedStepID, a.followLive)
	}

	// Reset approval feedback editor whenever an approval prompt clears or changes presentation.
	if appP == nil {
		a.activeApprovalPtr = nil
		a.submittedApprovalPtr = nil
		if a.activeApprovalCallID != "" {
			a.activeApprovalCallID = ""
			a.approvalNoteEd.SetText("")
		}
	} else if appP != a.activeApprovalPtr && appP != a.submittedApprovalPtr {
		a.activeApprovalPtr = appP
		a.submittedApprovalPtr = nil
		a.activeApprovalCallID = appP.CallID
		a.approvalNoteEd.SetText("")
	}

	// Clear stale decision drafts if a turn finished or was canceled while idle,
	// and forget the active presentation pointer once the card clears so a
	// subsequent presentation (even with a reused provider CallID) reconciles cleanly.
	if decP == nil {
		a.activeDecPtr = nil
		a.submittedDecPtr = nil
		if !tel.Busy && (a.activeDecCallID != "" || len(a.decisionAnswers) > 0) {
			a.resetDecisionDrafts()
		}
	}

	// Initialize or preserve decision draft cache. When a decision_prompt is
	// re-presented with the same title after pre-decision Q&A ("Ask First"),
	// keep the user's draft selections, sliders, editors, and rationale note,
	// while filtering out obsolete questions/options and restoring embedded _visual_state.
	if decP != nil && decP != a.activeDecPtr && decP != a.submittedDecPtr {
		preservingDraft := len(decP.QA) > 0 && ((a.activeDecTitle != "" && decP.Spec.Title == a.activeDecTitle) || len(a.decisionAnswers) > 0)
		a.activeDecPtr = decP
		a.submittedDecPtr = nil
		a.activeDecCallID = decP.CallID
		a.activeDecTitle = decP.Spec.Title
		a.decisionAskEd.SetText("")
		scopeKey := decisionPanelScopeKey(*decP)
		if !preservingDraft {
			a.decisionAnswers = make(map[string]any)
			a.decisionClicks = make(map[decisionOptionKey]*widget.Clickable)
			a.decisionSliders = make(map[string]*widget.Float)
			a.decisionEditors = make(map[string]*widget.Editor)
			a.decisionNoteEd.SetText("")
			if scopeKey != "" {
				delete(a.panelRuntimes, scopeKey)
			}
		}

		if decP.Spec.Visual != nil && scopeKey != "" {
			rt := a.runtimeForPanel(scopeKey, *decP.Spec.Visual)
			if visRaw, ok := decP.Answers["_visual_state"].(map[string]any); ok && len(visRaw) > 0 {
				for vk, vv := range hitl.CloneAnyMap(visRaw) {
					rt.state[vk] = vv
				}
			}
		}

		qByID := make(map[string]hitl.DecisionQuestion, len(decP.Spec.Questions))
		for _, q := range decP.Spec.Questions {
			qByID[q.ID] = q
		}
		for k := range a.decisionAnswers {
			if _, ok := qByID[k]; !ok {
				delete(a.decisionAnswers, k)
			}
		}
		for k := range a.decisionSliders {
			if _, ok := qByID[k]; !ok {
				delete(a.decisionSliders, k)
			}
		}
		for k := range a.decisionEditors {
			if _, ok := qByID[k]; !ok {
				delete(a.decisionEditors, k)
			}
		}

		for k, v := range decP.Answers {
			if k == "_visual_state" {
				continue
			}
			if _, valid := qByID[k]; !valid {
				continue
			}
			if _, exists := a.decisionAnswers[k]; !exists {
				a.decisionAnswers[k] = cloneSingleValue(v)
			}
		}

		for _, q := range decP.Spec.Questions {
			a.normalizeDraftAnswerForQuestion(q)
		}
	}

	// Handle Ctrl+Enter (Windows/Linux) and Cmd+Enter (macOS) for fast composer submission,
	// avoiding accidental composer submission while typing inside a blocking modal editor.
	for {
		ev, ok := gtx.Event(
			key.Filter{Name: key.NameReturn, Required: key.ModCtrl},
			key.Filter{Name: key.NameReturn, Required: key.ModCommand},
			key.Filter{Name: key.NameEnter, Required: key.ModCtrl},
			key.Filter{Name: key.NameEnter, Required: key.ModCommand},
		)
		if !ok {
			break
		}
		if ke, ok := ev.(key.Event); ok && ke.State == key.Press && !a.isBlockingEditorFocused(gtx) {
			a.submitComposer()
			gtx.Execute(op.InvalidateCmd{})
		}
	}

	// 4-panel layout: Top 3 columns (Left | Middle [largest] | Right) + Full-width Bottom telemetry bar.
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
				// Left column: Map / Task Timeline (~22%)
				layout.Flexed(0.22, func(gtx layout.Context) layout.Dimensions {
					return a.layoutLeftPane(gtx, board)
				}),
				layout.Rigid(drawDividerV),
				// Middle column: Largest — Bound to Selected Step (~54%)
				layout.Flexed(0.54, func(gtx layout.Context) layout.Dimensions {
					return a.layoutMiddlePane(gtx, board, tel, appP, decP, tlsP)
				}),
				layout.Rigid(drawDividerV),
				// Right column: Carried Thoughts (~24%)
				layout.Flexed(0.24, func(gtx layout.Context) layout.Dimensions {
					return a.layoutRightPane(gtx, board)
				}),
			)
		}),
		layout.Rigid(drawDividerH),
		// Bottom full-width telemetry & operational security bar.
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.layoutBottomBar(gtx, tel, board != nil && len(board.Turns) > 0)
		}),
	)
}

// selectStep switches the selected turn/step and resets Middle/Right scroll
// state immediately so panes laid out later in the same frame render cleanly.
func (a *App) selectStep(turnID int, stepID string, followLive bool) {
	a.followLive = followLive
	a.selectedTurnID = turnID
	a.selectedStepID = stepID
	if a.selectedTurnID != a.lastRenderedTurnID || a.selectedStepID != a.lastRenderedStepID {
		if a.lastRenderedStepID != "" {
			a.middleList.Position = layout.Position{}
			a.rightList.Position = layout.Position{}
			a.rightPinnedBottom = true
			a.rightWheelRemPx = 0
			a.lastRightScrollAt = time.Time{}
			a.middleWheelRemPx = 0
			a.lastMiddleScrollAt = time.Time{}
			a.middlePinnedBottom = followLive
			a.middleHeights = a.middleHeights[:0]
			a.middleBar.dragging = false
			a.stickyCollapse = nil
		}
		a.lastRenderedTurnID = a.selectedTurnID
		a.lastRenderedStepID = a.selectedStepID
	}
}

// layoutSmoothAuxList gives the side panes pixel-based smooth wheel scrolling
// and keeps their latest content visible while the reader remains attached.
func (a *App) layoutSmoothAuxList(
	gtx layout.Context,
	list *widget.List,
	wheelTag *struct{},
	remainder *float64,
	lastScrollAt *time.Time,
	pinned *bool,
	count int,
	item func(layout.Context, int) layout.Dimensions,
) layout.Dimensions {
	scrollingDown := false
	for {
		ev, ok := gtx.Event(pointer.Filter{
			Target:  wheelTag,
			Kinds:   pointer.Scroll,
			ScrollY: pointer.ScrollRange{Min: -10_000, Max: 10_000},
		})
		if !ok {
			break
		}
		pe, ok := ev.(pointer.Event)
		if !ok || pe.Kind != pointer.Scroll || pe.Scroll.Y == 0 {
			continue
		}
		if pe.Scroll.Y < 0 {
			*pinned = false
			if *remainder > 0 {
				*remainder = 0
			}
		} else {
			scrollingDown = true
			if *remainder < 0 {
				*remainder = 0
			}
		}
		*remainder += float64(pe.Scroll.Y)
	}

	pos := list.Position
	if *pinned && count > 0 && pos.Count > 0 {
		first := max(0, count-pos.Count)
		if pos.First != first {
			pos.First = first
			pos.Offset = 0
			list.Position = pos
		}
	}
	now := gtx.Now
	if now.IsZero() {
		now = time.Now()
	}
	if math.Abs(*remainder) >= 0.5 {
		dt := 1.0 / 60.0
		if !lastScrollAt.IsZero() {
			if elapsed := now.Sub(*lastScrollAt).Seconds(); elapsed > 0 {
				dt = min(elapsed, maxScrollFrameDt)
			}
		}
		*lastScrollAt = now
		step := int(math.Round(*remainder * (1 - math.Exp(-24*dt))))
		if step == 0 {
			if *remainder > 0 {
				step = 1
			} else {
				step = -1
			}
		}
		if step > 0 && pos.Count > 0 && pos.First+pos.Count >= count {
			maxDown := -pos.OffsetLast
			if maxDown <= 0 {
				step = 0
				*remainder = 0
			} else if step > maxDown {
				step = maxDown
				*remainder = 0
			}
		}
		list.Position.Offset += step
		*remainder -= float64(step)
		pos = list.Position
		if pos.First == 0 && pos.Offset <= 0 && *remainder < 0 {
			list.Position.Offset = 0
			*remainder = 0
		}
		if !pos.BeforeEnd && *remainder > 0 {
			*remainder = 0
		}
		if math.Abs(*remainder) >= 0.5 {
			gtx.Execute(op.InvalidateCmd{})
		} else {
			*remainder = 0
			*lastScrollAt = time.Time{}
		}
	} else {
		*remainder = 0
		*lastScrollAt = time.Time{}
	}

	measuredLastHeight := 0
	dims := list.List.Layout(gtx, count, func(gtx layout.Context, idx int) layout.Dimensions {
		m := op.Record(gtx.Ops)
		itemDims := item(gtx, idx)
		if idx == count-1 {
			measuredLastHeight = itemDims.Size.Y
		}
		call := m.Stop()
		if itemDims.Size.X > 0 && itemDims.Size.Y > 0 {
			area := clip.Rect{Max: itemDims.Size}.Push(gtx.Ops)
			pass := pointer.PassOp{}.Push(gtx.Ops)
			event.Op(gtx.Ops, wheelTag)
			pass.Pop()
			area.Pop()
		}
		call.Add(gtx.Ops)
		return itemDims
	})
	if *pinned && count > 0 && measuredLastHeight > 0 {
		pos = list.Position
		if pos.First == count-1 {
			offset := max(0, measuredLastHeight-gtx.Constraints.Max.Y)
			if pos.Offset != offset {
				list.Position.Offset = offset
				gtx.Execute(op.InvalidateCmd{})
			}
		} else if pos.BeforeEnd && pos.Count > 0 {
			first := max(0, count-pos.Count)
			if pos.First != first {
				list.Position.First = first
				list.Position.Offset = 0
				gtx.Execute(op.InvalidateCmd{})
			}
		}
	}
	if scrollingDown && !list.Position.BeforeEnd && *remainder >= 0 {
		*pinned = true
	}
	return dims
}

// --- LEFT PANE: Task Map / Timeline (grouped by request, always ending in Finished) ---

func (a *App) layoutLeftPane(gtx layout.Context, board *hitl.Board) layout.Dimensions {
	return layout.Stack{}.Layout(gtx,
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			fillRect(gtx, gtx.Constraints.Max, uiPalette.Surface)
			return layout.Dimensions{Size: gtx.Constraints.Max}
		}),
		layout.Stacked(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(a.th, "TASK MAP")
					lbl.Font.Weight = font.Bold
					lbl.Color = uiPalette.TextMuted
					return layout.Inset{Top: unit.Dp(12), Left: unit.Dp(12), Right: unit.Dp(12), Bottom: unit.Dp(8)}.Layout(gtx, lbl.Layout)
				}),
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					if board == nil || len(board.Turns) == 0 {
						lbl := material.Body2(a.th, "Submit a request below to start a task map.")
						lbl.Color = uiPalette.TextMuted
						return layout.Inset{Left: unit.Dp(12), Right: unit.Dp(12)}.Layout(gtx, lbl.Layout)
					}
					return a.layoutSmoothAuxList(gtx, &a.leftList, &a.leftWheelTag, &a.leftWheelRemPx, &a.lastLeftScrollAt, &a.leftPinnedBottom, len(board.Turns), func(gtx layout.Context, idx int) layout.Dimensions {
						tb := board.Turns[idx]
						bot := unit.Dp(6)
						if idx == len(board.Turns)-1 {
							bot = unit.Dp(14)
						}
						return layout.Inset{Left: unit.Dp(12), Right: unit.Dp(12), Bottom: bot}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							return a.layoutTurnGroup(gtx, board, tb)
						})
					})
				}),
			)
		}),
	)
}

func (a *App) layoutTurnGroup(gtx layout.Context, board *hitl.Board, tb *hitl.TurnBoard) layout.Dimensions {
	tClk := a.turnClick(tb.TurnID)
	if tClk.Clicked(gtx) {
		a.collapsedTurns[tb.TurnID] = !a.collapsedTurns[tb.TurnID]
	}
	collapsed := a.collapsedTurns[tb.TurnID]

	var rows []layout.FlexChild
	rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
		return tClk.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			return layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return drawChevron(gtx, !collapsed, uiPalette.TextMuted)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(5)}.Layout),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						title := fmt.Sprintf("Request #%d: %s", tb.TurnID, truncateRunes(tb.UserRequest, 36))
						lbl := material.Caption(a.th, title)
						lbl.Font.Weight = font.Bold
						lbl.Color = uiPalette.Text
						return lbl.Layout(gtx)
					}),
				)
			})
		})
	}))

	if !collapsed {
		for _, task := range tb.Tasks {
			t := task
			key := fmt.Sprintf("%d:%s", tb.TurnID, t.ID)
			clk := a.stepClick(key)
			if clk.Clicked(gtx) {
				if a.selectedTurnID != tb.TurnID || a.selectedStepID != t.ID {
					a.selectStep(tb.TurnID, t.ID, tb.TurnID == board.ActiveTurnID && t.ID == board.ActiveStepID)
					gtx.Execute(op.InvalidateCmd{})
				}
			}
			isSelected := (tb.TurnID == a.selectedTurnID && t.ID == a.selectedStepID)
			isLive := (tb.TurnID == board.ActiveTurnID && t.ID == board.ActiveStepID)

			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return clk.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						bg := color.NRGBA{}
						border := color.NRGBA{}
						if isSelected {
							bg = uiPalette.AccentSoft
							border = uiPalette.Accent
						} else if clk.Hovered() {
							bg = uiPalette.Card
						}
						return fillRoundedCard(gtx, bg, border, unit.Dp(6), unit.Dp(6), func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return layout.Inset{Right: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
										return drawTaskStatusIcon(gtx, a.th, t.Status)
									})
								}),
								layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
									lbl := material.Body2(a.th, t.Title)
									lbl.TextSize = unit.Sp(15)
									lbl.Color = uiPalette.Text
									if t.Status == hitl.TaskPending && !isSelected {
										lbl.Color = uiPalette.TextMuted
									}
									lbl.MaxLines = 2
									return lbl.Layout(gtx)
								}),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									if !isLive {
										return layout.Dimensions{}
									}
									return drawOutlinedPill(gtx, a.th, "LIVE", uiPalette.Good, uiPalette.GoodBg, color.NRGBA{R: 12, G: 60, B: 39, A: 255})
								}),
							)
						})
					})
				})
			}))
		}
	}

	return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

// --- MIDDLE PANE: Largest — Bound to Selected Step + Blocking Cards + Composer ---

func (a *App) layoutMiddlePane(
	gtx layout.Context,
	board *hitl.Board,
	tel engine.Telemetry,
	appP *engine.ApprovalPrompt,
	decP *hitl.DecisionCard,
	tlsP *engine.TLSDowngradePrompt,
) layout.Dimensions {
	var step *hitl.StepSnapshot
	if board != nil {
		step = board.Step(a.selectedTurnID, a.selectedStepID)
	}
	viewingSnapshot := board != nil && (a.selectedTurnID != board.ActiveTurnID || a.selectedStepID != board.ActiveStepID)
	needsInput := appP != nil || decP != nil || tlsP != nil

	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		// Time-travel or waiting-for-input banner when inspecting a past step.
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if !viewingSnapshot {
				return layout.Dimensions{}
			}
			bg, fg := uiPalette.AccentSoft, uiPalette.Accent
			msg := fmt.Sprintf("Viewing snapshot (Turn #%d • %s)", a.selectedTurnID, a.selectedStepID)
			if needsInput {
				bg, fg = uiPalette.WarnBg, uiPalette.Warn
				msg = "Live step is blocked waiting for your input!"
			}
			return layout.Inset{Top: unit.Dp(8), Left: unit.Dp(12), Right: unit.Dp(12)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return fillRoundedCard(gtx, bg, fg, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Spacing: layout.SpaceBetween, Alignment: layout.Middle}.Layout(gtx,
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							lbl := material.Body2(a.th, msg)
							lbl.Color = fg
							lbl.Font.Weight = font.SemiBold
							return lbl.Layout(gtx)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return drawActionButton(gtx, a.th, &a.jumpLiveBtn, "Jump to live", uiPalette.OnSolid, fg)
						}),
					)
				})
			})
		}),

		// Step header (Title + Description).
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Inset{Top: unit.Dp(14), Bottom: unit.Dp(10), Left: unit.Dp(18), Right: unit.Dp(18)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				if step == nil {
					lbl := material.H6(a.th, "ace")
					lbl.Color = uiPalette.Text
					lbl.Font.Weight = font.Bold
					return lbl.Layout(gtx)
				}
				fg, bg := toneColors(string(step.Status))
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
							layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
								lbl := material.H6(a.th, step.Title)
								lbl.Color = uiPalette.Text
								lbl.Font.Weight = font.Bold
								return lbl.Layout(gtx)
							}),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return drawPill(gtx, a.th, strings.ToUpper(string(step.Status)), fg, bg)
							}),
						)
					}),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						if step.Description == "" {
							return layout.Dimensions{}
						}
						lbl := material.Body2(a.th, step.Description)
						lbl.Color = uiPalette.TextMuted
						return layout.Inset{Top: unit.Dp(3)}.Layout(gtx, lbl.Layout)
					}),
				)
			})
		}),
		layout.Rigid(drawDividerH),

		// Main scrollable step body (chronological top-to-bottom stream of reasoning,
		// narrations, visuals, tool chips, decisions, finished quiz, and active blocking gates).
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			var blocks []middleBlock
			add := func(w layout.Widget) { blocks = append(blocks, middleBlock{layout: w}) }
			// contentStart is where the step's own blocks begin, after the
			// request that started the turn.
			contentStart := 0

			if step == nil {
				a.mu.Lock()
				startupErr := a.lastErr
				a.mu.Unlock()
				if startupErr != "" {
					add(func(gtx layout.Context) layout.Dimensions {
						return fillRoundedCard(gtx, uiPalette.DangerBg, uiPalette.Danger, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
							lbl := material.Caption(a.th, "Error: "+startupErr)
							lbl.Color = uiPalette.Danger
							return lbl.Layout(gtx)
						})
					})
				}
				add(func(gtx layout.Context) layout.Dimensions {
					return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(8), unit.Dp(16), func(gtx layout.Context) layout.Dimensions {
						lbl := material.Body2(a.th, fmt.Sprintf("Ready in %s.\nMain: %s (%s) • Reviewer: %s (%s)\nZDR enforced for inference • TLS 1.3 + PQC verified before transmitting credentials.",
							tel.WorkspaceDir, tel.MainModel, tel.MainEffort, tel.ReviewerModel, tel.ReviewerEffort))
						lbl.Color = uiPalette.TextMuted
						return lbl.Layout(gtx)
					})
				})
			} else {
				if req, ok := stepUserRequest(board, step); ok {
					turnID := step.TurnID
					add(func(gtx layout.Context) layout.Dimensions {
						return a.layoutUserRequest(gtx, turnID, req)
					})
					contentStart = len(blocks)
				}
				blocks = append(blocks, a.orderedStepBlocks(step)...)

				// Finished summary + optional comprehension quiz.
				if step.StepID == hitl.FinishedStepID {
					if step.FinishedSummary != "" {
						sum := step.FinishedSummary
						add(func(gtx layout.Context) layout.Dimensions {
							return a.layoutFinishedSummary(gtx, step.TurnID, sum)
						})
					}
					if step.FinishedQuiz != nil && len(step.FinishedQuiz.Questions) > 0 {
						q := *step.FinishedQuiz
						add(func(gtx layout.Context) layout.Dimensions {
							return a.layoutComprehensionQuiz(gtx, step.TurnID, q)
						})
					}
				}
			}

			// Active blocking prompts sit at the chronological live frontier (bottom) and
			// auto-scroll into view once when newly presented.
			var activePromptKey string
			if !viewingSnapshot {
				if tlsP != nil {
					p := *tlsP
					activePromptKey = "tls:" + p.Reason
					add(func(gtx layout.Context) layout.Dimensions {
						return a.layoutTLSDowngradeCard(gtx, p)
					})
				}
				if appP != nil {
					p := appP
					if p.CallSeq > 0 {
						activePromptKey = fmt.Sprintf("app:%d", p.CallSeq)
					} else {
						activePromptKey = fmt.Sprintf("app:%s:%p", p.CallID, p)
					}
					add(func(gtx layout.Context) layout.Dimensions {
						return a.layoutApprovalCard(gtx, p)
					})
				}
				if decP != nil {
					d := decP
					if d.CallSeq > 0 {
						activePromptKey = fmt.Sprintf("dec:%d", d.CallSeq)
					} else {
						activePromptKey = fmt.Sprintf("dec:%s:%p", d.CallID, d)
					}
					add(func(gtx layout.Context) layout.Dimensions {
						return a.layoutDecisionCard(gtx, d)
					})
				}
			}
			if activePromptKey == "" {
				a.lastScrolledPromptKey = ""
			} else if activePromptKey != a.lastScrolledPromptKey && len(blocks) > 0 {
				a.lastScrolledPromptKey = activePromptKey
				a.middlePinnedBottom = true
				a.middleWheelRemPx = 0
				gtx.Execute(op.InvalidateCmd{})
			}

			if step != nil && len(blocks) == contentStart {
				emptyMsg := "No narration or tool activity recorded on this step yet."
				switch step.Status {
				case hitl.TaskPending:
					emptyMsg = "This step is pending and has not started yet."
				case hitl.TaskSkipped:
					emptyMsg = "This step was skipped without tool calls or narration."
				case hitl.TaskDone:
					emptyMsg = "Marked complete with no separate narration or tool calls recorded while this step was active."
				case hitl.TaskActive:
					if !viewingSnapshot && tel.Busy && tel.Phase != "" {
						emptyMsg = fmt.Sprintf("Working on this step (%s)...", tel.Phase)
					}
				}
				msg := emptyMsg
				add(func(gtx layout.Context) layout.Dimensions {
					return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(8), unit.Dp(14), func(gtx layout.Context) layout.Dimensions {
						lbl := material.Body2(a.th, msg)
						lbl.Color = uiPalette.TextMuted
						return lbl.Layout(gtx)
					})
				})
			}
			if progress := tel.CompactionProgress; progress != nil && !viewingSnapshot {
				progressCopy := *progress
				add(func(gtx layout.Context) layout.Dimensions {
					return a.layoutCompactionCard(gtx, progressCopy)
				})
			}

			return a.layoutSmoothMiddleList(gtx, blocks, viewingSnapshot)
		}),
		layout.Rigid(drawDividerH),

		// Composer footer docked cleanly at the bottom of the Middle pane.
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.layoutComposer(gtx, tel)
		}),
	)
}

// requestPreviewLines is how many lines of a long request its block shows
// until it is expanded.
const requestPreviewLines = 12

// requestView is the state of the block showing a turn's request.
type requestView struct {
	toggle   widget.Clickable
	expanded bool
}

// stepUserRequest returns the request that started step's turn if step is
// the turn's first task, whose Middle pane shows it first.
func stepUserRequest(board *hitl.Board, step *hitl.StepSnapshot) (string, bool) {
	if board == nil || step == nil || step.StepID == hitl.FinishedStepID {
		return "", false
	}
	for _, tb := range board.Turns {
		if tb == nil || tb.TurnID != step.TurnID {
			continue
		}
		if len(tb.Tasks) == 0 || tb.Tasks[0].ID != step.StepID || strings.TrimSpace(tb.UserRequest) == "" {
			return "", false
		}
		return tb.UserRequest, true
	}
	return "", false
}

// layoutUserRequest renders the request req that started turn turnID, as
// typed. A long request shows its first requestPreviewLines lines until
// expanded.
func (a *App) layoutUserRequest(gtx layout.Context, turnID int, req string) layout.Dimensions {
	key := fmt.Sprintf("req:%d", turnID)
	rv := getOrInit(a.requestViews, turnID)
	if rv.toggle.Clicked(gtx) {
		rv.expanded = !rv.expanded
	}
	cpClk := a.copyClick(key)
	if cpClk.Clicked(gtx) {
		copyToClipboard(gtx, req)
	}
	sel := a.selectable(key)
	return fillRoundedCard(gtx, uiPalette.AccentSoft, uiPalette.Border, unit.Dp(8), unit.Dp(12), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				lbl := material.Caption(a.th, "YOUR REQUEST")
				lbl.Font.Weight = font.Bold
				lbl.Color = uiPalette.Accent
				return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, lbl.Layout)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				// Tabs are expanded for display (Gio draws a tab as a single
				// space); Copy still copies the original text.
				lbl := material.Body1(a.th, expandTabs(req, mdTabWidth))
				lbl.State = sel
				lbl.TextSize = unit.Sp(16.75)
				lbl.Color = uiPalette.Text
				if !rv.expanded {
					lbl.MaxLines = requestPreviewLines
				}
				return layoutSelectableLabel(gtx, lbl)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							// Laid out after the text, so Truncated reports
							// this frame's layout.
							if !rv.expanded && !sel.Truncated() {
								return layout.Dimensions{}
							}
							label := "Show full request"
							if rv.expanded {
								label = "Show less"
							}
							return drawActionButton(gtx, a.th, &rv.toggle, label, uiPalette.Accent, uiPalette.Card)
						}),
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							return layout.E.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
								return drawActionButton(gtx, a.th, cpClk, "Copy", uiPalette.TextMuted, uiPalette.Card)
							})
						}),
					)
				})
			}),
		)
	})
}

const (
	// middleBarMinor is the width of the Middle scrollbar's indicator and
	// middleBarPad the padding around it, as in material.Scrollbar.
	middleBarMinor = unit.Dp(6)
	middleBarPad   = unit.Dp(2)
	// middleAttachSlop is how close to the end of the Middle pane a downward
	// scroll must come to re-attach auto-follow. Streamed content can grow
	// the pane between frames, so requiring the exact end would let a busy
	// stream keep the user from ever reaching it.
	middleAttachSlop = unit.Dp(48)
	// maxScrollFrameDt bounds the time step, in seconds, of one frame of
	// Middle-pane scroll animation. The bound is loose so that the animation
	// keeps pace with the clock through slow frames instead of stalling and
	// then catching up.
	maxScrollFrameDt = 0.25
)

// layoutSmoothMiddleList renders the Middle pane's block stream with:
//   - a container-edge scrollbar (horizontal padding inside list items,
//     matching 18dp bottom margin on the bottommost block) that maps the
//     scroll position in pixels (see middleScrollbar);
//   - 60/120+ FPS exponential smooth wheel scrolling (positioned below child
//     widgets in the Z-stack so flowchart pan/zoom still receives wheel events);
//   - smooth auto-follow when attached to the bottom, immediate detach on
//     upward scroll/drag, re-attachment when a downward scroll reaches the end,
//     and a floating down-arrow button to glide back to bottom;
//   - the header of an expanded block scrolled past the top kept in view, so
//     the block can be collapsed from anywhere within it.
func (a *App) layoutSmoothMiddleList(gtx layout.Context, blocks []middleBlock, viewingSnapshot bool) layout.Dimensions {
	n := len(blocks)
	listW := max(0, gtx.Constraints.Max.X-gtx.Dp(middleBarMinor+2*middleBarPad))
	viewH := gtx.Constraints.Max.Y
	a.syncMiddleHeights(n, listW)

	if a.scrollBottomBtn.Clicked(gtx) {
		a.middlePinnedBottom = true
		a.middleWheelRemPx = 0
		pos := a.middleList.Position
		if keepWindow := pos.Count + 4; n > keepWindow && pos.First < n-keepWindow {
			a.middleList.Position.First = n - keepWindow
			a.middleList.Position.Offset = 0
		}
		if !viewingSnapshot {
			a.followLive = true
		}
		gtx.Execute(op.InvalidateCmd{})
	}
	if a.stickyBtn.Clicked(gtx) && a.stickyCollapse != nil {
		a.stickyCollapse()
		// Show the collapsed block's header where the sticky header was;
		// attached to the bottom, the pane stays at the bottom instead.
		if !a.middlePinnedBottom && a.stickyIndex < n {
			a.middleList.Position.First = a.stickyIndex
			a.middleList.Position.Offset = 0
		}
		a.middleWheelRemPx = 0
		gtx.Execute(op.InvalidateCmd{})
	}
	a.stickyCollapse = nil

	// Drain wheel/trackpad scroll events from the smooth scroller layer.
	for {
		ev, ok := gtx.Event(pointer.Filter{
			Target:  &a.middleWheelTag,
			Kinds:   pointer.Scroll,
			ScrollY: pointer.ScrollRange{Min: -10_000, Max: 10_000},
		})
		if !ok {
			break
		}
		pe, ok := ev.(pointer.Event)
		if !ok || pe.Kind != pointer.Scroll || pe.Scroll.Y == 0 {
			continue
		}
		if pe.Scroll.Y < 0 {
			// Intentional upward scroll detaches auto-follow immediately.
			a.middlePinnedBottom = false
			if a.middleWheelRemPx > 0 {
				a.middleWheelRemPx = 0
			}
		} else if a.middleWheelRemPx < 0 {
			a.middleWheelRemPx = 0
		}
		a.middleWheelRemPx += float64(pe.Scroll.Y)
	}

	// A scrollbar press or drag positions the list directly.
	if frac, ok := a.middleBar.update(gtx, a.middleBarGeometry(gtx, n, viewH)); ok {
		a.middleWheelRemPx = 0
		if frac < 1 {
			a.middlePinnedBottom = false
		}
		a.scrollMiddleTo(gtx, frac, n, viewH)
	}
	scrollingDown := a.middleWheelRemPx > 0

	now := gtx.Now
	if now.IsZero() {
		now = time.Now()
	}
	animating := false
	stepDt := func() float64 {
		animating = true
		dt := 1.0 / 60.0
		if !a.lastMiddleScrollAt.IsZero() {
			if d := now.Sub(a.lastMiddleScrollAt).Seconds(); d > 0 {
				dt = min(d, maxScrollFrameDt)
			}
		}
		a.lastMiddleScrollAt = now
		return dt
	}

	if math.Abs(a.middleWheelRemPx) >= 0.5 {
		alpha := 1.0 - math.Exp(-24.0*stepDt())
		step := a.middleWheelRemPx * alpha
		if math.Abs(a.middleWheelRemPx) < 2.0 {
			step = a.middleWheelRemPx
		}
		intStep := int(math.Round(step))
		if intStep == 0 {
			if a.middleWheelRemPx > 0 {
				intStep = 1
			} else {
				intStep = -1
			}
		}
		pos := a.middleList.Position
		if intStep > 0 && pos.Count > 0 && pos.First+pos.Count >= n {
			maxDown := -pos.OffsetLast
			if maxDown <= 0 {
				intStep = 0
				a.middleWheelRemPx = 0
			} else if intStep > maxDown {
				intStep = maxDown
				a.middleWheelRemPx = 0
			}
		}
		a.middleList.Position.Offset += intStep
		a.middleWheelRemPx -= float64(intStep)

		pos = a.middleList.Position
		if pos.First == 0 && pos.Offset <= 0 && a.middleWheelRemPx < 0 {
			a.middleList.Position.Offset = 0
			a.middleWheelRemPx = 0
		}
		if !pos.BeforeEnd && a.middleWheelRemPx > 0 {
			a.middleWheelRemPx = 0
		}
		if math.Abs(a.middleWheelRemPx) >= 0.5 {
			gtx.Execute(op.InvalidateCmd{})
		} else {
			a.middleWheelRemPx = 0
			animating = false
		}
	} else {
		a.middleWheelRemPx = 0
		if a.middlePinnedBottom && !a.middleBar.dragging && a.middleList.Position.BeforeEnd && n > 0 {
			pos := a.middleList.Position
			if keepWindow := pos.Count + 6; pos.Count > 0 && n > keepWindow && pos.First < n-keepWindow {
				a.middleList.Position.First = n - (pos.Count + 4)
				a.middleList.Position.Offset = 0
				pos = a.middleList.Position
			}
			remPx := max(0, -pos.OffsetLast)
			avg := a.middleAvgHeight(gtx, n)
			for i := pos.First + pos.Count; i < n; i++ {
				remPx += a.middleHeight(i, avg)
			}
			if remPx > 0 {
				alpha := 1.0 - math.Exp(-18.0*stepDt())
				step := int(math.Ceil(float64(remPx) * alpha))
				minStep := gtx.Dp(unit.Dp(2))
				if minStep < 2 {
					minStep = 2
				}
				if step < minStep {
					step = minStep
				}
				if step > remPx {
					step = remPx
				}
				a.middleList.Position.Offset += step
				gtx.Execute(op.InvalidateCmd{})
			}
		}
	}
	if !animating {
		a.lastMiddleScrollAt = time.Time{}
	}

	preFirst := a.middleList.Position.First
	preOffset := a.middleList.Position.Offset

	return layout.Stack{}.Layout(gtx,
		layout.Stacked(func(gtx layout.Context) layout.Dimensions {
			size := gtx.Constraints.Max
			lgtx := gtx
			lgtx.Constraints.Max.X = listW
			lgtx.Constraints.Min.X = min(lgtx.Constraints.Min.X, listW)
			a.middleList.Layout(lgtx, n, func(gtx layout.Context, idx int) layout.Dimensions {
				m := op.Record(gtx.Ops)
				itemDims := middleItemInset(idx, n).Layout(gtx, blocks[idx].layout)
				itemCall := m.Stop()

				if itemDims.Size.X > 0 && itemDims.Size.Y > 0 {
					area := clip.Rect{Max: itemDims.Size}.Push(gtx.Ops)
					pass := pointer.PassOp{}.Push(gtx.Ops)
					event.Op(gtx.Ops, &a.middleWheelTag)
					pass.Pop()
					area.Pop()
				}
				itemCall.Add(gtx.Ops)
				a.middleHeights[idx] = itemDims.Size.Y
				return itemDims
			})

			after := a.middleList.Position
			if after.OffsetLast > 0 && (after.First > 0 || after.Offset > 0) {
				if after.First == 0 && after.Offset < after.OffsetLast {
					a.middleList.Position.Offset = 0
				} else {
					a.middleList.Position.Offset -= after.OffsetLast
				}
				gtx.Execute(op.InvalidateCmd{})
			}
			// Measure every block when the scrollbar asks to, and while the
			// pointer is on the bar whenever a block has no height yet (it
			// is new, or the step or width changed). This runs after the
			// list, so the blocks have handled this frame's input, and the
			// bar below is drawn with the measured heights.
			if a.middleBar.measure || (a.middleBar.overBar && slices.Contains(a.middleHeights, 0)) {
				a.middleBar.measure = false
				a.measureMiddleBlocks(lgtx, blocks)
			}
			movedUp := after.First < preFirst || (after.First == preFirst && after.Offset < preOffset)
			// The end counts as reached within middleAttachSlop of it when
			// scrolling down, since the stream may have grown the content
			// since the scroll step was computed.
			nearEnd := !after.BeforeEnd || (after.First+after.Count >= n && -after.OffsetLast <= gtx.Dp(middleAttachSlop))
			switch {
			case a.middleBar.dragging:
			case movedUp && after.BeforeEnd:
				a.middlePinnedBottom = false
				// Upward wheel momentum continues: moving into an earlier
				// block renumbers First, which is not a reason to stop.
				if a.middleWheelRemPx > 0 {
					a.middleWheelRemPx = 0
				}
			case viewingSnapshot:
			case !after.BeforeEnd && a.middleWheelRemPx >= 0, scrollingDown && nearEnd:
				a.middlePinnedBottom = true
			}
			if a.middlePinnedBottom && !a.middleBar.dragging && after.BeforeEnd {
				gtx.Execute(op.InvalidateCmd{})
			}
			return layout.Dimensions{Size: size}
		}),
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			a.layoutMiddleBar(gtx, a.middleBarGeometry(gtx, n, viewH), listW)
			a.layoutMiddleSticky(gtx, blocks, listW)
			return layout.Dimensions{}
		}),
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			if a.middlePinnedBottom || !a.middleList.Position.BeforeEnd {
				return layout.Dimensions{}
			}
			return layout.SE.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Right: unit.Dp(24), Bottom: unit.Dp(18)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return drawScrollToBottomButton(gtx, &a.scrollBottomBtn)
				})
			})
		}),
	)
}

// middleItemPads returns the vertical padding around block idx of the n
// Middle-pane blocks.
func middleItemPads(idx, n int) (top, bottom unit.Dp) {
	top, bottom = unit.Dp(6), unit.Dp(6)
	if idx == 0 {
		top = unit.Dp(14)
	}
	if idx == n-1 {
		bottom = unit.Dp(18)
	}
	return top, bottom
}

// middleItemInset returns the inset around block idx of the n Middle-pane
// blocks.
func middleItemInset(idx, n int) layout.Inset {
	top, bottom := middleItemPads(idx, n)
	return layout.Inset{Top: top, Bottom: bottom, Left: unit.Dp(18), Right: unit.Dp(18)}
}

// measureMiddleBlocks records the height of every Middle-pane block that the
// list did not just lay out, by laying it out once more with input disabled
// and discarding what it draws. gtx is the list's context. With every height
// measured, the scrollbar maps positions exactly instead of through estimates
// that change as blocks come into view, which would move the content
// unevenly, and even backwards, under a steady drag. Since this lays out the
// whole step, it runs only while the scrollbar is in use (see
// layoutSmoothMiddleList), not on every frame.
func (a *App) measureMiddleBlocks(gtx layout.Context, blocks []middleBlock) {
	pos := a.middleList.Position
	mgtx := gtx
	mgtx.Ops = &a.middleMeasureOps
	mgtx.Source = gtx.Source.Disabled()
	// The main-axis constraints layout.List gives its children.
	mgtx.Constraints.Min.Y = 0
	mgtx.Constraints.Max.Y = 1e6
	for i, b := range blocks {
		if i >= len(a.middleHeights) {
			break
		}
		if i >= pos.First && i < pos.First+pos.Count {
			continue
		}
		a.middleMeasureOps.Reset()
		a.middleHeights[i] = middleItemInset(i, len(blocks)).Layout(mgtx, b.layout).Size.Y
	}
	a.middleMeasureOps.Reset()
}

// syncMiddleHeights sizes the block height cache for n blocks laid out at
// width, dropping every measurement when the width changed.
func (a *App) syncMiddleHeights(n, width int) {
	if width != a.middleHeightsW {
		a.middleHeightsW = width
		clear(a.middleHeights)
	}
	if len(a.middleHeights) > n {
		a.middleHeights = a.middleHeights[:n]
	}
	if k := n - len(a.middleHeights); k > 0 {
		a.middleHeights = append(a.middleHeights, make([]int, k)...)
	}
}

// middleAvgHeight returns the average measured height of the first n
// Middle-pane blocks, or a typical block height when none is measured.
func (a *App) middleAvgHeight(gtx layout.Context, n int) int {
	sum, known := 0, 0
	for _, h := range a.middleHeights[:min(n, len(a.middleHeights))] {
		if h > 0 {
			sum += h
			known++
		}
	}
	if known == 0 {
		return gtx.Dp(unit.Dp(72))
	}
	return sum / known
}

// middleHeight returns block i's measured height, or avg if it has none.
func (a *App) middleHeight(i, avg int) int {
	if i < len(a.middleHeights) && a.middleHeights[i] > 0 {
		return a.middleHeights[i]
	}
	return avg
}

// middleExtent estimates the height of all n Middle-pane blocks and how far
// the pane is scrolled down into them, in pixels. Unmeasured blocks count at
// the average measured height.
func (a *App) middleExtent(gtx layout.Context, n int) (total, top int) {
	avg := a.middleAvgHeight(gtx, n)
	first := min(a.middleList.Position.First, n)
	for i := range n {
		h := a.middleHeight(i, avg)
		if i < first {
			top += h
		}
		total += h
	}
	return total, top + a.middleList.Position.Offset
}

// scrollMiddleTo scrolls the Middle list so that the fraction frac of the
// content's scrollable height lies above the pane; 1 scrolls to the end.
func (a *App) scrollMiddleTo(gtx layout.Context, frac float32, n, viewH int) {
	if n == 0 {
		return
	}
	total, _ := a.middleExtent(gtx, n)
	top := int(math.Round(float64(frac) * float64(max(total-viewH, 0))))
	if frac >= 1 {
		// Past the last block: the list stops at its end, which the
		// estimate may place too high.
		top = total
	}
	avg := a.middleAvgHeight(gtx, n)
	i := 0
	for ; i < n-1; i++ {
		h := a.middleHeight(i, avg)
		if top < h {
			break
		}
		top -= h
	}
	a.middleList.Position.First = i
	a.middleList.Position.Offset = top
}

// middleScrollbar is the Middle pane's scrollbar. The pane's blocks range
// from one line to thousands of pixels tall, so the scrollbar maps the scroll
// position in pixels, through the measured block heights, rather than in rows
// as material.Scrollbar does; and it positions the list from where the
// pointer is rather than by how far it moved, so a dragged indicator stays
// under the pointer. When the pointer reaches the bar or presses it, every
// block is measured (see measureMiddleBlocks), so a drag maps exactly.
type middleScrollbar struct {
	drag     gesture.Drag
	hover    gesture.Hover // over the indicator
	hovered  bool
	dragging bool
	grab     float32 // pointer offset from the indicator's top, in pixels
	frac     float32 // scroll fraction the press or drag asks for
	// thumb is the indicator's length when the drag began; it is kept while
	// dragging, since the heights it comes from can still change (a block
	// that is streaming, or every block when a press measures them).
	thumb int
	// barHover tracks the pointer over the whole bar; overBar is its state.
	barHover gesture.Hover
	overBar  bool
	// measure asks layoutSmoothMiddleList to measure every block this frame.
	measure bool
}

// barGeometry is the layout of the Middle scrollbar, in pixels.
type barGeometry struct {
	scrollable bool
	pad        int     // padding at each end of the track
	track      int     // length of the track between the paddings
	thumb      int     // length of the indicator
	frac       float32 // scroll fraction: 0 at the top, 1 at the end
}

// middleBarGeometry lays out the Middle scrollbar along a viewH-pixel pane
// showing n blocks at the list's current position.
func (a *App) middleBarGeometry(gtx layout.Context, n, viewH int) barGeometry {
	pad := gtx.Dp(middleBarPad)
	g := barGeometry{pad: pad, track: viewH - 2*pad}
	pos := a.middleList.Position
	atTop := pos.First == 0 && pos.Offset <= 0
	if n == 0 || g.track <= 0 || (atTop && !pos.BeforeEnd) {
		// Everything fits.
		return g
	}
	g.scrollable = true
	total, top := a.middleExtent(gtx, n)
	total = max(total, viewH+1)
	switch {
	case a.middleBar.dragging:
		g.frac = a.middleBar.frac
	case !pos.BeforeEnd:
		g.frac = 1
	case atTop:
		g.frac = 0
	default:
		g.frac = min(max(float32(top)/float32(total-viewH), 0), 1)
	}
	thumb := int(float32(g.track) * float32(viewH) / float32(total))
	if a.middleBar.dragging {
		thumb = a.middleBar.thumb
	}
	g.thumb = min(max(thumb, gtx.Dp(a.th.FingerSize)), g.track)
	return g
}

// update handles input on the scrollbar laid out last frame with geometry g.
// It reports the scroll fraction that a press or drag asks for, if any. A
// press on the track off the indicator centers the indicator there.
func (sb *middleScrollbar) update(gtx layout.Context, g barGeometry) (float32, bool) {
	sb.hovered = sb.hover.Update(gtx.Source)
	over := sb.barHover.Update(gtx.Source)
	if over && !sb.overBar {
		// Measure as the pointer arrives, so that a press then starts from
		// exact geometry.
		sb.measure = true
	}
	sb.overBar = over
	moved := false
	for {
		ev, ok := sb.drag.Update(gtx.Metric, gtx.Source, gesture.Vertical)
		if !ok {
			break
		}
		y := ev.Position.Y - float32(g.pad)
		switch ev.Kind {
		case pointer.Press:
			if !g.scrollable {
				continue
			}
			// A touch press arrives without hovering first; measuring again
			// also catches blocks that changed size off screen.
			sb.measure = true
			sb.dragging = true
			sb.thumb = g.thumb
			sb.grab = y - g.frac*float32(g.track-g.thumb)
			if sb.grab < 0 || sb.grab > float32(g.thumb) {
				sb.grab = float32(g.thumb) / 2
			}
		case pointer.Drag:
			if !sb.dragging {
				continue
			}
		default: // pointer.Release or pointer.Cancel
			sb.dragging = false
			continue
		}
		travel := float32(g.track - g.thumb)
		if travel <= 0 {
			continue
		}
		sb.frac = min(max((y-sb.grab)/travel, 0), 1)
		moved = true
	}
	return sb.frac, moved
}

// layoutMiddleBar draws the Middle scrollbar with geometry g in the pane's
// columns from x to its right edge, and registers its input areas.
func (a *App) layoutMiddleBar(gtx layout.Context, g barGeometry, x int) {
	if !g.scrollable {
		return
	}
	sb := &a.middleBar
	size := image.Pt(gtx.Constraints.Max.X-x, gtx.Constraints.Max.Y)
	defer op.Offset(image.Pt(x, 0)).Push(gtx.Ops).Pop()

	area := clip.Rect{Max: size}.Push(gtx.Ops)
	sb.drag.Add(gtx.Ops)
	// The wheel scrolls the pane over its scrollbar too.
	pass := pointer.PassOp{}.Push(gtx.Ops)
	event.Op(gtx.Ops, &a.middleWheelTag)
	sb.barHover.Add(gtx.Ops)
	pass.Pop()
	area.Pop()

	minor := gtx.Dp(middleBarPad)
	top := g.pad + int(math.Round(float64(g.frac)*float64(g.track-g.thumb)))
	thumb := image.Rect(minor, top, size.X-minor, top+g.thumb)
	col := a.th.Palette.Fg
	col.A = 150
	if sb.hovered || sb.dragging {
		col.A = 200
	}
	paint.FillShape(gtx.Ops, col, clip.UniformRRect(thumb, thumb.Dx()/2).Op(gtx.Ops))
	hover := clip.Rect(thumb).Push(gtx.Ops)
	pass = pointer.PassOp{}.Push(gtx.Ops)
	sb.hover.Add(gtx.Ops)
	pass.Pop()
	hover.Pop()
}

// middleBlock is one block of the Middle pane's stream.
type middleBlock struct {
	layout layout.Widget
	// sticky, when set, returns the block's header while the block is
	// expanded, so that layoutMiddleSticky can keep it in view.
	sticky func() (stickyHeader, bool)
}

// stickyHeader is the header row of an expanded block, its card colors, and
// the action that collapses the block.
type stickyHeader struct {
	bg, border color.NRGBA
	row        layout.Widget
	collapse   func()
}

// layoutMiddleSticky keeps the header of an expanded block in view at the top
// of the Middle pane while the block's own header is scrolled out of it, as a
// click target that collapses the block. listW is the width of the list.
func (a *App) layoutMiddleSticky(gtx layout.Context, blocks []middleBlock, listW int) {
	pos := a.middleList.Position
	i := pos.First
	if i < 0 || i >= len(blocks) || i >= len(a.middleHeights) || blocks[i].sticky == nil {
		return
	}
	sh, ok := blocks[i].sticky()
	if !ok {
		return
	}
	topPad, botPad := middleItemPads(i, len(blocks))
	// visible is how much of the block's card is still in view.
	visible := a.middleHeights[i] - gtx.Dp(botPad) - pos.Offset
	if pos.Offset <= gtx.Dp(topPad) || visible <= 0 {
		return
	}
	inset := gtx.Dp(unit.Dp(18))
	cgtx := gtx
	cgtx.Constraints = layout.Constraints{
		Min: image.Pt(max(0, listW-2*inset), 0),
		Max: image.Pt(max(0, listW-2*inset), gtx.Constraints.Max.Y),
	}
	m := op.Record(gtx.Ops)
	dims := a.stickyBtn.Layout(cgtx, func(gtx layout.Context) layout.Dimensions {
		return fillStickyCard(gtx, sh.bg, sh.border, unit.Dp(8), sh.row)
	})
	call := m.Stop()

	// Clip to the Middle pane so the header slides cleanly behind its top edge
	// as its block leaves, rather than bleeding over the step header above it.
	defer clip.Rect{Max: image.Pt(listW, gtx.Constraints.Max.Y)}.Push(gtx.Ops).Pop()
	// The header leaves with the end of its block rather than covering the
	// block after it.
	defer op.Offset(image.Pt(inset, min(0, visible-dims.Size.Y))).Push(gtx.Ops).Pop()
	call.Add(gtx.Ops)
	area := clip.Rect{Max: dims.Size}.Push(gtx.Ops)
	pass := pointer.PassOp{}.Push(gtx.Ops)
	event.Op(gtx.Ops, &a.middleWheelTag)
	pass.Pop()
	area.Pop()
	a.stickyCollapse = sh.collapse
	a.stickyIndex = i
}

type orderedStepItem struct {
	hasOrder bool
	order    int
	seq      int
	kind     string // for testing/inspection
	widget   layout.Widget
	sticky   func() (stickyHeader, bool) // see middleBlock
}

// orderedStepBlocks interleaves reasoning traces, narrations, visual panels, tool
// cards, and submitted decisions in strict chronological order top-to-bottom.
func (a *App) orderedStepBlocks(step *hitl.StepSnapshot) []middleBlock {
	ordered := a.collectOrderedStepItems(step)
	out := make([]middleBlock, len(ordered))
	for i, item := range ordered {
		out[i] = middleBlock{layout: item.widget, sticky: item.sticky}
	}
	return out
}

func (a *App) collectOrderedStepItems(step *hitl.StepSnapshot) []orderedStepItem {
	if step == nil {
		return nil
	}
	total := len(step.Narrations) + len(step.Visuals) + len(step.Tools) + len(step.Decisions)
	items := make([]orderedStepItem, 0, total)
	seq := 0

	for i, nar := range step.Narrations {
		idx, n := i, nar
		nk := narrationKey{turn: step.TurnID, step: step.StepID}
		if n.Order > 0 {
			nk.order = n.Order
		} else {
			nk.index = idx
		}
		seq++
		item := orderedStepItem{
			hasOrder: n.Order > 0,
			order:    n.Order,
			seq:      seq,
			kind:     fmt.Sprintf("%s#%d", n.Kind, idx),
			widget: func(gtx layout.Context) layout.Dimensions {
				return a.layoutNarrationBlock(gtx, nk, n)
			},
		}
		if n.Kind == "reasoning" {
			item.sticky = func() (stickyHeader, bool) {
				if a.reasoningMode(nk, n) != reasonFull {
					return stickyHeader{}, false
				}
				return stickyHeader{
					bg:     uiPalette.VioletBg,
					border: uiPalette.Violet,
					row: func(gtx layout.Context) layout.Dimensions {
						return a.reasoningHeader(gtx, reasonFull)
					},
					collapse: func() { a.setReasoningExpanded(nk, n, false) },
				}, true
			}
		}
		items = append(items, item)
	}
	for _, vis := range step.Visuals {
		v := vis
		scopeKey := stepPanelScopeKey(step.TurnID, step.StepID, v.ID)
		seq++
		items = append(items, orderedStepItem{
			hasOrder: v.Order > 0,
			order:    v.Order,
			seq:      seq,
			kind:     "visual:" + v.ID,
			widget: func(gtx layout.Context) layout.Dimensions {
				return a.layoutVisualPanel(gtx, scopeKey, v, false)
			},
		})
	}
	for _, tc := range step.Tools {
		c := tc
		ck := newToolCardKey(step.TurnID, step.StepID, c)
		seq++
		items = append(items, orderedStepItem{
			hasOrder: c.Order > 0,
			order:    c.Order,
			seq:      seq,
			kind:     "tool:" + c.CallID,
			widget: func(gtx layout.Context) layout.Dimensions {
				return a.layoutToolCard(gtx, ck, c)
			},
			sticky: func() (stickyHeader, bool) {
				if !a.isToolExpanded(ck, c) {
					return stickyHeader{}, false
				}
				return stickyHeader{
					bg:     uiPalette.Card,
					border: uiPalette.Border,
					row: func(gtx layout.Context) layout.Dimensions {
						return a.toolCardHeader(gtx, c, true)
					},
					collapse: func() { a.toolExpanded[ck] = false },
				}, true
			},
		})
	}
	for _, dc := range step.Decisions {
		if !dc.Submitted {
			continue
		}
		d := dc
		seq++
		items = append(items, orderedStepItem{
			hasOrder: d.Order > 0,
			order:    d.Order,
			seq:      seq,
			kind:     "decision:" + d.CallID,
			widget: func(gtx layout.Context) layout.Dimensions {
				return a.layoutSubmittedDecisionSummary(gtx, d)
			},
		})
	}

	sort.SliceStable(items, func(i, j int) bool {
		x, y := items[i], items[j]
		if x.hasOrder && y.hasOrder {
			if x.order != y.order {
				return x.order < y.order
			}
			return x.seq < y.seq
		}
		if x.hasOrder != y.hasOrder {
			return !x.hasOrder
		}
		return x.seq < y.seq
	})
	return items
}

// reasonMode is how a reasoning trace is shown.
type reasonMode uint8

const (
	reasonCollapsed reasonMode = iota
	// reasonLive shows the newest lines of a trace that is still streaming,
	// in a box at most liveReasoningMaxHeight tall.
	reasonLive
	reasonFull
)

const (
	// liveReasoningMaxHeight bounds the box of a live reasoning trace.
	liveReasoningMaxHeight = unit.Dp(200)
	// liveReasoningTailBytes is about how much of the end of a live
	// reasoning trace is rendered, since its box shows only the last lines.
	liveReasoningTailBytes = 4096
)

// reasonToggle is the user's last choice to expand or collapse a reasoning
// trace, with the trace's leading text at the time (see reasoningAnchor).
type reasonToggle struct {
	anchor   string
	expanded bool
}

// reasoningMode returns how the reasoning trace n under key nk is shown: as
// the user last chose, or else live while it streams and collapsed once it is
// complete. A choice is remembered with the trace's leading non-whitespace
// text, so formatting changes on EventItemDone (trimming leading whitespace
// or joining summary parts with blank lines) keep it, while a different trace
// that inherits the key after step migration does not.
func (a *App) reasoningMode(nk narrationKey, n hitl.NarrationEntry) reasonMode {
	if tg, ok := a.reasonToggled[nk]; ok && matchesReasoningAnchor(n.Text, tg.anchor) {
		if tg.expanded {
			return reasonFull
		}
		return reasonCollapsed
	}
	if n.Streaming {
		return reasonLive
	}
	return reasonCollapsed
}

// setReasoningExpanded records the user's choice to expand or collapse the
// reasoning trace n under key nk.
func (a *App) setReasoningExpanded(nk narrationKey, n hitl.NarrationEntry, expanded bool) {
	if !expanded && !n.Streaming {
		// A complete trace is collapsed anyway.
		delete(a.reasonToggled, nk)
		return
	}
	a.reasonToggled[nk] = reasonToggle{anchor: reasoningAnchor(n.Text), expanded: expanded}
}

// reasoningHeader lays out the header row of a reasoning trace shown in mode.
func (a *App) reasoningHeader(gtx layout.Context, mode reasonMode) layout.Dimensions {
	label := "Reasoning trace (click to expand)"
	switch mode {
	case reasonLive:
		label = "Thinking…"
	case reasonFull:
		label = "Reasoning trace"
	}
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return drawChevron(gtx, mode != reasonCollapsed, uiPalette.Violet)
		}),
		layout.Rigid(layout.Spacer{Width: unit.Dp(5)}.Layout),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			lbl := material.Caption(a.th, label)
			lbl.Color = uiPalette.Violet
			lbl.Font.Weight = font.SemiBold
			return lbl.Layout(gtx)
		}),
	)
}

// reasoningTail returns the part of a live reasoning trace to render: the
// paragraphs within about its last liveReasoningTailBytes, or all of it when
// the cut could fall inside a fenced code block.
func reasoningTail(s string) string {
	if len(s) <= liveReasoningTailBytes {
		return s
	}
	from := len(s) - liveReasoningTailBytes
	cut := strings.Index(s[from:], "\n\n")
	if cut < 0 {
		return s
	}
	cut += from + 2
	if strings.Count(s[:cut], "```")%2 != 0 || strings.Count(s[:cut], "~~~")%2 != 0 {
		return s
	}
	return s[cut:]
}

// layoutTail lays out w at its natural height, up to maxH pixels. Taller
// content shows only its last maxH pixels, fading into bg at the top edge.
func layoutTail(gtx layout.Context, maxH int, bg color.NRGBA, w layout.Widget) layout.Dimensions {
	cgtx := gtx
	cgtx.Constraints.Min.Y = 0
	cgtx.Constraints.Max.Y = 1 << 24
	m := op.Record(gtx.Ops)
	dims := w(cgtx)
	call := m.Stop()
	if dims.Size.Y <= maxH {
		call.Add(gtx.Ops)
		return dims
	}
	size := image.Pt(max(dims.Size.X, gtx.Constraints.Min.X), maxH)
	defer clip.Rect{Max: size}.Push(gtx.Ops).Pop()
	off := op.Offset(image.Pt(0, maxH-dims.Size.Y)).Push(gtx.Ops)
	call.Add(gtx.Ops)
	off.Pop()

	fade := min(maxH/4, gtx.Dp(unit.Dp(28)))
	transparent := bg
	transparent.A = 0
	paint.LinearGradientOp{
		Stop1:  f32.Pt(0, 0),
		Color1: bg,
		Stop2:  f32.Pt(0, float32(fade)),
		Color2: transparent,
	}.Add(gtx.Ops)
	fadeArea := clip.Rect{Max: image.Pt(size.X, fade)}.Push(gtx.Ops)
	paint.PaintOp{}.Add(gtx.Ops)
	fadeArea.Pop()
	return layout.Dimensions{Size: size}
}

func (a *App) layoutNarrationBlock(gtx layout.Context, nk narrationKey, n hitl.NarrationEntry) layout.Dimensions {
	key := nk.String()
	if n.Kind == "reasoning" {
		clk := a.reasonToggleClick(nk)
		mode := a.reasoningMode(nk, n)
		if clk.Clicked(gtx) {
			// A click opens a collapsed trace in full and collapses a live
			// or open one.
			open := mode == reasonCollapsed
			a.setReasoningExpanded(nk, n, open)
			mode = reasonCollapsed
			if open {
				mode = reasonFull
			}
		}
		return fillRoundedCard(gtx, uiPalette.VioletBg, uiPalette.Violet, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
			header := layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return clk.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return a.reasoningHeader(gtx, mode)
				})
			})
			if mode == reasonCollapsed || strings.TrimSpace(n.Text) == "" {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx, header)
			}
			th := a.mdTheme(mdThemeOpts{
				BaseSize:  unit.Sp(15.5),
				TextColor: uiPalette.TextMuted,
				MutedCol:  uiPalette.TextMuted,
				CodeBg:    uiPalette.Card,
			})
			body := func(gtx layout.Context) layout.Dimensions {
				if mode == reasonLive {
					return layoutTail(gtx, gtx.Dp(liveReasoningMaxHeight), uiPalette.VioletBg, func(gtx layout.Context) layout.Dimensions {
						return a.layoutMarkdown(gtx, "reason-live:"+key, reasoningTail(n.Text), th)
					})
				}
				return a.layoutMarkdown(gtx, "reason:"+key, n.Text, th)
			}
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, header,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, body)
				}),
			)
		})
	}

	if n.Kind == "notice" || n.Kind == "compaction" {
		fg, bg := uiPalette.Accent, uiPalette.AccentSoft
		if strings.HasPrefix(n.Text, "Error:") {
			fg, bg = uiPalette.Danger, uiPalette.DangerBg
		}
		return fillRoundedCard(gtx, bg, fg, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
			lbl := material.Caption(a.th, n.Text)
			lbl.Color = fg
			return lbl.Layout(gtx)
		})
	}

	// Standard transparent narration block (rendered Markdown + Copy button).
	cpClk := a.copyClick("nar:" + key)
	if cpClk.Clicked(gtx) {
		copyToClipboard(gtx, n.Text)
	}
	return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(8), unit.Dp(12), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.layoutMarkdown(gtx, "nar:"+key, n.Text, a.mdTheme(defaultMDTheme()))
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return layout.E.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return drawActionButton(gtx, a.th, cpClk, "Copy", uiPalette.TextMuted, uiPalette.CardAlt)
					})
				})
			}),
		)
	})
}

func (a *App) isToolExpanded(key toolCardKey, tc hitl.ToolCard) bool {
	if exp, exists := a.toolExpanded[key]; exists {
		return exp
	}
	return tc.ToolName == "view_attachment" && len(tc.ImageBytes) > 0
}

// toolImageKey identifies a tool card's decoded inline image in the preview
// cache.
type toolImageKey struct {
	card    toolCardKey
	byteLen int
}

// toolImagePreview returns the inline preview for a view_attachment card's
// image bytes, starting a background decode on first use. It never decodes on
// the calling (UI) goroutine.
func (a *App) toolImagePreview(key toolCardKey, raw []byte) *cachedPreview {
	if len(raw) == 0 {
		return nil
	}
	return a.requestPreview(toolImageKey{card: key, byteLen: len(raw)}, func() decodedPreview {
		return decodePreviewImage(raw, maxPreviewSide)
	})
}

func (a *App) layoutToolCard(gtx layout.Context, key toolCardKey, tc hitl.ToolCard) layout.Dimensions {
	clk := a.toolClick(key)
	expanded := a.isToolExpanded(key, tc)
	if clk.Clicked(gtx) {
		expanded = !expanded
		a.toolExpanded[key] = expanded
	}
	viaExa := serverToolViaExa(tc)

	return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
		var rows []layout.FlexChild
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return clk.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return a.toolCardHeader(gtx, tc, expanded)
			})
		}))

		if expanded {
			var preview *cachedPreview
			if tc.ToolName == "view_attachment" && len(tc.ImageBytes) > 0 {
				preview = a.toolImagePreview(key, tc.ImageBytes)
			}
			if preview != nil {
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return fillRoundedCard(gtx, uiPalette.Bg, uiPalette.Border, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
							return a.layoutToolImagePreview(gtx, tc, preview)
						})
					})
				}))
			}
			if tc.Arguments != "" {
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return fillRoundedCard(gtx, uiPalette.CardAlt, uiPalette.Border, unit.Dp(5), unit.Dp(7), func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									lbl := material.Caption(a.th, "ARGUMENTS")
									lbl.Font.Weight = font.SemiBold
									lbl.Color = uiPalette.TextMuted
									return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, lbl.Layout)
								}),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									lbl := material.Caption(a.th, escapeInvisibleRunes(tc.Arguments))
									lbl.State = a.selectable("tool-arguments:" + key.String())
									lbl.Font.Typeface = fonts.MonoTypeface
									lbl.TextSize = unit.Sp(13.5)
									lbl.Color = uiPalette.Text
									return layoutSelectableLabel(gtx, lbl)
								}),
							)
						})
					})
				}))
			}
			if tc.ReviewerVerdict != "" || tc.ReviewerReason != "" || tc.ReviewerSuggestedFix != "" {
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return fillRoundedCard(gtx, uiPalette.CardAlt, uiPalette.Border, unit.Dp(5), unit.Dp(7), func(gtx layout.Context) layout.Dimensions {
							var reviewerRows []layout.FlexChild
							reviewerRows = append(reviewerRows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								title := "REVIEWER"
								if tc.ReviewerVerdict != "" {
									title += " • " + strings.ToUpper(tc.ReviewerVerdict)
								}
								lbl := material.Caption(a.th, title)
								lbl.Font.Weight = font.SemiBold
								lbl.Color = uiPalette.TextMuted
								return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, lbl.Layout)
							}))
							if tc.ReviewerReason != "" {
								reason := tc.ReviewerReason
								reviewerRows = append(reviewerRows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									lbl := material.Body2(a.th, escapeInvisibleRunes(reason))
									lbl.Color = uiPalette.Text
									return lbl.Layout(gtx)
								}))
							}
							if tc.ReviewerSuggestedFix != "" {
								fix := tc.ReviewerSuggestedFix
								reviewerRows = append(reviewerRows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return layout.Inset{Top: unit.Dp(4)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
										lbl := material.Body2(a.th, "Suggested fix: "+escapeInvisibleRunes(fix))
										lbl.Color = uiPalette.Text
										return lbl.Layout(gtx)
									})
								}))
							}
							return layout.Flex{Axis: layout.Vertical}.Layout(gtx, reviewerRows...)
						})
					})
				}))
			}
			if viaExa {
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						lbl := material.Caption(a.th, exaPrivacyNote)
						lbl.Color = uiPalette.TextMuted
						return lbl.Layout(gtx)
					})
				}))
			}
			infoParts := []string{"status: " + tc.Status}
			if tc.ToolName == "shell" && tc.Executed && tc.Status != "running" {
				infoParts = append(infoParts, fmt.Sprintf("exit: %d", tc.ExitCode))
				infoParts = append(infoParts, "duration: "+formatDur(time.Duration(tc.DurationMillis)*time.Millisecond))
			}
			if tc.Truncated || tc.HasSpill {
				infoParts = append(infoParts, "output truncated")
			}
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return fillRoundedCard(gtx, uiPalette.CardAlt, uiPalette.Border, unit.Dp(5), unit.Dp(7), func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								lbl := material.Caption(a.th, "OUTPUT INFO")
								lbl.Font.Weight = font.SemiBold
								lbl.Color = uiPalette.TextMuted
								return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, lbl.Layout)
							}),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								lbl := material.Caption(a.th, strings.Join(infoParts, "  •  "))
								lbl.Font.Typeface = fonts.MonoTypeface
								lbl.Color = uiPalette.Text
								return lbl.Layout(gtx)
							}),
						)
					})
				})
			}))
			// The text output is replaced by the image preview while it decodes
			// or displays, and shown again if the preview fails.
			showTextOutput := (tc.Output != "" || tc.HasSpill) && (preview == nil || preview.state == previewFailed)
			if showTextOutput {
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(a.th, "RAW OUTPUT")
					lbl.Font.Weight = font.SemiBold
					lbl.Color = uiPalette.TextMuted
					return layout.Inset{Top: unit.Dp(7)}.Layout(gtx, lbl.Layout)
				}))
				rows = append(rows, a.toolOutputRow(gtx, key, tc))
			}
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

// toolCardHeader lays out the header row of a tool card: its disclosure
// chevron, tool name, summary, and pills.
func (a *App) toolCardHeader(gtx layout.Context, tc hitl.ToolCard, expanded bool) layout.Dimensions {
	stFg, stBg := toneColors(tc.Status)
	name := tc.ToolName
	if tc.ServerSide {
		name = strings.TrimPrefix(name, "openrouter:")
	}
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return drawChevron(gtx, expanded, uiPalette.Accent)
		}),
		layout.Rigid(layout.Spacer{Width: unit.Dp(5)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			lbl := material.Caption(a.th, escapeInvisibleRunes(name))
			lbl.Font.Typeface = fonts.MonoTypeface
			lbl.Font.Weight = font.Bold
			lbl.Color = uiPalette.Accent
			return layout.Inset{Right: unit.Dp(8)}.Layout(gtx, lbl.Layout)
		}),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			// The summary is usually the command awaiting approval, so it
			// gets the same escaping as the approval card.
			lbl := material.Caption(a.th, escapeInvisibleRunes(tc.Summary))
			lbl.Font.Typeface = fonts.MonoTypeface
			lbl.Color = uiPalette.Text
			lbl.MaxLines = 1
			return lbl.Layout(gtx)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if !serverToolViaExa(tc) {
				return layout.Dimensions{}
			}
			return layout.Inset{Left: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return drawPill(gtx, a.th, "via Exa", uiPalette.TextMuted, uiPalette.CardAlt)
			})
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if tc.ReviewerVerdict == "" {
				return layout.Dimensions{}
			}
			rfg, rbg := toneColors(tc.ReviewerVerdict)
			return layout.Inset{Left: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return drawPill(gtx, a.th, "rev:"+tc.ReviewerVerdict, rfg, rbg)
			})
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Inset{Left: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return drawPill(gtx, a.th, tc.Status, stFg, stBg)
			})
		}),
	)
}

// exaPrivacyNote is the caption of an expanded web search or fetch card.
const exaPrivacyNote = "Runs on OpenRouter through Exa. ace's zero-data-retention setting covers model inference, not web searches or fetches."

// serverToolViaExa reports whether tc is a web search or fetch that
// OpenRouter ran through Exa (see provider.DefaultServerTools).
func serverToolViaExa(tc hitl.ToolCard) bool {
	return tc.ServerSide && (tc.ToolName == session.ServerToolWebSearch || tc.ToolName == session.ServerToolWebFetch)
}

// layoutToolImagePreview renders a view_attachment card's inline preview, or
// its decoding or failure state.
func (a *App) layoutToolImagePreview(gtx layout.Context, tc hitl.ToolCard, p *cachedPreview) layout.Dimensions {
	switch p.state {
	case previewLoading:
		lbl := material.Caption(a.th, "Decoding image preview…")
		lbl.Color = uiPalette.TextMuted
		return lbl.Layout(gtx)
	case previewFailed:
		lbl := material.Caption(a.th, "Inline preview unavailable: "+p.errMsg)
		lbl.Color = uiPalette.Warn
		return lbl.Layout(gtx)
	}
	maxH := gtx.Dp(unit.Dp(maxInlinePreviewDp))
	if maxH < 64 {
		maxH = 64
	}
	scale := float32(1.0)
	if gtx.Metric.PxPerDp > 0 {
		scale = 1.0 / gtx.Metric.PxPerDp
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			c := gtx
			c.Constraints.Min = image.Point{}
			if c.Constraints.Max.Y > maxH || c.Constraints.Max.Y <= 0 {
				c.Constraints.Max.Y = maxH
			}
			imWidget := widget.Image{
				Src:      p.op,
				Fit:      widget.ScaleDown,
				Position: layout.W,
				Scale:    scale,
			}
			m := op.Record(c.Ops)
			dims := imWidget.Layout(c)
			call := m.Stop()
			if dims.Size.X > 0 && dims.Size.Y > 0 {
				cl := clip.UniformRRect(image.Rect(0, 0, dims.Size.X, dims.Size.Y), c.Dp(unit.Dp(4))).Push(c.Ops)
				call.Add(c.Ops)
				cl.Pop()
			}
			return dims
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			var meta []string
			if tc.ImageFilename != "" {
				meta = append(meta, tc.ImageFilename)
			}
			meta = append(meta, fmt.Sprintf("%d×%d", p.srcSize.X, p.srcSize.Y))
			if tc.ImageMIME != "" {
				meta = append(meta, tc.ImageMIME)
			}
			meta = append(meta, formatDecimalK(len(tc.ImageBytes))+" B")
			lbl := material.Caption(a.th, strings.Join(meta, " • "))
			lbl.Font.Typeface = fonts.MonoTypeface
			lbl.TextSize = unit.Sp(12.5)
			lbl.Color = uiPalette.TextMuted
			return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, lbl.Layout)
		}),
	)
}

// toolOutputRow renders a tool card's text output with spilled-log paging.
// Page reads run in the background; while one is in flight the current text
// stays visible, paging clicks are ignored, and the footer shows its progress.
func (a *App) toolOutputRow(gtx layout.Context, key toolCardKey, tc hitl.ToolCard) layout.FlexChild {
	sv := a.spillView(key)
	if tc.HasSpill {
		if !sv.loading {
			if sv.loadBtn.Clicked(gtx) {
				a.requestSpillPage(sv, tc, spillFirst)
			}
			if sv.prevBtn.Clicked(gtx) {
				a.requestSpillPage(sv, tc, spillPrev)
			}
			if sv.nextBtn.Clicked(gtx) {
				a.requestSpillPage(sv, tc, spillNext)
			}
		}
		if sv.previewBtn.Clicked(gtx) {
			sv.reset()
		}
	}

	displayText := tc.Output
	if sv.active {
		switch {
		case sv.err != "":
			displayText = "Error loading spilled log: " + sv.err
		case len(sv.pageStarts) > 0:
			displayText = sv.text
		}
	}

	cpClk := a.copyClick("tool:" + key.String())
	if cpClk.Clicked(gtx) {
		copyToClipboard(gtx, displayText)
	}
	return layout.Rigid(func(gtx layout.Context) layout.Dimensions {
		return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			return fillRoundedCard(gtx, uiPalette.Bg, uiPalette.Border, unit.Dp(4), unit.Dp(6), func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						// Tabs are expanded for display (Gio draws a tab as a
						// single space); Copy still copies the original text.
						lbl := material.Caption(a.th, expandTabs(displayText, mdTabWidth))
						lbl.State = a.selectable("tool:" + key.String())
						lbl.Font.Typeface = fonts.MonoTypeface
						lbl.TextSize = unit.Sp(13)
						lbl.Color = uiPalette.Text
						return layoutSelectableLabel(gtx, lbl)
					}),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx, a.spillFooter(sv, tc, cpClk)...)
						})
					}),
				)
			})
		})
	})
}

// spillFooter builds the paging controls and Copy button under a tool output.
func (a *App) spillFooter(sv *spillViewState, tc hitl.ToolCard, cpClk *widget.Clickable) []layout.FlexChild {
	var footer []layout.FlexChild
	button := func(btn *widget.Clickable, label string, fg, bg color.NRGBA) {
		footer = append(footer,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return drawActionButton(gtx, a.th, btn, label, fg, bg)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(4)}.Layout),
		)
	}
	if tc.HasSpill {
		if !sv.active {
			// Pages are also capped by bytes, so long lines yield fewer lines.
			button(&sv.loadBtn, fmt.Sprintf("Page full log (up to %d lines/page)", spillPageLines), uiPalette.Accent, uiPalette.AccentSoft)
		} else {
			info := ""
			switch {
			case sv.loading:
				info = "Loading spilled log…"
			case sv.err == "" && len(sv.pageStarts) > 0:
				info = fmt.Sprintf("Spill lines %d–%d of %d (%s B)", sv.startLine, sv.endLine, sv.totalLines, formatDecimalK(sv.totalBytes))
			}
			if info != "" {
				footer = append(footer, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(a.th, info)
					lbl.Color = uiPalette.TextMuted
					return layout.Inset{Right: unit.Dp(8)}.Layout(gtx, lbl.Layout)
				}))
			}
			if !sv.loading {
				if len(sv.pageStarts) > 1 {
					button(&sv.prevBtn, "Prev", uiPalette.Text, uiPalette.Card)
				}
				if sv.hasMore && len(sv.pageStarts) > 0 {
					button(&sv.nextBtn, "Next", uiPalette.Text, uiPalette.Card)
				}
			}
			button(&sv.previewBtn, "Preview", uiPalette.TextMuted, uiPalette.Card)
		}
	}
	return append(footer,
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions { return layout.Dimensions{} }),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return drawActionButton(gtx, a.th, cpClk, "Copy", uiPalette.TextMuted, uiPalette.Card)
		}),
	)
}

func (a *App) layoutTLSDowngradeCard(gtx layout.Context, p engine.TLSDowngradePrompt) layout.Dimensions {
	if a.tlsApproveBtn.Clicked(gtx) {
		a.eng.ResolveTLSDowngrade(true, p.Observed.Version != 0 && p.Observed.Version < 0x0304)
	}
	if a.tlsAbortBtn.Clicked(gtx) {
		a.eng.ResolveTLSDowngrade(false, false)
	}
	return fillRoundedCard(gtx, uiPalette.DangerBg, uiPalette.Danger, unit.Dp(8), unit.Dp(12), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				lbl := material.Body1(a.th, "TLS 1.3 + PQC Verification Blocked Connection")
				lbl.Font.Weight = font.Bold
				lbl.Color = uiPalette.Danger
				return lbl.Layout(gtx)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				msg := fmt.Sprintf("%s\nObserved: %s • Key exchange: %s\nNo HTTP headers or API key bytes were sent. Proceeding allows connections like this one for the rest of this session.",
					escapeInvisibleRunes(p.Reason), escapeInvisibleRunes(p.Observed.VersionName), escapeInvisibleRunes(p.Observed.CurveName))
				lbl := material.Body2(a.th, msg)
				lbl.Color = uiPalette.Text
				return layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(10)}.Layout(gtx, lbl.Layout)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return drawActionButton(gtx, a.th, &a.tlsAbortBtn, "Abort (Keep Strict)", uiPalette.OnSolid, uiPalette.Danger)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return drawActionButton(gtx, a.th, &a.tlsApproveBtn, "Acknowledge & Proceed", uiPalette.OnSolid, uiPalette.Warn)
					}),
				)
			}),
		)
	})
}

func (a *App) layoutApprovalCard(gtx layout.Context, p *engine.ApprovalPrompt) layout.Dimensions {
	if a.approveBtn.Clicked(gtx) {
		note := a.approvalNoteEd.Text()
		a.approvalNoteEd.SetText("")
		a.submittedApprovalPtr = p
		a.eng.ResolveApproval(p.CallID, true, note)
	}
	if a.denyBtn.Clicked(gtx) {
		note := a.approvalNoteEd.Text()
		a.approvalNoteEd.SetText("")
		a.submittedApprovalPtr = p
		a.eng.ResolveApproval(p.CallID, false, note)
	}

	return fillRoundedCard(gtx, uiPalette.WarnBg, uiPalette.Warn, unit.Dp(8), unit.Dp(12), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				title := fmt.Sprintf("Human Approval Required — %s", escapeInvisibleRunes(p.ToolName))
				if p.FailClosed {
					title += " (Fail-Closed Escalation)"
				}
				lbl := material.Body1(a.th, title)
				lbl.Font.Weight = font.Bold
				lbl.Color = uiPalette.Warn
				return lbl.Layout(gtx)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				txt := "Reviewer: " + escapeInvisibleRunes(p.Reason)
				if p.SuggestedFix != "" {
					txt += "\nSuggested fix: " + escapeInvisibleRunes(p.SuggestedFix)
				}
				lbl := material.Body2(a.th, txt)
				lbl.Color = uiPalette.Text
				return layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(6)}.Layout(gtx, lbl.Layout)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(a.th, approvalTargetText(*p))
					lbl.Font.Typeface = fonts.MonoTypeface
					lbl.Color = uiPalette.Text
					return lbl.Layout(gtx)
				})
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(6), unit.Dp(6), func(gtx layout.Context) layout.Dimensions {
					ed := material.Editor(a.th, &a.approvalNoteEd, "Optional note for the agent, sent with your decision...")
					ed.Color = uiPalette.Text
					ed.HintColor = uiPalette.TextMuted
					return ed.Layout(gtx)
				})
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return drawActionButton(gtx, a.th, &a.approveBtn, "Approve & Run", uiPalette.OnSolid, uiPalette.Good)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return drawActionButton(gtx, a.th, &a.denyBtn, "Deny", uiPalette.OnSolid, uiPalette.Danger)
					}),
				)
			}),
		)
	})
}

// approvalTargetText is the monospace body of an approval card: the command
// (or attachment path) awaiting approval, preceded by its working directory.
// Invisible and bidi characters are shown as visible escapes so the text
// cannot display differently from the bytes that would run; the prompt that
// is approved is never modified.
func approvalTargetText(p engine.ApprovalPrompt) string {
	target := p.Command
	if p.ToolName == "view_attachment" {
		target = p.FilePath
	}
	target = escapeInvisibleRunes(target)
	if p.CWD != "" {
		return fmt.Sprintf("cwd: %s\n%s", escapeInvisibleRunes(p.CWD), target)
	}
	return target
}

// Delimiters of visible escapes. IBM Plex lacks U+27E8/U+27E9, so the single
// guillemets U+2039/U+203A are used; literal occurrences of them are escaped
// too, which keeps the escaping unambiguous.
const (
	escapeOpen  = '‹'
	escapeClose = '›'
)

// escapeInvisibleRunes returns s for display with every character that could
// make the rendered text differ from its bytes replaced by a visible escape
// such as ‹U+202E›. That covers bidi controls (U+202A–U+202E, U+2066–U+2069,
// U+200E, U+200F, U+061C) and every other format character, control
// characters other than newline and tab, line and paragraph separators,
// non-ASCII spaces (which look like a space but do not split shell words),
// variation selectors and invisible fillers, the escape delimiters
// themselves, and invalid UTF-8 bytes (shown as ‹0xFF›).
func escapeInvisibleRunes(s string) string {
	clean := true
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && size == 1) || needsVisibleEscape(r) {
			clean = false
			break
		}
		i += size
	}
	if clean {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 16)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, "%c0x%02X%c", escapeOpen, s[i], escapeClose)
		case needsVisibleEscape(r):
			fmt.Fprintf(&b, "%cU+%04X%c", escapeOpen, r, escapeClose)
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

func needsVisibleEscape(r rune) bool {
	switch r {
	case '\n', '\t', ' ':
		return false
	case escapeOpen, escapeClose,
		'\u034F',           // combining grapheme joiner
		'\u115F', '\u1160', // Hangul choseong/jungseong fillers
		'\u17B4', '\u17B5', // Khmer inherent vowels
		'\u3164', '\uFFA0': // Hangul fillers
		return true
	}
	return unicode.IsControl(r) ||
		unicode.In(r, unicode.Cf, unicode.Zs, unicode.Zl, unicode.Zp, unicode.Variation_Selector)
}

func (a *App) layoutDecisionCard(gtx layout.Context, d *hitl.DecisionCard) layout.Dimensions {
	if a.decisionAskBtn.Clicked(gtx) {
		q := strings.TrimSpace(a.decisionAskEd.Text())
		if q != "" {
			a.decisionAskEd.SetText("")
			a.eng.AskDecisionClarification(d.CallID, q, a.collectDecisionAnswers(*d))
		}
	}
	if a.decisionSubBtn.Clicked(gtx) {
		answers := a.collectDecisionAnswers(*d)
		note := a.decisionNoteEd.Text()
		a.resetDecisionDrafts()
		a.submittedDecPtr = d
		a.eng.SubmitDecision(d.CallID, answers, note)
	}
	decKey := d.CallID
	if d.CallSeq > 0 {
		decKey = fmt.Sprintf("seq:%d", d.CallSeq)
	}

	return fillRoundedCard(gtx, uiPalette.CardAlt, uiPalette.Accent, unit.Dp(8), unit.Dp(14), func(gtx layout.Context) layout.Dimensions {
		var rows []layout.FlexChild
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Spacing: layout.SpaceBetween, Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					lbl := material.Body1(a.th, escapeInvisibleRunes(d.Spec.Title))
					lbl.Font.Weight = font.Bold
					lbl.Color = uiPalette.Accent
					return lbl.Layout(gtx)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return drawPill(gtx, a.th, "DECISION REQUIRED", uiPalette.Warn, uiPalette.WarnBg)
				}),
			)
		}))

		if d.Spec.Context != "" {
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(8)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return a.layoutMarkdown(gtx, "decctx:"+decKey, escapeInvisibleRunes(d.Spec.Context), a.mdTheme(mdThemeOpts{
						BaseSize:  unit.Sp(16.25),
						TextColor: uiPalette.Text,
						MutedCol:  uiPalette.TextMuted,
						CodeBg:    uiPalette.Card,
					}))
				})
			}))
		}

		// Embedded interactive visual/tradeoff panel directly inside the decision card!
		if d.Spec.Visual != nil {
			vis := *d.Spec.Visual
			scopeKey := decisionPanelScopeKey(*d)
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Bottom: unit.Dp(10)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return a.layoutVisualPanel(gtx, scopeKey, vis, true)
				})
			}))
		}

		// Prior pre-decision clarifying questions.
		if len(d.QA) > 0 {
			for qi, qa := range d.QA {
				qIdx, pair := qi, qa
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Bottom: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
							var qaParts []layout.FlexChild
							qaParts = append(qaParts, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								lbl := material.Caption(a.th, "You asked: "+escapeInvisibleRunes(pair.Question))
								lbl.Font.Weight = font.SemiBold
								lbl.Color = uiPalette.Text
								return lbl.Layout(gtx)
							}))
							if pair.Answer != "" {
								qaParts = append(qaParts, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return layout.Inset{Top: unit.Dp(4)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
										return a.layoutMarkdown(gtx, fmt.Sprintf("decqa:%s:%d", decKey, qIdx), escapeInvisibleRunes(pair.Answer), a.mdTheme(mdThemeOpts{
											BaseSize:  unit.Sp(15),
											TextColor: uiPalette.TextMuted,
											MutedCol:  uiPalette.TextMuted,
											CodeBg:    uiPalette.CardAlt,
										}))
									})
								}))
							}
							return layout.Flex{Axis: layout.Vertical}.Layout(gtx, qaParts...)
						})
					})
				}))
			}
		}

		// Decision questions.
		for _, q := range d.Spec.Questions {
			question := q
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Bottom: unit.Dp(10)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return a.layoutDecisionQuestion(gtx, question)
				})
			}))
		}

		// Optional custom note.
		noteHint := "Optional notes / rationale with your decision..."
		if d.Spec.AllowCustomNote {
			noteHint = "Add custom notes, constraints, or rationale for your decision..."
		}
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Inset{Bottom: unit.Dp(8)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(6), unit.Dp(6), func(gtx layout.Context) layout.Dimensions {
					ed := material.Editor(a.th, &a.decisionNoteEd, noteHint)
					ed.Color = uiPalette.Text
					ed.HintColor = uiPalette.TextMuted
					return ed.Layout(gtx)
				})
			})
		}))

		// Pre-decision clarifying Q&A box (lets user ask questions BEFORE committing!).
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Inset{Bottom: unit.Dp(10)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(6), unit.Dp(6), func(gtx layout.Context) layout.Dimensions {
							ed := material.Editor(a.th, &a.decisionAskEd, "Ask a clarifying question before deciding...")
							ed.Color = uiPalette.Text
							ed.HintColor = uiPalette.TextMuted
							return ed.Layout(gtx)
						})
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return drawActionButton(gtx, a.th, &a.decisionAskBtn, "Ask First", uiPalette.Text, uiPalette.Card)
					}),
				)
			})
		}))

		// Final commit button (blocking; never auto-decides).
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return drawActionButton(gtx, a.th, &a.decisionSubBtn, "Submit Decision", uiPalette.OnSolid, uiPalette.Good)
		}))

		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

func (a *App) layoutDecisionQuestion(gtx layout.Context, q hitl.DecisionQuestion) layout.Dimensions {
	var rows []layout.FlexChild
	rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
		lbl := material.Body2(a.th, escapeInvisibleRunes(q.Prompt))
		lbl.Font.Weight = font.SemiBold
		lbl.Color = uiPalette.Text
		return layout.Inset{Bottom: unit.Dp(6)}.Layout(gtx, lbl.Layout)
	}))

	switch q.Kind {
	case "single_choice":
		cur, _ := a.decisionAnswers[q.ID].(string)
		for _, opt := range q.Options {
			o := opt
			clk := a.decisionClick(decisionOptionKey{question: q.ID, option: o.ID})
			if clk.Clicked(gtx) && cur != o.ID {
				a.decisionAnswers[q.ID] = o.ID
				cur = o.ID
				gtx.Execute(op.InvalidateCmd{})
			}
			selected := cur == o.ID
			bg, border := uiPalette.Card, uiPalette.Border
			titleCol := uiPalette.Text
			iconCol := uiPalette.TextMuted
			if selected {
				bg, border = uiPalette.AccentSoft, uiPalette.Accent
				titleCol = uiPalette.Accent
				iconCol = uiPalette.Accent
			}
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return clk.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return fillRoundedCard(gtx, bg, border, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
										layout.Rigid(func(gtx layout.Context) layout.Dimensions {
											return drawRadioIcon(gtx, selected, iconCol)
										}),
										layout.Rigid(layout.Spacer{Width: unit.Dp(6)}.Layout),
										layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
											lbl := material.Body2(a.th, escapeInvisibleRunes(o.Label))
											lbl.Font.Weight = font.SemiBold
											lbl.Color = titleCol
											return lbl.Layout(gtx)
										}),
									)
								}),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									if o.Description == "" {
										return layout.Dimensions{}
									}
									lbl := material.Caption(a.th, escapeInvisibleRunes(o.Description))
									lbl.Color = uiPalette.TextMuted
									return layout.Inset{Left: unit.Dp(22), Top: unit.Dp(2)}.Layout(gtx, lbl.Layout)
								}),
							)
						})
					})
				})
			}))
		}

	case "multi_choice":
		sel := normalizeCheckboxState(a.decisionAnswers[q.ID])
		a.decisionAnswers[q.ID] = sel
		for _, opt := range q.Options {
			o := opt
			clk := a.decisionClick(decisionOptionKey{question: q.ID, option: o.ID})
			if clk.Clicked(gtx) {
				sel[o.ID] = !sel[o.ID]
				gtx.Execute(op.InvalidateCmd{})
			}
			checked := sel[o.ID]
			bg, border := uiPalette.Card, uiPalette.Border
			titleCol := uiPalette.Text
			iconCol := uiPalette.TextMuted
			if checked {
				bg, border = uiPalette.AccentSoft, uiPalette.Accent
				titleCol = uiPalette.Accent
				iconCol = uiPalette.Accent
			}
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return clk.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return fillRoundedCard(gtx, bg, border, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
										layout.Rigid(func(gtx layout.Context) layout.Dimensions {
											return drawCheckboxIcon(gtx, checked, iconCol)
										}),
										layout.Rigid(layout.Spacer{Width: unit.Dp(6)}.Layout),
										layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
											lbl := material.Body2(a.th, escapeInvisibleRunes(o.Label))
											lbl.Font.Weight = font.SemiBold
											lbl.Color = titleCol
											return lbl.Layout(gtx)
										}),
									)
								}),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									if o.Description == "" {
										return layout.Dimensions{}
									}
									lbl := material.Caption(a.th, escapeInvisibleRunes(o.Description))
									lbl.Color = uiPalette.TextMuted
									return layout.Inset{Left: unit.Dp(22), Top: unit.Dp(2)}.Layout(gtx, lbl.Layout)
								}),
							)
						})
					})
				})
			}))
		}

	case "slider":
		minV, maxV := q.Min, q.Max
		if math.IsNaN(minV) || math.IsInf(minV, 0) {
			minV = 0
		}
		if math.IsNaN(maxV) || math.IsInf(maxV, 0) || maxV <= minV {
			maxV = minV + 100
		}
		cur := minV
		if v, ok := anyToFloat(a.decisionAnswers[q.ID]); ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			cur = v
		}
		if cur < minV {
			cur = minV
		}
		if cur > maxV {
			cur = maxV
		}
		norm := safeNormRange(cur, minV, maxV)
		sl := a.decisionSlider(q.ID, norm)
		if sl.Update(gtx) {
			// Snap to the step grid without leaving it at either end (rounding
			// and then clamping could land on maxV between grid points).
			val := snapSliderValue(sl.Value, minV, maxV, q.Step)
			cur = val
			norm = safeNormRange(cur, minV, maxV)
			a.decisionAnswers[q.ID] = val
			gtx.Execute(op.InvalidateCmd{})
		}
		if !sl.Dragging() {
			sl.Value = norm
		}
		valText := hitl.FormatNumber(cur)
		if q.Unit != "" {
			valText += " " + escapeInvisibleRunes(q.Unit)
		}
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			lbl := material.Caption(a.th, valText)
			lbl.Color = uiPalette.Accent
			lbl.Font.Typeface = fonts.MonoTypeface
			return lbl.Layout(gtx)
		}))
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints.Min.X = gtx.Constraints.Max.X
			s := material.Slider(a.th, sl)
			s.Color = uiPalette.Accent
			return s.Layout(gtx)
		}))

	case "text":
		initTxt, _ := a.decisionAnswers[q.ID].(string)
		ed := a.decisionEditor(q.ID, initTxt)
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			dims := fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(6), unit.Dp(6), func(gtx layout.Context) layout.Dimensions {
				e := material.Editor(a.th, ed, escapeInvisibleRunes(q.Placeholder))
				e.Color = uiPalette.Text
				e.HintColor = uiPalette.TextMuted
				return e.Layout(gtx)
			})
			newTxt := ed.Text()
			if prev, ok := a.decisionAnswers[q.ID].(string); !ok || prev != newTxt {
				a.decisionAnswers[q.ID] = newTxt
				gtx.Execute(op.InvalidateCmd{})
			}
			return dims
		}))
	}

	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
}

func (a *App) resetDecisionDrafts() {
	a.activeDecCallID = ""
	a.activeDecTitle = ""
	a.activeDecPtr = nil
	a.decisionAnswers = make(map[string]any)
	a.decisionClicks = make(map[decisionOptionKey]*widget.Clickable)
	a.decisionSliders = make(map[string]*widget.Float)
	a.decisionEditors = make(map[string]*widget.Editor)
	a.decisionNoteEd.SetText("")
	a.decisionAskEd.SetText("")
}

func (a *App) normalizeDraftAnswerForQuestion(q hitl.DecisionQuestion) {
	switch q.Kind {
	case "multi_choice":
		validOpt := make(map[string]bool, len(q.Options))
		for _, opt := range q.Options {
			validOpt[opt.ID] = true
		}
		var sel map[string]bool
		if raw, exists := a.decisionAnswers[q.ID]; exists {
			sel = normalizeCheckboxState(raw)
		} else if q.Default != nil {
			sel = normalizeCheckboxState(q.Default)
		} else {
			sel = make(map[string]bool)
		}
		for k := range sel {
			if !validOpt[k] {
				delete(sel, k)
			}
		}
		a.decisionAnswers[q.ID] = sel

	case "single_choice":
		validOpt := make(map[string]bool, len(q.Options))
		for _, opt := range q.Options {
			validOpt[opt.ID] = true
		}
		if cur, ok := a.decisionAnswers[q.ID].(string); ok {
			if !validOpt[cur] {
				delete(a.decisionAnswers, q.ID)
			}
		} else {
			delete(a.decisionAnswers, q.ID)
		}
		if _, exists := a.decisionAnswers[q.ID]; !exists && q.Default != nil {
			if defStr, ok := q.Default.(string); ok && validOpt[defStr] {
				a.decisionAnswers[q.ID] = defStr
			}
		}

	case "slider":
		minV, maxV := q.Min, q.Max
		if maxV <= minV {
			maxV = minV + 100
		}
		val := minV
		if v, ok := anyToFloat(a.decisionAnswers[q.ID]); ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			val = v
		} else if v, ok := anyToFloat(q.Default); ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			val = v
		}
		if val < minV {
			val = minV
		}
		if val > maxV {
			val = maxV
		}
		a.decisionAnswers[q.ID] = val

	case "text":
		if cur, ok := a.decisionAnswers[q.ID].(string); ok {
			a.decisionAnswers[q.ID] = cur
		} else if q.Default != nil {
			if defStr, ok := q.Default.(string); ok {
				a.decisionAnswers[q.ID] = defStr
			} else {
				a.decisionAnswers[q.ID] = fmt.Sprintf("%v", q.Default)
			}
		}
	}
}

func (a *App) collectDecisionAnswers(d hitl.DecisionCard) map[string]any {
	out := make(map[string]any, len(d.Spec.Questions)+1)
	for _, q := range d.Spec.Questions {
		switch q.Kind {
		case "multi_choice":
			sel := normalizeCheckboxState(a.decisionAnswers[q.ID])
			list := make([]string, 0, len(sel))
			for _, opt := range q.Options {
				if sel[opt.ID] {
					list = append(list, opt.ID)
				}
			}
			out[q.ID] = list

		case "text":
			if ed, ok := a.decisionEditors[q.ID]; ok {
				txt := ed.Text()
				a.decisionAnswers[q.ID] = txt
				out[q.ID] = txt
			} else if s, ok := a.decisionAnswers[q.ID].(string); ok {
				out[q.ID] = s
			} else if q.Default != nil {
				out[q.ID] = fmt.Sprintf("%v", q.Default)
			} else {
				out[q.ID] = ""
			}

		case "slider":
			minV, maxV := q.Min, q.Max
			if maxV <= minV {
				maxV = minV + 100
			}
			val := minV
			if v, ok := anyToFloat(a.decisionAnswers[q.ID]); ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
				val = v
			} else if v, ok := anyToFloat(q.Default); ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
				val = v
			}
			if val < minV {
				val = minV
			}
			if val > maxV {
				val = maxV
			}
			out[q.ID] = val

		case "single_choice":
			if s, ok := a.decisionAnswers[q.ID].(string); ok && s != "" {
				out[q.ID] = s
			} else if s, ok := q.Default.(string); ok && s != "" {
				out[q.ID] = s
			}
		}
	}

	// Include live embedded interactive visual state (slider/knob/node selections)
	// as an isolated deep copy with deterministic slice encodings.
	if d.Spec.Visual != nil {
		rt := a.runtimeForPanel(decisionPanelScopeKey(d), *d.Spec.Visual)
		rt.syncEditorsToState()
		visClone := hitl.CloneAnyMap(rt.state)
		for k, v := range visClone {
			if m, isBoolMap := v.(map[string]bool); isBoolMap {
				var list []string
				for id, on := range m {
					if on {
						list = append(list, id)
					}
				}
				sort.Strings(list)
				visClone[k] = list
			}
		}
		out["_visual_state"] = visClone
	}
	return out
}

// decisionPanelScopeKey scopes the runtime state of a decision's embedded
// visual. Components are quoted so IDs containing ':' cannot collide.
func decisionPanelScopeKey(d hitl.DecisionCard) string {
	if d.Spec.Visual == nil {
		return ""
	}
	return fmt.Sprintf("decision:%q:%q", d.Spec.Title, d.Spec.Visual.ID)
}

// stepPanelScopeKey scopes the runtime state of a visual presented in a step.
// Components are quoted so IDs containing ':' cannot collide.
func stepPanelScopeKey(turnID int, stepID, visualID string) string {
	return fmt.Sprintf("step:%d:%q:%q", turnID, stepID, visualID)
}

func (a *App) isBlockingEditorFocused(gtx layout.Context) bool {
	if gtx.Focused(&a.approvalNoteEd) || gtx.Focused(&a.decisionAskEd) || gtx.Focused(&a.decisionNoteEd) {
		return true
	}
	for _, ed := range a.decisionEditors {
		if gtx.Focused(ed) {
			return true
		}
	}
	for _, rt := range a.panelRuntimes {
		for _, ed := range rt.editors {
			if gtx.Focused(ed) {
				return true
			}
		}
	}
	return false
}

func (a *App) layoutSubmittedDecisionSummary(gtx layout.Context, d hitl.DecisionCard) layout.Dimensions {
	return fillRoundedCard(gtx, uiPalette.GoodBg, uiPalette.Good, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
		msg := "Decision committed: " + d.Spec.Title
		if summary := formatSubmittedDecisionAnswers(d.Spec, d.Answers); summary != "" {
			msg += " — " + summary
		}
		if d.Note != "" {
			msg += " (Note: " + d.Note + ")"
		}
		lbl := material.Caption(a.th, escapeInvisibleRunes(msg))
		lbl.Color = uiPalette.Good
		return lbl.Layout(gtx)
	})
}

func formatSubmittedDecisionAnswers(spec hitl.DecisionSpec, answers map[string]any) string {
	var parts []string
	seen := make(map[string]bool, len(spec.Questions))
	for _, q := range spec.Questions {
		v, ok := answers[q.ID]
		if !ok {
			continue
		}
		seen[q.ID] = true
		parts = append(parts, fmt.Sprintf("%s: %s", q.Prompt, formatDecisionAnswerValue(q, v)))
	}
	var extraKeys []string
	for k := range answers {
		if k == "_visual_state" || seen[k] {
			continue
		}
		extraKeys = append(extraKeys, k)
	}
	sort.Strings(extraKeys)
	for _, k := range extraKeys {
		parts = append(parts, fmt.Sprintf("%s: %v", k, answers[k]))
	}
	return strings.Join(parts, "; ")
}

func formatDecisionAnswerValue(q hitl.DecisionQuestion, v any) string {
	labelFor := func(id string) string {
		for _, o := range q.Options {
			if o.ID == id {
				return o.Label
			}
		}
		return id
	}
	switch x := v.(type) {
	case string:
		if len(q.Options) > 0 {
			return labelFor(x)
		}
		return x
	case []string:
		out := make([]string, len(x))
		for i, id := range x {
			out[i] = labelFor(id)
		}
		return strings.Join(out, ", ")
	case []any:
		out := make([]string, 0, len(x))
		for _, el := range x {
			if s, ok := el.(string); ok {
				out = append(out, labelFor(s))
			} else {
				out = append(out, fmt.Sprint(el))
			}
		}
		return strings.Join(out, ", ")
	case float64:
		s := hitl.FormatNumber(x)
		if q.Unit != "" {
			s += " " + q.Unit
		}
		return s
	default:
		return fmt.Sprint(x)
	}
}

func (a *App) layoutFinishedSummary(gtx layout.Context, turnID int, summary string) layout.Dimensions {
	cpClk := a.copyClick(fmt.Sprintf("fin:%d", turnID))
	if cpClk.Clicked(gtx) {
		copyToClipboard(gtx, summary)
	}
	return fillRoundedCard(gtx, uiPalette.GoodBg, uiPalette.Good, unit.Dp(8), unit.Dp(12), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				lbl := material.Body1(a.th, "Task Summary")
				lbl.Font.Weight = font.Bold
				lbl.Color = uiPalette.Good
				return layout.Inset{Bottom: unit.Dp(6)}.Layout(gtx, lbl.Layout)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.layoutMarkdown(gtx, fmt.Sprintf("fin:%d", turnID), summary, a.mdTheme(mdThemeOpts{
					BaseSize:  unit.Sp(16.75),
					TextColor: uiPalette.Text,
					MutedCol:  uiPalette.TextMuted,
					CodeBg:    uiPalette.Card,
				}))
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Top: unit.Dp(8)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return layout.E.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return drawActionButton(gtx, a.th, cpClk, "Copy summary", uiPalette.Text, uiPalette.Card)
					})
				})
			}),
		)
	})
}

func (a *App) layoutComprehensionQuiz(gtx layout.Context, turnID int, q hitl.QuizSpec) layout.Dimensions {
	tClk := a.quizToggle(turnID)
	if tClk.Clicked(gtx) {
		a.quizExpanded[turnID] = !a.quizExpanded[turnID]
	}
	expanded := a.quizExpanded[turnID]
	label := fmt.Sprintf("Optional Comprehension Check: %s (%d questions)", q.Title, len(q.Questions))
	if expanded {
		label = fmt.Sprintf("Optional Comprehension Check: %s", q.Title)
	}

	return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Violet, unit.Dp(8), unit.Dp(12), func(gtx layout.Context) layout.Dimensions {
		var rows []layout.FlexChild
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return tClk.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return drawChevron(gtx, expanded, uiPalette.Violet)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(6)}.Layout),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						lbl := material.Body2(a.th, label)
						lbl.Font.Weight = font.Bold
						lbl.Color = uiPalette.Violet
						return lbl.Layout(gtx)
					}),
				)
			})
		}))
		if expanded {
			if q.Intro != "" {
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(a.th, q.Intro)
					lbl.Color = uiPalette.TextMuted
					return layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(8)}.Layout(gtx, lbl.Layout)
				}))
			}
			for _, qq := range q.Questions {
				item := qq
				qKey := quizQuestionKey{turn: turnID, question: item.ID}
				picked := a.quizPicked[qKey]
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						var qRows []layout.FlexChild
						qRows = append(qRows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							lbl := material.Body2(a.th, item.Prompt)
							lbl.Font.Weight = font.SemiBold
							lbl.Color = uiPalette.Text
							return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, lbl.Layout)
						}))
						for _, opt := range item.Options {
							o := opt
							oClk := a.quizOptClick(quizOptionKey{turn: turnID, question: item.ID, option: o.ID})
							if oClk.Clicked(gtx) && picked != o.ID {
								a.quizPicked[qKey] = o.ID
								picked = o.ID
								gtx.Execute(op.InvalidateCmd{})
							}
							bg, border := uiPalette.Bg, uiPalette.Border
							if picked != "" && o.ID == item.CorrectID {
								bg, border = uiPalette.GoodBg, uiPalette.Good
							} else if picked == o.ID && o.ID != item.CorrectID {
								bg, border = uiPalette.DangerBg, uiPalette.Danger
							}
							qRows = append(qRows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return layout.Inset{Bottom: unit.Dp(3)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
									return oClk.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
										return fillRoundedCard(gtx, bg, border, unit.Dp(5), unit.Dp(6), func(gtx layout.Context) layout.Dimensions {
											return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
												layout.Rigid(func(gtx layout.Context) layout.Dimensions {
													lbl := material.Caption(a.th, o.Label)
													lbl.Color = uiPalette.Text
													lbl.Font.Weight = font.SemiBold
													return lbl.Layout(gtx)
												}),
												layout.Rigid(func(gtx layout.Context) layout.Dimensions {
													if o.Description == "" {
														return layout.Dimensions{}
													}
													lbl := material.Caption(a.th, o.Description)
													lbl.Color = uiPalette.TextMuted
													return layout.Inset{Top: unit.Dp(2)}.Layout(gtx, lbl.Layout)
												}),
											)
										})
									})
								})
							}))
						}
						if picked != "" && item.Explanation != "" {
							qRows = append(qRows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								lbl := material.Caption(a.th, "Explanation: "+item.Explanation)
								lbl.Color = uiPalette.TextMuted
								return layout.Inset{Top: unit.Dp(4)}.Layout(gtx, lbl.Layout)
							}))
						}
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx, qRows...)
					})
				}))
			}
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

// composerStatus is one status line shown above the composer input.
type composerStatus struct {
	text  string
	color color.NRGBA
}

// composerView is the composer state drawn in one frame.
type composerView struct {
	attachments []session.ContentPart
	ids         []uint64
	picking     bool
	status      []composerStatus
}

func (a *App) snapshotComposer() composerView {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.syncAttachmentIDsLocked()
	v := composerView{
		attachments: append([]session.ContentPart(nil), a.pendingAttachments...),
		ids:         append([]uint64(nil), a.pendingAttachmentIDs...),
		picking:     a.pickingFile,
	}
	if a.attachLoading > 0 {
		v.status = append(v.status, composerStatus{"Attaching…", uiPalette.TextMuted})
	}
	if a.submitting {
		v.status = append(v.status, composerStatus{"Sending…", uiPalette.TextMuted})
	}
	for _, msg := range a.attachErrs {
		v.status = append(v.status, composerStatus{"Attachment error: " + msg, uiPalette.Danger})
	}
	if a.submitErr != "" {
		v.status = append(v.status, composerStatus{"Send failed: " + a.submitErr, uiPalette.Danger})
	}
	if a.linkErr != "" {
		v.status = append(v.status, composerStatus{"Could not open link: " + a.linkErr, uiPalette.Danger})
	}
	return v
}

func (a *App) layoutComposer(gtx layout.Context, tel engine.Telemetry) layout.Dimensions {
	// Handle every input before snapshotting state so the outcome of this
	// frame's actions, such as "Sending…" after an Enter submit, is drawn in
	// this same frame.
	if a.attachBtn.Clicked(gtx) {
		a.toggleAttachmentPicker()
	}
	if a.sendBtn.Clicked(gtx) {
		a.submitComposer()
	}
	for {
		ev, ok := a.composer.Update(gtx)
		if !ok {
			break
		}
		if _, isSubmit := ev.(widget.SubmitEvent); isSubmit {
			a.submitComposer()
		}
	}

	// Accept external OS file drops ("text/uri-list") directly onto the composer.
	for {
		ev, ok := gtx.Event(transfer.TargetFilter{
			Target: &a.composerDropTag,
			Type:   "text/uri-list",
		})
		if !ok {
			break
		}
		if de, isData := ev.(transfer.DataEvent); isData && de.Type == "text/uri-list" && de.Open != nil {
			a.handleComposerFileDrop(de.Open())
		}
	}

	// Process remove clicks on pending attachment chips using monotonic chip IDs
	// so deleting chip 0 never aliases chip 1's widget.Clickable on the same frame.
	a.mu.Lock()
	a.syncAttachmentIDsLocked()
	chipIDs := append([]uint64(nil), a.pendingAttachmentIDs...)
	a.mu.Unlock()
	for _, id := range chipIDs {
		if a.attachDelClick(id).Clicked(gtx) {
			a.removePendingAttachment(id)
		}
	}

	view := a.snapshotComposer()
	if tel.ShellWarning != "" {
		// Shell setup problems found at startup (for example, no PowerShell 7
		// or no process containment) stay visible for the whole session.
		view.status = append([]composerStatus{{"Shell warning: " + tel.ShellWarning, uiPalette.Warn}}, view.status...)
	}

	hint := "Describe a task or ask ace... (Enter to send, Shift+Enter for newline)"
	btnLabel := "Send"
	btnBg := uiPalette.Accent
	if tel.Busy {
		hint = "Steer this turn... (Enter to send, Shift+Enter for newline)"
		btnLabel = "Steer"
		if tel.SteeringQueued > 0 {
			btnLabel = fmt.Sprintf("Steer (%d)", tel.SteeringQueued)
		}
		btnBg = uiPalette.Warn
	}
	attachLabel := "Attach"
	if view.picking {
		// The button cancels the open picker request (see toggleAttachmentPicker).
		attachLabel = "Cancel Picking"
	}

	m := op.Record(gtx.Ops)
	dims := layout.Inset{Top: unit.Dp(12), Bottom: unit.Dp(12), Left: unit.Dp(18), Right: unit.Dp(18)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		var rows []layout.FlexChild
		for _, st := range view.status {
			line := st
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				lbl := material.Caption(a.th, line.text)
				lbl.Color = line.color
				return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, lbl.Layout)
			}))
		}
		if len(view.attachments) > 0 {
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Bottom: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return a.attachChipsList.Layout(gtx, len(view.attachments), func(gtx layout.Context, idx int) layout.Dimensions {
						part := view.attachments[idx]
						name := part.Filename
						if name == "" {
							name = string(part.Kind)
						}
						label := fmt.Sprintf("%s ×", name)
						if part.MIMEType != "" {
							label = fmt.Sprintf("%s (%s) ×", name, part.MIMEType)
						}
						inset := layout.Inset{}
						if idx > 0 {
							inset.Left = unit.Dp(6)
						}
						return inset.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							return drawActionButton(gtx, a.th, a.attachDelClick(view.ids[idx]), label, uiPalette.Accent, uiPalette.AccentSoft)
						})
					})
				})
			}))
		}
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return drawActionButton(gtx, a.th, &a.attachBtn, attachLabel, uiPalette.Text, uiPalette.Card)
				}),
				layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(8), unit.Dp(10), func(gtx layout.Context) layout.Dimensions {
						c := gtx
						c.Constraints.Max.Y = gtx.Dp(unit.Dp(128))
						c.Constraints.Min.Y = gtx.Dp(unit.Dp(30))
						ed := material.Editor(a.th, &a.composer, hint)
						ed.TextSize = unit.Sp(16.5)
						ed.Color = uiPalette.Text
						ed.HintColor = uiPalette.TextMuted
						return ed.Layout(c)
					})
				}),
				layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return drawActionButton(gtx, a.th, &a.sendBtn, btnLabel, uiPalette.OnSolid, btnBg)
				}),
			)
		}))
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
	call := m.Stop()
	if dims.Size.X > 0 && dims.Size.Y > 0 {
		area := clip.Rect{Max: dims.Size}.Push(gtx.Ops)
		pass := pointer.PassOp{}.Push(gtx.Ops)
		event.Op(gtx.Ops, &a.composerDropTag)
		pass.Pop()
		area.Pop()
	}
	call.Add(gtx.Ops)
	return dims
}

// syncAttachmentIDsLocked keeps exactly one chip ID per pending attachment,
// assigning IDs to attachments added without one. a.mu must be held.
func (a *App) syncAttachmentIDsLocked() {
	for len(a.pendingAttachmentIDs) < len(a.pendingAttachments) {
		a.nextAttachID++
		a.pendingAttachmentIDs = append(a.pendingAttachmentIDs, a.nextAttachID)
	}
	if len(a.pendingAttachmentIDs) > len(a.pendingAttachments) {
		a.pendingAttachmentIDs = a.pendingAttachmentIDs[:len(a.pendingAttachments)]
	}
}

// addPendingAttachmentLocked appends part with a fresh chip ID. a.mu must be held.
func (a *App) addPendingAttachmentLocked(part session.ContentPart) {
	a.syncAttachmentIDsLocked()
	a.nextAttachID++
	a.pendingAttachments = append(a.pendingAttachments, part)
	a.pendingAttachmentIDs = append(a.pendingAttachmentIDs, a.nextAttachID)
}

// removePendingAttachment drops the pending attachment with chip ID id.
func (a *App) removePendingAttachment(id uint64) {
	a.mu.Lock()
	a.syncAttachmentIDsLocked()
	for i, pid := range a.pendingAttachmentIDs {
		if pid == id {
			copy(a.pendingAttachments[i:], a.pendingAttachments[i+1:])
			a.pendingAttachments[len(a.pendingAttachments)-1] = session.ContentPart{}
			a.pendingAttachments = a.pendingAttachments[:len(a.pendingAttachments)-1]
			a.pendingAttachmentIDs = append(a.pendingAttachmentIDs[:i], a.pendingAttachmentIDs[i+1:]...)
			break
		}
	}
	a.mu.Unlock()
	delete(a.attachDelClicks, id)
}

// handleComposerFileDrop attaches the local files named by a dropped
// text/uri-list. Reading the list, opening the files, and harness validation
// all run on a background goroutine, so a slow source (a FIFO or a hung
// network mount) can never stall the frame loop; the composer shows
// "Attaching…" until the drop has been processed. Every rejected file gets
// its own error line.
func (a *App) handleComposerFileDrop(rc io.ReadCloser) {
	if rc == nil {
		return
	}
	a.mu.Lock()
	a.clearSettledAttachErrsLocked()
	a.attachLoading++
	a.mu.Unlock()

	go func() {
		defer a.finishAttachLoad()
		paths, err := readDroppedFilePaths(rc)
		if err != nil {
			a.recordAttachErr(err.Error())
			return
		}
		for _, p := range paths {
			a.attachFromPath(p)
		}
	}()
}

// clearSettledAttachErrsLocked clears the errors of finished attachment
// batches when a new action begins. While a batch is still loading its errors
// stay, so that every per-file failure remains visible. a.mu must be held.
func (a *App) clearSettledAttachErrsLocked() {
	if a.attachLoading == 0 {
		a.attachErrs = nil
	}
}

// readDroppedFilePaths reads a bounded text/uri-list and returns the local
// file paths it names, skipping comments and non-file URIs.
func readDroppedFilePaths(rc io.ReadCloser) ([]string, error) {
	defer rc.Close()
	raw, err := io.ReadAll(io.LimitReader(rc, maxURIListBytes))
	if err != nil {
		return nil, fmt.Errorf("read dropped file list: %w", err)
	}
	var paths []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if p, ok := parseFileURIPath(line); ok {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

func (a *App) finishAttachLoad() {
	a.mu.Lock()
	a.attachLoading--
	a.mu.Unlock()
	a.requestRedraw()
}

func (a *App) recordAttachErr(msg string) {
	a.mu.Lock()
	a.attachErrs = append(a.attachErrs, msg)
	a.mu.Unlock()
	a.requestRedraw()
}

// attachFromPath loads one file as a pending attachment, or records an error
// naming the file if it is rejected. It performs blocking filesystem I/O and
// must not run on the UI goroutine.
func (a *App) attachFromPath(path string) {
	part, err := a.loadAttachmentFromPath(path)
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			err = pathErr.Err // The file name is already part of the message.
		}
		a.recordAttachErr(fmt.Sprintf("%s: %v", filepath.Base(path), err))
		return
	}
	a.mu.Lock()
	a.addPendingAttachmentLocked(part)
	a.mu.Unlock()
	a.requestRedraw()
}

// loadAttachmentFromPath turns path into a composer attachment. The file is
// stat'ed first and must be a non-empty regular file that passes the engine's
// ~/.ace_harness guard, so FIFOs and devices are never opened. A PNG, JPEG,
// GIF, or WebP image of at most 20 MB is attached as an image; any other file
// (including PDFs) is attached as a text reference to its absolute path,
// without its contents, so the agent opens it with its own tools (see
// engine.ComposerAttachmentPart).
func (a *App) loadAttachmentFromPath(path string) (session.ContentPart, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return session.ContentPart{}, err
	}
	checkPath := func(info os.FileInfo) error {
		if a.eng == nil {
			return nil
		}
		if info != nil && (info.IsDir() || !info.Mode().IsRegular()) {
			return errors.New("selected attachment must be a regular file")
		}
		return a.eng.ValidateAttachmentFile(abs, nil)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return session.ContentPart{}, err
	}
	if info.Mode().IsRegular() && info.Size() > maxComposerAttachByte {
		// Too large to send as an image, so it can only be a path reference.
		if err := checkPath(info); err != nil {
			return session.ContentPart{}, err
		}
		return engine.ComposerAttachmentPart(abs, nil), nil
	}
	f, opened, err := openVerifiedRegularFile(abs, maxComposerAttachByte, checkPath)
	if err != nil {
		if errors.Is(err, errFileTooLarge) {
			// File grew past 20 MB between the pre-stat and open: attach as a path reference.
			if info2, statErr := os.Stat(abs); statErr == nil && info2.Mode().IsRegular() {
				if err := checkPath(info2); err != nil {
					return session.ContentPart{}, err
				}
				return engine.ComposerAttachmentPart(abs, nil), nil
			}
		}
		return session.ContentPart{}, err
	}
	defer f.Close()
	if a.eng != nil {
		if err := a.eng.ValidateAttachmentOpenFile(abs, f, opened); err != nil {
			return session.ContentPart{}, err
		}
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxComposerAttachByte+1))
	if err != nil {
		return session.ContentPart{}, fmt.Errorf("read file: %w", err)
	}
	if len(raw) > maxComposerAttachByte {
		return engine.ComposerAttachmentPart(abs, nil), nil
	}
	return engine.ComposerAttachmentPart(abs, raw), nil
}

var errFileTooLarge = errors.New("file exceeds size limit")

// openVerifiedRegularFile stats path without opening it and requires a
// non-empty regular file of at most maxBytes, so directories, FIFOs, and
// devices are rejected before an open could block on them. check, if
// non-nil, vets the pre-open FileInfo. After opening, the handle is stat'ed
// again and must still be the same regular file, which rejects a file
// swapped in between the two steps.
func openVerifiedRegularFile(path string, maxBytes int64, check func(os.FileInfo) error) (*os.File, os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errors.New("not a regular file")
	}
	if info.Size() == 0 {
		return nil, nil, errors.New("file is empty")
	}
	if info.Size() > maxBytes {
		return nil, nil, fmt.Errorf("%w (%d MB limit)", errFileTooLarge, maxBytes/1_000_000)
	}
	if check != nil {
		if err := check(info); err != nil {
			return nil, nil, err
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	opened, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("inspect opened file: %w", err)
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		_ = f.Close()
		return nil, nil, errors.New("file changed while it was being opened")
	}
	return f, opened, nil
}

func parseFileURIPath(rawURI string) (string, bool) {
	u, err := url.Parse(rawURI)
	if err != nil || !strings.EqualFold(u.Scheme, "file") {
		return "", false
	}
	// url.Parse already percent-decodes u.Path; do not call url.PathUnescape
	// again or filenames containing literal "%XX" sequences will be corrupted.
	p := u.Path
	isLocalHost := u.Host == "" || strings.EqualFold(u.Host, "localhost")
	if runtime.GOOS == "windows" {
		if !isLocalHost {
			if p == "" || p == "/" {
				return "", false
			}
			return `\\` + u.Host + filepath.FromSlash(p), true
		}
		if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
			p = p[1:]
		}
		return filepath.FromSlash(p), p != ""
	}
	if !isLocalHost {
		return "", false
	}
	return p, p != ""
}

// toggleAttachmentPicker opens the native file picker, or cancels the
// request if a picker is already open (the Attach button reads "Cancel
// Picking" meanwhile).
func (a *App) toggleAttachmentPicker() {
	a.mu.Lock()
	picking, cancel := a.pickingFile, a.pickCancel
	a.mu.Unlock()
	if picking {
		if cancel != nil {
			cancel()
		}
		return
	}
	a.launchAttachmentPicker()
}

// launchAttachmentPicker shows the native file picker on a background
// goroutine and attaches the chosen file through the same Stat-before-Open
// path as drag and drop.
func (a *App) launchAttachmentPicker() {
	if a.picker == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.mu.Lock()
	if a.pickingFile {
		a.mu.Unlock()
		cancel()
		return
	}
	a.pickingFile = true
	a.pickCancel = cancel
	a.clearSettledAttachErrsLocked()
	a.mu.Unlock()

	go func() {
		path, err := a.picker.chooseFile(ctx, ".png", ".jpg", ".jpeg", ".webp", ".gif", ".pdf")
		cancel()
		a.mu.Lock()
		a.pickingFile = false
		a.pickCancel = nil
		switch {
		case err == nil:
			a.attachLoading++
		case !errors.Is(err, errFilePickerCanceled):
			a.attachErrs = append(a.attachErrs, "file picker: "+err.Error())
		}
		a.mu.Unlock()
		a.requestRedraw()
		if err != nil {
			return
		}
		defer a.finishAttachLoad()
		a.attachFromPath(path)
	}()
}

// submitComposer sends the composer text and pending attachments to the
// engine on a background goroutine: when the engine is idle it writes the
// message, inline images included, to the session log and syncs it to disk
// before accepting it, which must not stall the frame loop. The composer keeps
// its content until the engine has accepted the message, and a submit while
// another is in flight is ignored. It runs on the UI goroutine.
func (a *App) submitComposer() {
	if a.submitting {
		return
	}
	raw := a.composer.Text()
	txt := strings.TrimSpace(raw)
	a.mu.Lock()
	a.syncAttachmentIDsLocked()
	attachments := append([]session.ContentPart(nil), a.pendingAttachments...)
	sentIDs := append([]uint64(nil), a.pendingAttachmentIDs...)
	a.mu.Unlock()
	if txt == "" && len(attachments) == 0 {
		return
	}

	a.submitting = true
	submit := a.submitUserInput
	go func() {
		err := submit(txt, attachments)
		a.postUI(func() { a.finishSubmit(raw, sentIDs, err) }, true)
	}()
}

// finishSubmit applies the outcome of a submission started by submitComposer
// for the composer text sentText and the attachments sentIDs. It runs on the
// UI goroutine.
func (a *App) finishSubmit(sentText string, sentIDs []uint64, err error) {
	a.submitting = false
	if err != nil {
		a.mu.Lock()
		a.submitErr = err.Error()
		a.mu.Unlock()
		return
	}

	// Remove only the attachments that were sent. A picker or drop that
	// finished while SubmitUserInput ran keeps its attachment pending for the
	// next message instead of losing it.
	sent := make(map[uint64]bool, len(sentIDs))
	for _, id := range sentIDs {
		sent[id] = true
	}
	a.mu.Lock()
	keptParts := make([]session.ContentPart, 0, len(a.pendingAttachments))
	keptIDs := make([]uint64, 0, len(a.pendingAttachmentIDs))
	for i, id := range a.pendingAttachmentIDs {
		if !sent[id] {
			keptParts = append(keptParts, a.pendingAttachments[i])
			keptIDs = append(keptIDs, id)
		}
	}
	a.pendingAttachments = keptParts
	a.pendingAttachmentIDs = keptIDs
	a.clearSettledAttachErrsLocked()
	a.submitErr = ""
	a.lastErr = ""
	a.mu.Unlock()

	for _, id := range sentIDs {
		delete(a.attachDelClicks, id)
	}

	// Text added after the sent text while it was being sent stays for the
	// next message; if the sent text itself was edited, everything stays.
	if cur := a.composer.Text(); strings.HasPrefix(cur, sentText) {
		a.composer.SetText(strings.TrimLeft(cur[len(sentText):], " \t\r\n"))
	}
	a.followLive = true
	a.middlePinnedBottom = true
	a.middleWheelRemPx = 0
}

// --- RIGHT PANE: Carried Thoughts (live on active step, time-travel snapshot on past steps) ---

func (a *App) layoutRightPane(gtx layout.Context, board *hitl.Board) layout.Dimensions {
	var thoughts []hitl.CarriedThought
	header := "CARRIED THOUGHTS"
	if board != nil {
		isLive := a.selectedTurnID == board.ActiveTurnID && a.selectedStepID == board.ActiveStepID
		if isLive {
			thoughts = board.LiveThoughts
			header = "CARRIED THOUGHTS • LIVE"
		} else if st := board.Step(a.selectedTurnID, a.selectedStepID); st != nil {
			thoughts = st.ThoughtsSnapshot
			header = fmt.Sprintf("CARRIED THOUGHTS • %s", st.StepID)
		}
	}

	return layout.Stack{}.Layout(gtx,
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			fillRect(gtx, gtx.Constraints.Max, uiPalette.Surface)
			return layout.Dimensions{Size: gtx.Constraints.Max}
		}),
		layout.Stacked(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(a.th, header)
					lbl.Font.Weight = font.Bold
					lbl.Color = uiPalette.TextMuted
					return layout.Inset{Top: unit.Dp(12), Left: unit.Dp(12), Right: unit.Dp(12), Bottom: unit.Dp(8)}.Layout(gtx, lbl.Layout)
				}),
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					if len(thoughts) == 0 {
						lbl := material.Body2(a.th, "Questions, assumptions, leads, ideas, risks, and findings tracked by the agent appear here.")
						lbl.Color = uiPalette.TextMuted
						return layout.Inset{Left: unit.Dp(12), Right: unit.Dp(12)}.Layout(gtx, lbl.Layout)
					}
					return a.layoutSmoothAuxList(gtx, &a.rightList, &a.rightWheelTag, &a.rightWheelRemPx, &a.lastRightScrollAt, &a.rightPinnedBottom, len(thoughts), func(gtx layout.Context, idx int) layout.Dimensions {
						th := thoughts[idx]
						fg, bg := toneColors(string(th.Kind))
						bot := unit.Dp(8)
						if idx == len(thoughts)-1 {
							bot = unit.Dp(14)
						}
						return layout.Inset{Left: unit.Dp(12), Right: unit.Dp(12), Bottom: bot}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							gtx.Constraints.Min.X = gtx.Constraints.Max.X
							return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
								return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
											layout.Rigid(func(gtx layout.Context) layout.Dimensions {
												return drawPill(gtx, a.th, strings.ToUpper(string(th.Kind)), fg, bg)
											}),
											layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
											layout.Rigid(func(gtx layout.Context) layout.Dimensions {
												sfg, sbg := toneColors(string(th.Status))
												return drawPill(gtx, a.th, string(th.Status), sfg, sbg)
											}),
										)
									}),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										mdOpts := defaultMDTheme()
										mdOpts.TextColor = uiPalette.Text
										if th.Status != hitl.ThoughtOpen {
											mdOpts.TextColor = uiPalette.TextMuted
										}
										return layout.Inset{Top: unit.Dp(5)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
											return a.layoutMarkdown(gtx, "thought:"+th.ID, th.Text, a.mdTheme(mdOpts))
										})
									}),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										if th.Note == "" {
											return layout.Dimensions{}
										}
										mdOpts := defaultMDTheme()
										mdOpts.TextColor = uiPalette.TextMuted
										return layout.Inset{Top: unit.Dp(3)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
											return a.layoutMarkdown(gtx, "thought-note:"+th.ID, th.Note, a.mdTheme(mdOpts))
										})
									}),
								)
							})
						})
					})
				}),
			)
		}),
	)
}

func (a *App) layoutCompactionCard(gtx layout.Context, progress compaction.Progress) layout.Dimensions {
	return fillRoundedCard(gtx, uiPalette.VioletBg, uiPalette.Violet, unit.Dp(9), unit.Dp(12), func(gtx layout.Context) layout.Dimensions {
		var details []string
		if progress.Attempt > 0 && progress.Attempts > 0 {
			details = append(details, fmt.Sprintf("Attempt %d of %d", progress.Attempt, progress.Attempts))
		}
		if progress.ModelAuthored {
			details = append(details, "Model-authored")
		}
		if progress.Fallback {
			details = append(details, "Fallback")
		}
		if progress.HasMeasurement {
			qualifier := "over target"
			if progress.FitsTarget {
				qualifier = "within target"
			}
			details = append(details, fmt.Sprintf("Exact probe: %d tokens (%s)", progress.MeasuredTokens, qualifier))
		}
		stage := strings.ToUpper(strings.ReplaceAll(progress.Stage, "_", " "))
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						sz := gtx.Dp(unit.Dp(10))
						if sz < 8 {
							sz = 8
						}
						paint.FillShape(gtx.Ops, uiPalette.Violet, clip.Ellipse{Max: image.Pt(sz, sz)}.Op(gtx.Ops))
						return layout.Dimensions{Size: image.Pt(sz, sz)}
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(7)}.Layout),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						lbl := material.Caption(a.th, "COMPACTION IN PROGRESS")
						lbl.Font.Weight = font.Bold
						lbl.Color = uiPalette.Violet
						return lbl.Layout(gtx)
					}),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return drawPill(gtx, a.th, "LIVE", uiPalette.Violet, uiPalette.Card)
					}),
				)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				lbl := material.Body1(a.th, stage)
				lbl.Font.Weight = font.SemiBold
				lbl.Color = uiPalette.Text
				return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, lbl.Layout)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				lbl := material.Body2(a.th, progress.Detail)
				lbl.Color = uiPalette.TextMuted
				return layout.Inset{Top: unit.Dp(3)}.Layout(gtx, lbl.Layout)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				if len(details) == 0 {
					return layout.Dimensions{}
				}
				lbl := material.Caption(a.th, strings.Join(details, "  •  "))
				lbl.Font.Typeface = fonts.MonoTypeface
				lbl.Color = uiPalette.TextMuted
				return layout.Inset{Top: unit.Dp(7)}.Layout(gtx, lbl.Layout)
			}),
		)
	})
}

// --- BOTTOM FULL-WIDTH BAR: Models, Effort, Context, Cost, PQC, Inference, Wall Time ---

func (a *App) layoutBottomBar(gtx layout.Context, tel engine.Telemetry, hasHistory bool) layout.Dimensions {
	if a.cancelBtn.Clicked(gtx) {
		a.eng.Cancel()
	}
	if a.compactBtn.Clicked(gtx) && !tel.Busy && hasHistory {
		_ = a.eng.RequestManualCompact("")
	}

	pqcLabel, pqcFg, pqcBg := "TLS 1.3+PQC (idle)", uiPalette.TextMuted, uiPalette.Card
	if tel.TLSStatus.Version != 0 {
		if tel.TLSStatus.PQCVerified {
			pqcLabel = fmt.Sprintf("%s • %s", tel.TLSStatus.VersionName, tel.TLSStatus.CurveName)
			pqcFg, pqcBg = uiPalette.Good, uiPalette.GoodBg
		} else if tel.TLSStatus.DowngradeApproved {
			pqcLabel = fmt.Sprintf("NO PQC (%s • %s)", tel.TLSStatus.VersionName, tel.TLSStatus.CurveName)
			pqcFg, pqcBg = uiPalette.Warn, uiPalette.WarnBg
		} else {
			pqcLabel = fmt.Sprintf("UNVERIFIED (%s)", tel.TLSStatus.VersionName)
			pqcFg, pqcBg = uiPalette.Danger, uiPalette.DangerBg
		}
	}

	tpsText := "— TPS"
	if tel.TokensPerSec >= 0.5 {
		tpsText = fmt.Sprintf("%d TPS", int(math.Round(tel.TokensPerSec)))
	}
	ctxLimit := tel.AutoCompactThreshold
	if ctxLimit <= 0 {
		ctxLimit = compaction.AutoCompactThreshold
	}
	// After server tools run, the reported input size is an upper bound
	// (see engine.Telemetry.InputTokensUpperBound).
	ctxBound := ""
	if tel.InputTokensUpperBound {
		ctxBound = "≤"
	}
	ctxText := fmt.Sprintf("ctx %s%s / %s", ctxBound, formatDecimalK(tel.CurrentInputTokens), formatThresholdK(ctxLimit))
	costText := fmt.Sprintf("$%.4f", tel.TotalCostUSD)
	modelTime := fmt.Sprintf("main inf %s / rev inf %s", formatDur(tel.MainModelTime), formatDur(tel.ReviewerModelTime))
	wallTime := fmt.Sprintf("wall %s", formatDur(tel.WallClockTime))
	modelsText := fmt.Sprintf("%s [%s]  |  rev: %s [%s]", tel.MainModel, tel.MainEffort, tel.ReviewerModel, tel.ReviewerEffort)

	return layout.Stack{}.Layout(gtx,
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			fillRect(gtx, gtx.Constraints.Min, uiPalette.Surface)
			return layout.Dimensions{Size: gtx.Constraints.Min}
		}),
		layout.Stacked(func(gtx layout.Context) layout.Dimensions {
			return layout.Inset{Top: unit.Dp(8), Bottom: unit.Dp(8), Left: unit.Dp(14), Right: unit.Dp(14)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return drawOutlinedPill(gtx, a.th, "ZDR", uiPalette.Good, uiPalette.GoodBg, color.NRGBA{R: 12, G: 60, B: 39, A: 255})
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						if pqcFg == uiPalette.Good {
							return drawOutlinedPill(gtx, a.th, pqcLabel, pqcFg, pqcBg, color.NRGBA{R: 12, G: 60, B: 39, A: 255})
						}
						return drawPill(gtx, a.th, pqcLabel, pqcFg, pqcBg)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						lbl := material.Caption(a.th, modelsText)
						lbl.Font.Typeface = fonts.MonoTypeface
						lbl.TextSize = unit.Sp(13)
						lbl.Color = uiPalette.Text
						lbl.MaxLines = 1
						return lbl.Layout(gtx)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						lbl := material.Caption(a.th, fmt.Sprintf("%s  •  %s  •  %s  •  %s  •  %s", tpsText, ctxText, costText, modelTime, wallTime))
						lbl.Font.Typeface = fonts.MonoTypeface
						lbl.TextSize = unit.Sp(13)
						lbl.Color = uiPalette.TextMuted
						return lbl.Layout(gtx)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						if tel.Busy {
							return drawActionButton(gtx, a.th, &a.cancelBtn, "Cancel ("+tel.Phase+")", uiPalette.OnSolid, uiPalette.Danger)
						}
						compactFg := uiPalette.Text
						if !hasHistory {
							compactFg = uiPalette.TextMuted
						}
						return drawActionButton(gtx, a.th, &a.compactBtn, "Compact", compactFg, uiPalette.Card)
					}),
				)
			})
		}),
	)
}

// --- Image previews: background decode, downscale, and bounded LRU cache ---

// previewState is the lifecycle of one cached image preview.
type previewState uint8

const (
	previewLoading previewState = iota
	previewReady
	previewFailed
)

// cachedPreview is one decoded image preview, or a cached decode failure.
type cachedPreview struct {
	key     any
	state   previewState
	op      paint.ImageOp
	size    image.Point // pixel size of op, after any downscaling
	srcSize image.Point // dimensions of the encoded source image
	errMsg  string
	cost    int64
	elem    *list.Element
}

// decodedPreview is the result of a background decode.
type decodedPreview struct {
	img     *image.RGBA
	srcSize image.Point
	err     error
}

// previewCache holds decoded previews under a byte budget of decoded pixels
// with least-recently-used eviction. Failures are cached too, at a small
// nominal cost, so a broken image is not decoded again on every frame.
// Entries still decoding cost nothing and are never evicted. The cache is
// owned by the UI goroutine.
type previewCache struct {
	budget  int64
	used    int64
	entries map[any]*cachedPreview
	lru     list.List // Front is most recently used.
}

func newPreviewCache(budget int64) *previewCache {
	return &previewCache{budget: budget, entries: make(map[any]*cachedPreview)}
}

// get returns the entry for key, marking it most recently used.
func (c *previewCache) get(key any) *cachedPreview {
	p := c.entries[key]
	if p != nil {
		c.lru.MoveToFront(p.elem)
	}
	return p
}

func (c *previewCache) add(p *cachedPreview) {
	c.entries[p.key] = p
	p.elem = c.lru.PushFront(p)
	c.used += p.cost
	c.evict()
}

// complete records the outcome of p's decode, if p is still cached.
func (c *previewCache) complete(p *cachedPreview, res decodedPreview) {
	if c.entries[p.key] != p {
		return
	}
	p.srcSize = res.srcSize
	if res.err != nil {
		p.state = previewFailed
		p.errMsg = res.err.Error()
		p.cost = failedPreviewCost
	} else {
		p.state = previewReady
		p.op = paint.NewImageOp(res.img)
		p.op.Filter = paint.FilterLinear
		p.size = res.img.Bounds().Size()
		p.cost = int64(p.size.X) * int64(p.size.Y) * 4
	}
	c.used += p.cost
	if p.elem != nil {
		c.lru.MoveToFront(p.elem)
	}
	c.evict()
}

// evict drops least recently used finished entries until the cache fits its
// budget. The most recently used entry is always kept.
func (c *previewCache) evict() {
	for e := c.lru.Back(); e != nil && c.used > c.budget && e != c.lru.Front(); {
		prev := e.Prev()
		if p := e.Value.(*cachedPreview); p.state != previewLoading {
			c.lru.Remove(e)
			delete(c.entries, p.key)
			c.used -= p.cost
		}
		e = prev
	}
}

// requestPreview returns the cached preview for key, starting load on a
// background goroutine if there is none. The calling (UI) goroutine never
// decodes; the result is published through postUI, which also requests a
// redraw so the preview appears as soon as it is ready.
func (a *App) requestPreview(key any, load func() decodedPreview) *cachedPreview {
	if p := a.previews.get(key); p != nil {
		return p
	}
	p := &cachedPreview{key: key, state: previewLoading}
	a.previews.add(p)
	go func() {
		a.decodeSlots <- struct{}{}
		res := load()
		<-a.decodeSlots
		a.postUI(func() { a.previews.complete(p, res) }, true)
	}()
	return p
}

// decodePreviewImage decodes PNG, JPEG, GIF, or WebP bytes into an RGBA
// preview. Dimensions are checked before any pixels are allocated
// (decompression-bomb guard), and images whose long side exceeds maxSide are
// downscaled with a Catmull-Rom filter. It is CPU-heavy and must not run on
// the UI goroutine.
func decodePreviewImage(raw []byte, maxSide int) decodedPreview {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return decodedPreview{err: fmt.Errorf("unrecognized or corrupt image data: %w", err)}
	}
	src := image.Pt(cfg.Width, cfg.Height)
	switch format {
	case "png", "jpeg", "gif", "webp":
	default:
		return decodedPreview{srcSize: src, err: fmt.Errorf("unsupported image format %q", format)}
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxInlineImageDim || cfg.Height > maxInlineImageDim ||
		int64(cfg.Width)*int64(cfg.Height) > maxInlineImagePixels {
		return decodedPreview{srcSize: src, err: fmt.Errorf("%d×%d exceeds the %d MP preview limit", cfg.Width, cfg.Height, maxInlineImagePixels/1_000_000)}
	}
	decoded, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return decodedPreview{srcSize: src, err: fmt.Errorf("decode %s: %w", format, err)}
	}
	return decodedPreview{img: scaleToRGBA(decoded, maxSide), srcSize: src}
}

// scaleToRGBA converts img to a zero-origin RGBA image whose long side is at
// most maxSide pixels, downscaling with a Catmull-Rom filter when needed.
func scaleToRGBA(img image.Image, maxSide int) *image.RGBA {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	dw, dh := w, h
	if w > maxSide || h > maxSide {
		if w >= h {
			dw = maxSide
			dh = max(1, int(math.Round(float64(h)*float64(maxSide)/float64(w))))
		} else {
			dh = maxSide
			dw = max(1, int(math.Round(float64(w)*float64(maxSide)/float64(h))))
		}
	}
	if rgba, ok := img.(*image.RGBA); ok && dw == w && dh == h && b.Min == (image.Point{}) {
		return rgba
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	if dw == w && dh == h {
		draw.Draw(dst, dst.Bounds(), img, b.Min, draw.Src)
	} else {
		draw.CatmullRom.Scale(dst, dst.Bounds(), img, b, draw.Src, nil)
	}
	return dst
}

// --- Local Markdown images ---

var errHarnessImage = errors.New("images inside the protected ~/.ace_harness directory are not displayed")

// markdownLocalImage returns the preview of a local image referenced by a
// Markdown image destination: a file:// URL or a plain path, with relative
// paths resolved against the workspace directory. It is called on the UI
// goroutine and never blocks on the filesystem: resolving, validating, and
// decoding all happen in the background, and the window is redrawn when a
// result is ready. Until then it reports neither ready nor failed. Failures
// are cached (keyed by resolved path, modification time, and size, and
// rechecked at most every localImageRecheckInterval) so a broken image is
// not reread on every frame.
//
// Any local regular file of at most 20 MB in PNG, JPEG, GIF, or WebP format
// may be shown, except files inside (or hard-linked from) the protected
// ~/.ace_harness directory. Other URL schemes and network paths (starting
// with "//", or UNC, device, and NT-namespace paths on Windows) are rejected.
func (a *App) markdownLocalImage(dest string) (imgOp paint.ImageOp, size image.Point, ready, failed bool, errMsg string) {
	ref := a.localImages[dest]
	if ref == nil {
		ref = &localImageRef{}
		a.localImages[dest] = ref
		a.checkLocalImage(dest, ref)
	} else if !ref.checking && time.Since(ref.checkedAt) >= localImageRecheckInterval {
		a.checkLocalImage(dest, ref)
	}
	if ref.err != "" {
		return paint.ImageOp{}, image.Point{}, false, true, ref.err
	}
	if ref.key == (localImageKey{}) {
		return paint.ImageOp{}, image.Point{}, false, false, ""
	}
	key, harnessDir := ref.key, a.harnessDir
	p := a.requestPreview(key, func() decodedPreview {
		return loadLocalPreview(key, harnessDir)
	})
	switch p.state {
	case previewReady:
		return p.op, p.size, true, false, ""
	case previewFailed:
		return paint.ImageOp{}, image.Point{}, false, true, p.errMsg
	}
	return paint.ImageOp{}, image.Point{}, false, false, ""
}

// checkLocalImage re-resolves and re-stats dest on a background goroutine
// and publishes the resulting file version (or error) to ref.
func (a *App) checkLocalImage(dest string, ref *localImageRef) {
	ref.checking = true
	prevKey, prevInfo, prevErr := ref.key, ref.info, ref.err
	workspaceDir, harnessDir := a.workspaceDir, a.harnessDir
	go func() {
		key, info, err := statLocalImage(dest, workspaceDir, harnessDir, prevKey, prevInfo)
		errMsg := ""
		if err != nil {
			key, info, errMsg = localImageKey{}, nil, err.Error()
		}
		changed := key != prevKey || errMsg != prevErr
		a.postUI(func() {
			ref.checking = false
			ref.checkedAt = time.Now()
			ref.key, ref.info, ref.err = key, info, errMsg
		}, changed)
	}()
}

// statLocalImage resolves dest and returns the identity of the file version
// it names after the harness guard and regular-file checks. It skips repeating
// the guard when the file is still the version knownKey and knownInfo describe:
// the same file at the same resolved path, unmodified since it was validated.
func statLocalImage(dest, workspaceDir, harnessDir string, knownKey localImageKey, knownInfo os.FileInfo) (localImageKey, os.FileInfo, error) {
	p, err := resolveLocalImagePath(dest, workspaceDir)
	if err != nil {
		return localImageKey{}, nil, err
	}
	clean := filepath.Clean(p)
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		if config.IsInsideHarnessDir(harnessDir, clean) {
			return localImageKey{}, nil, errHarnessImage
		}
		return localImageKey{}, nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return localImageKey{}, nil, err
	}
	key := localImageKey{path: resolved, modTime: info.ModTime().UnixNano(), size: info.Size()}
	if knownInfo != nil && key == knownKey && os.SameFile(info, knownInfo) {
		return key, info, nil
	}
	if config.IsInsideHarnessDir(harnessDir, clean) || config.IsInsideHarnessDir(harnessDir, resolved) {
		return localImageKey{}, nil, errHarnessImage
	}
	if !info.Mode().IsRegular() {
		return localImageKey{}, nil, errors.New("not a regular file")
	}
	if info.Size() > maxLocalImageBytes {
		return localImageKey{}, nil, fmt.Errorf("file exceeds %d MB limit", maxLocalImageBytes/1_000_000)
	}
	return key, info, nil
}

// loadLocalPreview reads and decodes the file version identified by key. It
// repeats the harness guard before opening and verifies the opened file handle
// via config.ReferencesHarnessOpenFile so a hardlink or TOCTOU swap after
// statLocalImage is caught without walking ~/.ace_harness for normal files.
func loadLocalPreview(key localImageKey, harnessDir string) decodedPreview {
	f, opened, err := openVerifiedRegularFile(key.path, maxLocalImageBytes, func(_ os.FileInfo) error {
		if config.IsInsideHarnessDir(harnessDir, key.path) {
			return errHarnessImage
		}
		return nil
	})
	if err != nil {
		return decodedPreview{err: err}
	}
	defer f.Close()
	if config.ReferencesHarnessOpenFile(harnessDir, f, opened) {
		return decodedPreview{err: errHarnessImage}
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxLocalImageBytes+1))
	if err != nil {
		return decodedPreview{err: fmt.Errorf("read image: %w", err)}
	}
	if len(raw) > maxLocalImageBytes {
		return decodedPreview{err: fmt.Errorf("file exceeds %d MB limit", maxLocalImageBytes/1_000_000)}
	}
	return decodePreviewImage(raw, maxPreviewSide)
}

// resolveLocalImagePath maps a Markdown image destination to an absolute
// local path without touching the filesystem. It accepts file:// URLs with
// an empty or "localhost" host and plain paths; relative paths resolve
// against workspaceDir. Other schemes, network paths (leading "//", or UNC,
// device, and NT-namespace paths on Windows), and Windows drive-relative
// paths are rejected; on Windows an absolute path must start with a drive
// letter.
func resolveLocalImagePath(dest, workspaceDir string) (string, error) {
	d := strings.TrimSpace(dest)
	if d == "" {
		return "", errors.New("empty image path")
	}
	for _, r := range d {
		if unicode.IsControl(r) {
			return "", errors.New("image path contains control characters")
		}
	}
	if isNetworkPath(d) {
		return "", errors.New("network image paths are not loaded")
	}
	var p string
	switch {
	case isWindowsDrivePath(d):
		if runtime.GOOS != "windows" {
			return "", fmt.Errorf("unsupported image path %q", d)
		}
		p = d
	case urlScheme(d) != "":
		if scheme := urlScheme(d); !strings.EqualFold(scheme, "file") {
			return "", fmt.Errorf("unsupported image source scheme %q", scheme)
		}
		u, err := url.Parse(d)
		if err != nil {
			return "", fmt.Errorf("invalid file URL: %w", err)
		}
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			return "", errors.New("network image paths are not loaded")
		}
		fp, ok := parseFileURIPath(d)
		if !ok {
			return "", errors.New("file URL has no path")
		}
		p = fp
	default:
		p = filepath.FromSlash(d)
		if runtime.GOOS == "windows" && filepath.VolumeName(p) == "" && (strings.HasPrefix(p, `\`) || strings.HasPrefix(p, "/")) {
			// Rooted without a drive: use the workspace's drive, as the engine does.
			p = filepath.VolumeName(workspaceDir) + p
		}
	}
	if isNetworkPath(p) {
		return "", errors.New("network image paths are not loaded")
	}
	if runtime.GOOS == "windows" {
		// Only drive-letter volumes name local files. NT-namespace and device
		// forms such as \??\UNC\host\share (in any mix of slashes) reach
		// network shares and devices without starting with two separators.
		if vol := filepath.VolumeName(p); vol != "" && !isWindowsDrivePath(vol) {
			return "", errors.New("network image paths are not loaded")
		}
	}
	if !filepath.IsAbs(p) {
		if filepath.VolumeName(p) != "" {
			return "", fmt.Errorf("drive-relative image path %q is not supported", d)
		}
		if strings.TrimSpace(workspaceDir) == "" {
			return "", errors.New("no workspace directory to resolve a relative image path")
		}
		p = filepath.Join(workspaceDir, p)
	}
	return filepath.Clean(p), nil
}

// isNetworkPath reports whether p names a network or device location:
// anything starting with "//", plus UNC and device paths on Windows.
func isNetworkPath(p string) bool {
	if strings.HasPrefix(p, "//") {
		return true
	}
	return runtime.GOOS == "windows" && (strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, `\/`) || strings.HasPrefix(p, `/\`))
}

// isWindowsDrivePath reports whether s starts with a drive letter and colon,
// which url.Parse would otherwise read as a one-letter URL scheme.
func isWindowsDrivePath(s string) bool {
	return len(s) >= 2 && s[1] == ':' && ('a' <= s[0] && s[0] <= 'z' || 'A' <= s[0] && s[0] <= 'Z')
}

// urlScheme returns the RFC 3986 scheme of s, or "" if s has none (a scheme
// must precede any '/', '?', or '#').
func urlScheme(s string) string {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z':
		case i > 0 && ('0' <= c && c <= '9' || c == '+' || c == '-' || c == '.'):
		case i > 0 && c == ':':
			return s[:i]
		default:
			return ""
		}
	}
	return ""
}

// --- External links ---

// validateExternalURL returns the canonical form of rawURL if it is an
// absolute http, https, or mailto URL that may be handed to the operating
// system's URL handler. Anything else is rejected, including other schemes
// (file:, javascript:, custom protocol handlers), local paths, relative
// references, URLs containing control or invisible formatting characters,
// and http(s) URLs with embedded credentials (a common way to disguise the
// real host).
func validateExternalURL(rawURL string) (string, error) {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return "", errors.New("empty link")
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return "", errors.New("link contains control or invisible formatting characters")
		}
		if unicode.IsSpace(r) && r != ' ' {
			return "", errors.New("link contains unsafe whitespace")
		}
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid link: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Opaque != "" || u.Hostname() == "" {
			return "", errors.New("http(s) links must be absolute and name a host")
		}
		if u.User != nil {
			return "", errors.New("links with embedded credentials are not opened")
		}
	case "mailto":
		if u.Opaque == "" {
			return "", errors.New("mailto links must name an address")
		}
	case "":
		return "", errors.New("only absolute http, https, and mailto links can be opened")
	default:
		return "", fmt.Errorf("only http, https, and mailto links can be opened (not %q)", u.Scheme+":")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	out := u.String()
	// Go's url.URL.String() emits RawQuery and Opaque verbatim. Reject any
	// unencoded spaces, quotes, backslashes, or shell/delimiter characters in
	// the canonicalized output so Windows ShellExecuteW, xdg-open, and macOS
	// /usr/bin/open cannot split arguments or misparse the URL.
	for _, r := range out {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "", errors.New("link contains unencoded whitespace or control characters")
		}
		switch r {
		case '"', '<', '>', '\\', '`', '{', '}', '|', '^':
			return "", errors.New("link contains unsafe unencoded characters")
		}
	}
	return out, nil
}

// openURL opens rawURL with the operating system's default handler after
// validating it with validateExternalURL. It may block (for example while a
// D-Bus service starts) and must not be called on the UI goroutine; see
// openLink.
func openURL(rawURL string) error {
	u, err := validateExternalURL(rawURL)
	if err != nil {
		return err
	}
	return openURLWithOS(u)
}

// openLink opens rawURL on a background goroutine and reports any failure in
// the composer status area. It is safe to call from the UI goroutine.
func (a *App) openLink(rawURL string) {
	canon, err := validateExternalURL(rawURL)
	a.mu.Lock()
	a.linkErr = ""
	if err != nil {
		a.linkErr = err.Error()
	}
	a.mu.Unlock()
	a.requestRedraw()
	if err != nil {
		return
	}
	open := a.openExternal
	if open == nil {
		open = openURL
	}
	go func() {
		if err := open(canon); err != nil {
			a.mu.Lock()
			a.linkErr = err.Error()
			a.mu.Unlock()
			a.requestRedraw()
		}
	}()
}

// --- Spilled-log paging ---

// reset returns the spill view to preview mode, clears any loaded page state,
// and invalidates any in-flight page read.
func (sv *spillViewState) reset() {
	sv.active = false
	sv.loading = false
	sv.reqGen++ // Discard any page read still in flight.
	sv.text = ""
	sv.startLine = 0
	sv.endLine = 0
	sv.totalLines = 0
	sv.totalBytes = 0
	sv.hasMore = false
	sv.err = ""
	sv.pageStarts = nil
	sv.next = spillPos{}
}

// requestSpillPage loads a page of tc's spilled log on a background
// goroutine. The log is identified by the card's call seq when it has one
// (call IDs can repeat across turns) and by its call ID otherwise. nav
// selects the page relative to the one shown: the first page, the page after
// it, or exactly the page before it (from sv.pageStarts).
func (a *App) requestSpillPage(sv *spillViewState, tc hitl.ToolCard, nav spillNav) {
	start := spillPos{line: 1}
	switch nav {
	case spillNext:
		if len(sv.pageStarts) == 0 || !sv.hasMore {
			return
		}
		start = sv.next
	case spillPrev:
		if len(sv.pageStarts) < 2 {
			return
		}
		start = sv.pageStarts[len(sv.pageStarts)-2]
	}
	sv.reqGen++
	gen := sv.reqGen
	sv.active = true
	sv.loading = true
	if nav == spillFirst {
		sv.text = ""
		sv.startLine = 0
		sv.endLine = 0
		sv.totalLines = 0
		sv.totalBytes = 0
		sv.hasMore = false
		sv.err = ""
		sv.pageStarts = nil
		sv.next = spillPos{}
	}
	eng := a.eng
	callSeq, callID := tc.CallSeq, tc.CallID
	go func() {
		res, err := eng.ReadSpillPage(callSeq, callID, start.line, start.byte, spillPageLines)
		a.postUI(func() { sv.applyPage(gen, nav, start, res, err) }, true)
	}()
}

// applyPage records the result of the page request numbered gen, unless a
// newer request or a return to the preview superseded it. A failed request
// leaves the last loaded page and its page history intact.
func (sv *spillViewState) applyPage(gen uint64, nav spillNav, start spillPos, res session.HistoryResult, err error) {
	if gen != sv.reqGen {
		return
	}
	sv.loading = false
	if err != nil {
		sv.err = err.Error()
		return
	}
	sv.err = ""
	sv.text = res.SpillText
	sv.startLine = res.StartLine
	sv.endLine = res.EndLine
	sv.totalLines = res.TotalLines
	sv.totalBytes = res.TotalBytes
	sv.hasMore = res.HasMore
	sv.next = spillPos{line: res.NextStartLine, byte: res.NextStartByte}
	switch nav {
	case spillFirst:
		sv.pageStarts = append(sv.pageStarts[:0], start)
	case spillNext:
		sv.pageStarts = append(sv.pageStarts, start)
	case spillPrev:
		sv.pageStarts = sv.pageStarts[:len(sv.pageStarts)-1]
	}
}

// --- Widget state accessors & formatters ---

// widgetSweepInterval is how often, in frames, sweepWidgetState runs, and how
// many frames a copyClicks or selectables entry survives without being laid
// out.
const widgetSweepInterval = 600

// widgetUseKey identifies an entry of copyClicks (selectable false) or
// selectables (selectable true).
type widgetUseKey struct {
	selectable bool
	key        string
}

func (a *App) touchWidget(k widgetUseKey) {
	if a.widgetLastUse == nil {
		a.widgetLastUse = make(map[widgetUseKey]uint64)
	}
	a.widgetLastUse[k] = a.widgetFrame
}

// sweepWidgetState drops the copy buttons and text selections of content
// that has not been laid out recently (scrolled far away, collapsed, or no
// longer on the board), so a long session does not keep a widget, and the
// text a Selectable holds, for everything it ever showed. Lists lay out only
// visible rows, and a dropped entry is recreated empty when its content is
// shown again.
func (a *App) sweepWidgetState() {
	for k, last := range a.widgetLastUse {
		if a.widgetFrame-last < widgetSweepInterval {
			continue
		}
		delete(a.widgetLastUse, k)
		if k.selectable {
			delete(a.selectables, k.key)
		} else {
			delete(a.copyClicks, k.key)
		}
	}
}

func getOrInit[K comparable, V any](m map[K]*V, key K) *V {
	if v, ok := m[key]; ok {
		return v
	}
	v := new(V)
	m[key] = v
	return v
}

func (a *App) attachDelClick(id uint64) *widget.Clickable         { return getOrInit(a.attachDelClicks, id) }
func (a *App) stepClick(k string) *widget.Clickable               { return getOrInit(a.stepClicks, k) }
func (a *App) turnClick(turnID int) *widget.Clickable             { return getOrInit(a.turnClicks, turnID) }
func (a *App) toolClick(key toolCardKey) *widget.Clickable        { return getOrInit(a.toolToggleClick, key) }
func (a *App) spillView(key toolCardKey) *spillViewState          { return getOrInit(a.toolSpillViews, key) }
func (a *App) reasonToggleClick(k narrationKey) *widget.Clickable { return getOrInit(a.reasonClick, k) }

func (a *App) copyClick(key string) *widget.Clickable {
	a.touchWidget(widgetUseKey{key: key})
	return getOrInit(a.copyClicks, key)
}

func (a *App) selectable(key string) *widget.Selectable {
	a.touchWidget(widgetUseKey{selectable: true, key: key})
	return getOrInit(a.selectables, key)
}

func (a *App) decisionClick(k decisionOptionKey) *widget.Clickable {
	return getOrInit(a.decisionClicks, k)
}
func (a *App) quizToggle(turnID int) *widget.Clickable { return getOrInit(a.quizToggleBtn, turnID) }
func (a *App) quizOptClick(key quizOptionKey) *widget.Clickable {
	return getOrInit(a.quizOptClicks, key)
}

func (a *App) decisionSlider(key string, initial float32) *widget.Float {
	if f, ok := a.decisionSliders[key]; ok {
		return f
	}
	f := &widget.Float{Value: initial}
	a.decisionSliders[key] = f
	return f
}

func (a *App) decisionEditor(key, initial string) *widget.Editor {
	if ed, ok := a.decisionEditors[key]; ok {
		return ed
	}
	ed := &widget.Editor{SingleLine: true}
	if initial != "" {
		ed.SetText(initial)
	}
	a.decisionEditors[key] = ed
	return ed
}

func formatDecimalK(tokens int) string {
	if tokens < 1000 {
		return fmt.Sprintf("%d", tokens)
	}
	return fmt.Sprintf("%.1fk", float64(tokens)/1000.0)
}

func formatThresholdK(tokens int) string {
	if tokens < 1000 {
		return fmt.Sprintf("%d", tokens)
	}
	if tokens%1000 == 0 {
		return fmt.Sprintf("%dk", tokens/1000)
	}
	return fmt.Sprintf("%.1fk", float64(tokens)/1000.0)
}

func formatDur(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	secs := int(d.Seconds())
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	mins := secs / 60
	rem := secs % 60
	if mins < 60 {
		return fmt.Sprintf("%dm%02ds", mins, rem)
	}
	hrs := mins / 60
	return fmt.Sprintf("%dh%02dm", hrs, mins%60)
}

func truncateRunes(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

// reasoningAnchor returns up to reasoningAnchorBytes of the leading
// non-whitespace runes of s, so EventItemDone whitespace reformatting does not
// invalidate an expanded reasoning trace's identity.
func reasoningAnchor(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsSpace(r) {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > reasoningAnchorBytes {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

// matchesReasoningAnchor reports whether the leading non-whitespace runes of
// text match anchor (as produced by reasoningAnchor).
func matchesReasoningAnchor(text, anchor string) bool {
	if anchor == "" {
		return strings.TrimSpace(text) == ""
	}
	pos := 0
	for _, r := range text {
		if unicode.IsSpace(r) {
			continue
		}
		ar, sz := utf8.DecodeRuneInString(anchor[pos:])
		if r != ar {
			return false
		}
		pos += sz
		if pos >= len(anchor) {
			return true
		}
	}
	return false
}
