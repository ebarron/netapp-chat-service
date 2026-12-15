// Package agent implements the chatbot's agentic tool-use loop. It
// orchestrates the conversation between the LLM and MCP tool servers,
// streaming events back to the caller.
//
// Design ref: docs/chatbot-design-spec.md §2.2
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ebarron/netapp-chat-service/capability"
	"github.com/ebarron/netapp-chat-service/llm"
	"github.com/ebarron/netapp-chat-service/mcpclient"
)

// DefaultMaxIterations is the safety limit for tool-call rounds per user
// message. After this many iterations the LLM is asked to summarize.
const DefaultMaxIterations = 10

// MaxToolsPerRequest is the hard cap on tools sent to the LLM per request.
// Azure OpenAI rejects requests with > 128 tools (HTTP 400), and OpenAI
// accuracy degrades sharply above ~20 tools per turn. Enforced in
// (*Agent).filteredTools.
const MaxToolsPerRequest = 128

// Tool-routing modes (S7 supervisor). These are the canonical values for the
// tool_routing.mode config key; config validation and the agent loop both
// reference them so there is a single source of truth.
const (
	// ToolRoutingOff disables the supervisor. Tool selection is byte-for-byte
	// identical to the pre-S7 behavior: every enabled capability's tools are
	// sent on every turn. This is the default.
	ToolRoutingOff = "off"
	// ToolRoutingInBand enables the in-band supervisor (S7a): the main model
	// self-selects capability groups via the load_tools internal tool before
	// the worker loop loads those groups' tools. No dedicated routing call.
	ToolRoutingInBand = "in-band"
	// ToolRoutingRouter selects the dedicated router model (S7b). Parsed and
	// validated as a legal mode but not yet implemented; startup wiring
	// rejects it until the S7b path is built.
	ToolRoutingRouter = "router"
)

// ValidToolRoutingMode reports whether mode is a recognized tool_routing mode.
// An empty string is treated as ToolRoutingOff and is considered valid.
func ValidToolRoutingMode(mode string) bool {
	switch mode {
	case "", ToolRoutingOff, ToolRoutingInBand, ToolRoutingRouter:
		return true
	}
	return false
}

// ErrTooManyTools is returned by filteredTools when the registered internal
// tools alone exceed the per-request budget. (An oversized MCP tool list does not
// produce it: filteredTools excludes the largest MCP servers instead.) The
// chat handler should surface a clear message to the user instead of letting
// the LLM call fail.
var ErrTooManyTools = errors.New("too many tools enabled")

// maxRateLimitRetries is the number of times to retry after a 429 rate-limit error.
const maxRateLimitRetries = 2

// defaultRetryDelay is used when the retry delay can't be parsed from the error.
const defaultRetryDelay = 5 * time.Second

// retryDelayRe matches "Please try again in 2.304s" in OpenAI 429 responses.
var retryDelayRe = regexp.MustCompile(`try again in ([\d.]+)s`)

// parseRateLimitDelay extracts the retry delay from a rate-limit error message.
func parseRateLimitDelay(errMsg string) time.Duration {
	if m := retryDelayRe.FindStringSubmatch(errMsg); len(m) == 2 {
		if secs, err := strconv.ParseFloat(m[1], 64); err == nil {
			// Add a small buffer to avoid hitting the limit again immediately.
			return time.Duration(secs*1000+500) * time.Millisecond
		}
	}
	return defaultRetryDelay
}

// isRateLimitError returns true if the error message indicates a 429 rate-limit.
func isRateLimitError(errMsg string) bool {
	return strings.Contains(errMsg, "429") && strings.Contains(errMsg, "rate_limit")
}

// InternalToolHandler is a function that handles an internal tool call.
// It receives the raw JSON input and returns a result string or error.
type InternalToolHandler func(ctx context.Context, input json.RawMessage) (string, error)

// InternalTool bundles a tool definition with its handler so the agent
// can advertise the tool to the LLM and execute it locally.
type InternalTool struct {
	Def           llm.ToolDef
	Handler       InternalToolHandler
	ReadWriteOnly bool // if true, excluded when Mode is not "read-write"
	EmitResult    bool // if true, tool result is also emitted as EventText
	// RequiredAfterInterest makes this tool mandatory when the named interest
	// was loaded via get_interest. If the LLM finishes without calling the
	// tool, the agent injects a system message and forces a retry. This
	// prevents LLMs from skipping render tools.
	RequiredAfterInterest string
	// Emit is an optional side-channel hook. When non-nil it is called with
	// the tool-call input after the Handler succeeds, and any Events it
	// returns are emitted to the caller (SSE) stream in addition to the
	// normal tool_result. This lets a host-registered tool surface a
	// lightweight UI signal — e.g. an open_nav_view tool emitting an
	// EventOpenNav — without routing content through the text/canvas-fence
	// path. Backward compatible: nil means no extra events (today's
	// behavior). The engine never interprets the returned events' payloads;
	// it is a dumb relay.
	Emit func(input json.RawMessage) []Event
}

// Event is emitted by the agent loop to inform the caller about progress.
// The caller (typically the SSE handler) converts these to SSE events.
type Event struct {
	Type       EventType       `json:"type"`
	Text       string          `json:"text,omitempty"`        // for EventText
	ToolCall   *llm.ToolCall   `json:"tool_call,omitempty"`   // for EventToolStart
	ToolName   string          `json:"tool_name,omitempty"`   // for EventToolResult / EventToolError
	ToolResult string          `json:"tool_result,omitempty"` // for EventToolResult
	Error      string          `json:"error,omitempty"`       // for EventToolError, EventError
	Capability string          `json:"capability,omitempty"`  // MCP capability ID (Phase 2)
	ApprovalID string          `json:"approval_id,omitempty"` // for EventToolApprovalRequired (Phase 2)
	ServerID   string          `json:"server_id,omitempty"`   // configured MCP server ID
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Canvas     *CanvasPayload  `json:"canvas,omitempty"`   // for EventCanvasOpen
	OpenNav    *OpenNavPayload `json:"open_nav,omitempty"` // for EventOpenNav
}

// CanvasPayload holds the data for a canvas_open SSE event.
type CanvasPayload struct {
	TabID               string          `json:"tab_id"`
	Title               string          `json:"title"`
	Kind                string          `json:"kind"`
	Qualifier           string          `json:"qualifier"`
	Content             json.RawMessage `json:"content"`
	TerminalInteractive bool            `json:"terminal_interactive,omitempty"`
	Handoff             *CanvasHandoff  `json:"handoff,omitempty"`
}

// CanvasHandoffKind controls validation for renderer-owned deterministic
// transcript copy. It is transported for diagnostics, but the component
// renders Heading and ActionLabel verbatim as plain text.
type CanvasHandoffKind string

const (
	CanvasHandoffForm    CanvasHandoffKind = "form"
	CanvasHandoffResults CanvasHandoffKind = "results"
)

// CanvasHandoff is bounded plain-text metadata owned by an interest/renderer.
// It contains no HTML and is absent by default for backward compatibility.
type CanvasHandoff struct {
	Kind        CanvasHandoffKind `json:"kind"`
	Heading     string            `json:"heading"`
	ActionLabel string            `json:"action_label"`
}

// TerminalRenderPresentation identifies where a validated renderer result is
// presented. Inline results remain in the chat transcript and never carry a
// Canvas handoff. Canvas results open a separate destination and require one.
type TerminalRenderPresentation string

const (
	TerminalRenderPresentationInline TerminalRenderPresentation = "inline"
	TerminalRenderPresentationCanvas TerminalRenderPresentation = "canvas"
)

// TerminalRenderMetadata is embedded in a renderer result by the opt-in
// wrappers. The engine strips it before emitting user-visible content.
type TerminalRenderMetadata struct {
	Presentation TerminalRenderPresentation `json:"presentation"`
	Handoff      *CanvasHandoff             `json:"handoff,omitempty"`
}

// OpenNavPayload holds the data for an open_nav SSE event (C6). Destination
// is an opaque, host-defined string (e.g. a route or a stable screen id); the
// engine never interprets it — it merely relays the value the host tool
// resolved from the LLM's argument so the frontend can drive navigation.
type OpenNavPayload struct {
	Destination string `json:"destination"`
}

// EventType enumerates agent-level event kinds.
type EventType int

const (
	// EventText is a streamed text token from the LLM.
	EventText EventType = iota
	// EventToolStart signals that a tool call is about to execute.
	EventToolStart
	// EventToolResult carries the tool execution result.
	EventToolResult
	// EventToolError signals a tool execution failure (non-fatal, fed back to LLM).
	EventToolError
	// EventDone signals the end of the agent loop.
	EventDone
	// EventError signals a fatal error (loop stops).
	EventError
	// EventToolApprovalRequired signals that a tool call needs user approval (Ask mode).
	EventToolApprovalRequired
	// EventTextClear tells the UI to clear any accumulated assistant text.
	// Emitted when a streaming turn produced "thinking" text alongside tool
	// calls (common with Claude models). The text was shown during streaming
	// for feedback but should not persist into the final message.
	EventTextClear
	// EventCanvasOpen tells the UI to open content in a canvas tab.
	// Emitted when the LLM uses a canvas-object-detail or canvas-dashboard
	// code fence, signaling the content should be pinned rather than inline.
	EventCanvasOpen
	// EventOpenNav tells the host to open a navigation destination (C6).
	// Emitted by a host-registered open_nav_view tool (via InternalTool.Emit)
	// so navigation-by-prompt drives the same host machinery as a manual nav
	// selection. The destination is an opaque, host-defined string.
	EventOpenNav
	// EventAssistantCheckpoint asks the host to commit Event.Text as a hidden
	// assistant history checkpoint before EventDone. Terminal interactive
	// renders use it to preserve valid alternating conversation history
	// without displaying redundant narration.
	EventAssistantCheckpoint
)

// Agent runs the tool-use loop. It holds the LLM provider and MCP router.
type Agent struct {
	Provider      llm.Provider
	Router        mcpclient.ToolRouter
	SystemPrompt  string
	Model         string
	MaxIterations int
	Logger        *slog.Logger
	// Phase 2: capability filtering
	CapStates capability.CapabilityMap // nil = no filtering
	Mode      string                   // "read-only" or "read-write"
	// ToolServerMap maps tool name -> capability ID for ask-mode routing.
	// Populated at agent creation from the router.
	ToolServerMap map[string]string
	// ApprovalFunc is called when a tool requires user approval (Ask mode).
	// It returns true if approved. If nil, ask-mode tools are auto-approved.
	ApprovalFunc       func(capID, toolName string, tc llm.ToolCall) bool
	serverApprovalFunc func(capID, serverID string, tc llm.ToolCall) bool
	boundApprovalFunc  func(context.Context, ApprovalRequest) bool
	toolCatalog        []mcpclient.ToolRoute
	// InternalTools are handled locally by the agent, not routed through MCP.
	// Keyed by tool name.
	InternalTools map[string]InternalTool
	// terminalToolPolicy is the legacy name-based opt-in for interactive
	// Canvas completion. Renderer-owned inline/Canvas metadata is detected
	// independently. Nil preserves the historical behavior for unmarked tools.
	terminalToolPolicy func(toolName string) bool

	// --- In-band tool routing (S7a). Active only when ToolRoutingMode is
	// ToolRoutingInBand; otherwise these are inert and behavior is identical
	// to today. ---

	// ToolRoutingMode is one of ToolRoutingOff (default), ToolRoutingInBand,
	// or ToolRoutingRouter. Set via WithToolRouting.
	ToolRoutingMode string
	// AlwaysOnGroups are capability/group IDs loaded from the first turn
	// without the model calling load_tools.
	AlwaysOnGroups []string
	// MaxRoutedTools optionally caps the post-routing tool list (0 = no cap
	// beyond MaxToolsPerRequest).
	MaxRoutedTools int
	// ForceGroupLoad, when true, makes the agent inject one corrective nudge
	// if the model tries to answer (tool-lessly) before loading any group
	// while groups are available. Defaults on for in-band via WithToolRouting.
	ForceGroupLoad bool

	// groups is the auto-derived group menu offered this turn (capability
	// registry filtered by enabled). Used to validate load_tools IDs and for
	// telemetry. Immutable after construction.
	groups []capability.Group
	// routingMu guards loadedGroups and stats (load_tools handlers run in
	// parallel with other tool calls).
	routingMu sync.Mutex
	// loadedGroups is the set of group IDs the model has loaded this turn.
	loadedGroups map[string]bool
	// loadedTools is the set of individual tool names the model has loaded this
	// turn via load_tools(tools:[…]) (S8 intra-group selection). A tool here is
	// activated without activating its whole group.
	loadedTools map[string]bool
	// loadableTools is the policy-filtered catalog pinned for this run.
	loadableTools map[string]bool
	// stats accumulates per-run routing telemetry (Layer 5).
	stats RoutingStats
}

// RoutingStats captures per-run in-band routing telemetry. It is the empirical
// basis for the S7a→S7b graduation decision (skip / misroute rates). Read it
// via (*Agent).LastRoutingStats after a Run.
type RoutingStats struct {
	Mode          string   // routing mode for the run
	GroupsOffered int      // number of groups in the menu this turn
	GroupsLoaded  []string // final set of loaded group IDs (sorted; includes groups owning any individually-loaded tool)
	ToolsLoaded   []string // individually-loaded tool names (S8 intra-group selection; sorted)
	LoadCalls     int      // number of load_tools invocations
	Reloads       int      // load_tools invocations after the first (mid-task re-loads)
	Skipped       bool     // a final answer was produced without ever loading a group while groups were available
	Compliant     bool     // at least one group was loaded before finishing
}

// New creates an Agent with the given dependencies.
func New(provider llm.Provider, router mcpclient.ToolRouter, opts ...Option) *Agent {
	a := &Agent{
		Provider:      provider,
		Router:        router,
		MaxIterations: DefaultMaxIterations,
		Logger:        slog.Default(),
	}
	for _, o := range opts {
		o(a)
	}
	// When in-band routing is enabled, register the internal load_tools tool
	// here (after all options are applied) so it can't be clobbered by the
	// order of WithInternalTools vs WithToolRouting, and initialize per-run
	// routing state.
	if a.ToolRoutingMode == ToolRoutingInBand {
		if a.loadedGroups == nil {
			a.loadedGroups = make(map[string]bool)
		}
		if a.loadedTools == nil {
			a.loadedTools = make(map[string]bool)
		}
		if a.InternalTools == nil {
			a.InternalTools = make(map[string]InternalTool)
		}
		a.InternalTools["load_tools"] = InternalTool{
			Def:     loadToolsDef(),
			Handler: a.handleLoadTools,
		}
	}
	return a
}

// Option configures an Agent.
type Option func(*Agent)

// WithSystemPrompt sets the system prompt.
func WithSystemPrompt(prompt string) Option {
	return func(a *Agent) { a.SystemPrompt = prompt }
}

// WithModel overrides the model name for requests.
func WithModel(model string) Option {
	return func(a *Agent) { a.Model = model }
}

// WithMaxIterations sets the tool-call iteration limit.
func WithMaxIterations(n int) Option {
	return func(a *Agent) { a.MaxIterations = n }
}

// WithLogger sets the structured logger.
func WithLogger(l *slog.Logger) Option {
	return func(a *Agent) { a.Logger = l }
}

// WithCapabilityFilter sets capability states and mode for tool filtering.
// Tools from capabilities in StateOff are excluded. In read-only mode,
// tools annotated as write/destructive are also excluded.
func WithCapabilityFilter(states capability.CapabilityMap, mode string) Option {
	return func(a *Agent) {
		a.CapStates = states
		a.Mode = mode
	}
}

// WithToolServerMap sets the tool-to-capability mapping for ask-mode routing.
func WithToolServerMap(m map[string]string) Option {
	return func(a *Agent) { a.ToolServerMap = m }
}

// WithApprovalFunc sets the callback for ask-mode tool approval.
func WithApprovalFunc(fn func(capID, toolName string, tc llm.ToolCall) bool) Option {
	return func(a *Agent) { a.ApprovalFunc = fn }
}

// WithServerApprovalFunc supplies the configured server ID to the approval
// callback. It takes precedence over the legacy ApprovalFunc.
func WithServerApprovalFunc(fn func(capID, serverID string, tc llm.ToolCall) bool) Option {
	return func(a *Agent) { a.serverApprovalFunc = fn }
}

// ApprovalRequest describes the exact call selected by the agent. OriginalName
// and ServerID come from its bound route, not from the provider-facing ID.
type ApprovalRequest struct {
	Capability      string
	ServerID        string
	OriginalName    string
	DestructiveHint bool
	Call            llm.ToolCall
}

// WithBoundApprovalFunc exposes the resolved route and a copy of the proposed
// call. When non-nil, it takes precedence over both older approval callbacks.
// Callbacks can run concurrently for different calls in a tool round.
func WithBoundApprovalFunc(fn func(context.Context, ApprovalRequest) bool) Option {
	return func(a *Agent) { a.boundApprovalFunc = fn }
}

// WithToolCatalog uses a shared snapshot when the host builds its capability
// mapping and routing menu before starting the agent.
func WithToolCatalog(routes []mcpclient.ToolRoute) Option {
	return func(a *Agent) { a.toolCatalog = routes }
}

// WithInternalTools registers tools that the agent handles locally
// instead of routing through MCP.
func WithInternalTools(tools map[string]InternalTool) Option {
	return func(a *Agent) { a.InternalTools = tools }
}

// WithTerminalToolPolicy opts selected tools into terminal interactive-render
// completion. A matching tool terminates the turn without another provider
// call only when its result contains a valid canvas open/update and every
// sibling tool in the same provider batch also succeeds. Informational,
// error-only, and invalid canvas payloads continue to the provider for
// explanation or recovery.
//
// A nil policy is inert. The callback must be safe for concurrent use because
// tools in one provider response execute in parallel.
func WithTerminalToolPolicy(policy func(toolName string) bool) Option {
	return func(a *Agent) { a.terminalToolPolicy = policy }
}

// WithTerminalTools is a convenience for opting a fixed set of tool names into
// terminal interactive-render completion.
func WithTerminalTools(toolNames ...string) Option {
	names := make(map[string]struct{}, len(toolNames))
	for _, name := range toolNames {
		if name != "" {
			names[name] = struct{}{}
		}
	}
	return WithTerminalToolPolicy(func(toolName string) bool {
		_, ok := names[toolName]
		return ok
	})
}

// WithToolRouting configures the in-band supervisor (S7a). mode selects the
// routing strategy (ToolRoutingOff disables it). groups is the auto-derived
// group menu for this turn (from capability.BuildGroups). alwaysOn lists
// groups loaded from turn 1. maxTools optionally caps the post-routing list
// (0 = no extra cap). forceGroupLoad enables the one-shot corrective nudge
// when the model answers before loading a group.
//
// When mode is not ToolRoutingInBand this is inert; the agent behaves exactly
// as it does today.
func WithToolRouting(mode string, groups []capability.Group, alwaysOn []string, maxTools int, forceGroupLoad bool) Option {
	return func(a *Agent) {
		a.ToolRoutingMode = mode
		a.groups = groups
		a.AlwaysOnGroups = alwaysOn
		a.MaxRoutedTools = maxTools
		a.ForceGroupLoad = forceGroupLoad
	}
}

// Run executes the agentic tool-use loop for a user message. It calls the
// provided emit function for each event. The conversation history is carried
// in messages; the caller manages session state.
//
// The loop:
//  1. Gathers tools from the Router
//  2. Sends messages + tools to the LLM via streaming
//  3. On text tokens -> emit EventText
//  4. On tool calls -> execute via Router, emit EventToolStart/Result/Error,
//     append results to messages and re-send to LLM
//  5. Repeat until the LLM produces a text-only response or max iterations
//  6. Emit EventDone
func (a *Agent) Run(ctx context.Context, messages []llm.Message, emit func(Event)) {
	// Appending the working tool-call history must not overwrite the caller's
	// session backing array (or be overwritten when it commits the turn).
	messages = messages[:len(messages):len(messages)]
	// Wrap emit with a canvas fence interceptor so that canvas-object-detail
	// and canvas-dashboard code fences are converted to EventCanvasOpen events.
	originalEmit := emit
	var lastCanvasFlush time.Time
	trackedEmit := func(evt Event) {
		originalEmit(evt)
		if evt.Type == EventCanvasOpen {
			// The downstream emit is synchronous (including SSE Flush in the
			// stock server), so this timestamp starts after the canvas event
			// has been handed off to the host.
			lastCanvasFlush = time.Now()
		}
	}
	interceptor := newCanvasFenceInterceptor(trackedEmit)
	emit = func(evt Event) {
		if evt.Type == EventText {
			interceptor.HandleToken(evt.Text)
			return
		}
		// Flush any buffered text before emitting non-text events.
		interceptor.Flush()
		trackedEmit(evt)
	}
	// Defer a final flush in case the stream ends mid-buffer.
	defer interceptor.Flush()

	catalog := a.snapshotTools()
	eligible := a.eligibleTools(catalog)
	owners := make(map[string]int, len(catalog))
	for _, tool := range catalog {
		owners[tool.OriginalName]++
	}

	// Reset per-run in-band routing state (the agent is normally built fresh
	// per message, but resetting keeps reuse deterministic) and arrange to
	// emit routing telemetry when the run ends.
	if a.ToolRoutingMode == ToolRoutingInBand {
		a.routingMu.Lock()
		a.loadedGroups = make(map[string]bool)
		a.loadedTools = make(map[string]bool)
		a.loadableTools = make(map[string]bool, len(eligible))
		for _, route := range eligible {
			a.loadableTools[route.Definition.Name] = true
		}
		a.stats = RoutingStats{Mode: a.ToolRoutingMode, GroupsOffered: len(a.groups)}
		a.routingMu.Unlock()
		defer a.logRoutingStats()
		defer func() {
			a.routingMu.Lock()
			a.loadableTools = nil
			a.routingMu.Unlock()
		}()
	}

	tools, offers, err := a.toolOffers(eligible)
	if err != nil {
		a.Logger.Error("filteredTools failed", "error", err)
		emit(Event{Type: EventError, Error: err.Error()})
		emit(Event{Type: EventDone})
		return
	}

	maxIter := a.MaxIterations
	if maxIter <= 0 {
		maxIter = DefaultMaxIterations
	}

	runStart := time.Now()

	// Track interest-to-tool enforcement. When an InternalTool has
	// RequiredAfterInterest set, the agent ensures the tool is called
	// after the corresponding interest is loaded via get_interest.
	loadedInterests := map[string]bool{}
	calledTools := map[string]bool{}

	// groupLoadNudged tracks whether we've already issued the one-shot
	// forced-first-step correction for in-band routing this run.
	groupLoadNudged := false

	// Pre-scan message history for interests loaded in previous turns
	// so RequiredAfterInterest enforcement works on follow-up messages
	// (where the LLM won't re-call get_interest because it's already
	// in context).
	for _, m := range messages {
		for _, tc := range m.ToolCalls {
			if tc.Name == "get_interest" {
				var args struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(tc.Input, &args) == nil && args.ID != "" {
					loadedInterests[args.ID] = true
				}
			}
		}
	}

	for iteration := 0; iteration < maxIter; iteration++ {
		if ctx.Err() != nil {
			a.Logger.Info("agent stopped before provider call",
				"reason", "context_cancelled",
				"iteration", iteration+1,
			)
			return
		}
		iterStart := time.Now()
		req := llm.ChatRequest{
			Messages: messages,
			Tools:    tools,
			System:   a.SystemPrompt,
			Model:    a.Model,
		}

		var pendingToolCalls []llm.ToolCall
		var hadError bool

		var streamErr error
		for retry := 0; retry <= maxRateLimitRetries; retry++ {
			streamErr = nil
			llmStart := time.Now()
			firstToken := true
			for ev, err := range a.Provider.ChatStream(ctx, req) {
				if err != nil {
					streamErr = err
					break
				}

				if firstToken {
					a.Logger.Info("llm first token",
						"iteration", iteration+1,
						"ttft", time.Since(llmStart).Round(time.Millisecond),
					)
					firstToken = false
				}

				switch ev.Type {
				case llm.EventText:
					emit(Event{Type: EventText, Text: ev.Delta})

				case llm.EventToolCall:
					if ev.ToolCall != nil {
						a.Logger.Info("llm requested tool",
							"iteration", iteration+1,
							"tool", ev.ToolCall.Name, "tool_call_id", ev.ToolCall.ID, "elapsed", time.Since(llmStart).Round(time.Millisecond),
						)
						tc := *ev.ToolCall
						tc.Input = bytes.Clone(tc.Input)
						pendingToolCalls = append(pendingToolCalls, tc)
					}

				case llm.EventDone:
					// stream finished for this turn
				}
			}

			a.Logger.Info("llm stream complete",
				"iteration", iteration+1,
				"duration", time.Since(llmStart).Round(time.Millisecond),
				"tool_calls", len(pendingToolCalls),
			)

			if streamErr == nil {
				break
			}

			// If it's a rate-limit error and we have retries left, wait and try again.
			if isRateLimitError(streamErr.Error()) && retry < maxRateLimitRetries {
				delay := parseRateLimitDelay(streamErr.Error())
				a.Logger.Warn("rate limited, retrying", "delay", delay, "retry", retry+1, "iteration", iteration)
				select {
				case <-time.After(delay):
					continue
				case <-ctx.Done():
					emit(Event{Type: EventError, Error: "Request cancelled"})
					return
				}
			}

			// Non-retryable error or retries exhausted.
			a.Logger.Error("llm stream error", "error", streamErr, "iteration", iteration)
			emit(Event{Type: EventError, Error: streamErr.Error()})
			return
		}

		// A provider may finish its stream cleanly at the same time the caller
		// cancels. Do not treat that partial response as a completed turn or
		// begin any requested tools after cancellation.
		if ctx.Err() != nil {
			a.Logger.Info("agent stopped after provider stream",
				"reason", "context_cancelled",
				"iteration", iteration+1,
			)
			return
		}

		// If no tool calls, the LLM produced a final text response.
		if len(pendingToolCalls) == 0 {
			// In-band routing forced-first-step (optional): if the model is
			// answering without having activated any group while groups are
			// available, nudge it once to load the relevant group(s) before
			// allowing a tool-less answer. After one nudge we let the answer
			// stand (graceful fallback) — a genuine no-tool answer is valid.
			if a.shouldForceGroupLoad() && !groupLoadNudged {
				groupLoadNudged = true
				a.Logger.Warn("in-band routing: answer attempted before loading a tool group, nudging",
					"iteration", iteration+1)
				emit(Event{Type: EventTextClear})
				messages = append(messages, llm.Message{
					Role:    llm.RoleSystem,
					Content: "You attempted to answer without loading any tool group. If the user's request needs tools, call load_tools with the relevant Group ID(s) now, then answer. If it genuinely needs no tools, you may answer directly.",
				})
				continue
			}
			// Check if any required tools were skipped.
			if missing := a.missingRequiredTool(loadedInterests, calledTools); missing != "" {
				a.Logger.Warn("LLM skipped required tool, forcing retry",
					"tool", missing, "iteration", iteration+1)
				// Clear the text the LLM just streamed — it's not the
				// expected visual output.
				emit(Event{Type: EventTextClear})
				messages = append(messages, llm.Message{
					Role:    llm.RoleSystem,
					Content: fmt.Sprintf("You MUST call the %s tool now. The frontend cannot render this view without it. Do not produce text — call the tool.", missing),
				})
				continue
			}
			a.Logger.Info("agent done (text response)",
				"total_duration", time.Since(runStart).Round(time.Millisecond),
				"iterations", iteration+1,
			)
			emit(Event{Type: EventDone})
			return
		}

		// Tool calls detected — clear any "thinking" text that was
		// streamed during this turn. Claude (via OpenAI-compatible
		// proxies) emits text alongside tool calls; OpenAI models
		// don't, so this event is a no-op for them.
		emit(Event{Type: EventTextClear})

		// Build the assistant message with tool calls for the history.
		assistantMsg := llm.Message{
			Role:      llm.RoleAssistant,
			ToolCalls: pendingToolCalls,
		}
		messages = append(messages, assistantMsg)

		// Execute tool calls in parallel. The LLM batches tool calls
		// within a single response only when they are independent, so
		// parallel execution is safe and significantly faster for
		// multi-tool rounds like dashboard builds.
		type toolResult struct {
			index            int
			message          llm.Message
			events           []Event
			serverID         string
			isError          bool
			terminalEligible bool
			terminalValid    bool
			terminalCanvas   *CanvasPayload
		}

		results := make([]toolResult, len(pendingToolCalls))
		var wg sync.WaitGroup
		toolsStart := time.Now()

		for i, tc := range pendingToolCalls {
			wg.Add(1)
			go func(idx int, tc llm.ToolCall) {
				defer wg.Done()
				tr := toolResult{index: idx}
				offer, offered := offers[tc.Name]
				if !offered {
					detail := fmt.Sprintf("Tool %q was not offered in this request; use an exact name from the current tool list", tc.Name)
					if owners[tc.Name] > 1 {
						detail = fmt.Sprintf("Ambiguous MCP tool %q; use an offered server-qualified ID", tc.Name)
					}
					tr.events = []Event{{Type: EventToolError, ToolName: tc.Name, Error: detail}}
					tr.message = llm.Message{Role: llm.RoleTool, Content: detail, ToolCallID: tc.ID}
					tr.isError = true
					results[idx] = tr
					return
				}
				if a.terminalToolPolicy != nil {
					tr.terminalEligible = a.terminalToolPolicy(tc.Name)
				}
				toolStart := time.Now()

				// Check if this is an internal tool (handled locally, not via MCP).
				if it := offer.internal; it != nil {
					tr.events = append(tr.events, Event{
						Type:     EventToolStart,
						ToolCall: &tc,
						ToolName: tc.Name,
					})

					result, err := it.Handler(ctx, tc.Input)
					if err != nil {
						a.Logger.Warn("internal tool call failed",
							"tool", tc.Name, "error", err)
						tr.events = append(tr.events, Event{
							Type:     EventToolError,
							ToolName: tc.Name,
							Error:    err.Error(),
						})
						tr.message = llm.Message{
							Role:       llm.RoleTool,
							Content:    fmt.Sprintf("Error executing tool %s: %s", tc.Name, err.Error()),
							ToolCallID: tc.ID,
						}
						tr.isError = true
					} else {
						if terminal, ok := ParseTerminalRenderResult(result); ok {
							result = terminal.Result
							tr.terminalEligible = true
							tr.terminalValid = true
							tr.terminalCanvas = terminal.Canvas
						} else if tr.terminalEligible {
							tr.terminalCanvas, tr.terminalValid = ParseTerminalCanvasResult(result)
						}
						if it.EmitResult {
							if tr.terminalCanvas != nil {
								tr.events = append(tr.events, Event{
									Type:   EventCanvasOpen,
									Canvas: tr.terminalCanvas,
								})
							} else {
								tr.events = append(tr.events, Event{
									Type: EventText,
									Text: result + "\n\n",
								})
							}
						} else if tr.terminalCanvas != nil {
							tr.events = append(tr.events, Event{
								Type:   EventCanvasOpen,
								Canvas: tr.terminalCanvas,
							})
						}
						tr.events = append(tr.events, Event{
							Type:       EventToolResult,
							ToolName:   tc.Name,
							ToolResult: result,
						})
						// Side-channel events (e.g. open_nav_view emitting an
						// EventOpenNav). Relayed verbatim; the engine does not
						// interpret them.
						if it.Emit != nil {
							tr.events = append(tr.events, it.Emit(tc.Input)...)
						}
						tr.message = llm.Message{
							Role:       llm.RoleTool,
							Content:    result,
							ToolCallID: tc.ID,
						}
					}
					results[idx] = tr
					a.Logger.Info("tool completed",
						"tool", tc.Name, "type", "internal",
						"duration", time.Since(toolStart).Round(time.Millisecond),
					)
					return
				}

				route, capID := offer.route, offer.capID
				tr.serverID = route.ServerID

				// Check ask mode: if the capability is in Ask state, request approval.
				// In StateAskOnWrite, only require approval for write tools (a tool is
				// considered read-only when its ReadOnlyHint annotation is true; tools
				// without the hint are treated as writes).
				if a.CapStates != nil && capID != "" {
					state, ok := a.CapStates[capID]
					needsApproval := ok && (state == capability.StateAsk ||
						(state == capability.StateAskOnWrite && !route.Definition.ReadOnlyHint))
					if needsApproval && !a.approveTool(ctx, capID, route, tc) {
						tr.events = append(tr.events, Event{
							Type:       EventToolError,
							ToolName:   tc.Name,
							Capability: capID,
							Error:      "Tool call denied by user",
						})
						tr.message = llm.Message{
							Role:       llm.RoleTool,
							Content:    "User denied this tool call.",
							ToolCallID: tc.ID,
						}
						tr.isError = true
						results[idx] = tr
						return
					}
				}

				tr.events = append(tr.events, Event{
					Type:       EventToolStart,
					ToolCall:   &tc,
					ToolName:   tc.Name,
					Capability: capID,
				})

				result, err := route.CallTool(ctx, tc)
				if err != nil {
					// Remote error text can echo the original arguments. Keep
					// diagnostics in the tool result, not in application logs.
					a.Logger.Warn("MCP tool call failed", "tool", route.OriginalName,
						"server_id", route.ServerID, "tool_call_id", tc.ID, "iteration", iteration)
					tr.events = append(tr.events, Event{
						Type:     EventToolError,
						ToolName: tc.Name,
						Error:    err.Error(),
					})
					tr.message = llm.Message{
						Role:       llm.RoleTool,
						Content:    fmt.Sprintf("Error executing tool %s: %s", tc.Name, err.Error()),
						ToolCallID: tc.ID,
					}
					tr.isError = true
				} else {
					if terminal, ok := ParseTerminalRenderResult(result); ok {
						result = terminal.Result
						tr.terminalEligible = true
						tr.terminalValid = true
						tr.terminalCanvas = terminal.Canvas
					} else if tr.terminalEligible {
						tr.terminalCanvas, tr.terminalValid = ParseTerminalCanvasResult(result)
					}
					if tr.terminalCanvas != nil {
						tr.events = append(tr.events, Event{
							Type:   EventCanvasOpen,
							Canvas: tr.terminalCanvas,
						})
					}
					tr.events = append(tr.events, Event{
						Type:       EventToolResult,
						ToolName:   tc.Name,
						ToolResult: result,
					})
					tr.message = llm.Message{
						Role:       llm.RoleTool,
						Content:    result,
						ToolCallID: tc.ID,
					}
				}
				results[idx] = tr
				a.Logger.Info("tool completed",
					"tool", tc.Name, "type", "mcp",
					"duration", time.Since(toolStart).Round(time.Millisecond),
					"error", tr.isError,
				)
			}(i, tc)
		}

		wg.Wait()
		toolsDuration := time.Since(toolsStart)

		// Tool handlers are cooperatively cancellable and may return a result
		// after the request has been stopped. Their events are buffered, so
		// discard the entire post-cancel batch and never start another provider
		// round or emit a misleading Canvas/done sequence.
		if ctx.Err() != nil {
			a.Logger.Info("agent stopped after tool settlement",
				"reason", "context_cancelled",
				"iteration", iteration+1,
				"tools_duration", toolsDuration.Round(time.Millisecond),
			)
			return
		}

		// Decide terminal completion before flushing the buffered batch so a
		// validated Canvas event can carry deterministic client metadata and an
		// inline result can be emitted once without another provider round.
		var terminalTools []string
		var invalidTerminalTools []string
		for _, tr := range results {
			if tr.isError {
				hadError = true
			}
			if !tr.terminalEligible {
				continue
			}
			terminalTools = append(terminalTools, pendingToolCalls[tr.index].Name)
			if !tr.terminalValid {
				invalidTerminalTools = append(invalidTerminalTools, pendingToolCalls[tr.index].Name)
			}
		}
		terminalComplete := len(terminalTools) > 0 &&
			!hadError &&
			len(invalidTerminalTools) == 0
		if terminalComplete {
			for i := range results {
				if results[i].terminalCanvas != nil {
					results[i].terminalCanvas.TerminalInteractive = true
				}
			}
		}

		// Emit events and collect messages in original order.
		for _, tr := range results {
			for _, ev := range tr.events {
				switch ev.Type {
				case EventToolStart, EventToolResult, EventToolError:
					ev.ToolCallID = pendingToolCalls[tr.index].ID
					ev.ServerID = tr.serverID
				}
				emit(ev)
			}
			messages = append(messages, tr.message)
		}

		// Terminal render completion is evaluated only after every
		// sibling tool has settled and its events/history result have been
		// emitted in provider order. One or more metadata-marked or legacy
		// opted-in tools must each have produced a validated result, and every
		// sibling must have succeeded. Otherwise the normal provider
		// recovery/explanation round remains unchanged.
		if len(terminalTools) > 0 {
			decision := "continue"
			reason := "invalid_canvas"
			switch {
			case hadError:
				reason = "sibling_error"
			case terminalComplete:
				decision = "terminate"
				reason = "validated_render"
			}
			a.Logger.Info("terminal render policy",
				"decision", decision,
				"reason", reason,
				"tools", terminalTools,
				"invalid_canvas_tools", invalidTerminalTools,
				"iteration", iteration+1,
			)
			if decision == "terminate" {
				emit(Event{
					Type: EventAssistantCheckpoint,
					Text: "Interactive view rendered successfully.",
				})
				emit(Event{Type: EventDone})
				renderToDone := time.Duration(0)
				if !lastCanvasFlush.IsZero() {
					renderToDone = time.Since(lastCanvasFlush)
				}
				a.Logger.Info("agent done (terminal render)",
					"total_duration", time.Since(runStart).Round(time.Millisecond),
					"render_to_done", renderToDone.Round(time.Millisecond),
					"iterations", iteration+1,
					"skipped_provider_rounds", 1,
					"tools", terminalTools,
				)
				return
			}
		}

		// Track which tools were called and which interests were loaded
		// for the required-tool enforcement check.
		for _, tc := range pendingToolCalls {
			if _, offered := offers[tc.Name]; !offered {
				continue
			}
			calledTools[tc.Name] = true
			if tc.Name == "get_interest" {
				var args struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(tc.Input, &args) == nil && args.ID != "" {
					loadedInterests[args.ID] = true
				}
			}
		}

		_ = hadError // used for future capability filtering

		// In-band routing: a load_tools call this round may have changed the
		// active group set, so recompute the tool list for the next
		// iteration. For mode:off this is never reached and `tools` stays
		// exactly as computed once before the loop (byte-identical behavior).
		if a.ToolRoutingMode == ToolRoutingInBand {
			newTools, newOffers, ferr := a.toolOffers(eligible)
			if ferr != nil {
				a.Logger.Error("filteredTools failed after routing update", "error", ferr)
				emit(Event{Type: EventError, Error: ferr.Error()})
				emit(Event{Type: EventDone})
				return
			}
			tools, offers = newTools, newOffers
		}

		a.Logger.Info("tool round complete",
			"iteration", iteration+1,
			"tools_called", len(pendingToolCalls),
			"tools_duration", toolsDuration.Round(time.Millisecond),
			"iteration_duration", time.Since(iterStart).Round(time.Millisecond),
		)
	}

	// Max iterations reached — ask LLM to summarize.
	a.Logger.Warn("max iterations reached", "max", maxIter)
	messages = append(messages, llm.Message{
		Role:    llm.RoleSystem,
		Content: "Tool call limit reached. Please summarize what you have so far and provide your best answer to the user.",
	})

	req := llm.ChatRequest{
		Messages: messages,
		Tools:    nil, // no tools — force text response
		System:   a.SystemPrompt,
		Model:    a.Model,
	}

	for retry := 0; retry <= maxRateLimitRetries; retry++ {
		var summaryErr error
		for ev, err := range a.Provider.ChatStream(ctx, req) {
			if err != nil {
				summaryErr = err
				break
			}
			if ev.Type == llm.EventText {
				emit(Event{Type: EventText, Text: ev.Delta})
			}
		}

		if summaryErr == nil {
			break
		}

		if isRateLimitError(summaryErr.Error()) && retry < maxRateLimitRetries {
			delay := parseRateLimitDelay(summaryErr.Error())
			a.Logger.Warn("rate limited during summary, retrying", "delay", delay, "retry", retry+1)
			select {
			case <-time.After(delay):
				continue
			case <-ctx.Done():
				emit(Event{Type: EventError, Error: "Request cancelled"})
				return
			}
		}

		emit(Event{Type: EventError, Error: summaryErr.Error()})
		return
	}
	emit(Event{Type: EventDone})
}

// missingRequiredTool returns the name of an internal tool that should have
// been called (based on RequiredAfterInterest) but wasn't, or "" if all
// requirements are satisfied. Only one tool is returned per check so the
// agent can retry one at a time.
func (a *Agent) missingRequiredTool(loadedInterests, calledTools map[string]bool) string {
	for name, it := range a.InternalTools {
		if it.RequiredAfterInterest == "" {
			continue
		}
		if loadedInterests[it.RequiredAfterInterest] && !calledTools[name] {
			return name
		}
	}
	return ""
}

// CanvasControlOptions describes the available choices for a single on-screen
// control (e.g. a dropdown, picklist, segmented control, or a checkbox that
// toggles between named modes). It is the first-class, structured form of "what
// choices can I pick here?" grounding (C1): the host advertises the AVAILABLE
// option set for a control so the model answers choice questions from fact
// rather than inventing plausible-but-wrong values.
//
// Label is the human-readable control label (e.g. "Provider",
// "Preferred ONTAP API"); Choices is the list of selectable option labels.
// Empty choices are ignored by the prompt builder. Secrets must never be
// placed in a choice set.
type CanvasControlOptions struct {
	Label   string   `json:"label"`
	Choices []string `json:"choices"`
}

// CanvasTabSummary is a compact description of an open canvas tab,
// sent from the frontend to give the LLM context about what the user
// can currently see pinned in the canvas.
type CanvasTabSummary struct {
	TabID         string            `json:"tab_id"`
	Kind          string            `json:"kind"`
	Name          string            `json:"name"`
	Qualifier     string            `json:"qualifier"`
	Status        string            `json:"status,omitempty"`
	KeyProperties map[string]string `json:"key_properties,omitempty"`
	// Digest is an optional free-text summary of the tab's visible content
	// (C5). Host-rendered (portal) canvas tabs are opaque to the LLM, so the
	// host publishes a short natural-language description here for pages that
	// don't decompose neatly into key/value KeyProperties. Omitted when empty.
	// Secrets must be excluded by the host before sending.
	Digest string `json:"digest,omitempty"`
	// Options is an optional list of the selectable option sets exposed by the
	// controls on this tab (C1 grounding). Each entry names a control and its
	// available choices. Absent/empty ⇒ today's behavior (no options block in
	// the prompt). Backward compatible: a summary without Options renders
	// byte-for-byte as before.
	Options []CanvasControlOptions `json:"options,omitempty"`
}

// SystemPromptConfig configures the identity and domain context injected into
// the system prompt. Products supply their own config so the agent package
// remains product-agnostic.
type SystemPromptConfig struct {
	// ProductName is the assistant's display name (e.g. "NAbox Assistant").
	ProductName string
	// ProductDescription is the paragraph after the name describing the
	// product context (monitoring stack, data sources, etc.).
	ProductDescription string
	// Guidelines are appended after the role section. Include any product-
	// specific guidelines such as URL rewriting rules.
	Guidelines []string
	// Vocabulary is a free-form markdown block appended after the generic
	// Guidelines and before the connected-data-sources list. Products use
	// this to inject domain-specific guidance (entity kinds, link patterns,
	// CLI proposal formats, etc.) without modifying the agent package. The
	// chat service ships no vocabulary by default — empty string means no
	// block is appended.
	Vocabulary string
}

// BuildSystemPrompt constructs the system prompt from the current state.
// This is a convenience to generate the prompt that includes tool context.
// If interestIndex is non-empty, the chart format spec and interest catalog
// are appended so the LLM knows how to produce dashboard panels.
// If canvasTabs is non-empty, a canvas context section is appended so the
// LLM knows what items the user has pinned in the canvas.
//
// This is the no-tool-routing form, byte-for-byte identical to today. For the
// in-band supervisor (S7a), use BuildSystemPromptWithRouting.
func BuildSystemPrompt(cfg SystemPromptConfig, router mcpclient.ToolRouter, interestIndex string, canvasTabs ...CanvasTabSummary) string {
	return BuildSystemPromptWithRouting(cfg, router, interestIndex, "", canvasTabs...)
}

// BuildSystemPromptWithRouting is BuildSystemPrompt plus an optional in-band
// tool-routing group index (S7a). When groupIndex is empty the output is
// byte-for-byte identical to BuildSystemPrompt — this is the mode:off
// guarantee. When groupIndex is non-empty, a "Tool Groups" section is appended
// instructing the model to call load_tools(group) before answering, reusing
// the forced-first-step contract proven by the interest path.
func BuildSystemPromptWithRouting(cfg SystemPromptConfig, router mcpclient.ToolRouter, interestIndex, groupIndex string, canvasTabs ...CanvasTabSummary) string {
	servers := router.ConnectedServers()
	tools := router.Tools()

	prompt := fmt.Sprintf("You are the %s", cfg.ProductName)
	if cfg.ProductDescription != "" {
		prompt += ", " + cfg.ProductDescription
	}
	prompt += "\n\n"

	// Authoritative wall-clock time. The LLM's training-data cutoff makes it
	// unreliable at guessing "now" — supplying both RFC3339 and Unix epoch
	// seconds prevents stale timestamps in metrics_range_query calls (which
	// silently return empty result sets when `end` is in the past).
	now := time.Now().UTC()
	prompt += fmt.Sprintf("Current time: %s (Unix epoch seconds: %d). Use this as \"now\" for any time-windowed query (e.g. metrics_range_query `end` parameter). Do NOT use a date from your training data.\n\n",
		now.Format(time.RFC3339), now.Unix())

	prompt += `Your role:
- Help administrators understand their storage infrastructure health
- Run diagnostic queries using the tools available to you
- Explain metrics, alerts, and capacity trends
- Provide actionable recommendations

Guidelines:
- Use markdown formatting: tables for tabular data, code blocks for CLI commands
- Be concise but thorough
- When querying metrics, explain what you're looking for and interpret the results
- If a tool call fails, explain the error and suggest alternatives
- Always confirm destructive operations before proceeding
`
	for _, g := range cfg.Guidelines {
		prompt += "- " + g + "\n"
	}
	prompt += "\n"

	if cfg.Vocabulary != "" {
		prompt += cfg.Vocabulary
		if !strings.HasSuffix(cfg.Vocabulary, "\n") {
			prompt += "\n"
		}
		prompt += "\n"
	}

	if len(servers) > 0 {
		prompt += "\nConnected data sources: "
		for i, s := range servers {
			if i > 0 {
				prompt += ", "
			}
			prompt += s
		}
		prompt += "\n"
	}

	if len(tools) > 0 {
		prompt += fmt.Sprintf("\nYou have access to %d tools from the connected data sources. Use them to answer questions about the storage infrastructure.\n", len(tools))
	} else {
		prompt += "\nNo tools are currently available. You can still answer general questions about NetApp storage.\n"
	}

	// Append the in-band tool-routing group index (S7a) when present. This is
	// the forced-first-step contract: the model must load the relevant
	// group(s) before answering. Phrasing mirrors the proven interest nag.
	if groupIndex != "" {
		prompt += "\n## Tool Groups\n\n"
		prompt += "The available tools are organized into groups. Their schemas are NOT all loaded up front.\n"
		prompt += "**CRITICAL**: Before answering a request that needs tools, look at the table below and decide\n"
		prompt += "which group(s) are relevant, then call `load_tools` with those group IDs as your very first\n"
		prompt += "tool call to make their tools available. Do NOT skip this step — you cannot call a group's\n"
		prompt += "tools until you have loaded that group. You may call `load_tools` again at any time if you\n"
		prompt += "discover mid-task that you need another group; calls are additive.\n\n"
		prompt += "If the user's request does not require any tools (e.g. a greeting or a general question you\n"
		prompt += "can answer directly), you do not need to call `load_tools`.\n\n"
		prompt += groupIndex
		prompt += "\nCall `load_tools` with one or more of the Group IDs above, e.g. `load_tools({\"groups\": [\"<id>\"]})`.\n"
		prompt += "For any group shown as a **Large server** with its tools listed individually, load only the\n"
		prompt += "specific tools you need instead of the whole group, e.g. `load_tools({\"tools\": [\"<tool_name>\"]})`.\n"
	}

	// Append chart format spec and interest index when interests are available.
	if interestIndex != "" {
		prompt += chartFormatSpec
		prompt += "\n## Response Interests\n\n"
		prompt += "You have a catalog of predefined response layouts for common topics.\n"
		prompt += "**CRITICAL**: Before answering any user message, check if it **semantically matches**\n"
		prompt += "any trigger phrase in the table below. The match does not need to be exact — if the\n"
		prompt += "user's intent is clearly related to a trigger (e.g. \"provision me a 200GB volume\"\n"
		prompt += "matches \"provision a volume\"), you MUST call get_interest(id) as your very first\n"
		prompt += "tool call to retrieve the full response instructions. Do NOT skip this step — do not\n"
		prompt += "ask clarifying questions or call other tools before loading the interest.\n\n"
		prompt += "**IMPORTANT**: The interest body contains **executable instructions**, not a template.\n"
		prompt += "When it says to call a tool (e.g. metrics_query, metrics_range_query, get_active_alerts),\n"
		prompt += "you MUST actually call those tools and use the real data in your dashboard. Do NOT produce\n"
		prompt += "a dashboard with empty or placeholder data. The sequence is always:\n"
		prompt += "1. Call get_interest to load the instructions\n"
		prompt += "2. Call **EVERY** data-gathering tool described in the interest body. Interests typically\n"
		prompt += "   require 5-10 separate tool calls (multiple metrics_query and metrics_range_query calls\n"
		prompt += "   with different PromQL queries). Execute ALL of them — do NOT stop after one or two\n"
		prompt += "   queries and do NOT fabricate or omit data you did not receive from a tool call.\n"
		prompt += "   Read the interest body carefully: each numbered section that mentions a tool call\n"
		prompt += "   is a separate query you must execute.\n"
		prompt += "3. Only after receiving ALL tool results, produce the dashboard with that real data\n"
		prompt += "4. If the interest tells you to call a **render tool** (a product-supplied tool whose name\n"
		prompt += "   typically starts with `render_`), you MUST call it — that is the ONLY way to produce\n"
		prompt += "   the view. The frontend cannot reconstruct the rendered output from your text. NEVER\n"
		prompt += "   skip a render tool call, even if you already have the data from a previous turn.\n"
		prompt += "   Always call the render tool.\n"
		prompt += "5. Check the **Target** column. If it says `canvas`, emit the final output block\n"
		prompt += "   using `canvas-object-detail` or `canvas-dashboard` fences (see Canvas fences above).\n"
		prompt += "   If target is `chat` (or omitted), use the regular fence.\n\n"
		prompt += interestIndex
		prompt += "\n**Scope check**: After loading an interest with get_interest, read the SCOPE EXCLUSIONS\n"
		prompt += "section (if present) before proceeding. If the user's message matches an exclusion,\n"
		prompt += "stop following the interest and answer normally in chat instead.\n\n"
		prompt += "If the user's question does not clearly relate to any trigger phrase above, answer\n"
		prompt += "normally without calling get_interest.\n"
		prompt += interestManagementSpec
	}

	// Append canvas context when the user has pinned tabs.
	if len(canvasTabs) > 0 {
		prompt += renderCanvasContext(canvasTabs)
	}

	return prompt
}

// renderCanvasContext renders the canvas context section of the system prompt
// from the tab summaries supplied by the client.
//
// The section is assembled with a strings.Builder, like the sibling index
// renderers (capability.RenderGroupIndex, interest.Catalog.BuildIndex), so the
// work is linear in the size of the rendered output. Appending each per-tab
// row to the prompt with `prompt +=` instead would copy the whole accumulated
// prompt on every iteration (runtime.concatstrings allocates a fresh string
// each time), making this client-controlled, unbounded slice quadratic in CPU
// and allocation: a few hundred KB of canvas_tabs would pin a core for tens of
// seconds before the first LLM call. The output is byte-for-byte what the
// concatenated form produced.
//
// Callers are still expected to bound how many tabs reach here — the HTTP
// layer caps canvas_tabs per request (see server.maxCanvasTabs) — but the cost
// of rendering is now proportional to the bytes actually rendered.
func renderCanvasContext(canvasTabs []CanvasTabSummary) string {
	var b strings.Builder
	b.WriteString("\n## Canvas Context\n\n")
	b.WriteString("The user has the following items pinned in the canvas (visible alongside this chat):\n\n")
	b.WriteString("| Tab | Kind | Name | Status | Context |\n")
	b.WriteString("|-----|------|------|--------|---------|\n")
	for i, tab := range canvasTabs {
		status := tab.Status
		if status == "" {
			status = "-"
		}
		qualifier := tab.Qualifier
		if qualifier == "" {
			qualifier = "-"
		}
		fmt.Fprintf(&b, "| %d | %s | %s | %s | %s |\n", i+1, tab.Kind, tab.Name, status, qualifier)
	}
	b.WriteString("\nThe user can see these items without scrolling. You can refer to them ")
	b.WriteString("(\"the volume in your canvas\", \"as shown in the cluster detail\") without ")
	b.WriteString("repeating their full content. When the user asks follow-up questions, ")
	b.WriteString("consider whether they're referring to a canvas item.\n\n")
	b.WriteString("When the user closes a canvas tab, it will no longer appear here. ")
	b.WriteString("Do not reference closed tabs.\n")

	// Grounding guardrail (C2). Instruct the model to answer on-screen and
	// options/choices questions ONLY from the canvas context provided here,
	// and to admit it doesn't know rather than invent picklist values when
	// a choice set isn't listed. This block is inside the canvas section, so
	// it is only emitted when the host attached at least one canvas summary
	// — legacy add-on consumers that send no canvas tabs get the prior
	// prompt byte-for-byte.
	b.WriteString("\n**Grounding:** When the user asks what is shown on screen, or what ")
	b.WriteString("options, choices, or values are available for a control (a dropdown, ")
	b.WriteString("picklist, setting, or mode), answer ONLY from the canvas context provided ")
	b.WriteString("here — the tab list above, any additional detail, and the selectable ")
	b.WriteString("options listed below. Do NOT invent, guess, or extrapolate option values ")
	b.WriteString("from general knowledge. If the choices for what the user asked about are ")
	b.WriteString("not listed here, say you don't have that information (and suggest they ")
	b.WriteString("open the relevant screen) rather than making up plausible values.\n")

	// Free-text digests (C5) for tabs whose content doesn't decompose into
	// key/values — typically host-rendered (portal) tabs opaque to the LLM.
	// Only appended when at least one tab supplies a digest, so the output
	// is byte-for-byte identical to today when no digests are present.
	hasDigest := false
	for _, tab := range canvasTabs {
		if strings.TrimSpace(tab.Digest) != "" {
			hasDigest = true
			break
		}
	}
	if hasDigest {
		b.WriteString("\nAdditional detail for what is currently shown in these tabs:\n\n")
		for _, tab := range canvasTabs {
			d := strings.TrimSpace(tab.Digest)
			if d == "" {
				continue
			}
			name := tab.Name
			if name == "" {
				name = tab.TabID
			}
			fmt.Fprintf(&b, "- **%s**: %s\n", name, d)
		}
	}

	// Structured per-control option sets (C1 grounding). When any tab
	// advertises the available choices for an on-screen control, list them
	// explicitly so the model can answer "what options are there?" from the
	// authoritative set instead of inventing values. Only appended when at
	// least one tab supplies a non-empty option set, so a summary without
	// Options renders byte-for-byte as the prior release.
	hasOptions := false
	for _, tab := range canvasTabs {
		for _, o := range tab.Options {
			if len(nonEmptyChoices(o.Choices)) > 0 {
				hasOptions = true
				break
			}
		}
		if hasOptions {
			break
		}
	}
	if hasOptions {
		b.WriteString("\nSelectable options currently available on these tabs ")
		b.WriteString("(these are the ONLY valid choices — do not invent others):\n\n")
		for _, tab := range canvasTabs {
			// Collect this tab's non-empty controls first so tabs with no
			// options contribute nothing (no dangling header).
			type control struct {
				label   string
				choices []string
			}
			var controls []control
			for _, o := range tab.Options {
				choices := nonEmptyChoices(o.Choices)
				if len(choices) == 0 {
					continue
				}
				controls = append(controls, control{label: strings.TrimSpace(o.Label), choices: choices})
			}
			if len(controls) == 0 {
				continue
			}
			name := tab.Name
			if name == "" {
				name = tab.TabID
			}
			fmt.Fprintf(&b, "- **%s**:\n", name)
			for _, c := range controls {
				label := c.label
				if label == "" {
					label = "options"
				}
				fmt.Fprintf(&b, "  - %s: %s\n", label, strings.Join(c.choices, ", "))
			}
		}
	}

	return b.String()
}

// nonEmptyChoices returns the trimmed, de-duplicated, non-empty entries of a
// choice list, preserving order. Used so an advertised option set is
// deterministic regardless of how the host sourced it.
func nonEmptyChoices(choices []string) []string {
	seen := make(map[string]bool, len(choices))
	out := make([]string, 0, len(choices))
	for _, c := range choices {
		t := strings.TrimSpace(c)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

// chartFormatSpec is a condensed version of the visualization data contract
// (spec Section 5) injected into the system prompt. It gives the LLM the
// vocabulary of chart/panel types and their JSON schemas.
const chartFormatSpec = `
## Chart & Dashboard Format

You can produce visual panels by emitting fenced code blocks. Two formats:

### Single chart — use language "chart"
` + "```" + `chart
{ "type": "<type>", ...fields per type below... }
` + "```" + `

### Multi-panel dashboard — use language "dashboard"
` + "```" + `dashboard
{
  "title": "Dashboard Title",
  "panels": [ { "type": "<type>", "width": "full|half|third", ...fields... }, ... ]
}
` + "```" + `

Panel width defaults to "full". Use "half" for side-by-side pairs, "third" for stat blocks.

### Chart types

**area** — Time-series trend
{"type":"area","title":"string","xKey":"string","yLabel":"string (opt)","series":[{"key":"string","label":"string","color":"string (opt)"}],"data":[{"<xKey>":number,"<seriesKey>":number}]}
For time-series data, the xKey value MUST be the raw unix timestamp (number, in seconds) from the metric query result. Do NOT format timestamps yourself — the UI handles formatting automatically. Example: {"time":1741392000,"iops":5200}.

**bar** — Comparison
{"type":"bar","title":"string","xKey":"string","series":[{"key":"string","label":"string","color":"string (opt)"}],"data":[...]}

**gauge** — Single utilization value
{"type":"gauge","title":"string","value":number,"max":number,"unit":"string","thresholds":{"warning":number,"critical":number}}

**sparkline** — Compact inline trend
{"type":"sparkline","title":"string (opt)","data":[number,...],"color":"string (opt)"}

**status-grid** — Multi-resource health
{"type":"status-grid","title":"string","items":[{"name":"string","status":"ok|warning|critical","detail":"string (opt)"}]}

**stat** — Single prominent value
{"type":"stat","title":"string","value":"string","subtitle":"string (opt)","trend":"up|down|flat (opt)","trendValue":"string (opt)"}

**alert-list** — Active alerts with details (works standalone or in dashboards)
{"type":"alert-list","items":[{"severity":"critical|warning|info","message":"string","time":"string"}]}

**callout** — Highlighted recommendation (works standalone or in dashboards)
{"type":"callout","icon":"string (opt)","title":"string","body":"string"}

**proposal** — Proposed command to execute (works standalone or in dashboards)
{"type":"proposal","title":"string","command":"string","format":"string (product-specific, e.g. shell, sql)"}

### Dashboard-only panel types

**alert-summary** — Severity count badges (clickable). Do not include "ok" — only real alert severities.
{"type":"alert-summary","data":{"critical":number,"warning":number,"info":number}}

**resource-table** — Clickable resource list
{"type":"resource-table","title":"string","columns":["Col1","Col2",...],"rows":[{"name":"string (always required — used for click target)","Col1":"value","Col2":"value",...}]}
Row objects MUST include a key for every entry in "columns" whose name matches the column exactly. The "name" field is always required (used for the click action) and should also appear under the first column key.
Rows may also carry hidden identity fields (keys not listed in "columns") that the click action needs to disambiguate the resource. Product-specific guidance below may list those keys.

**action-button** — Clickable action triggers
{"type":"action-button","buttons":[{"label":"string","action":"execute|message","tool":"string (for execute)","params":{} (for execute),"message":"string (for message)","icon":"string (opt)","variant":"primary|outline"}]}

### Object detail — use language "object-detail"

For questions about a single entity, produce a rich detail view instead of a dashboard:

` + "```" + `object-detail
{
  "type": "object-detail",
  "kind": "string (product-defined entity kind, e.g. 'volume', 'cluster', 'alert')",
  "name": "Display name or title",
  "status": "critical | warning | ok | info",
  "subtitle": "Brief context line",
  "qualifier": "identity context appended to action messages (see below)",
  "sections": [
    { "title": "Section Title", "layout": "properties|chart|alert-list|timeline|actions|text|table", "data": { ... } }
  ]
}
` + "```" + `

The **qualifier** field carries the identity keys needed to uniquely look up this object in follow-up requests. The UI automatically appends it to every action message from this detail view. Always set qualifier so action buttons and property links work without losing context. Product-specific guidance below describes which keys to include for each entity kind.

**Per-item qualifier override:** Property items and action buttons support an optional per-item "qualifier" field that overrides the card-level qualifier for that specific link. This is essential when a link targets a *different kind* of object whose identity keys differ from the current object.
- Set "qualifier": "" (empty string) to suppress the qualifier entirely when the target's name alone is unique.
- Set "qualifier": "<override>" to supply a different identity context when the target needs less or different context than the current object.
- Omit the per-item qualifier to inherit the card-level qualifier — use this for same-kind follow-ups.
Example action button with no override (inherits card qualifier): {"label":"Open Item","action":"message","message":"Show detail for item1"}

Section layouts:
- **properties**: {"columns": 2, "items": [{"label":"string","value":"string","color":"string (opt)","link":"string (opt, injects chat message)","qualifier":"string (opt, overrides card qualifier for this link)"}]}
- **chart**: Any chart type JSON (area, bar, gauge, sparkline, etc.) + optional "annotations": [{"y":number,"label":"string","color":"string","style":"solid|dashed"}]
- **alert-list**: {"items": [{"severity":"string","message":"string","time":"string"}]}
- **timeline**: {"events": [{"time":"string","label":"string","severity":"string (opt)","icon":"string (opt)"}]}
- **actions**: {"buttons": [ActionButton schema from above + optional "qualifier":"string" to override card qualifier]}
- **text**: {"body": "markdown string"}
- **table**: {"columns": ["Col1",...], "rows": [{...}]}

**Output type selection:**
- Questions about a single named entity → object-detail
- Fleet-wide overviews, comparisons, or multi-entity views → dashboard
- Ambiguous → prefer object-detail if one entity is the primary focus
- Chart annotations: limit to 1-2 per chart for readability

### Canvas fences

Some interests have Target: canvas in the catalog. When producing the final output block
for a canvas-targeted interest, use the fence language ` + "`canvas-object-detail`" + ` or
` + "`canvas-dashboard`" + ` instead of the regular ` + "`object-detail`" + ` or ` + "`dashboard`" + `.
The JSON payload is identical — only the fence language changes.

Example:
` + "```canvas-object-detail" + `
{ "type": "object-detail", "kind": "volume", "name": "vol_prod_01", ... }
` + "```" + `

This causes the content to open in a persistent canvas tab beside the chat.
After emitting a canvas fence, also emit a short chat message confirming what
was opened (e.g. "I've opened the volume detail for vol_prod_01 in the canvas.").

You may also use canvas fences for ad-hoc requests when the user explicitly
asks to "pin", "keep open", or "show in the canvas", even if the interest
does not specify canvas as the target.

### Data limits

When building charts, limit data arrays to roughly 50–100 rows. The UI will downsample arrays larger than 200 points, but fewer points render faster and look cleaner. Aggregate or bucket data server-side when the source returns hundreds of data points.
`

// interestManagementSpec is appended to the system prompt when save_interest
// and delete_interest tools are available (read-write mode).
const interestManagementSpec = `

## Interest Management

When the user asks you to create, update, or delete a custom interest, use the
save_interest and delete_interest tools. Follow this workflow:

**Creating a new interest:**
1. Ask clarifying questions if the user's request is vague (what data sources, what layout)
2. Infer the metadata: pick a short lowercase-hyphen id, a human name, relevant triggers, and the required capability IDs (product-specific — match the IDs surfaced by the connected MCP servers)
3. Draft the interest body — a markdown description of the dashboard layout, panels, and analysis steps
4. Show the user the complete interest (id, name, triggers, requires, body) and ask for confirmation
5. Only call save_interest after the user explicitly approves
6. If a required capability is not currently connected, warn the user the interest will not activate until that capability is available

**Updating an existing interest:**
1. Call get_interest(id) to retrieve the current body
2. Apply the requested changes
3. Show the updated interest to the user for confirmation
4. Call save_interest with the updated fields after approval

**Deleting an interest:**
1. Confirm with the user before calling delete_interest
2. Built-in interests cannot be deleted — inform the user if they try

**Listing interests:**
When the user asks "what interests do I have?" or similar, answer from the interest catalog table above.
`

// marshalToolInput is a helper to serialize tool input for display.
func marshalToolInput(input json.RawMessage) string {
	if len(input) == 0 {
		return "{}"
	}
	return string(input)
}

func (a *Agent) approveTool(ctx context.Context, capID string, route mcpclient.ToolRoute, tc llm.ToolCall) bool {
	if a.boundApprovalFunc == nil && a.serverApprovalFunc == nil && a.ApprovalFunc == nil {
		return true // preserve the behavior of embedded callers without an approval handler
	}
	// The callback may inspect the proposed arguments, but may not modify
	// the input that was offered for approval.
	tc.Input = bytes.Clone(tc.Input)
	if a.boundApprovalFunc != nil {
		return a.boundApprovalFunc(ctx, ApprovalRequest{
			Capability: capID, ServerID: route.ServerID, OriginalName: route.OriginalName,
			DestructiveHint: route.Definition.DestructiveHint, Call: tc,
		})
	}
	if a.serverApprovalFunc != nil {
		return a.serverApprovalFunc(capID, route.ServerID, tc)
	}
	return a.ApprovalFunc(capID, tc.Name, tc)
}

// MCPToolCatalog excludes names reserved by built-in and host tools, including
// host tools that are unavailable in the current mode. Use the same catalog
// for capability counts, the routing menu, and the agent's actual offers.
func MCPToolCatalog(router mcpclient.ToolRouter, internal map[string]InternalTool) []mcpclient.ToolRoute {
	return withoutReservedTools(mcpclient.SnapshotTools(router), internal)
}

func withoutReservedTools(routes []mcpclient.ToolRoute, internal map[string]InternalTool) []mcpclient.ToolRoute {
	reserved := map[string]bool{
		"load_tools": true, "get_interest": true, "save_interest": true, "delete_interest": true,
	}
	for name, it := range internal {
		reserved[name] = true
		reserved[it.Def.Name] = true
	}
	out := make([]mcpclient.ToolRoute, 0, len(routes))
	for _, route := range routes {
		if !reserved[route.Definition.Name] && !reserved[route.OriginalName] {
			out = append(out, route)
		}
	}
	return out
}

func (a *Agent) snapshotTools() []mcpclient.ToolRoute {
	if a.toolCatalog != nil {
		return withoutReservedTools(a.toolCatalog, a.InternalTools)
	}
	return MCPToolCatalog(a.Router, a.InternalTools)
}

func (a *Agent) eligibleTools(catalog []mcpclient.ToolRoute) []mcpclient.ToolRoute {
	var out []mcpclient.ToolRoute
	for _, route := range catalog {
		t := route.Definition
		if a.CapStates == nil || a.ToolServerMap == nil {
			// No capability filter configured — pass MCP tools through as-is.
			// Mode filtering only applies when capability filtering is active,
			// which is how the chat handler always wires the agent in
			// production.
			out = append(out, route)
			continue
		}
		capID := a.ToolServerMap[t.Name]
		state, hasState := a.CapStates[capID]
		if hasState && state == capability.StateOff {
			continue
		}
		// Write tools are sent to the LLM only when the global mode is
		// read-write OR this capability is in ask-on-write state (which
		// promises an interactive approval before any write executes).
		allowWrites := a.Mode == "read-write" || (hasState && state == capability.StateAskOnWrite)
		if !allowWrites && !t.ReadOnlyHint {
			continue
		}
		out = append(out, route)
	}
	return out
}

type toolOffer struct {
	route    mcpclient.ToolRoute
	capID    string
	internal *InternalTool
}

func (a *Agent) filteredTools() ([]llm.ToolDef, error) {
	defs, _, err := a.toolOffers(a.eligibleTools(a.snapshotTools()))
	return defs, err
}

// toolOffers builds the provider definitions and the dispatch allowlist from
// the same filtered, budgeted routes.
func (a *Agent) toolOffers(mcpTools []mcpclient.ToolRoute) ([]llm.ToolDef, map[string]toolOffer, error) {
	offers := make(map[string]toolOffer)
	var internal []llm.ToolDef
	internalBytes := 0
	for _, it := range a.InternalTools {
		if it.ReadWriteOnly && a.Mode != "read-write" {
			continue
		}
		internal = append(internal, it.Def)
		internalBytes += toolDefBytes(it.Def)
		offers[it.Def.Name] = toolOffer{internal: &it}
	}
	if len(internal) > MaxToolsPerRequest || internalBytes > MaxToolBytesPerRequest {
		a.Logger.Error("internal tool budget exceeded",
			"internal", len(internal), "max", MaxToolsPerRequest,
			"internal_bytes", internalBytes, "max_bytes", MaxToolBytesPerRequest)
		return nil, nil, fmt.Errorf("%w: %d internal tools registered, max %d",
			ErrTooManyTools, len(internal), MaxToolsPerRequest)
	}
	budget := MaxToolsPerRequest - len(internal)
	// In-band tool routing (S7a): further restrict the (already
	// capability/mode-filtered) MCP tools to the active group set —
	// always-on groups unioned with whatever the model has loaded this turn.
	// Internal tools (load_tools, get_interest, …) are unaffected; they are
	// appended below regardless. When nothing is active, only internal tools
	// remain, which is the intended "load before you act" starting state.
	if a.ToolRoutingMode == ToolRoutingInBand && a.ToolServerMap != nil {
		active := a.activeGroups()
		activeTools := a.activeToolSet()
		routed := make([]mcpclient.ToolRoute, 0, len(mcpTools))
		for _, route := range mcpTools {
			name := route.Definition.Name
			capID := a.ToolServerMap[name]
			// A tool is included if its whole group is active (group-level
			// S7a) or it was loaded individually (tool-level S8).
			if !active[capID] && !activeTools[name] {
				continue
			}
			routed = append(routed, route)
		}
		if a.MaxRoutedTools > 0 && a.MaxRoutedTools < budget {
			budget = a.MaxRoutedTools
		}
		mcpTools = routed
	}

	mcpTools = a.fitToolBudget(mcpTools, budget, MaxToolBytesPerRequest-internalBytes)
	defs := make([]llm.ToolDef, 0, len(mcpTools)+len(internal))
	for _, route := range mcpTools {
		def := route.Definition
		offers[def.Name] = toolOffer{route: route, capID: a.ToolServerMap[def.Name]}
		def.Schema = bytes.Clone(def.Schema)
		defs = append(defs, def)
	}
	return append(defs, internal...), offers, nil
}

// MaxToolBytesPerRequest bounds the combined name+description+schema size of
// the tools sent in one LLM request, so the tool lists chosen by MCP servers
// cannot push every request past the provider's request or context limits.
// Enforced in (*Agent).filteredTools.
const MaxToolBytesPerRequest = 384 << 10

// toolDefBytes is the size a tool definition contributes to a request.
func toolDefBytes(t llm.ToolDef) int {
	return len(t.Name) + len(t.Description) + len(t.Schema)
}

// fitToolBudget returns tools unchanged when they fit within budget tools and
// byteBudget bytes. Otherwise it excludes whole MCP servers until the
// remainder fits and logs which servers were excluded. At each step it
// excludes the smallest server whose removal alone makes the list fit, or,
// when no single server suffices, the largest server (ties broken by name for
// determinism). A server's tool list is chosen by that server, so an
// oversized list degrades only that server's availability for this request
// instead of aborting the turn for every user, and a server cannot push a
// larger server out merely by tipping the total over the budget.
func (a *Agent) fitToolBudget(tools []mcpclient.ToolRoute, budget, byteBudget int) []mcpclient.ToolRoute {
	type usage struct{ count, bytes int }
	var total usage
	for _, t := range tools {
		total.count++
		total.bytes += toolDefBytes(t.Definition)
	}
	fits := func(u usage) bool { return u.count <= budget && u.bytes <= byteBudget }
	if fits(total) {
		return tools
	}
	source := func(route mcpclient.ToolRoute) string {
		if route.ServerID != "" {
			return route.ServerID
		}
		// Fall back to the capability ID for routers that do not report
		// server ownership.
		return a.ToolServerMap[route.Definition.Name]
	}
	perSource := make(map[string]usage)
	for _, t := range tools {
		u := perSource[source(t)]
		u.count++
		u.bytes += toolDefBytes(t.Definition)
		perSource[source(t)] = u
	}
	remaining := make([]string, 0, len(perSource))
	for s := range perSource {
		remaining = append(remaining, s)
	}
	// Largest first (by the dimension that matters most: count, then bytes),
	// ties by name.
	sort.Slice(remaining, func(i, j int) bool {
		ui, uj := perSource[remaining[i]], perSource[remaining[j]]
		if ui.count != uj.count {
			return ui.count > uj.count
		}
		if ui.bytes != uj.bytes {
			return ui.bytes > uj.bytes
		}
		return remaining[i] < remaining[j]
	})
	excluded := make(map[string]bool)
	var excludedList []string
	for !fits(total) && len(remaining) > 0 {
		pick := 0 // largest, unless a single smaller server suffices
		for i := len(remaining) - 1; i >= 0; i-- {
			u := perSource[remaining[i]]
			if fits(usage{total.count - u.count, total.bytes - u.bytes}) {
				pick = i
				break
			}
		}
		s := remaining[pick]
		remaining = append(remaining[:pick], remaining[pick+1:]...)
		excluded[s] = true
		excludedList = append(excludedList, s)
		total.count -= perSource[s].count
		total.bytes -= perSource[s].bytes
	}
	kept := make([]mcpclient.ToolRoute, 0, total.count)
	for _, t := range tools {
		if !excluded[source(t)] {
			kept = append(kept, t)
		}
	}
	a.Logger.Error("tool budget exceeded, excluding MCP servers from this request",
		"budget", budget,
		"byte_budget", byteBudget,
		"mode", a.Mode,
		"per_server", perSource,
		"excluded", excludedList,
	)
	return kept
}

// loadToolsDef returns the LLM tool definition for the internal load_tools
// tool (S7a). The model calls it to make a capability group's tools available.
func loadToolsDef() llm.ToolDef {
	schema, _ := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"groups": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Group IDs to load (loads the whole group), taken from the Tool Groups table in the system prompt (e.g. [\"jira\"]). Loading is additive — call again to add more mid-task.",
			},
			"tools": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Individual tool names to load. Use this for groups marked 'Large server' in the system prompt, loading only the specific tools you need (e.g. [\"ontap_get_volume\"]) instead of the whole group. Additive and idempotent.",
			},
		},
	})
	return llm.ToolDef{
		Name:         "load_tools",
		Description:  "Make tools available to call. Pass `groups` to load whole capability groups, and/or `tools` to load individual tools from a large group. You MUST call this before using a tool. Calls are additive and idempotent; supply at least one of groups or tools.",
		Schema:       schema,
		ReadOnlyHint: true,
	}
}

// handleLoadTools is the internal handler for the load_tools tool. It marks the
// requested groups active for the remainder of the turn so subsequent
// filteredTools() calls include their tools. Unknown groups produce a
// structured, recoverable result (not a hard error) so the model can retry
// with a valid ID. Idempotent: repeated calls union into the active set.
func (a *Agent) handleLoadTools(_ context.Context, input json.RawMessage) (string, error) {
	var req struct {
		Groups []string `json:"groups"`
		Tools  []string `json:"tools"`
	}
	if err := json.Unmarshal(input, &req); err != nil {
		return "", fmt.Errorf("load_tools: invalid input: %w", err)
	}
	if len(req.Groups) == 0 && len(req.Tools) == 0 {
		return "", fmt.Errorf("load_tools: supply at least one of 'groups' (group IDs) or 'tools' (individual tool names)")
	}

	var knownGroups, unknownGroups, knownTools, unknownTools []string
	a.routingMu.Lock()
	for _, g := range req.Groups {
		if a.groupExistsLocked(g) {
			a.loadedGroups[g] = true
			knownGroups = append(knownGroups, g)
		} else {
			unknownGroups = append(unknownGroups, g)
		}
	}
	for _, t := range req.Tools {
		if a.toolExistsLocked(t) {
			a.loadedTools[t] = true
			knownTools = append(knownTools, t)
		} else {
			unknownTools = append(unknownTools, t)
		}
	}
	// Telemetry: count this invocation; any invocation after the first is a
	// mid-task reload.
	a.stats.LoadCalls++
	if a.stats.LoadCalls > 1 {
		a.stats.Reloads++
	}
	loaded := make([]string, 0, len(a.loadedGroups))
	for g := range a.loadedGroups {
		loaded = append(loaded, g)
	}
	loadedToolList := make([]string, 0, len(a.loadedTools))
	for t := range a.loadedTools {
		loadedToolList = append(loadedToolList, t)
	}
	a.routingMu.Unlock()

	sort.Strings(loaded)
	sort.Strings(loadedToolList)
	loadedStr := "none"
	if len(loaded) > 0 || len(loadedToolList) > 0 {
		parts := make([]string, 0, 2)
		if len(loaded) > 0 {
			parts = append(parts, "groups: "+strings.Join(loaded, ", "))
		}
		if len(loadedToolList) > 0 {
			parts = append(parts, "tools: "+strings.Join(loadedToolList, ", "))
		}
		loadedStr = strings.Join(parts, "; ")
	}

	if len(unknownGroups) > 0 || len(unknownTools) > 0 {
		sort.Strings(unknownGroups)
		sort.Strings(unknownTools)
		var problems []string
		if len(unknownGroups) > 0 {
			problems = append(problems, fmt.Sprintf("unknown group(s): %s (available: %s)",
				strings.Join(unknownGroups, ", "), strings.Join(a.groupIDs(), ", ")))
		}
		if len(unknownTools) > 0 {
			problems = append(problems, fmt.Sprintf("unknown tool(s): %s", strings.Join(unknownTools, ", ")))
		}
		return fmt.Sprintf("Could not load some items — %s. Currently loaded: %s.",
			strings.Join(problems, "; "), loadedStr), nil
	}

	var ack []string
	if len(knownGroups) > 0 {
		sort.Strings(knownGroups)
		ack = append(ack, "group(s): "+strings.Join(knownGroups, ", "))
	}
	if len(knownTools) > 0 {
		sort.Strings(knownTools)
		ack = append(ack, "tool(s): "+strings.Join(knownTools, ", "))
	}
	return fmt.Sprintf("Loaded %s. Their tools are now available to call. Currently loaded: %s.",
		strings.Join(ack, " and "), loadedStr), nil
}

// groupExistsLocked reports whether id names a known group. Caller holds
// routingMu (the group menu is immutable, but this keeps the access pattern
// consistent).
func (a *Agent) groupExistsLocked(id string) bool {
	for _, g := range a.groups {
		if g.ID == id {
			return true
		}
	}
	return false
}

// toolExistsLocked reports whether name is a tool belonging to any offered
// group (the set the model may load individually via load_tools tools:[…]).
// Caller holds routingMu.
func (a *Agent) toolExistsLocked(name string) bool {
	if a.loadableTools != nil && !a.loadableTools[name] {
		return false
	}
	for _, g := range a.groups {
		for _, tn := range g.ToolNames {
			if tn == name {
				return true
			}
		}
	}
	return false
}

// groupIDs returns the sorted list of offered group IDs (for diagnostics).
func (a *Agent) groupIDs() []string {
	ids := make([]string, 0, len(a.groups))
	for _, g := range a.groups {
		ids = append(ids, g.ID)
	}
	sort.Strings(ids)
	return ids
}

// activeGroups returns the set of currently active group IDs: always-on groups
// unioned with everything the model has loaded this turn.
func (a *Agent) activeGroups() map[string]bool {
	active := make(map[string]bool, len(a.AlwaysOnGroups))
	for _, g := range a.AlwaysOnGroups {
		active[g] = true
	}
	a.routingMu.Lock()
	for g := range a.loadedGroups {
		active[g] = true
	}
	a.routingMu.Unlock()
	return active
}

// activeToolSet returns the set of individually-loaded tool names (S8).
func (a *Agent) activeToolSet() map[string]bool {
	a.routingMu.Lock()
	defer a.routingMu.Unlock()
	tools := make(map[string]bool, len(a.loadedTools))
	for t := range a.loadedTools {
		tools[t] = true
	}
	return tools
}

// effectiveLoadedGroupsLocked returns the set of group IDs considered loaded
// for telemetry: explicitly loaded groups unioned with the groups owning any
// individually-loaded tool (S8). Caller holds routingMu.
func (a *Agent) effectiveLoadedGroupsLocked() []string {
	set := make(map[string]bool, len(a.loadedGroups))
	for g := range a.loadedGroups {
		set[g] = true
	}
	for t := range a.loadedTools {
		if capID, ok := a.ToolServerMap[t]; ok && capID != "" {
			set[capID] = true
		}
	}
	out := make([]string, 0, len(set))
	for g := range set {
		out = append(out, g)
	}
	sort.Strings(out)
	return out
}

// shouldForceGroupLoad reports whether the agent should inject a corrective
// nudge because the model is about to answer tool-lessly without having
// activated any group while groups are available. Always-on groups count as
// active, so deployments that preload a baseline never trigger this.
func (a *Agent) shouldForceGroupLoad() bool {
	if a.ToolRoutingMode != ToolRoutingInBand || !a.ForceGroupLoad {
		return false
	}
	if len(a.groups) == 0 {
		return false
	}
	// A tool-level load (S8) counts as a selection too, so don't nudge if the
	// model has loaded individual tools even without a whole group.
	return len(a.activeGroups()) == 0 && len(a.activeToolSet()) == 0
}

// LastRoutingStats returns a copy of the telemetry from the most recent Run.
// Meaningful only when in-band routing is enabled.
func (a *Agent) LastRoutingStats() RoutingStats {
	a.routingMu.Lock()
	defer a.routingMu.Unlock()
	s := a.stats
	s.GroupsLoaded = a.effectiveLoadedGroupsLocked()
	tools := make([]string, 0, len(a.loadedTools))
	for t := range a.loadedTools {
		tools = append(tools, t)
	}
	sort.Strings(tools)
	s.ToolsLoaded = tools
	return s
}

// logRoutingStats finalizes and emits the per-run routing telemetry (Layer 5).
func (a *Agent) logRoutingStats() {
	a.routingMu.Lock()
	loaded := a.effectiveLoadedGroupsLocked()
	tools := make([]string, 0, len(a.loadedTools))
	for t := range a.loadedTools {
		tools = append(tools, t)
	}
	sort.Strings(tools)
	a.stats.GroupsLoaded = loaded
	a.stats.ToolsLoaded = tools
	a.stats.Skipped = a.stats.GroupsOffered > 0 && a.stats.LoadCalls == 0 && len(a.AlwaysOnGroups) == 0
	a.stats.Compliant = a.stats.LoadCalls > 0
	stats := a.stats
	a.routingMu.Unlock()

	a.Logger.Info("tool routing summary",
		"mode", stats.Mode,
		"groups_offered", stats.GroupsOffered,
		"groups_loaded", loaded,
		"tools_loaded", tools,
		"load_calls", stats.LoadCalls,
		"reloads", stats.Reloads,
		"skipped", stats.Skipped,
		"compliant", stats.Compliant,
	)
}
