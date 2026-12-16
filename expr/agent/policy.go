package agent

import (
	"fmt"
	"time"

	"goa.design/goa/v3/eval"
)

type (
	// RunPolicyExpr defines runtime execution and resource constraints for a
	// single agent.
	RunPolicyExpr struct {
		eval.DSLFunc

		// Agent is the agent expression this policy applies to.
		Agent *AgentExpr
		// DefaultCaps specifies default per-run limits on tool usage.
		DefaultCaps *CapsExpr
		// TimeBudget limits active planner and tool work. External-input waits
		// do not consume it.
		TimeBudget time.Duration
		// PlanTimeout applies to both Plan and Resume activities when set.
		PlanTimeout time.Duration
		// ToolTimeout is the default ExecuteTool activity timeout when set.
		ToolTimeout time.Duration
		// OnMissingFields controls behavior when validation indicates
		// missing fields.  Allowed values: "finalize" |
		// "await_clarification" | "resume". Empty means unspecified.
		OnMissingFields string
		// History configures how the runtime prunes or compresses
		// conversational history before planner invocations.
		History *HistoryExpr
		// Cache configures prompt caching hints for planner/model calls.
		Cache *CacheExpr
		// Thinking is the reasoning choice for the agent's planner model calls.
		// Nil means the design declares none.
		Thinking *ThinkingExpr
	}

	// CapsExpr defines per-run limits on agent tool usage.
	CapsExpr struct {
		// Policy is the run policy expression this caps configuration
		// belongs to.
		Policy *RunPolicyExpr
		// MaxToolCalls is the maximum number of tool invocations
		// allowed in a single run.
		MaxToolCalls int
		// MaxRecoveryTurns is the maximum number of consecutive additional
		// planner activities scheduled after rejected tool or model output.
		MaxRecoveryTurns int
	}

	// HistoryMode identifies which history policy is configured on an agent.
	HistoryMode string

	// HistoryExpr captures the design-time configuration for history
	// management. It encodes either a KeepRecentTurns or Compress
	// policy; at most one mode may be set.
	HistoryExpr struct {
		eval.DSLFunc

		// Policy is the run policy expression this history configuration
		// belongs to.
		Policy *RunPolicyExpr
		// Mode selects the history strategy.
		Mode HistoryMode
		// KeepRecent is the number of recent turns to retain when
		// ModeKeepRecent is selected.
		KeepRecent int
		// CompressAtTurns is the optional logical-turn threshold that triggers
		// summarization when ModeCompress is selected.
		CompressAtTurns int
		// CompressAtMaxInputTokens is the optional runtime-counted input-token
		// threshold that triggers summarization when ModeCompress is selected.
		CompressAtMaxInputTokens int
		// KeepMaxTurns is the optional maximum number of newest logical turns to
		// keep exact after summarizing older history.
		KeepMaxTurns int
		// KeepMaxInputTokens is the optional runtime-counted input-token budget
		// for selecting newest whole turns to keep exact after summarization.
		KeepMaxInputTokens int
	}

	// CacheExpr captures the design-time configuration for prompt caching
	// behavior. Zero-value means no cache policy is configured.
	CacheExpr struct {
		eval.DSLFunc

		// Policy is the run policy expression this cache configuration
		// belongs to.
		Policy *RunPolicyExpr
		// AfterSystem places a cache checkpoint after all system messages.
		AfterSystem bool
		// AfterTools places a cache checkpoint after tool definitions.
		AfterTools bool
	}

	// ThinkingExpr captures the design-time reasoning choice for an agent's
	// planner model calls. It holds the same two settings as
	// model.ThinkingOptions; the Thinking DSL function applies that type's
	// validation rule before the expression is used.
	ThinkingExpr struct {
		// Policy is the run policy expression this thinking choice belongs to.
		Policy *RunPolicyExpr
		// Effort is the requested model.ThinkingEffort. It is required.
		Effort string
		// Summaries asks providers to return readable reasoning text.
		Summaries bool
	}
)

const (
	// HistoryModeKeepRecent configures a sliding-window policy that
	// retains only the most recent N turns.
	HistoryModeKeepRecent HistoryMode = "keep_recent"
	// HistoryModeCompress configures a summarization policy that
	// compresses older turns once a trigger threshold is reached.
	HistoryModeCompress HistoryMode = "compress"
)

// EvalName returns a descriptive identifier for error reporting.
func (r *RunPolicyExpr) EvalName() string {
	return fmt.Sprintf("run policy for agent %q", r.Agent.Name)
}

// Validate enforces semantic constraints on the run policy.
func (r *RunPolicyExpr) Validate() error {
	verr := new(eval.ValidationErrors)
	if r.DefaultCaps != nil {
		if r.DefaultCaps.MaxToolCalls < 0 {
			verr.Add(r.DefaultCaps, "DefaultCaps requires MaxToolCalls >= 0")
		}
		if r.DefaultCaps.MaxRecoveryTurns < 0 {
			verr.Add(r.DefaultCaps, "DefaultCaps requires MaxRecoveryTurns >= 0")
		}
	}
	if r.OnMissingFields != "" {
		switch r.OnMissingFields {
		case "finalize", "await_clarification", "resume":
			// ok
		default:
			verr.Add(r, "invalid OnMissingFields value %q (allowed: finalize, await_clarification, resume)", r.OnMissingFields)
		}
	}
	if r.History != nil {
		switch r.History.Mode {
		case "":
			verr.Add(r.History, "history policy must specify a mode")
		case HistoryModeKeepRecent:
			if r.History.KeepRecent <= 0 {
				verr.Add(r.History, "KeepRecentTurns requires a positive turn count")
			}
		case HistoryModeCompress:
			if r.History.CompressAtTurns <= 0 && r.History.CompressAtMaxInputTokens <= 0 {
				verr.Add(r.History, "compression requires CompressAtTurns or CompressAtMaxInputTokens")
			}
			if r.History.KeepMaxTurns <= 0 && r.History.KeepMaxInputTokens <= 0 {
				verr.Add(r.History, "compression requires KeepMaxTurns or KeepMaxInputTokens")
			}
			if r.History.CompressAtTurns < 0 {
				verr.Add(r.History, "CompressAtTurns must be positive when set")
			}
			if r.History.CompressAtMaxInputTokens < 0 {
				verr.Add(r.History, "CompressAtMaxInputTokens must be positive when set")
			}
			if r.History.KeepMaxTurns < 0 {
				verr.Add(r.History, "KeepMaxTurns must be positive when set")
			}
			if r.History.KeepMaxInputTokens < 0 {
				verr.Add(r.History, "KeepMaxInputTokens must be positive when set")
			}
			if r.History.CompressAtTurns > 0 && r.History.KeepMaxTurns >= r.History.CompressAtTurns {
				verr.Add(r.History, "KeepMaxTurns must be less than CompressAtTurns")
			}
		default:
			verr.Add(r.History, "unknown history mode %q", r.History.Mode)
		}
	}
	return verr
}

// EvalName returns a descriptive identifier for error reporting.
func (h *HistoryExpr) EvalName() string {
	if h == nil || h.Policy == nil || h.Policy.Agent == nil {
		return "history policy"
	}
	return fmt.Sprintf("history policy for agent %q", h.Policy.Agent.Name)
}

// EvalName returns a descriptive identifier for error reporting.
func (c *CacheExpr) EvalName() string {
	if c == nil || c.Policy == nil || c.Policy.Agent == nil {
		return "cache policy"
	}
	return fmt.Sprintf("cache policy for agent %q", c.Policy.Agent.Name)
}

// EvalName returns a descriptive identifier for error reporting.
func (t *ThinkingExpr) EvalName() string {
	if t == nil || t.Policy == nil || t.Policy.Agent == nil {
		return "thinking policy"
	}
	return fmt.Sprintf("thinking policy for agent %q", t.Policy.Agent.Name)
}

// EvalName returns a descriptive identifier for error reporting.
func (c *CapsExpr) EvalName() string {
	return fmt.Sprintf("caps for agent %q", c.Policy.Agent.Name)
}
