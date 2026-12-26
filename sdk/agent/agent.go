// Package agent provides the agent definition and builder API.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spawn08/chronos/engine/graph"
	"github.com/spawn08/chronos/engine/guardrails"
	"github.com/spawn08/chronos/engine/hooks"
	"github.com/spawn08/chronos/engine/mcp"
	"github.com/spawn08/chronos/engine/model"
	"github.com/spawn08/chronos/engine/stream"
	"github.com/spawn08/chronos/engine/tool"
	chronostrace "github.com/spawn08/chronos/os/trace"
	"github.com/spawn08/chronos/sdk/knowledge"
	"github.com/spawn08/chronos/sdk/memory"
	"github.com/spawn08/chronos/sdk/skill"
	"github.com/spawn08/chronos/storage"
)

// Agent is the top-level agent definition.
type Agent struct {
	ID          string
	Name        string
	Description string
	UserID      string

	// Core components
	Model   model.Provider
	Tools   *tool.Registry
	Skills  *skill.Registry
	Memory  *memory.Store
	Storage storage.Storage
	Graph   *graph.CompiledGraph

	// Enhancements
	Knowledge      knowledge.Knowledge
	MemoryManager  *memory.Manager
	Hooks          hooks.Chain
	Guardrails     *guardrails.Engine
	Broker         *stream.Broker          // SSE broker for real-time event streaming
	Tracer         *chronostrace.Collector // execution tracer for span-based observability
	SessionState   map[string]any          // persistent cross-turn state
	OutputSchema   map[string]any          // JSON Schema for structured output
	NumHistoryRuns int                     // number of past runs to inject into context
	ContextCfg     ContextConfig           // context window management and summarization
	MemoryRecall   RecallConfig            // automatic semantic long-term recall policy

	// ContextPinsFn supplies dynamic pinned context evaluated fresh on every
	// turn. Like ContextConfig.PinnedMessages, its output is injected as system
	// context and is never summarized or evicted by compaction — but because it
	// runs per turn it can reflect live state (e.g. the current task plan). It is
	// the decoupled seam the deep-agent preset (WC-A-005) uses to keep the active
	// plan pinned without the SDK depending on the planning toolkit.
	ContextPinsFn func(ctx context.Context) []model.Message

	// System prompt and instructions
	SystemPrompt   string
	Instructions   []string
	InstructionsFn func(ctx context.Context, state map[string]any) []string
	Examples       []Example

	// Reasoning and iteration control
	Reasoning        ReasoningStrategy
	ReasoningConfig  model.ReasoningConfig // provider-native reasoning/thinking settings
	ReasoningModel   model.Provider        // separate, more capable model for reasoning steps
	Debug            bool                  // when set, logs detailed execution info
	MaxIterations    int                   // max tool-calling loop iterations; 0 = default (90)
	Stream           bool                  // preferred CLI response mode
	StreamConfigured bool                  // distinguishes an explicit YAML value from the default

	// MCP servers
	MCPClients []*mcp.Client

	// Multi-agent
	SubAgents              []*Agent
	MaxConcurrentSubAgents int
	Capabilities           []string // advertised capabilities for the protocol bus

	sessionLocksMu sync.Mutex
	sessionLocks   map[string]*sessionLock
}

// defaultRecallTopK is the number of memories recalled per turn when
// RecallConfig.TopK is unset. It mirrors memory.Manager's own default.
const defaultRecallTopK = 5

// defaultMaxToolIterations bounds the tool-calling loop when MaxIterations is
// unset. Streaming previously defaulted to 25 while blocking chat used 90,
// which made the TUI stop mid-task while non-stream calls kept going.
const defaultMaxToolIterations = 90

func (a *Agent) toolLoopLimit() int {
	if a != nil && a.MaxIterations > 0 {
		return a.MaxIterations
	}
	return defaultMaxToolIterations
}

var modelCallSequence atomic.Uint64

// RecallConfig controls automatic semantic long-term recall. Recall is enabled
// by default (zero value) and fires only when the agent has a MemoryManager with
// an attached vector index (see memory.Manager.WithVectorIndex); otherwise the
// agent falls back to the legacy full-memory dump, so existing agents are
// unaffected.
type RecallConfig struct {
	Disabled       bool    `json:"disabled" yaml:"disabled"`               // opt out of semantic recall
	TopK           int     `json:"top_k" yaml:"top_k"`                     // memories to recall per turn; 0 = default 5
	ScoreThreshold float32 `json:"score_threshold" yaml:"score_threshold"` // drop recalled memories below this score; 0 = keep all
}

// effectiveTopK returns the configured top-k or the default when unset.
func (c RecallConfig) effectiveTopK() int {
	if c.TopK > 0 {
		return c.TopK
	}
	return defaultRecallTopK
}

// ContextConfig controls context window management and automatic summarization.
//
// Automatic compaction (WC-A-004): when a session conversation approaches the
// model's context window, ChatWithSession summarizes older turns into a compact
// running summary and preserves only the most recent turns (see SummarizeThreshold
// and PreserveRecentTurns). PinnedMessages are always retained verbatim and are
// never summarized, so critical context — e.g. an operating contract or the active
// task plan (WC-A-001) — survives every compaction pass.
type ContextConfig struct {
	MaxContextTokens        int     `json:"max_context_tokens" yaml:"max_tokens"`                 // override model default; 0 = use model default
	SummarizeThreshold      float64 `json:"summarize_threshold" yaml:"summarize_threshold"`       // fraction of context window to trigger summarization (default 0.8)
	PreserveRecentTurns     int     `json:"preserve_recent_turns" yaml:"preserve_recent_turns"`   // number of recent user/assistant pairs to keep (default 5)
	MaxToolResultTokens     int     `json:"max_tool_result_tokens" yaml:"max_tool_result_tokens"` // max tokens for tool result before eviction (default 20000)
	MaxToolCallsFromHistory int     `json:"max_tool_calls_from_history" yaml:"max_tool_calls"`    // max tool call pairs to keep in history

	// PersistToolRounds makes session chat append each completed tool round
	// (assistant tool calls plus every result) to the session ledger as it
	// happens, and compact the session inside a long turn when it nears the
	// context window. A turn that errors or pauses mid-loop then leaves its
	// working context in the session for the next turn. Off by default.
	PersistToolRounds bool `json:"persist_tool_rounds" yaml:"persist_tool_rounds"`

	// PinnedMessages are injected as system context on every turn and are never
	// summarized or evicted by compaction. Use them for content that must always
	// be visible to the model (policies, invariants, a fixed brief). Set
	// programmatically via the builder; there is no YAML surface for structured
	// messages, so no yaml tag is advertised.
	PinnedMessages []model.Message `json:"pinned_messages,omitempty"`
}

// Builder provides a fluent API for constructing agents.
type Builder struct {
	agent *Agent
	graph *graph.StateGraph
}

// New creates a new agent builder.
func New(id, name string) *Builder {
	return &Builder{
		agent: &Agent{
			ID:                     id,
			Name:                   name,
			Tools:                  tool.NewRegistry(),
			Skills:                 skill.NewRegistry(),
			Guardrails:             guardrails.NewEngine(),
			SessionState:           make(map[string]any),
			MaxConcurrentSubAgents: 5,
		},
	}
}

func (b *Builder) Description(d string) *Builder                { b.agent.Description = d; return b }
func (b *Builder) WithUserID(id string) *Builder                { b.agent.UserID = id; return b }
func (b *Builder) WithModel(p model.Provider) *Builder          { b.agent.Model = p; return b }
func (b *Builder) WithStorage(s storage.Storage) *Builder       { b.agent.Storage = s; return b }
func (b *Builder) WithMemory(m *memory.Store) *Builder          { b.agent.Memory = m; return b }
func (b *Builder) WithKnowledge(k knowledge.Knowledge) *Builder { b.agent.Knowledge = k; return b }
func (b *Builder) WithMemoryManager(m *memory.Manager) *Builder { b.agent.MemoryManager = m; return b }
func (b *Builder) WithOutputSchema(s map[string]any) *Builder   { b.agent.OutputSchema = s; return b }
func (b *Builder) WithHistoryRuns(n int) *Builder               { b.agent.NumHistoryRuns = n; return b }
func (b *Builder) WithMaxIterations(n int) *Builder             { b.agent.MaxIterations = n; return b }
func (b *Builder) WithReasoningModel(p model.Provider) *Builder { b.agent.ReasoningModel = p; return b }
func (b *Builder) WithReasoningConfig(cfg model.ReasoningConfig) *Builder {
	b.agent.ReasoningConfig = cfg
	return b
}
func (b *Builder) WithStreaming(enabled bool) *Builder {
	b.agent.Stream = enabled
	b.agent.StreamConfigured = true
	return b
}
func (b *Builder) WithContextConfig(cfg ContextConfig) *Builder  { b.agent.ContextCfg = cfg; return b }
func (b *Builder) WithMemoryRecall(cfg RecallConfig) *Builder    { b.agent.MemoryRecall = cfg; return b }
func (b *Builder) WithBroker(br *stream.Broker) *Builder         { b.agent.Broker = br; return b }
func (b *Builder) WithTracer(t *chronostrace.Collector) *Builder { b.agent.Tracer = t; return b }
func (b *Builder) WithSystemPrompt(prompt string) *Builder       { b.agent.SystemPrompt = prompt; return b }
func (b *Builder) WithDebug(debug bool) *Builder                 { b.agent.Debug = debug; return b }

// WithContextPins registers a function that supplies dynamic pinned context,
// evaluated fresh on every turn and always retained through compaction. See
// Agent.ContextPinsFn.
func (b *Builder) WithContextPins(fn func(ctx context.Context) []model.Message) *Builder {
	b.agent.ContextPinsFn = fn
	return b
}

// Example represents a few-shot learning example.
type Example struct {
	Input  string `json:"input"`
	Output string `json:"output"`
}

func (b *Builder) AddInstruction(instruction string) *Builder {
	b.agent.Instructions = append(b.agent.Instructions, instruction)
	return b
}

func (b *Builder) WithInstructionsFn(fn func(ctx context.Context, state map[string]any) []string) *Builder {
	b.agent.InstructionsFn = fn
	return b
}

func (b *Builder) AddExample(input, output string) *Builder {
	b.agent.Examples = append(b.agent.Examples, Example{Input: input, Output: output})
	return b
}

func (b *Builder) AddCapability(capability string) *Builder {
	b.agent.Capabilities = append(b.agent.Capabilities, capability)
	return b
}

func (b *Builder) AddTool(def *tool.Definition) *Builder {
	b.agent.Tools.Register(def)
	return b
}

func (b *Builder) AddToolkit(tk *tool.Toolkit) *Builder {
	tk.Register(b.agent.Tools)
	return b
}

func (b *Builder) AddSkill(s *skill.Skill) *Builder {
	b.agent.Skills.Register(s)
	return b
}

func (b *Builder) AddMCPServer(cfg mcp.ServerConfig) *Builder {
	client, err := mcp.NewClient(cfg)
	if err == nil {
		b.agent.MCPClients = append(b.agent.MCPClients, client)
	}
	return b
}

func (b *Builder) AddSubAgent(sub *Agent) *Builder {
	b.agent.SubAgents = append(b.agent.SubAgents, sub)
	return b
}

func (b *Builder) AddHook(h hooks.Hook) *Builder {
	b.agent.Hooks = append(b.agent.Hooks, h)
	return b
}

func (b *Builder) AddInputGuardrail(name string, g guardrails.Guardrail) *Builder {
	b.agent.Guardrails.AddRule(guardrails.Rule{Name: name, Position: guardrails.Input, Guardrail: g})
	return b
}

func (b *Builder) AddOutputGuardrail(name string, g guardrails.Guardrail) *Builder {
	b.agent.Guardrails.AddRule(guardrails.Rule{Name: name, Position: guardrails.Output, Guardrail: g})
	return b
}

func (b *Builder) WithGraph(g *graph.StateGraph) *Builder {
	b.graph = g
	return b
}

// Build compiles the graph (if set) and returns the agent.
func (b *Builder) Build() (*Agent, error) {
	if b.graph != nil {
		compiled, err := b.graph.Compile()
		if err != nil {
			return nil, fmt.Errorf("agent %q: %w", b.agent.ID, err)
		}
		b.agent.Graph = compiled
	}
	return b.agent, nil
}

// ConnectMCP connects all configured MCP servers and registers their tools
// in the agent's tool registry. Call after Build.
func (a *Agent) ConnectMCP(ctx context.Context) error {
	for _, client := range a.MCPClients {
		if err := client.Connect(ctx); err != nil {
			return fmt.Errorf("mcp connect %q: %w", client.Info().Name, err)
		}
		if _, err := mcp.RegisterTools(ctx, client, a.Tools); err != nil {
			return fmt.Errorf("mcp register tools: %w", err)
		}
	}
	return nil
}

// CloseMCP disconnects all MCP server connections.
func (a *Agent) CloseMCP() {
	for _, client := range a.MCPClients {
		client.Close()
	}
}

func (a *Agent) debugLog(format string, args ...any) {
	if a.Debug {
		log.Printf("[chronos:debug:%s] %s", a.ID, fmt.Sprintf(format, args...))
	}
}

func (a *Agent) modelProvider(ctx context.Context) model.Provider {
	if provider, ok := ModelProviderFromContext(ctx); ok {
		return provider
	}
	return a.Model
}

// publish emits an execution event on the broker, routed to the session's topic
// when a session is in context (storage.WithSession) so per-session SSE
// subscribers never receive other sessions' events. With no active session (the
// plain Chat path) it broadcasts, preserving the firehose. It is a no-op when no
// broker is configured, so callers need not nil-check.
func (a *Agent) publish(ctx context.Context, evt stream.Event) {
	if a.Broker == nil {
		return
	}
	if session := storage.SessionFromContext(ctx); session != "" {
		a.Broker.PublishTopic(session, evt)
	} else {
		a.Broker.Publish(evt)
	}
}

// memoryManager returns the agent's memory manager scoped to the agent's
// UserID so long-term memory reads and writes are isolated per tenant. When
// the agent has no UserID, the manager's own tenant scope (which may be the
// global/tenantless bucket) is used unchanged.
func (a *Agent) memoryManager() *memory.Manager {
	if a.MemoryManager == nil {
		return nil
	}
	if a.UserID != "" {
		return a.MemoryManager.WithUserID(a.UserID)
	}
	return a.MemoryManager
}

// pinnedMessages returns the pinned system context for this turn: the static
// ContextConfig.PinnedMessages first, then any dynamic pins from ContextPinsFn.
// Pinned content is injected on every turn and is never summarized or evicted by
// compaction, so it is always visible to the model. Shared by buildChatRequest
// and buildSystemContext so pins are injected identically across the blocking,
// streaming, and session paths.
func (a *Agent) pinnedMessages(ctx context.Context) []model.Message {
	var pins []model.Message
	if len(a.ContextCfg.PinnedMessages) > 0 {
		pins = append(pins, a.ContextCfg.PinnedMessages...)
	}
	if a.ContextPinsFn != nil {
		pins = append(pins, a.ContextPinsFn(ctx)...)
	}
	return pins
}

// memoryMessages returns the long-term memory context to inject for this turn,
// scoped to the agent's tenant. When recall is enabled and the manager has a
// semantic index, it injects the top-k memories relevant to userMessage;
// otherwise it falls back to the legacy full-memory dump. Errors degrade to no
// memory context (best-effort), preserving prior behavior. Shared by
// buildChatRequest and buildSystemContext so both paths stay identical.
func (a *Agent) memoryMessages(ctx context.Context, userMessage string) []model.Message {
	mgr := a.memoryManager()
	if mgr == nil {
		return nil
	}
	if !a.MemoryRecall.Disabled && mgr.CanRecall() {
		recalled, err := mgr.Recall(ctx, userMessage, a.MemoryRecall.effectiveTopK())
		if err != nil {
			return nil
		}
		return a.injectRecalledMemories(recalled)
	}
	if memCtx, err := mgr.GetUserMemories(ctx); err == nil && memCtx != "" {
		return []model.Message{{Role: model.RoleSystem, Content: memCtx}}
	}
	return nil
}

// injectRecalledMemories formats ranked recall candidates into a single system
// message, dropping any below the configured score threshold. This is the
// WC-A-004 seam: automatic context compaction will apply its token budget here
// to select/trim the ranked candidates before formatting.
func (a *Agent) injectRecalledMemories(recalled []memory.RecalledMemory) []model.Message {
	var b strings.Builder
	b.WriteString("Relevant user memories:\n")
	kept := 0
	for _, r := range recalled {
		if a.MemoryRecall.ScoreThreshold > 0 && r.Score < a.MemoryRecall.ScoreThreshold {
			continue
		}
		b.WriteString("- ")
		b.WriteString(r.Content)
		b.WriteString("\n")
		kept++
	}
	if kept == 0 {
		return nil
	}
	return []model.Message{{Role: model.RoleSystem, Content: strings.TrimRight(b.String(), "\n")}}
}

// buildChatRequest assembles the full message list (system prompt, instructions,
// few-shot examples, long-term memory, RAG knowledge, run history and reasoning
// scaffolding) plus the user message, applies input guardrails and the output
// schema, and attaches registered tool definitions. It is shared by the blocking
// Chat and streaming ChatStream paths so both send identical context to the model.
func (a *Agent) buildChatRequest(ctx context.Context, userMessage string) (*model.ChatRequest, []model.Message, error) {
	messages := make([]model.Message, 0, 8)
	if a.SystemPrompt != "" {
		messages = append(messages, model.Message{Role: model.RoleSystem, Content: a.SystemPrompt})
	}

	instructions := a.Instructions
	if a.InstructionsFn != nil {
		instructions = a.InstructionsFn(ctx, a.SessionState)
	}
	for _, inst := range instructions {
		messages = append(messages, model.Message{Role: model.RoleSystem, Content: inst})
	}

	// Pinned context is always retained (never summarized) — see pinnedMessages.
	messages = append(messages, a.pinnedMessages(ctx)...)

	for _, ex := range a.Examples {
		messages = append(messages,
			model.Message{Role: model.RoleUser, Content: ex.Input},
			model.Message{Role: model.RoleAssistant, Content: ex.Output},
		)
	}

	// Inject long-term user memories into context (semantic recall when enabled,
	// else the full dump — scoped to the agent's tenant).
	messages = append(messages, a.memoryMessages(ctx, userMessage)...)

	// Inject relevant knowledge via RAG
	if a.Knowledge != nil {
		if docs, err := a.Knowledge.Search(ctx, userMessage, 5); err == nil && len(docs) > 0 {
			var kb strings.Builder
			kb.WriteString("Relevant knowledge:\n")
			for _, d := range docs {
				kb.WriteString("- ")
				kb.WriteString(d.Content)
				kb.WriteString("\n")
			}
			messages = append(messages, model.Message{Role: model.RoleSystem, Content: kb.String()})
		}
	}

	// Inject past run history from storage
	if a.NumHistoryRuns > 0 && a.Storage != nil {
		historyMsgs := a.loadHistoryRuns(ctx)
		if len(historyMsgs) > 0 {
			messages = append(messages, model.Message{
				Role:    model.RoleSystem,
				Content: "Previous conversation history:\n" + formatHistoryMessages(historyMsgs),
			})
		}
	}

	messages = applyReasoning(a.Reasoning, messages)

	messages = append(messages, model.Message{Role: model.RoleUser, Content: userMessage})

	// Check input guardrails
	if result := a.Guardrails.CheckInput(ctx, userMessage); result != nil {
		return nil, nil, fmt.Errorf("input guardrail failed: %s", result.Reason)
	}

	req := &model.ChatRequest{
		Messages: messages,
		CacheKey: a.promptCacheKey(ctx),
	}
	// Effort applies even without native thinking (see ReasoningConfig).
	if a.ReasoningConfig.Enabled || a.ReasoningConfig.Effort != "" {
		reasoning := a.ReasoningConfig
		req.Reasoning = &reasoning
	}

	// Apply output schema — pass the full JSON Schema, not just json_object mode
	applyOutputSchema(req, a.OutputSchema)

	// Add tool definitions if any are registered
	tools := a.Tools.List()
	if len(tools) > 0 {
		for _, t := range tools {
			req.Tools = append(req.Tools, model.ToolDefinition{
				Type: "function",
				Function: model.FunctionDef{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  t.Parameters,
				},
			})
		}
	}

	return req, messages, nil
}

// Chat sends a single user message to the agent's model and returns the response.
// This is a convenience method for agents that have a model but no graph.
func (a *Agent) Chat(ctx context.Context, userMessage string) (*model.ChatResponse, error) {
	ctx = context.WithValue(ctx, toolRoundInputKey{}, userMessage)
	provider := a.modelProvider(ctx)
	if provider == nil {
		return nil, fmt.Errorf("agent %q has no model", a.ID)
	}
	ctx = WithModelProvider(ctx, provider)
	a.debugLog("Chat called with message length=%d", len(userMessage))

	req, _, buildErr := a.buildChatRequest(ctx, userMessage)
	if buildErr != nil {
		return nil, buildErr
	}
	if journal := agentReplyJournalFromContext(ctx); journal != nil {
		prior, err := journal.ResumeAgentReply(ctx, a.ID, userMessage, provider.Model())
		if err != nil {
			return nil, fmt.Errorf("resume agent reply: %w", err)
		}
		if prior != nil {
			if prior.Content != "" {
				if result := a.Guardrails.CheckOutput(ctx, prior.Content); result != nil {
					return nil, fmt.Errorf("output guardrail failed: %s", result.Reason)
				}
			}
			if a.OutputSchema != nil && prior.Content != "" {
				if err := validateAgainstSchema(prior.Content, a.OutputSchema); err != nil {
					return nil, fmt.Errorf("output schema validation failed: %w", err)
				}
			}
			return prior, nil
		}
	}
	if journal := toolRoundJournalFromContext(ctx); journal != nil {
		prior, err := journal.ResumeToolRound(ctx, a.ID, userMessage, provider.Model())
		if err != nil {
			return nil, fmt.Errorf("resume tool round: %w", err)
		}
		if len(prior) > 0 {
			req.Messages = prior
		}
	}

	a.debugLog("sending %d messages to model %q (tools=%d)", len(req.Messages), provider.Name(), len(req.Tools))
	resp, err := a.modelCall(ctx, provider, req, false, func() (*model.ChatResponse, error) {
		return provider.Chat(ctx, req)
	}, nil)
	if err != nil {
		a.publish(ctx, stream.Event{Type: stream.EventError, Data: map[string]any{
			"agent": a.ID, "error": err.Error(),
		}})
		return nil, fmt.Errorf("agent %q chat: %w", a.ID, err)
	}

	a.publish(ctx, stream.Event{Type: stream.EventModelResponse, Data: map[string]any{
		"agent": a.ID, "stop_reason": string(resp.StopReason), "content": resp.Content,
	}})

	// Handle tool calls under the fixed iteration cap or a ToolLoopController.
	loop := a.newToolLoop(ctx, nil)
	messages := req.Messages
	totalUsage := resp.Usage
	var paused *ToolLoopAction
	for resp.StopReason == model.StopReasonToolCall && len(resp.ToolCalls) > 0 {
		if roundErr := loop.beforeRound(); roundErr != nil {
			return nil, roundErr
		}
		resp, messages, paused, err = a.handleToolCalls(ctx, loop, messages, resp, req)
		if err != nil {
			return nil, err
		}
		if paused != nil {
			break
		}
		accumulateUsage(&totalUsage, resp.Usage)
	}
	if paused != nil {
		result := pausedResponse(paused)
		result.Usage = totalUsage
		result.Usage.ContextTokens = resp.Usage.WindowTokens()
		return result, nil
	}
	lastWindow := resp.Usage.WindowTokens()
	resp.Usage = totalUsage
	resp.Usage.ContextTokens = lastWindow

	// Check output guardrails
	if resp.Content != "" {
		if result := a.Guardrails.CheckOutput(ctx, resp.Content); result != nil {
			return nil, fmt.Errorf("output guardrail failed: %s", result.Reason)
		}
	}

	// Validate response against output schema
	if a.OutputSchema != nil && resp.Content != "" {
		if valErr := validateAgainstSchema(resp.Content, a.OutputSchema); valErr != nil {
			return nil, fmt.Errorf("output schema validation failed: %w", valErr)
		}
	}

	// Extract memories from conversation (scoped to the agent's tenant)
	if mgr := a.memoryManager(); mgr != nil {
		_ = mgr.ExtractMemories(ctx, messages)
	}
	if resp.StopReason == model.StopReasonEnd {
		if journal := agentReplyJournalFromContext(ctx); journal != nil {
			if err := journal.CheckpointAgentReply(ctx, a.ID, userMessage, provider.Model(), resp); err != nil {
				return nil, fmt.Errorf("checkpoint agent reply: %w", err)
			}
		}
	}

	return resp, nil
}

// modelCall is the shared lifecycle boundary for every model round.
func (a *Agent) modelCall(ctx context.Context, provider model.Provider, req *model.ChatRequest, streaming bool, call func() (*model.ChatResponse, error), canRetry func() bool) (*model.ChatResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	req.Model = provider.Model()
	modelEvt := &hooks.Event{
		Type:  hooks.EventModelCallBefore,
		Name:  provider.Name(),
		Input: req,
		Metadata: map[string]any{
			"provider":       provider,
			"request":        req,
			"stream":         streaming,
			"correlation_id": fmt.Sprintf("%s:%d", a.ID, modelCallSequence.Add(1)),
		},
	}
	if err := a.Hooks.Before(ctx, modelEvt); err != nil {
		return nil, fmt.Errorf("hook before model call: %w", err)
	}

	a.publish(ctx, stream.Event{Type: stream.EventModelCall, Data: map[string]any{
		"agent": a.ID, "model": provider.Name(), "messages": len(req.Messages), "stream": streaming,
	}})

	var modelSpan *storage.Trace
	if a.Tracer != nil {
		sessionID := storage.SessionFromContext(ctx)
		if sessionID == "" {
			sessionID = a.ID
		}
		modelSpan, _ = a.Tracer.StartSpan(ctx, sessionID, "model:"+provider.Name(), "model_call")
	}

	// An explicit blocking RetryHook owns its retry policy; do not multiply it
	// by SDK retries. Its Chat fallback is unsuitable for streams, which use the
	// bounded streaming closure instead. Other hooks still unwind once per round.
	afterHooks := make(hooks.Chain, 0, len(a.Hooks))
	legacyRetry := false
	for _, h := range a.Hooks {
		if _, ok := h.(*hooks.RetryHook); ok {
			if streaming || ctx.Value(modelRetriesDisabledKey{}) == true {
				continue
			}
			legacyRetry = true
		}
		afterHooks = append(afterHooks, h)
	}
	var resp *model.ChatResponse
	var err error
	providerAttempts := 0
	trackedCall := func() (*model.ChatResponse, error) {
		providerAttempts++
		return call()
	}
	if legacyRetry || ctx.Value(modelRetriesDisabledKey{}) == true {
		if err = ctx.Err(); err == nil {
			resp, err = trackedCall()
		}
	} else {
		resp, err = retryModelRequest(ctx, trackedCall, canRetry)
	}
	if providerAttempts > 1 {
		modelEvt.Metadata["retry_count"] = providerAttempts - 1
	}
	modelEvt.Metadata["provider_attempts"] = providerAttempts
	modelEvt.Type = hooks.EventModelCallAfter
	modelEvt.Output = resp
	modelEvt.Error = err
	afterErr := afterHooks.After(ctx, modelEvt)
	if err != nil && (canRetry == nil || canRetry()) {
		if modelEvt.Error == nil {
			resp, _ = modelEvt.Output.(*model.ChatResponse)
		}
		err = modelEvt.Error
	}
	if afterErr != nil {
		err = errors.Join(err, fmt.Errorf("hook after model call: %w", afterErr))
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	// A retry hook can replace the provider result. Validate the final response
	// before tracing or returning it to callers that expect a successful round.
	if err == nil && resp == nil {
		err = fmt.Errorf("model provider %q returned a nil response", provider.Name())
	}
	if resp != nil {
		if resp.Provider == "" {
			resp.Provider = provider.Name()
		}
		if resp.Model == "" {
			resp.Model = provider.Model()
		}
	}

	if modelSpan != nil {
		if err != nil {
			_ = a.Tracer.EndSpan(ctx, modelSpan, nil, err.Error())
		} else {
			// Per-call usage, including prompt-cache reads and writes, so a
			// session's cache effectiveness can be audited after the fact.
			_ = a.Tracer.EndSpan(ctx, modelSpan, map[string]any{"stop_reason": string(resp.StopReason), "stream": streaming, "model": resp.Model, "usage": map[string]int{
				"input_tokens":             resp.Usage.UncachedPromptTokens(),
				"cache_read_tokens":        resp.Usage.CacheReadTokens,
				"cache_creation_tokens":    resp.Usage.CacheCreationTokens,
				"cache_creation_1h_tokens": resp.Usage.CacheCreation1hTokens,
				"output_tokens":            resp.Usage.CompletionTokens,
			}}, "")
		}
	}
	return resp, err
}

// retryModelRequest retries only the already-built provider request, at most
// once. Provider-internal retries remain bounded by their own configuration:
// this adds at most a factor of two, never a new agent/tool execution.
func retryModelRequest(ctx context.Context, call func() (*model.ChatResponse, error), canRetry func() bool) (*model.ChatResponse, error) {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resp, err := call()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil || attempt == 1 || (canRetry != nil && !canRetry()) || !transientModelError(err) {
			return resp, err
		}
		delay := 100 * time.Millisecond
		var apiErr *model.APIError
		if errors.As(err, &apiErr) && apiErr.RetryAfter > delay {
			delay = apiErr.RetryAfter
		}
		// Surface long server delays instead of retrying before Retry-After or
		// holding an agent turn indefinitely. The caller can schedule recovery.
		if delay > 2*time.Second {
			return resp, err
		}
		info := model.RetryInfo{Attempt: attempt + 1, Delay: delay, Err: err}
		if apiErr != nil {
			info.StatusCode = apiErr.StatusCode
		}
		model.NotifyRetry(ctx, info)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func transientModelError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, model.ErrCircuitOpen) {
		return false
	}
	var apiErr *model.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == 408 || apiErr.StatusCode == 429 || (apiErr.StatusCode >= 500 && apiErr.StatusCode < 600)
	}
	// Preserve the legacy network error contract: some providers report
	// temporary failures that are not timeouts.
	var networkErr interface {
		error
		Timeout() bool
		Temporary() bool
	}
	return (errors.As(err, &networkErr) && (networkErr.Timeout() || networkErr.Temporary())) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

// ChatStream sends a single user message and streams the model's response token
// by token. It returns a channel of *model.ChatResponse that the caller must
// drain to completion; the channel is closed when the turn finishes.
//
// Channel protocol:
//   - Delta chunks have Delta == true and carry a Content fragment to print.
//   - Exactly one final chunk has Delta == false with the aggregated Usage and
//     StopReason (and empty Content, since the text was already streamed).
//   - A chunk with Err != nil signals a fatal error; it is the last chunk.
//
// Tool calls are handled transparently: when the model requests tools, the
// fragments are aggregated, the tools are executed, and the follow-up turn is
// streamed — so callers see live text across every round.
//
// Note on guardrails/schema: because tokens are emitted as they arrive, output
// guardrails and OutputSchema are validated only AFTER the full response has been
// streamed. A validation failure surfaces as a trailing Err chunk, by which point
// the (rejected) text has already been shown. Use the blocking Chat when you need
// pre-emission validation.
func (a *Agent) ChatStream(ctx context.Context, userMessage string) (<-chan *model.ChatResponse, error) {
	provider := a.modelProvider(ctx)
	if provider == nil {
		return nil, fmt.Errorf("agent %q has no model", a.ID)
	}
	ctx = WithModelProvider(ctx, provider)
	a.debugLog("ChatStream called with message length=%d", len(userMessage))

	// Build the request synchronously so input-guardrail rejections are returned
	// to the caller directly rather than buried in the stream.
	req, _, err := a.buildChatRequest(ctx, userMessage)
	if err != nil {
		return nil, err
	}

	out := make(chan *model.ChatResponse, 64)
	go func() {
		defer close(out)
		_, _ = a.streamLoop(ctx, provider, req, out, nil)
	}()
	return out, nil
}

// streamLoop drives the streaming model call and the tool-calling rounds,
// forwarding text deltas to out and reassembling each round's full response so it
// can decide whether more tool calls are pending.
func (a *Agent) streamLoop(ctx context.Context, provider model.Provider, req *model.ChatRequest, out chan<- *model.ChatResponse, session *sessionRecorder) (*model.ChatResponse, error) {
	resp, err := a.streamOnce(ctx, provider, req, out)
	messages := req.Messages
	if err != nil {
		err = fmt.Errorf("agent %q stream: %w", a.ID, err)
		a.emitError(ctx, out, err)
		return nil, err
	}

	var totalUsage model.Usage
	accumulateUsage(&totalUsage, resp.Usage)

	loop := a.newToolLoop(ctx, session)
	for resp.StopReason == model.StopReasonToolCall && len(resp.ToolCalls) > 0 {
		if err = loop.beforeRound(); err != nil {
			a.emitError(ctx, out, err)
			return nil, err
		}
		// Tool calls are reassembled internally from provider fragments. Surface
		// the completed calls before execution so interactive clients can show
		// delegation and tool activity while the stream is still running.
		sendStream(ctx, out, &model.ChatResponse{
			Role:      model.RoleAssistant,
			Delta:     true,
			ToolCalls: append([]model.ToolCall(nil), resp.ToolCalls...),
		})
		before := len(messages)
		messages, err = a.executeToolCalls(ctx, messages, resp)
		if err != nil {
			a.emitError(ctx, out, err)
			return nil, err
		}
		var paused *ToolLoopAction
		messages, paused, err = loop.afterRound(ctx, messages, before, resp)
		if err != nil {
			a.emitError(ctx, out, err)
			return nil, err
		}
		if paused != nil {
			return a.finishPausedStream(ctx, out, paused, totalUsage, resp.Usage.WindowTokens()), nil
		}
		followReq := &model.ChatRequest{Messages: messages, Tools: req.Tools, Reasoning: req.Reasoning, CacheKey: req.CacheKey}
		resp, err = a.streamOnce(ctx, provider, followReq, out)
		messages = followReq.Messages
		if err != nil {
			err = fmt.Errorf("agent %q stream: %w", a.ID, err)
			a.emitError(ctx, out, err)
			return nil, err
		}
		accumulateUsage(&totalUsage, resp.Usage)
	}

	// No "content" here: the streaming deltas already carried the text; this
	// event closes the assistant message for stream consumers (e.g. AG-UI).
	a.publish(ctx, stream.Event{Type: stream.EventModelResponse, Data: map[string]any{
		"agent": a.ID, "stop_reason": string(resp.StopReason),
	}})

	// Post-emission validation: guardrails and schema run on the fully streamed text.
	if resp.Content != "" {
		if result := a.Guardrails.CheckOutput(ctx, resp.Content); result != nil {
			err = fmt.Errorf("output guardrail failed: %s", result.Reason)
			a.emitError(ctx, out, err)
			return nil, err
		}
	}
	if a.OutputSchema != nil && resp.Content != "" {
		if valErr := validateAgainstSchema(resp.Content, a.OutputSchema); valErr != nil {
			err = fmt.Errorf("output schema validation failed: %w", valErr)
			a.emitError(ctx, out, err)
			return nil, err
		}
	}

	// Extract memories from the conversation (scoped to the agent's tenant).
	if mgr := a.memoryManager(); mgr != nil {
		_ = mgr.ExtractMemories(ctx, messages)
	}

	// Emit the final summary chunk carrying usage and stop reason.
	totalUsage.ContextTokens = resp.Usage.WindowTokens()
	sendStream(ctx, out, &model.ChatResponse{
		Role:       model.RoleAssistant,
		Usage:      totalUsage,
		StopReason: resp.StopReason,
	})
	return resp, nil
}

// finishPausedStream follows the normal stream protocol for a controller
// stop: the harness message as a delta, then one final chunk carrying the
// aggregated usage and StopReasonPaused.
func (a *Agent) finishPausedStream(ctx context.Context, out chan<- *model.ChatResponse, action *ToolLoopAction, totalUsage model.Usage, contextTokens int) *model.ChatResponse {
	resp := pausedResponse(action)
	if resp.Content != "" {
		sendStream(ctx, out, &model.ChatResponse{Role: model.RoleAssistant, Content: resp.Content, Delta: true})
	}
	a.publish(ctx, stream.Event{Type: stream.EventModelResponse, Data: map[string]any{
		"agent": a.ID, "stop_reason": string(resp.StopReason),
	}})
	totalUsage.ContextTokens = contextTokens
	resp.Usage = totalUsage
	sendStream(ctx, out, &model.ChatResponse{
		Role:       model.RoleAssistant,
		Usage:      totalUsage,
		StopReason: resp.StopReason,
	})
	return resp
}

// streamOnce issues a single streaming model call. It forwards each text delta to
// out as it arrives while teeing the raw chunks into AggregateStream, which
// returns the reassembled full response (content, tool calls, usage, stop reason)
// for the caller's tool-loop decision.
func (a *Agent) streamOnce(ctx context.Context, provider model.Provider, req *model.ChatRequest, out chan<- *model.ChatResponse) (*model.ChatResponse, error) {
	a.debugLog("streaming %d messages to model %q (tools=%d)", len(req.Messages), provider.Name(), len(req.Tools))
	var streamedContent atomic.Bool
	resp, err := a.modelCall(ctx, provider, req, true, func() (*model.ChatResponse, error) {
		ch, err := provider.StreamChat(ctx, req)
		if err != nil {
			return nil, err
		}

		agg := make(chan *model.ChatResponse, 64)
		progress := &toolInputProgress{agent: a, now: time.Now}
		go func() {
			defer close(agg)
			for cr := range ch {
				if cr == nil {
					continue
				}
				if cr.Err == nil && len(cr.ToolCalls) > 0 {
					progress.observe(ctx, cr.ToolCalls)
				}
				// Forward provider-approved reasoning separately when explicitly
				// requested. It is never mixed into final answer content.
				if cr.Reasoning != "" && cr.Err == nil && a.ReasoningConfig.Summary {
					streamedContent.Store(true)
					sendStream(ctx, out, &model.ChatResponse{
						Role:      model.RoleAssistant,
						Reasoning: cr.Reasoning,
						Delta:     true,
					})
				}
				// Forward live text to the consumer; tool-call fragments and usage
				// are carried through to the aggregator only.
				if cr.Content != "" && cr.Err == nil {
					streamedContent.Store(true)
					sendStream(ctx, out, &model.ChatResponse{
						Role:    model.RoleAssistant,
						Content: cr.Content,
						Delta:   true,
					})
					// Mirror the token delta onto the broker so SSE consumers (e.g.
					// the AG-UI stream) render text as it streams.
					a.publish(ctx, stream.Event{Type: stream.EventModelDelta, Data: map[string]any{
						"agent": a.ID, "content": cr.Content,
					}})
				}
				select {
				case agg <- cr:
				case <-ctx.Done():
					return
				}
			}
		}()

		return model.AggregateStream(ctx, agg)
	}, func() bool { return !streamedContent.Load() })
	if err == nil && !streamedContent.Load() && resp.Content != "" {
		sendStream(ctx, out, &model.ChatResponse{Role: model.RoleAssistant, Content: resp.Content, Delta: true})
	}
	return resp, err
}

// emitError sends err as a terminal chunk on the stream.
func (a *Agent) emitError(ctx context.Context, out chan<- *model.ChatResponse, err error) {
	a.publish(ctx, stream.Event{Type: stream.EventError, Data: map[string]any{
		"agent": a.ID, "error": err.Error(),
	}})
	sendStream(ctx, out, &model.ChatResponse{Role: model.RoleAssistant, Err: err})
}

// sendStream delivers cr on out unless ctx is done, so a canceled/abandoned stream
// never blocks the producing goroutine.
func sendStream(ctx context.Context, out chan<- *model.ChatResponse, cr *model.ChatResponse) {
	select {
	case out <- cr:
	case <-ctx.Done():
	}
}

// accumulateUsage adds a round's token counts into the running total.
func accumulateUsage(total *model.Usage, u model.Usage) {
	total.Add(u)
}

// handleToolCalls executes the tool calls in resp, appends the assistant
// message and each tool result to messages, and issues the follow-up model
// call. It returns the follow-up response together with the accumulated
// message history so the caller can thread it into the next iteration — this
// is what preserves context across multiple tool-calling rounds.
//
// The original request's tools and native-reasoning settings are passed through
// to every follow-up so multi-round tool use keeps the same provider mode.
//
// loop records the round and may stop it before the follow-up call; the
// returned action is then non-nil and resp is the round's own response.
func (a *Agent) handleToolCalls(ctx context.Context, loop *toolLoop, messages []model.Message, resp *model.ChatResponse, req *model.ChatRequest) (*model.ChatResponse, []model.Message, *ToolLoopAction, error) {
	before := len(messages)
	messages, err := a.executeToolCalls(ctx, messages, resp)
	if err != nil {
		return nil, messages, nil, err
	}
	messages, paused, err := loop.afterRound(ctx, messages, before, resp)
	if err != nil || paused != nil {
		return resp, messages, paused, err
	}

	// Pass the tool definitions on the follow-up call so the model can request
	// more tools on the next round.
	followReq := &model.ChatRequest{Messages: messages, Tools: req.Tools, Reasoning: req.Reasoning, CacheKey: req.CacheKey}
	provider := a.modelProvider(ctx)
	followUp, err := a.modelCall(ctx, provider, followReq, false, func() (*model.ChatResponse, error) {
		return provider.Chat(ctx, followReq)
	}, nil)
	messages = followReq.Messages
	if err != nil {
		return nil, messages, nil, err
	}
	// Publish the follow-up response so a stream consumer (e.g. AG-UI) receives
	// the post-tool text — including the final answer of a tool-using turn, which
	// the caller's pre-loop model_response event never covers.
	a.publish(ctx, stream.Event{Type: stream.EventModelResponse, Data: map[string]any{
		"agent": a.ID, "stop_reason": string(followUp.StopReason), "content": followUp.Content,
	}})
	return followUp, messages, nil, nil
}

// executeToolCalls appends the assistant message and runs each requested tool,
// appending its result to the message history. It fires tool hooks and publishes
// broker events, but does NOT issue the follow-up model call — callers thread the
// returned messages into the next (blocking or streaming) round themselves.
func (a *Agent) executeToolCalls(ctx context.Context, messages []model.Message, resp *model.ChatResponse) ([]model.Message, error) {
	messages = append(messages, model.Message{
		Role:          model.RoleAssistant,
		Content:       resp.Content,
		ToolCalls:     resp.ToolCalls,
		ProviderState: resp.ProviderState,
	})

	a.debugLog("handling %d tool calls", len(resp.ToolCalls))
	results := make([]toolExecution, len(resp.ToolCalls))
	// Consecutive parallel-safe calls run concurrently; any other call is a
	// barrier that runs alone, in order, after everything before it. One
	// shell or write call in a batch no longer serializes the reads around it,
	// and an edit followed by a read of the same file still sees the edit.
	for start := 0; start < len(resp.ToolCalls); {
		end := start + 1
		for end < len(resp.ToolCalls) && a.toolCallParallelSafe(resp.ToolCalls[start]) && a.toolCallParallelSafe(resp.ToolCalls[end]) {
			end++
		}
		a.runToolCallGroup(ctx, resp.ToolCalls[start:end], results[start:end])
		if err := firstToolError(results[start:end]); err != nil {
			break
		}
		start = end
	}
	for i := range results {
		if results[i].err != nil {
			return messages, results[i].err
		}
		messages = append(messages, results[i].message)
	}
	return messages, nil
}

type toolExecution struct {
	message model.Message
	err     error
}

func (a *Agent) toolCallParallelSafe(call model.ToolCall) bool {
	definition, ok := a.Tools.Get(call.Name)
	return ok && definition.ParallelSafe
}

// runToolCallGroup runs calls (one barrier call, or a run of parallel-safe
// calls) and stores each result at its own index.
func (a *Agent) runToolCallGroup(ctx context.Context, calls []model.ToolCall, results []toolExecution) {
	if len(calls) == 1 {
		results[0] = a.executeToolCall(ctx, calls[0])
		return
	}
	limit := a.MaxConcurrentSubAgents
	if limit <= 0 {
		limit = 5
	}
	semaphore := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i, tc := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-ctx.Done():
				results[i].err = ctx.Err()
				return
			}
			results[i] = a.executeToolCall(ctx, tc)
		}()
	}
	wg.Wait()
}

func firstToolError(results []toolExecution) error {
	for i := range results {
		if results[i].err != nil {
			return results[i].err
		}
	}
	return nil
}

func (a *Agent) executeToolCall(ctx context.Context, tc model.ToolCall) toolExecution {
	ctx = withToolCallID(ctx, tc.ID)
	var args map[string]any
	_ = json.Unmarshal([]byte(tc.Arguments), &args)
	a.debugLog("calling tool %q", tc.Name)
	a.publish(ctx, stream.Event{Type: stream.EventToolCall, Data: map[string]any{
		"agent": a.ID, "id": tc.ID, "tool": tc.Name, "args": args,
	}})

	toolEvt := &hooks.Event{Type: hooks.EventToolCallBefore, Name: tc.Name, Input: args}
	if err := a.Hooks.Before(ctx, toolEvt); err != nil {
		wrapped := fmt.Errorf("hook before tool %q: %w", tc.Name, err)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return toolExecution{err: wrapped}
		}
		a.publish(ctx, stream.Event{Type: stream.EventToolResult, Data: map[string]any{
			"agent": a.ID, "id": tc.ID, "tool": tc.Name, "error": wrapped.Error(),
		}})
		return toolExecution{message: model.Message{
			Role:       model.RoleTool,
			Content:    "Error: " + wrapped.Error(),
			ToolCallID: tc.ID,
			Name:       tc.Name,
		}}
	}

	var toolSpan *storage.Trace
	if a.Tracer != nil {
		sessionID := storage.SessionFromContext(ctx)
		if sessionID == "" {
			sessionID = a.ID
		}
		span, spanErr := a.Tracer.StartSpan(ctx, sessionID, "tool:"+tc.Name, "tool_call")
		if spanErr == nil {
			toolSpan = span
		}
	}

	result, err := a.Tools.Execute(ctx, tc.Name, args)
	if toolSpan != nil {
		if err != nil {
			_ = a.Tracer.EndSpan(ctx, toolSpan, nil, err.Error())
		} else {
			_ = a.Tracer.EndSpan(ctx, toolSpan, result, "")
		}
	}

	toolEvt.Type = hooks.EventToolCallAfter
	toolEvt.Output = result
	toolEvt.Error = err
	if hookErr := a.Hooks.After(ctx, toolEvt); hookErr != nil {
		// The effect may have occurred but its durable observation did not.
		// Stop this turn; a model-visible tool error could cause a duplicate.
		return toolExecution{err: fmt.Errorf("hook after tool %q: %w", tc.Name, hookErr)}
	}
	var fatalEffect interface{ FatalEffect() }
	if errors.As(err, &fatalEffect) {
		return toolExecution{err: fmt.Errorf("tool %q requires effect reconciliation: %w", tc.Name, err)}
	}
	toolResultData := map[string]any{"agent": a.ID, "id": tc.ID, "tool": tc.Name}
	if err != nil {
		toolResultData["error"] = err.Error()
	} else {
		toolResultData["result"] = result
	}
	a.publish(ctx, stream.Event{Type: stream.EventToolResult, Data: toolResultData})

	content := ""
	if err != nil {
		content = fmt.Sprintf("Error: %s", err.Error())
	} else {
		resultJSON, _ := json.Marshal(result)
		content = string(resultJSON)
	}
	return toolExecution{message: model.Message{
		Role:       model.RoleTool,
		Content:    content,
		ToolCallID: tc.ID,
		Name:       tc.Name,
	}}
}

// Execute runs the agent on a text task and returns the text response.
// Unlike Run, Execute works with just a model — no graph or storage needed.
// This is the primary entry point for team-based orchestration where agents
// are lightweight task executors.
func (a *Agent) Execute(ctx context.Context, task string) (string, error) {
	if a.modelProvider(ctx) == nil {
		return "", fmt.Errorf("agent %q: no model configured", a.ID)
	}

	resp, err := a.Chat(ctx, task)
	if err != nil {
		return "", err
	}
	return resp.Content, nil
}

// Run starts a new execution session for this agent.
func (a *Agent) Run(ctx context.Context, input map[string]any) (*graph.RunState, error) {
	// If no graph, use model-only execution via Execute
	if a.Graph == nil && a.modelProvider(ctx) != nil {
		msg, _ := input["message"].(string)
		if msg == "" {
			msg = stateToPrompt(input)
		}
		content, err := a.Execute(ctx, msg)
		if err != nil {
			return nil, err
		}
		out := make(map[string]any, len(input)+1)
		for k, v := range input {
			out[k] = v
		}
		out["response"] = content
		return &graph.RunState{
			Status: graph.RunStatusCompleted,
			State:  graph.State(out),
		}, nil
	}

	if a.Graph == nil {
		return nil, fmt.Errorf("agent %q has no graph or model", a.ID)
	}
	if a.Storage == nil {
		return nil, fmt.Errorf("agent %q has no storage", a.ID)
	}

	if inputMsg, ok := input["message"].(string); ok {
		if result := a.Guardrails.CheckInput(ctx, inputMsg); result != nil {
			return nil, fmt.Errorf("input guardrail failed: %s", result.Reason)
		}
	}

	sess := &storage.Session{
		ID:        fmt.Sprintf("sess_%d", time.Now().UnixNano()),
		AgentID:   a.ID,
		Status:    "running",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	if err := a.Storage.CreateSession(ctx, sess); err != nil {
		return nil, err
	}

	evt := &hooks.Event{Type: hooks.EventNodeBefore, Name: "run_start", Input: input}
	if err := a.Hooks.Before(ctx, evt); err != nil {
		return nil, fmt.Errorf("hook before run: %w", err)
	}

	runner := graph.NewRunner(a.Graph, a.Storage)
	if a.Broker != nil {
		runner.WithBroker(a.Broker)
	}
	if a.Tracer != nil {
		runner.WithTracer(a.Tracer)
	}
	result, err := runner.Run(ctx, sess.ID, graph.State(input))

	evt.Type = hooks.EventNodeAfter
	evt.Output = result
	if hookErr := a.Hooks.After(ctx, evt); hookErr != nil && err == nil {
		err = hookErr
	}

	if mgr := a.memoryManager(); mgr != nil && err == nil {
		if inputMsg, ok := input["message"].(string); ok {
			msgs := []model.Message{{Role: model.RoleUser, Content: inputMsg}}
			if result != nil {
				if resp, ok := result.State["response"].(string); ok {
					msgs = append(msgs, model.Message{Role: model.RoleAssistant, Content: resp})
				}
			}
			_ = mgr.ExtractMemories(ctx, msgs)
		}
	}

	return result, err
}

// stateToPrompt converts a state map into a textual prompt for model-only execution.
func stateToPrompt(state map[string]any) string {
	var b strings.Builder
	for k, v := range state {
		if strings.HasPrefix(k, "_") {
			continue
		}
		fmt.Fprintf(&b, "%s: %v\n", k, v)
	}
	return b.String()
}

// Resume continues a paused session.
func (a *Agent) Resume(ctx context.Context, sessionID string) (*graph.RunState, error) {
	if a.Graph == nil || a.Storage == nil {
		return nil, fmt.Errorf("agent %q: graph or storage not set", a.ID)
	}
	runner := graph.NewRunner(a.Graph, a.Storage)
	if a.Broker != nil {
		runner.WithBroker(a.Broker)
	}
	if a.Tracer != nil {
		runner.WithTracer(a.Tracer)
	}
	return runner.Resume(ctx, sessionID)
}

// loadHistoryRuns retrieves past conversation messages from storage for context injection.
// It loads events from the most recent sessions up to NumHistoryRuns.
func (a *Agent) loadHistoryRuns(ctx context.Context) []model.Message {
	if a.Storage == nil || a.NumHistoryRuns <= 0 {
		return nil
	}

	sessions, err := a.Storage.ListSessions(ctx, a.ID, a.NumHistoryRuns, 0)
	if err != nil || len(sessions) == 0 {
		return nil
	}

	var history []model.Message
	for _, sess := range sessions {
		events, err := a.Storage.ListEvents(ctx, sess.ID, 0)
		if err != nil {
			continue
		}
		cs := chatSessionFromEvents(events)
		for i := range cs.Messages {
			if cs.Messages[i].Role == model.RoleUser || cs.Messages[i].Role == model.RoleAssistant {
				history = append(history, cs.Messages[i])
			}
		}
	}
	return history
}

// formatHistoryMessages converts a slice of messages into a readable string.
func formatHistoryMessages(msgs []model.Message) string {
	var b strings.Builder
	for i := range msgs {
		switch msgs[i].Role {
		case model.RoleUser:
			b.WriteString("User: ")
		case model.RoleAssistant:
			b.WriteString("Assistant: ")
		default:
			b.WriteString(msgs[i].Role + ": ")
		}
		b.WriteString(msgs[i].Content)
		b.WriteString("\n")
	}
	return b.String()
}

// applyOutputSchema sets the request's response format using the full JSON Schema
// rather than just requesting json_object mode.
func applyOutputSchema(req *model.ChatRequest, schema map[string]any) {
	if schema == nil {
		return
	}
	req.ResponseFormat = "json_schema"
	if req.Metadata == nil {
		req.Metadata = make(map[string]any)
	}
	req.Metadata["json_schema"] = schema
}

// validateAgainstSchema performs basic structural validation of a JSON response
// against the provided JSON Schema. It checks required fields and basic types.
func validateAgainstSchema(content string, schema map[string]any) error {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(content), &parsed); err != nil {
		return fmt.Errorf("response is not valid JSON: %w", err)
	}

	props, _ := schema["properties"].(map[string]any)
	if props == nil {
		return nil
	}

	required, _ := schema["required"].([]any)
	for _, r := range required {
		fieldName, ok := r.(string)
		if !ok {
			continue
		}
		if _, exists := parsed[fieldName]; !exists {
			return fmt.Errorf("required field %q is missing from response", fieldName)
		}
	}

	for fieldName, fieldSpec := range props {
		val, exists := parsed[fieldName]
		if !exists {
			continue
		}
		specMap, ok := fieldSpec.(map[string]any)
		if !ok {
			continue
		}
		expectedType, _ := specMap["type"].(string)
		if expectedType == "" {
			continue
		}
		if typeErr := checkJSONType(fieldName, val, expectedType); typeErr != nil {
			return typeErr
		}
	}

	return nil
}

// checkJSONType validates that a JSON value matches the expected JSON Schema type.
func checkJSONType(field string, val any, expected string) error {
	switch expected {
	case "string":
		if _, ok := val.(string); !ok {
			return fmt.Errorf("field %q: expected string, got %T", field, val)
		}
	case "number", "integer":
		if _, ok := val.(float64); !ok {
			return fmt.Errorf("field %q: expected number, got %T", field, val)
		}
	case "boolean":
		if _, ok := val.(bool); !ok {
			return fmt.Errorf("field %q: expected boolean, got %T", field, val)
		}
	case "array":
		if _, ok := val.([]any); !ok {
			return fmt.Errorf("field %q: expected array, got %T", field, val)
		}
	case "object":
		if _, ok := val.(map[string]any); !ok {
			return fmt.Errorf("field %q: expected object, got %T", field, val)
		}
	}
	return nil
}
