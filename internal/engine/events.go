package engine

import (
	"time"

	"github.com/esu-rs/ace/internal/compaction"
	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/provider"
)

// Telemetry holds live bottom-bar operational metrics.
type Telemetry struct {
	MainModel            string             `json:"main_model"`
	MainEffort           string             `json:"main_effort"`
	ReviewerModel        string             `json:"reviewer_model"`
	ReviewerEffort       string             `json:"reviewer_effort"`
	WorkspaceDir         string             `json:"workspace_dir"`
	SessionID            string             `json:"session_id"`
	CurrentInputTokens   int                `json:"current_input_tokens"`
	AutoCompactThreshold int                `json:"auto_compact_threshold"`
	CachedTokens         int                `json:"cached_tokens"`
	TotalOutputTokens    int                `json:"total_output_tokens"`
	TotalReasoningTokens int                `json:"total_reasoning_tokens"`
	TokensPerSec         float64            `json:"tokens_per_sec"`
	TotalCostUSD         float64            `json:"total_cost_usd"`
	TLSStatus            provider.TLSStatus `json:"tls_status"`
	MainModelTime        time.Duration      `json:"main_model_time"`
	ReviewerModelTime    time.Duration      `json:"reviewer_model_time"`
	WallClockTime        time.Duration      `json:"wall_clock_time"`
	Busy                 bool               `json:"busy"`
	WaitingForHuman      bool               `json:"waiting_for_human"`
	Phase                string             `json:"phase"`
	SteeringQueued       int                `json:"steering_queued"`
	// ManualCompaction reports that the engine is busy with a compaction the
	// user asked for rather than with a turn. Input sent meanwhile starts a new
	// turn once it ends.
	ManualCompaction bool `json:"manual_compaction,omitempty"`
	// CompactionProgress is the state of the running compaction, or nil when
	// none is running. It is shared between copies of Telemetry, so it must
	// not be modified.
	CompactionProgress *compaction.Progress `json:"compaction_progress,omitempty"`
	// ShellWarning is the shell detection warning (for example, a failed
	// process-containment self-test), empty when there is none.
	ShellWarning string `json:"shell_warning,omitempty"`
	// InputTokensUpperBound reports that CurrentInputTokens is an upper
	// bound rather than the exact context size: the last response ran server
	// tools, and its input_tokens add up the input of every inner step.
	InputTokensUpperBound bool `json:"input_tokens_upper_bound,omitempty"`
}

// ApprovalPrompt describes a blocking command/attachment escalation in the GUI.
type ApprovalPrompt struct {
	CallID       string
	CallSeq      int64
	ToolName     string
	Command      string
	CWD          string
	FilePath     string
	Reason       string
	SuggestedFix string
	FailClosed   bool
}

// TLSDowngradePrompt requests explicit user approval to proceed without TLS 1.3 + PQC.
type TLSDowngradePrompt struct {
	Observed provider.TLSStatus
	Reason   string
}

// EventKind identifies typed engine events sent to GUI/CLI/test subscribers.
type EventKind string

const (
	EventSnapshot            EventKind = "snapshot"
	EventTelemetry           EventKind = "telemetry"
	EventApprovalRequested   EventKind = "approval_requested"
	EventApprovalCleared     EventKind = "approval_cleared"
	EventDecisionRequested   EventKind = "decision_requested"
	EventDecisionCleared     EventKind = "decision_cleared"
	EventTLSDowngrade        EventKind = "tls_downgrade"
	EventTLSDowngradeCleared EventKind = "tls_downgrade_cleared"
	EventStepFlipped         EventKind = "step_flipped"
	EventNotice              EventKind = "notice"
	EventError               EventKind = "error"
	EventTurnStarted         EventKind = "turn_started"
	EventTurnFinished        EventKind = "turn_finished"
	EventTurnCanceled        EventKind = "turn_canceled"
)

// Event is pushed asynchronously to UI subscribers. Board is read-only: its
// turns before the current one are shared with other events.
type Event struct {
	Kind         EventKind
	TurnID       int
	StepID       string
	Message      string
	Err          error
	Board        *hitl.Board
	Telemetry    *Telemetry
	Approval     *ApprovalPrompt
	Decision     *hitl.DecisionCard
	TLSDowngrade *TLSDowngradePrompt
}
