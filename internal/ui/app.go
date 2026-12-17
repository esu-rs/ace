package ui

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"gioui.org/app"
	"gioui.org/font"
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
	_ "golang.org/x/image/webp"

	"github.com/esu-rs/ace/internal/engine"
	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/session"
	"github.com/esu-rs/ace/internal/ui/fonts"
)

const (
	spillPageLines        = 200
	maxComposerAttachByte = 20 * 1000 * 1000 // 20 MB
	maxInlineImageDim     = 8192
	maxInlineImagePixels  = 25_000_000 // 25 MP decompression-bomb guard (~100 MB RGBA max)
	maxInlinePreviewDp    = 300
)

type cachedToolImage struct {
	byteLen int
	ready   bool
	op      paint.ImageOp
	width   int
	height  int
	errMsg  string
}

type spillViewState struct {
	active     bool
	text       string
	startLine  int
	endLine    int
	totalLines int
	totalBytes int
	hasMore    bool
	err        string
	loadBtn    widget.Clickable
	prevBtn    widget.Clickable
	nextBtn    widget.Clickable
	previewBtn widget.Clickable
}

// App renders ace's 4-panel HITL Gio interface strictly decoupled from core logic.
type App struct {
	eng    *engine.Engine
	th     *material.Theme
	win    *app.Window
	picker *filePicker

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
	attachErr            string
	lastErr              string

	// Live-follow vs. time-travel snapshot navigation & Middle-pane smooth auto-scroll.
	followLive         bool
	selectedTurnID     int
	selectedStepID     string
	lastRenderedTurnID int
	lastRenderedStepID string
	collapsedTurns     map[int]bool
	middlePinnedBottom bool
	middleWheelTag     struct{}
	middleWheelRemPx   float64
	lastMiddleScrollAt time.Time
	scrollBottomBtn    widget.Clickable

	// Interactive widget state caches (UI thread only).
	leftList        widget.List
	middleList      widget.List
	rightList       widget.List
	attachChipsList widget.List
	composer        widget.Editor
	attachBtn       widget.Clickable
	attachDelClicks map[uint64]*widget.Clickable
	sendBtn         widget.Clickable
	cancelBtn       widget.Clickable
	compactBtn      widget.Clickable
	jumpLiveBtn     widget.Clickable
	stepClicks      map[string]*widget.Clickable
	turnClicks      map[int]*widget.Clickable
	toolExpanded    map[string]bool
	toolToggleClick map[string]*widget.Clickable
	toolSpillViews  map[string]*spillViewState
	toolImages      map[string]*cachedToolImage
	reasonExpanded  map[string]bool
	reasonClick     map[string]*widget.Clickable
	copyClicks      map[string]*widget.Clickable
	selectables     map[string]*widget.Selectable
	mdCache         map[string]cachedMarkdown
	composerDropTag struct{}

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
	decisionClicks        map[string]*widget.Clickable
	decisionSliders       map[string]*widget.Float
	decisionEditors       map[string]*widget.Editor
	activeApprovalCallID  string
	activeDecCallID       string
	activeDecTitle        string
	lastScrolledPromptKey string

	// Optional Finished comprehension quiz state.
	quizExpanded  map[int]bool
	quizToggleBtn map[int]*widget.Clickable
	quizPicked    map[string]string
	quizOptClicks map[string]*widget.Clickable
	panelRuntimes map[string]*panelRuntime
}

// NewApp constructs a Gio UI controller attached to eng.
func NewApp(eng *engine.Engine) *App {
	b, tel, appP, decP, tlsP := eng.Snapshot()
	return &App{
		eng:                eng,
		th:                 newAceTheme(),
		board:              b,
		telemetry:          tel,
		pendingApproval:    appP,
		pendingDecision:    decP,
		pendingTLS:         tlsP,
		followLive:         true,
		middlePinnedBottom: true,
		collapsedTurns:     make(map[int]bool),
		leftList:           widget.List{List: layout.List{Axis: layout.Vertical}},
		middleList:         widget.List{List: layout.List{Axis: layout.Vertical}},
		rightList:          widget.List{List: layout.List{Axis: layout.Vertical}},
		attachChipsList:    widget.List{List: layout.List{Axis: layout.Horizontal}},
		composer:           widget.Editor{Submit: true},
		attachDelClicks:    make(map[uint64]*widget.Clickable),
		stepClicks:         make(map[string]*widget.Clickable),
		turnClicks:         make(map[int]*widget.Clickable),
		toolExpanded:       make(map[string]bool),
		toolToggleClick:    make(map[string]*widget.Clickable),
		toolSpillViews:     make(map[string]*spillViewState),
		toolImages:         make(map[string]*cachedToolImage),
		reasonExpanded:     make(map[string]bool),
		reasonClick:        make(map[string]*widget.Clickable),
		copyClicks:         make(map[string]*widget.Clickable),
		selectables:        make(map[string]*widget.Selectable),
		mdCache:            make(map[string]cachedMarkdown),
		decisionAnswers:    make(map[string]any),
		decisionClicks:     make(map[string]*widget.Clickable),
		decisionSliders:    make(map[string]*widget.Float),
		decisionEditors:    make(map[string]*widget.Editor),
		quizExpanded:       make(map[int]bool),
		quizToggleBtn:      make(map[int]*widget.Clickable),
		quizPicked:         make(map[string]string),
		quizOptClicks:      make(map[string]*widget.Clickable),
		panelRuntimes:      make(map[string]*panelRuntime),
	}
}

// Run opens the foreground Gio window and pumps engine events until closed.
func (a *App) Run(w *app.Window) error {
	a.win = w
	a.picker = newFilePicker()

	w.Option(
		app.Title("ace — Human-in-the-Loop Coding Harness"),
		app.Size(unit.Dp(1380), unit.Dp(860)),
	)

	events := a.eng.Subscribe()
	stopPump := make(chan struct{})
	defer close(stopPump)

	// Event pump + 1s timer ticker for live wall-clock display.
	go func() {
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case ev := <-events:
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
		switch e := evt.(type) {
		case app.DestroyEvent:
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
		a.followLive = true
		a.middlePinnedBottom = true
		a.middleWheelRemPx = 0
		a.selectedTurnID = board.ActiveTurnID
		a.selectedStepID = board.ActiveStepID
		gtx.Execute(op.InvalidateCmd{})
	}

	if board != nil && (a.selectedStepID == "" || a.followLive) {
		a.selectedTurnID = board.ActiveTurnID
		a.selectedStepID = board.ActiveStepID
	} else if board != nil && len(board.Turns) > 0 && board.Step(a.selectedTurnID, a.selectedStepID) == nil {
		// If a previously clicked placeholder/pending step was replaced in ApplyUpdate,
		// snap cleanly back to the active live step rather than showing a blank state.
		a.followLive = true
		a.middlePinnedBottom = true
		a.middleWheelRemPx = 0
		a.selectedTurnID = board.ActiveTurnID
		a.selectedStepID = board.ActiveStepID
	}

	if a.selectedTurnID != a.lastRenderedTurnID || a.selectedStepID != a.lastRenderedStepID {
		if a.lastRenderedStepID != "" {
			a.middleList.Position = layout.Position{}
			a.rightList.Position = layout.Position{}
			a.middleWheelRemPx = 0
			a.lastMiddleScrollAt = time.Time{}
			a.middlePinnedBottom = a.followLive
		}
		a.lastRenderedTurnID = a.selectedTurnID
		a.lastRenderedStepID = a.selectedStepID
	}

	// Reset approval feedback editor whenever an approval prompt clears or changes CallID.
	if appP == nil {
		if a.activeApprovalCallID != "" {
			a.activeApprovalCallID = ""
			a.approvalNoteEd.SetText("")
		}
	} else if appP.CallID != a.activeApprovalCallID {
		a.activeApprovalCallID = appP.CallID
		a.approvalNoteEd.SetText("")
	}

	// Clear stale decision drafts if a turn finished or was canceled while idle.
	if decP == nil && !tel.Busy && (a.activeDecCallID != "" || len(a.decisionAnswers) > 0) {
		a.resetDecisionDrafts()
	}

	// Initialize or preserve decision draft cache. When a decision_prompt is
	// re-presented with the same title after pre-decision Q&A ("Ask First"),
	// keep the user's draft selections, sliders, editors, and rationale note,
	// while filtering out obsolete questions/options and restoring embedded _visual_state.
	if decP != nil && decP.CallID != a.activeDecCallID {
		preservingDraft := len(decP.QA) > 0 && ((a.activeDecTitle != "" && decP.Spec.Title == a.activeDecTitle) || len(a.decisionAnswers) > 0)
		a.activeDecCallID = decP.CallID
		a.activeDecTitle = decP.Spec.Title
		a.decisionAskEd.SetText("")
		scopeKey := decisionPanelScopeKey(*decP)
		if !preservingDraft {
			a.decisionAnswers = make(map[string]any)
			a.decisionClicks = make(map[string]*widget.Clickable)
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
					return material.List(a.th, &a.leftList).Layout(gtx, len(board.Turns), func(gtx layout.Context, idx int) layout.Dimensions {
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
					a.selectedTurnID = tb.TurnID
					a.selectedStepID = t.ID
					a.followLive = (tb.TurnID == board.ActiveTurnID && t.ID == board.ActiveStepID)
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
									lbl.TextSize = unit.Sp(14)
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
									return drawPill(gtx, a.th, "LIVE", uiPalette.Good, uiPalette.GoodBg)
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
			var blocks []layout.Widget

			if step == nil {
				a.mu.Lock()
				startupErr := a.lastErr
				a.mu.Unlock()
				if startupErr != "" {
					blocks = append(blocks, func(gtx layout.Context) layout.Dimensions {
						return fillRoundedCard(gtx, uiPalette.DangerBg, uiPalette.Danger, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
							lbl := material.Caption(a.th, "Error: "+startupErr)
							lbl.Color = uiPalette.Danger
							return lbl.Layout(gtx)
						})
					})
				}
				blocks = append(blocks, func(gtx layout.Context) layout.Dimensions {
					return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(8), unit.Dp(16), func(gtx layout.Context) layout.Dimensions {
						lbl := material.Body2(a.th, fmt.Sprintf("Ready in %s.\nMain: %s (%s) • Reviewer: %s (%s)\nZDR enforced • TLS 1.3 + PQC verified before transmitting credentials.",
							tel.WorkspaceDir, tel.MainModel, tel.MainEffort, tel.ReviewerModel, tel.ReviewerEffort))
						lbl.Color = uiPalette.TextMuted
						return lbl.Layout(gtx)
					})
				})
			} else {
				for _, w := range a.orderedStepBlocks(step) {
					blocks = append(blocks, w)
				}

				// Finished summary + optional comprehension quiz.
				if step.StepID == hitl.FinishedStepID {
					if step.FinishedSummary != "" {
						sum := step.FinishedSummary
						blocks = append(blocks, func(gtx layout.Context) layout.Dimensions {
							return a.layoutFinishedSummary(gtx, step.TurnID, sum)
						})
					}
					if step.FinishedQuiz != nil && len(step.FinishedQuiz.Questions) > 0 {
						q := *step.FinishedQuiz
						blocks = append(blocks, func(gtx layout.Context) layout.Dimensions {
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
					blocks = append(blocks, func(gtx layout.Context) layout.Dimensions {
						return a.layoutTLSDowngradeCard(gtx, p)
					})
				}
				if appP != nil {
					p := *appP
					activePromptKey = "app:" + p.CallID
					blocks = append(blocks, func(gtx layout.Context) layout.Dimensions {
						return a.layoutApprovalCard(gtx, p)
					})
				}
				if decP != nil {
					d := *decP
					activePromptKey = "dec:" + d.CallID
					blocks = append(blocks, func(gtx layout.Context) layout.Dimensions {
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

			if step != nil && len(blocks) == 0 {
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
				blocks = append(blocks, func(gtx layout.Context) layout.Dimensions {
					return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(8), unit.Dp(14), func(gtx layout.Context) layout.Dimensions {
						lbl := material.Body2(a.th, msg)
						lbl.Color = uiPalette.TextMuted
						return lbl.Layout(gtx)
					})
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

// layoutSmoothMiddleList renders the Middle pane's block stream with:
//   - container-edge scrollbar (horizontal padding inside list items, matching
//     18dp bottom margin on the bottommost block);
//   - 60/120+ FPS exponential smooth wheel scrolling (positioned below child
//     widgets in the Z-stack so flowchart pan/zoom still receives wheel events);
//   - smooth auto-follow when attached to the bottom, immediate detach on upward
//     scroll/drag, and a floating down-arrow button to glide back to bottom.
func (a *App) layoutSmoothMiddleList(gtx layout.Context, blocks []layout.Widget, viewingSnapshot bool) layout.Dimensions {
	if a.scrollBottomBtn.Clicked(gtx) {
		a.middlePinnedBottom = true
		a.middleWheelRemPx = 0
		pos := a.middleList.Position
		if keepWindow := pos.Count + 4; len(blocks) > keepWindow && pos.First < len(blocks)-keepWindow {
			a.middleList.Position.First = len(blocks) - keepWindow
			a.middleList.Position.Offset = 0
		}
		if !viewingSnapshot {
			a.followLive = true
		}
		gtx.Execute(op.InvalidateCmd{})
	}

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

	now := gtx.Now
	if now.IsZero() {
		now = time.Now()
	}
	dt := 1.0 / 60.0
	if !a.lastMiddleScrollAt.IsZero() {
		if d := now.Sub(a.lastMiddleScrollAt).Seconds(); d > 0 {
			if d > 0.05 {
				dt = 0.05
			} else {
				dt = d
			}
		}
	}
	a.lastMiddleScrollAt = now

	if math.Abs(a.middleWheelRemPx) >= 0.5 {
		alpha := 1.0 - math.Exp(-24.0*dt)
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
		if intStep > 0 && pos.Count > 0 && pos.First+pos.Count >= len(blocks) {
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
		}
	} else {
		a.middleWheelRemPx = 0
		if a.middlePinnedBottom && a.middleList.Position.BeforeEnd && len(blocks) > 0 {
			pos := a.middleList.Position
			if keepWindow := pos.Count + 6; pos.Count > 0 && len(blocks) > keepWindow && pos.First < len(blocks)-keepWindow {
				a.middleList.Position.First = len(blocks) - (pos.Count + 4)
				a.middleList.Position.Offset = 0
				pos = a.middleList.Position
			}
			remPx := 0
			if pos.OffsetLast < 0 {
				remPx += -pos.OffsetLast
			}
			if remItems := len(blocks) - (pos.First + pos.Count); remItems > 0 {
				avgH := 72
				if pos.Length > 0 {
					if h := pos.Length / len(blocks); h > 24 {
						avgH = h
					}
				}
				remPx += remItems * avgH
			}
			if remPx > 0 {
				alpha := 1.0 - math.Exp(-18.0*dt)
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

	preFirst := a.middleList.Position.First
	preOffset := a.middleList.Position.Offset

	return layout.Stack{}.Layout(gtx,
		layout.Stacked(func(gtx layout.Context) layout.Dimensions {
			dims := material.List(a.th, &a.middleList).Layout(gtx, len(blocks), func(gtx layout.Context, idx int) layout.Dimensions {
				topPad := unit.Dp(6)
				if idx == 0 {
					topPad = unit.Dp(14)
				}
				botPad := unit.Dp(6)
				if idx == len(blocks)-1 {
					botPad = unit.Dp(18)
				}
				m := op.Record(gtx.Ops)
				itemDims := layout.Inset{
					Top:    topPad,
					Bottom: botPad,
					Left:   unit.Dp(18),
					Right:  unit.Dp(18),
				}.Layout(gtx, blocks[idx])
				itemCall := m.Stop()

				if itemDims.Size.X > 0 && itemDims.Size.Y > 0 {
					area := clip.Rect{Max: itemDims.Size}.Push(gtx.Ops)
					pass := pointer.PassOp{}.Push(gtx.Ops)
					event.Op(gtx.Ops, &a.middleWheelTag)
					pass.Pop()
					area.Pop()
				}
				itemCall.Add(gtx.Ops)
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
			movedUp := after.First < preFirst || (after.First == preFirst && after.Offset < preOffset)
			if movedUp && after.BeforeEnd {
				a.middlePinnedBottom = false
				a.middleWheelRemPx = 0
			} else if !after.BeforeEnd && a.middleWheelRemPx >= 0 && !viewingSnapshot {
				a.middlePinnedBottom = true
			}
			if a.middlePinnedBottom && after.BeforeEnd {
				gtx.Execute(op.InvalidateCmd{})
			}
			return dims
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

type orderedStepItem struct {
	hasOrder bool
	order    int
	seq      int
	kind     string // for testing/inspection
	widget   layout.Widget
}

// orderedStepBlocks interleaves reasoning traces, narrations, visual panels, tool
// cards, and submitted decisions in strict chronological order top-to-bottom.
func (a *App) orderedStepBlocks(step *hitl.StepSnapshot) []layout.Widget {
	ordered := a.collectOrderedStepItems(step)
	out := make([]layout.Widget, len(ordered))
	for i, item := range ordered {
		out[i] = item.widget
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
		seq++
		items = append(items, orderedStepItem{
			hasOrder: n.Order > 0,
			order:    n.Order,
			seq:      seq,
			kind:     fmt.Sprintf("%s#%d", n.Kind, idx),
			widget: func(gtx layout.Context) layout.Dimensions {
				return a.layoutNarrationBlock(gtx, fmt.Sprintf("%d:%s:%d", step.TurnID, step.StepID, idx), n)
			},
		})
	}
	for _, vis := range step.Visuals {
		v := vis
		scopeKey := fmt.Sprintf("step:%d:%s:%s", step.TurnID, step.StepID, v.ID)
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
		seq++
		items = append(items, orderedStepItem{
			hasOrder: c.Order > 0,
			order:    c.Order,
			seq:      seq,
			kind:     "tool:" + c.CallID,
			widget: func(gtx layout.Context) layout.Dimensions {
				return a.layoutToolCard(gtx, c)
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

func (a *App) layoutNarrationBlock(gtx layout.Context, key string, n hitl.NarrationEntry) layout.Dimensions {
	if n.Kind == "reasoning" {
		clk := a.reasonToggleClick(key)
		if clk.Clicked(gtx) {
			a.reasonExpanded[key] = !a.reasonExpanded[key]
		}
		expanded := a.reasonExpanded[key]
		label := "Reasoning trace (click to expand)"
		if expanded {
			label = "Reasoning trace"
		}
		return fillRoundedCard(gtx, uiPalette.VioletBg, uiPalette.Violet, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
			var parts []layout.FlexChild
			parts = append(parts, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return clk.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return drawChevron(gtx, expanded, uiPalette.Violet)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(5)}.Layout),
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							lbl := material.Caption(a.th, label)
							lbl.Color = uiPalette.Violet
							lbl.Font.Weight = font.SemiBold
							return lbl.Layout(gtx)
						}),
					)
				})
			}))
			if expanded {
				parts = append(parts, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return a.layoutMarkdown(gtx, "reason:"+key, n.Text, mdThemeOpts{
							BaseSize:  unit.Sp(14.5),
							TextColor: uiPalette.TextMuted,
							MutedCol:  uiPalette.TextMuted,
							CodeBg:    uiPalette.Card,
						})
					})
				}))
			}
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, parts...)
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
	cpClk := a.copyClick(key)
	if cpClk.Clicked(gtx) {
		copyToClipboard(gtx, n.Text)
	}
	return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(8), unit.Dp(12), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.layoutMarkdown(gtx, "nar:"+key, n.Text, defaultMDTheme())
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

func (a *App) isToolExpanded(tc hitl.ToolCard) bool {
	if exp, exists := a.toolExpanded[tc.CallID]; exists {
		return exp
	}
	return tc.ToolName == "view_attachment" && len(tc.ImageBytes) > 0
}

func (a *App) resolveToolImage(callID string, raw []byte) *cachedToolImage {
	if len(raw) == 0 {
		return nil
	}
	if cached, ok := a.toolImages[callID]; ok && cached.byteLen == len(raw) {
		return cached
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		entry := &cachedToolImage{
			byteLen: len(raw),
			errMsg:  "Inline preview unavailable: " + err.Error(),
		}
		a.toolImages[callID] = entry
		return entry
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxInlineImageDim || cfg.Height > maxInlineImageDim ||
		int64(cfg.Width)*int64(cfg.Height) > maxInlineImagePixels {
		entry := &cachedToolImage{
			byteLen: len(raw),
			width:   cfg.Width,
			height:  cfg.Height,
			errMsg:  fmt.Sprintf("Inline preview skipped (%d×%d exceeds %d MP inline preview cap).", cfg.Width, cfg.Height, maxInlineImagePixels/1_000_000),
		}
		a.toolImages[callID] = entry
		return entry
	}
	decoded, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		entry := &cachedToolImage{
			byteLen: len(raw),
			width:   cfg.Width,
			height:  cfg.Height,
			errMsg:  "Inline preview decode failed: " + err.Error(),
		}
		a.toolImages[callID] = entry
		return entry
	}
	imgOp := paint.NewImageOp(decoded)
	imgOp.Filter = paint.FilterLinear
	b := decoded.Bounds()
	entry := &cachedToolImage{
		byteLen: len(raw),
		ready:   true,
		op:      imgOp,
		width:   b.Dx(),
		height:  b.Dy(),
	}
	a.toolImages[callID] = entry
	return entry
}

func (a *App) layoutToolCard(gtx layout.Context, tc hitl.ToolCard) layout.Dimensions {
	clk := a.toolClick(tc.CallID)
	expanded := a.isToolExpanded(tc)
	if clk.Clicked(gtx) {
		expanded = !expanded
		a.toolExpanded[tc.CallID] = expanded
	}
	stFg, stBg := toneColors(tc.Status)

	return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
		var rows []layout.FlexChild
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return clk.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return drawChevron(gtx, expanded, uiPalette.Accent)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(5)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						lbl := material.Caption(a.th, tc.ToolName)
						lbl.Font.Typeface = fonts.MonoTypeface
						lbl.Font.Weight = font.Bold
						lbl.Color = uiPalette.Accent
						return layout.Inset{Right: unit.Dp(8)}.Layout(gtx, lbl.Layout)
					}),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						lbl := material.Caption(a.th, tc.Summary)
						lbl.Font.Typeface = fonts.MonoTypeface
						lbl.Color = uiPalette.Text
						lbl.MaxLines = 1
						return lbl.Layout(gtx)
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
			})
		}))

		if expanded {
			var imgEntry *cachedToolImage
			if tc.ToolName == "view_attachment" && len(tc.ImageBytes) > 0 {
				imgEntry = a.resolveToolImage(tc.CallID, tc.ImageBytes)
			}
			if imgEntry != nil {
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return fillRoundedCard(gtx, uiPalette.Bg, uiPalette.Border, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
							if !imgEntry.ready {
								lbl := material.Caption(a.th, imgEntry.errMsg)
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
										Src:      imgEntry.op,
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
									meta = append(meta, fmt.Sprintf("%d×%d", imgEntry.width, imgEntry.height))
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
						})
					})
				}))
			}
			if tc.ReviewerReason != "" {
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						lbl := material.Caption(a.th, "Reviewer: "+tc.ReviewerReason)
						lbl.Color = uiPalette.TextMuted
						return lbl.Layout(gtx)
					})
				}))
			}
			showTextOutput := (tc.Output != "" || tc.HasSpill) && (imgEntry == nil || !imgEntry.ready)
			if showTextOutput {
				sv := a.spillView(tc.CallID)
				if tc.HasSpill {
					if sv.loadBtn.Clicked(gtx) {
						a.loadSpillPage(sv, tc.CallID, 1)
					}
					if sv.prevBtn.Clicked(gtx) && sv.startLine > 1 {
						prevStart := sv.startLine - spillPageLines
						if prevStart < 1 {
							prevStart = 1
						}
						a.loadSpillPage(sv, tc.CallID, prevStart)
					}
					if sv.nextBtn.Clicked(gtx) && sv.hasMore {
						a.loadSpillPage(sv, tc.CallID, sv.endLine+1)
					}
					if sv.previewBtn.Clicked(gtx) {
						sv.active = false
					}
				}

				displayText := tc.Output
				if sv.active {
					if sv.err != "" {
						displayText = "Error loading spilled log: " + sv.err
					} else {
						displayText = sv.text
					}
				}

				cpClk := a.copyClick("tool:" + tc.CallID)
				if cpClk.Clicked(gtx) {
					copyToClipboard(gtx, displayText)
				}
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return fillRoundedCard(gtx, uiPalette.Bg, uiPalette.Border, unit.Dp(4), unit.Dp(6), func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									lbl := material.Caption(a.th, displayText)
									lbl.State = a.selectable("tool:" + tc.CallID)
									lbl.Font.Typeface = fonts.MonoTypeface
									lbl.TextSize = unit.Sp(13)
									lbl.Color = uiPalette.Text
									return lbl.Layout(gtx)
								}),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
										var footer []layout.FlexChild
										if tc.HasSpill {
											if !sv.active {
												footer = append(footer, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
													return drawActionButton(gtx, a.th, &sv.loadBtn, fmt.Sprintf("Page full log (%d lines/page)", spillPageLines), uiPalette.Accent, uiPalette.AccentSoft)
												}))
											} else {
												footer = append(footer,
													layout.Rigid(func(gtx layout.Context) layout.Dimensions {
														info := fmt.Sprintf("Spill lines %d–%d of %d (%s B)", sv.startLine, sv.endLine, sv.totalLines, formatDecimalK(sv.totalBytes))
														lbl := material.Caption(a.th, info)
														lbl.Color = uiPalette.TextMuted
														return layout.Inset{Right: unit.Dp(8)}.Layout(gtx, lbl.Layout)
													}),
												)
												if sv.startLine > 1 {
													footer = append(footer,
														layout.Rigid(func(gtx layout.Context) layout.Dimensions {
															return drawActionButton(gtx, a.th, &sv.prevBtn, "Prev", uiPalette.Text, uiPalette.Card)
														}),
														layout.Rigid(layout.Spacer{Width: unit.Dp(4)}.Layout),
													)
												}
												if sv.hasMore {
													footer = append(footer,
														layout.Rigid(func(gtx layout.Context) layout.Dimensions {
															return drawActionButton(gtx, a.th, &sv.nextBtn, "Next", uiPalette.Text, uiPalette.Card)
														}),
														layout.Rigid(layout.Spacer{Width: unit.Dp(4)}.Layout),
													)
												}
												footer = append(footer, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
													return drawActionButton(gtx, a.th, &sv.previewBtn, "Preview", uiPalette.TextMuted, uiPalette.Card)
												}))
											}
										}
										footer = append(footer,
											layout.Flexed(1, func(gtx layout.Context) layout.Dimensions { return layout.Dimensions{} }),
											layout.Rigid(func(gtx layout.Context) layout.Dimensions {
												return drawActionButton(gtx, a.th, cpClk, "Copy", uiPalette.TextMuted, uiPalette.Card)
											}),
										)
										return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx, footer...)
									})
								}),
							)
						})
					})
				}))
			}
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

func (a *App) layoutTLSDowngradeCard(gtx layout.Context, p engine.TLSDowngradePrompt) layout.Dimensions {
	if a.tlsApproveBtn.Clicked(gtx) {
		a.eng.ResolveTLSDowngrade(true, p.Observed.Version < 0x0304)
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
				msg := fmt.Sprintf("%s\nObserved: %s • Key exchange: %s\nNo HTTP headers or API key bytes were sent.",
					p.Reason, p.Observed.VersionName, p.Observed.CurveName)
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

func (a *App) layoutApprovalCard(gtx layout.Context, p engine.ApprovalPrompt) layout.Dimensions {
	if a.approveBtn.Clicked(gtx) {
		note := a.approvalNoteEd.Text()
		a.approvalNoteEd.SetText("")
		a.eng.ResolveApproval(p.CallID, true, note)
	}
	if a.denyBtn.Clicked(gtx) {
		note := a.approvalNoteEd.Text()
		a.approvalNoteEd.SetText("")
		a.eng.ResolveApproval(p.CallID, false, note)
	}

	target := p.Command
	if p.ToolName == "view_attachment" {
		target = p.FilePath
	}

	return fillRoundedCard(gtx, uiPalette.WarnBg, uiPalette.Warn, unit.Dp(8), unit.Dp(12), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				title := fmt.Sprintf("Human Approval Required — %s", p.ToolName)
				if p.FailClosed {
					title += " (Fail-Closed Escalation)"
				}
				lbl := material.Body1(a.th, title)
				lbl.Font.Weight = font.Bold
				lbl.Color = uiPalette.Warn
				return lbl.Layout(gtx)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				txt := "Reviewer: " + p.Reason
				if p.SuggestedFix != "" {
					txt += "\nSuggested fix: " + p.SuggestedFix
				}
				lbl := material.Body2(a.th, txt)
				lbl.Color = uiPalette.Text
				return layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(6)}.Layout(gtx, lbl.Layout)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
					body := target
					if p.CWD != "" {
						body = fmt.Sprintf("cwd: %s\n%s", p.CWD, target)
					}
					lbl := material.Caption(a.th, body)
					lbl.Font.Typeface = fonts.MonoTypeface
					lbl.Color = uiPalette.Text
					return lbl.Layout(gtx)
				})
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(6), unit.Dp(6), func(gtx layout.Context) layout.Dimensions {
					ed := material.Editor(a.th, &a.approvalNoteEd, "Optional feedback for the agent if denying...")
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

func (a *App) layoutDecisionCard(gtx layout.Context, d hitl.DecisionCard) layout.Dimensions {
	if a.decisionAskBtn.Clicked(gtx) {
		q := strings.TrimSpace(a.decisionAskEd.Text())
		if q != "" {
			a.decisionAskEd.SetText("")
			a.eng.AskDecisionClarification(d.CallID, q, a.collectDecisionAnswers(d))
		}
	}
	if a.decisionSubBtn.Clicked(gtx) {
		answers := a.collectDecisionAnswers(d)
		note := a.decisionNoteEd.Text()
		a.resetDecisionDrafts()
		a.eng.SubmitDecision(d.CallID, answers, note)
	}

	return fillRoundedCard(gtx, uiPalette.CardAlt, uiPalette.Accent, unit.Dp(8), unit.Dp(14), func(gtx layout.Context) layout.Dimensions {
		var rows []layout.FlexChild
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Spacing: layout.SpaceBetween, Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					lbl := material.Body1(a.th, d.Spec.Title)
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
					return a.layoutMarkdown(gtx, "decctx:"+d.CallID, d.Spec.Context, mdThemeOpts{
						BaseSize:  unit.Sp(15.25),
						TextColor: uiPalette.Text,
						MutedCol:  uiPalette.TextMuted,
						CodeBg:    uiPalette.Card,
					})
				})
			}))
		}

		// Embedded interactive visual/tradeoff panel directly inside the decision card!
		if d.Spec.Visual != nil {
			vis := *d.Spec.Visual
			scopeKey := decisionPanelScopeKey(d)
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
								lbl := material.Caption(a.th, "You asked: "+pair.Question)
								lbl.Font.Weight = font.SemiBold
								lbl.Color = uiPalette.Text
								return lbl.Layout(gtx)
							}))
							if pair.Answer != "" {
								qaParts = append(qaParts, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return layout.Inset{Top: unit.Dp(4)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
										return a.layoutMarkdown(gtx, fmt.Sprintf("decqa:%s:%d", d.CallID, qIdx), pair.Answer, mdThemeOpts{
											BaseSize:  unit.Sp(14),
											TextColor: uiPalette.TextMuted,
											MutedCol:  uiPalette.TextMuted,
											CodeBg:    uiPalette.CardAlt,
										})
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
		lbl := material.Body2(a.th, q.Prompt)
		lbl.Font.Weight = font.SemiBold
		lbl.Color = uiPalette.Text
		return layout.Inset{Bottom: unit.Dp(6)}.Layout(gtx, lbl.Layout)
	}))

	switch q.Kind {
	case "single_choice":
		cur, _ := a.decisionAnswers[q.ID].(string)
		for _, opt := range q.Options {
			o := opt
			clk := a.decisionClick(q.ID + ":" + o.ID)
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
											lbl := material.Body2(a.th, o.Label)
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
									lbl := material.Caption(a.th, o.Description)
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
			clk := a.decisionClick(q.ID + ":" + o.ID)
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
											lbl := material.Body2(a.th, o.Label)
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
									lbl := material.Caption(a.th, o.Description)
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
			val := lerpRange(minV, maxV, float64(sl.Value))
			if q.Step > 0 && !math.IsNaN(q.Step) && !math.IsInf(q.Step, 0) {
				steps := math.Round((val - minV) / q.Step)
				if !math.IsNaN(steps) && !math.IsInf(steps, 0) {
					val = minV + steps*q.Step
				}
			}
			if val < minV {
				val = minV
			}
			if val > maxV {
				val = maxV
			}
			cur = val
			norm = safeNormRange(cur, minV, maxV)
			a.decisionAnswers[q.ID] = val
			gtx.Execute(op.InvalidateCmd{})
		}
		if !sl.Dragging() {
			sl.Value = norm
		}
		valText := formatFloatTrim(cur)
		if q.Unit != "" {
			valText += " " + q.Unit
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
				e := material.Editor(a.th, ed, q.Placeholder)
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
	a.decisionAnswers = make(map[string]any)
	a.decisionClicks = make(map[string]*widget.Clickable)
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

func decisionPanelScopeKey(d hitl.DecisionCard) string {
	if d.Spec.Visual == nil {
		return ""
	}
	return fmt.Sprintf("decision:%s:%s", d.Spec.Title, d.Spec.Visual.ID)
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
		msg := fmt.Sprintf("Decision committed: %s — %v", d.Spec.Title, d.Answers)
		if d.Note != "" {
			msg += " (Note: " + d.Note + ")"
		}
		lbl := material.Caption(a.th, msg)
		lbl.Color = uiPalette.Good
		return lbl.Layout(gtx)
	})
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
				return a.layoutMarkdown(gtx, fmt.Sprintf("fin:%d", turnID), summary, mdThemeOpts{
					BaseSize:  unit.Sp(15.75),
					TextColor: uiPalette.Text,
					MutedCol:  uiPalette.TextMuted,
					CodeBg:    uiPalette.Card,
				})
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
				qKey := fmt.Sprintf("%d:%s", turnID, item.ID)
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
							oClk := a.quizOptClick(qKey + ":" + o.ID)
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

func (a *App) layoutComposer(gtx layout.Context, tel engine.Telemetry) layout.Dimensions {
	if a.attachBtn.Clicked(gtx) {
		a.launchAttachmentPicker()
	}
	if a.sendBtn.Clicked(gtx) {
		a.submitComposer()
	}

	a.mu.Lock()
	for len(a.pendingAttachmentIDs) < len(a.pendingAttachments) {
		a.nextAttachID++
		a.pendingAttachmentIDs = append(a.pendingAttachmentIDs, a.nextAttachID)
	}
	if len(a.pendingAttachmentIDs) > len(a.pendingAttachments) {
		a.pendingAttachmentIDs = a.pendingAttachmentIDs[:len(a.pendingAttachments)]
	}
	attachments := append([]session.ContentPart(nil), a.pendingAttachments...)
	attachmentIDs := append([]uint64(nil), a.pendingAttachmentIDs...)
	picking := a.pickingFile
	attachErr := a.attachErr
	a.mu.Unlock()

	// Process remove clicks on pending attachment chips using monotonic chip IDs
	// so deleting chip 0 never aliases chip 1's widget.Clickable on the same frame.
	var removeID uint64
	for _, id := range attachmentIDs {
		if a.attachDelClick(id).Clicked(gtx) {
			removeID = id
		}
	}
	if removeID != 0 {
		delete(a.attachDelClicks, removeID)
		a.mu.Lock()
		for i, id := range a.pendingAttachmentIDs {
			if id == removeID && i < len(a.pendingAttachments) {
				a.pendingAttachments = append(a.pendingAttachments[:i], a.pendingAttachments[i+1:]...)
				a.pendingAttachmentIDs = append(a.pendingAttachmentIDs[:i], a.pendingAttachmentIDs[i+1:]...)
				break
			}
		}
		attachments = append([]session.ContentPart(nil), a.pendingAttachments...)
		attachmentIDs = append([]uint64(nil), a.pendingAttachmentIDs...)
		a.mu.Unlock()
		gtx.Execute(op.InvalidateCmd{})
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
			gtx.Execute(op.InvalidateCmd{})
		}
	}

	hint := "Describe a task or ask ace... (Enter to send, Shift+Enter for newline)"
	btnLabel := "Send"
	btnBg := uiPalette.Accent
	if tel.Busy {
		hint = "Queue a mid-turn steering message... (Enter to send, Shift+Enter for newline)"
		btnLabel = "Queue Steer"
		if tel.SteeringQueued > 0 {
			btnLabel = fmt.Sprintf("Queue (%d)", tel.SteeringQueued)
		}
		btnBg = uiPalette.Warn
	}
	attachLabel := "Attach"
	if picking {
		attachLabel = "Picking..."
	}

	m := op.Record(gtx.Ops)
	dims := layout.Inset{Top: unit.Dp(12), Bottom: unit.Dp(12), Left: unit.Dp(18), Right: unit.Dp(18)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		var rows []layout.FlexChild
		if attachErr != "" {
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				lbl := material.Caption(a.th, "Attachment error: "+attachErr)
				lbl.Color = uiPalette.Danger
				return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, lbl.Layout)
			}))
		}
		if len(attachments) > 0 {
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Bottom: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return a.attachChipsList.Layout(gtx, len(attachments), func(gtx layout.Context, idx int) layout.Dimensions {
						part := attachments[idx]
						name := part.Filename
						if name == "" {
							name = string(part.Kind)
						}
						label := fmt.Sprintf("%s (%s) ×", name, part.MIMEType)
						inset := layout.Inset{}
						if idx > 0 {
							inset.Left = unit.Dp(6)
						}
						return inset.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							return drawActionButton(gtx, a.th, a.attachDelClick(attachmentIDs[idx]), label, uiPalette.Accent, uiPalette.AccentSoft)
						})
					})
				})
			}))
		}
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.End}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return drawActionButton(gtx, a.th, &a.attachBtn, attachLabel, uiPalette.Text, uiPalette.Card)
				}),
				layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(8), unit.Dp(10), func(gtx layout.Context) layout.Dimensions {
						c := gtx
						c.Constraints.Max.Y = gtx.Dp(unit.Dp(128))
						c.Constraints.Min.Y = gtx.Dp(unit.Dp(26))
						ed := material.Editor(a.th, &a.composer, hint)
						ed.TextSize = unit.Sp(15.5)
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

func (a *App) handleComposerFileDrop(rc io.ReadCloser) {
	if rc == nil {
		return
	}
	defer rc.Close()
	raw, err := io.ReadAll(io.LimitReader(rc, 64*1024))
	if err != nil {
		a.mu.Lock()
		a.attachErr = "drop read failed: " + err.Error()
		a.mu.Unlock()
		return
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		path, ok := parseFileURIPath(line)
		if !ok {
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			a.mu.Lock()
			a.attachErr = err.Error()
			a.mu.Unlock()
			continue
		}
		part, valErr := a.readValidatedAttachment(f)
		_ = f.Close()
		if valErr != nil {
			a.mu.Lock()
			a.attachErr = valErr.Error()
			a.mu.Unlock()
			continue
		}
		a.mu.Lock()
		a.nextAttachID++
		a.pendingAttachments = append(a.pendingAttachments, part)
		a.pendingAttachmentIDs = append(a.pendingAttachmentIDs, a.nextAttachID)
		a.attachErr = ""
		a.mu.Unlock()
	}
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

func (a *App) launchAttachmentPicker() {
	if a.picker == nil {
		return
	}
	a.mu.Lock()
	if a.pickingFile {
		a.mu.Unlock()
		return
	}
	a.pickingFile = true
	a.attachErr = ""
	a.mu.Unlock()

	go func() {
		defer func() {
			a.mu.Lock()
			a.pickingFile = false
			a.mu.Unlock()
			if a.win != nil {
				a.win.Invalidate()
			}
		}()

		rc, err := a.picker.chooseFile(".png", ".jpg", ".jpeg", ".webp", ".gif", ".pdf")
		if err != nil {
			if errors.Is(err, errFilePickerCanceled) {
				return
			}
			a.mu.Lock()
			a.attachErr = err.Error()
			a.mu.Unlock()
			return
		}
		defer rc.Close()

		part, err := a.readValidatedAttachment(rc)
		if err != nil {
			a.mu.Lock()
			a.attachErr = err.Error()
			a.mu.Unlock()
			return
		}

		a.mu.Lock()
		a.nextAttachID++
		a.pendingAttachments = append(a.pendingAttachments, part)
		a.pendingAttachmentIDs = append(a.pendingAttachmentIDs, a.nextAttachID)
		a.attachErr = ""
		a.mu.Unlock()
	}()
}

func (a *App) readValidatedAttachment(rc io.ReadCloser) (session.ContentPart, error) {
	return readAttachmentWithValidator(rc, func(rawPath string, info os.FileInfo) error {
		if a.eng == nil {
			return nil
		}
		return a.eng.ValidateAttachmentFile(rawPath, info)
	})
}

func readAttachmentFromReader(rc io.ReadCloser) (session.ContentPart, error) {
	return readAttachmentWithValidator(rc, nil)
}

func readAttachmentWithValidator(rc io.ReadCloser, validate func(rawPath string, info os.FileInfo) error) (session.ContentPart, error) {
	var rawPath string
	if named, ok := rc.(interface{ Name() string }); ok {
		rawPath = strings.TrimSpace(named.Name())
	}
	var info os.FileInfo
	if statter, ok := rc.(interface{ Stat() (os.FileInfo, error) }); ok {
		st, err := statter.Stat()
		if err != nil {
			return session.ContentPart{}, fmt.Errorf("inspect file: %w", err)
		}
		info = st
		if info.IsDir() || !info.Mode().IsRegular() {
			return session.ContentPart{}, errors.New("selected attachment must be a regular file")
		}
		if info.Size() == 0 {
			return session.ContentPart{}, errors.New("selected file is empty")
		}
		if info.Size() > maxComposerAttachByte {
			return session.ContentPart{}, fmt.Errorf("file exceeds %d MB limit", maxComposerAttachByte/1_000_000)
		}
	}
	if validate != nil {
		if err := validate(rawPath, info); err != nil {
			return session.ContentPart{}, err
		}
	}

	raw, err := io.ReadAll(io.LimitReader(rc, maxComposerAttachByte+1))
	if err != nil {
		return session.ContentPart{}, fmt.Errorf("read file: %w", err)
	}
	if len(raw) == 0 {
		return session.ContentPart{}, errors.New("selected file is empty")
	}
	if len(raw) > maxComposerAttachByte {
		return session.ContentPart{}, fmt.Errorf("file exceeds %d MB limit", maxComposerAttachByte/1_000_000)
	}

	filename := "attachment"
	if rawPath != "" {
		filename = filepath.Base(rawPath)
	}

	mime := sniffComposerMIME(filename, raw)
	kind := session.PartFile
	if strings.HasPrefix(mime, "image/") && !strings.EqualFold(mime, "image/svg+xml") {
		kind = session.PartImage
	}
	return session.ContentPart{
		Kind:       kind,
		MIMEType:   mime,
		DataBase64: base64.StdEncoding.EncodeToString(raw),
		Filename:   filename,
	}, nil
}

func sniffComposerMIME(filename string, raw []byte) string {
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
	switch strings.ToLower(filepath.Ext(filename)) {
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

func (a *App) submitComposer() {
	txt := strings.TrimSpace(a.composer.Text())
	a.mu.Lock()
	attachments := append([]session.ContentPart(nil), a.pendingAttachments...)
	if txt == "" && len(attachments) == 0 {
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()

	if err := a.eng.SubmitUserInput(txt, attachments); err != nil {
		a.mu.Lock()
		a.attachErr = err.Error()
		a.mu.Unlock()
		return
	}

	a.mu.Lock()
	clearedIDs := append([]uint64(nil), a.pendingAttachmentIDs...)
	a.pendingAttachments = nil
	a.pendingAttachmentIDs = nil
	a.attachErr = ""
	a.lastErr = ""
	a.mu.Unlock()

	for _, id := range clearedIDs {
		delete(a.attachDelClicks, id)
	}

	a.composer.SetText("")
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
						lbl := material.Body2(a.th, "Questions, assumptions, leads, ideas, and risks tracked by the agent appear here.")
						lbl.Color = uiPalette.TextMuted
						return layout.Inset{Left: unit.Dp(12), Right: unit.Dp(12)}.Layout(gtx, lbl.Layout)
					}
					return material.List(a.th, &a.rightList).Layout(gtx, len(thoughts), func(gtx layout.Context, idx int) layout.Dimensions {
						th := thoughts[idx]
						fg, bg := toneColors(string(th.Kind))
						bot := unit.Dp(8)
						if idx == len(thoughts)-1 {
							bot = unit.Dp(14)
						}
						return layout.Inset{Left: unit.Dp(12), Right: unit.Dp(12), Bottom: bot}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
								return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return layout.Flex{Axis: layout.Horizontal, Spacing: layout.SpaceBetween, Alignment: layout.Middle}.Layout(gtx,
											layout.Rigid(func(gtx layout.Context) layout.Dimensions {
												return drawPill(gtx, a.th, strings.ToUpper(string(th.Kind)), fg, bg)
											}),
											layout.Rigid(func(gtx layout.Context) layout.Dimensions {
												sfg, sbg := toneColors(string(th.Status))
												return drawPill(gtx, a.th, string(th.Status), sfg, sbg)
											}),
										)
									}),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										lbl := material.Body2(a.th, th.Text)
										lbl.TextSize = unit.Sp(14)
										lbl.Color = uiPalette.Text
										if th.Status != hitl.ThoughtOpen {
											lbl.Color = uiPalette.TextMuted
										}
										return layout.Inset{Top: unit.Dp(5)}.Layout(gtx, lbl.Layout)
									}),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										if th.Note == "" {
											return layout.Dimensions{}
										}
										lbl := material.Caption(a.th, th.Note)
										lbl.Color = uiPalette.TextMuted
										return layout.Inset{Top: unit.Dp(3)}.Layout(gtx, lbl.Layout)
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

// --- BOTTOM FULL-WIDTH BAR: Models, Effort, Context, Cost, PQC Badge, Model Time, Wall Time ---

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
	ctxText := fmt.Sprintf("Ctx %s / 400k", formatDecimalK(tel.CurrentInputTokens))
	costText := fmt.Sprintf("$%.4f", tel.TotalCostUSD)
	modelTime := fmt.Sprintf("Model %s (rev %s)", formatDur(tel.MainModelTime+tel.ReviewerModelTime), formatDur(tel.ReviewerModelTime))
	wallTime := fmt.Sprintf("Wall %s", formatDur(tel.WallClockTime))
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
						return drawPill(gtx, a.th, "ZDR", uiPalette.Good, uiPalette.GoodBg)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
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

// --- Widget state accessors & formatters ---

func (a *App) attachDelClick(id uint64) *widget.Clickable {
	if c, ok := a.attachDelClicks[id]; ok {
		return c
	}
	c := &widget.Clickable{}
	a.attachDelClicks[id] = c
	return c
}

func (a *App) stepClick(k string) *widget.Clickable {
	if c, ok := a.stepClicks[k]; ok {
		return c
	}
	c := &widget.Clickable{}
	a.stepClicks[k] = c
	return c
}

func (a *App) turnClick(turnID int) *widget.Clickable {
	if c, ok := a.turnClicks[turnID]; ok {
		return c
	}
	c := &widget.Clickable{}
	a.turnClicks[turnID] = c
	return c
}

func (a *App) toolClick(callID string) *widget.Clickable {
	if c, ok := a.toolToggleClick[callID]; ok {
		return c
	}
	c := &widget.Clickable{}
	a.toolToggleClick[callID] = c
	return c
}

func (a *App) spillView(callID string) *spillViewState {
	if s, ok := a.toolSpillViews[callID]; ok {
		return s
	}
	s := &spillViewState{}
	a.toolSpillViews[callID] = s
	return s
}

func (a *App) loadSpillPage(sv *spillViewState, callID string, startLine int) {
	res, err := a.eng.ReadSpillPage(callID, startLine, spillPageLines)
	sv.active = true
	if err != nil {
		sv.err = err.Error()
		sv.text = ""
		sv.hasMore = false
		return
	}
	sv.err = ""
	sv.text = res.SpillText
	sv.startLine = res.StartLine
	sv.endLine = res.EndLine
	sv.totalLines = res.TotalLines
	sv.totalBytes = res.TotalBytes
	sv.hasMore = res.HasMore
}

func (a *App) reasonToggleClick(key string) *widget.Clickable {
	if c, ok := a.reasonClick[key]; ok {
		return c
	}
	c := &widget.Clickable{}
	a.reasonClick[key] = c
	return c
}

func (a *App) copyClick(key string) *widget.Clickable {
	if c, ok := a.copyClicks[key]; ok {
		return c
	}
	c := &widget.Clickable{}
	a.copyClicks[key] = c
	return c
}

func (a *App) selectable(key string) *widget.Selectable {
	if s, ok := a.selectables[key]; ok {
		return s
	}
	s := &widget.Selectable{}
	a.selectables[key] = s
	return s
}

func (a *App) decisionClick(key string) *widget.Clickable {
	if c, ok := a.decisionClicks[key]; ok {
		return c
	}
	c := &widget.Clickable{}
	a.decisionClicks[key] = c
	return c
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

func (a *App) quizToggle(turnID int) *widget.Clickable {
	if c, ok := a.quizToggleBtn[turnID]; ok {
		return c
	}
	c := &widget.Clickable{}
	a.quizToggleBtn[turnID] = c
	return c
}

func (a *App) quizOptClick(key string) *widget.Clickable {
	if c, ok := a.quizOptClicks[key]; ok {
		return c
	}
	c := &widget.Clickable{}
	a.quizOptClicks[key] = c
	return c
}

func formatDecimalK(tokens int) string {
	if tokens < 1000 {
		return fmt.Sprintf("%d", tokens)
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
