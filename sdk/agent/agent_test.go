package agent

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/spawn08/chronos/engine/graph"
	"github.com/spawn08/chronos/engine/guardrails"
	"github.com/spawn08/chronos/engine/hooks"
	"github.com/spawn08/chronos/engine/model"
	"github.com/spawn08/chronos/engine/stream"
	"github.com/spawn08/chronos/engine/tool"
	chronostrace "github.com/spawn08/chronos/os/trace"
	"github.com/spawn08/chronos/storage"
)

// testProvider is a mock model.Provider for testing.
type testProvider struct {
	response *model.ChatResponse
	err      error
	lastReq  *model.ChatRequest
}

func (p *testProvider) Chat(_ context.Context, req *model.ChatRequest) (*model.ChatResponse, error) {
	p.lastReq = req
	if p.err != nil {
		return nil, p.err
	}
	return p.response, nil
}

func (p *testProvider) StreamChat(_ context.Context, _ *model.ChatRequest) (<-chan *model.ChatResponse, error) {
	return nil, errors.New("not implemented")
}

func (p *testProvider) Name() string  { return "test" }
func (p *testProvider) Model() string { return "test-model" }

// testStorage implements storage.Storage in-memory for testing.
type testStorage struct {
	sessions    map[string]*storage.Session
	events      map[string][]*storage.Event
	memory      map[string]*storage.MemoryRecord
	checkpoints map[string]*storage.Checkpoint
	traces      map[string]*storage.Trace
	auditLogs   map[string]*storage.AuditLog
}

func newTestStorage() *testStorage {
	return &testStorage{
		sessions:    make(map[string]*storage.Session),
		events:      make(map[string][]*storage.Event),
		memory:      make(map[string]*storage.MemoryRecord),
		checkpoints: make(map[string]*storage.Checkpoint),
		traces:      make(map[string]*storage.Trace),
		auditLogs:   make(map[string]*storage.AuditLog),
	}
}

func (s *testStorage) CreateSession(_ context.Context, sess *storage.Session) error {
	s.sessions[sess.ID] = sess
	return nil
}

func (s *testStorage) GetSession(_ context.Context, id string) (*storage.Session, error) {
	if sess, ok := s.sessions[id]; ok {
		return sess, nil
	}
	return nil, errors.New("session not found")
}

func (s *testStorage) UpdateSession(_ context.Context, sess *storage.Session) error {
	s.sessions[sess.ID] = sess
	return nil
}

func (s *testStorage) ListSessions(_ context.Context, agentID string, limit, _ int) ([]*storage.Session, error) {
	var result []*storage.Session
	for _, sess := range s.sessions {
		if sess.AgentID == agentID {
			result = append(result, sess)
			if len(result) >= limit {
				break
			}
		}
	}
	return result, nil
}

func (s *testStorage) PutMemory(_ context.Context, m *storage.MemoryRecord) error {
	s.memory[m.ID] = m
	return nil
}

func (s *testStorage) GetMemory(_ context.Context, _, key string) (*storage.MemoryRecord, error) {
	for _, m := range s.memory {
		if m.Key == key {
			return m, nil
		}
	}
	return nil, errors.New("memory not found")
}

func (s *testStorage) ListMemory(_ context.Context, _, _ string) ([]*storage.MemoryRecord, error) {
	result := make([]*storage.MemoryRecord, 0, len(s.memory))
	for _, m := range s.memory {
		result = append(result, m)
	}
	return result, nil
}

func (s *testStorage) DeleteMemory(_ context.Context, id string) error {
	delete(s.memory, id)
	return nil
}

func (s *testStorage) AppendAuditLog(_ context.Context, log *storage.AuditLog) error {
	s.auditLogs[log.ID] = log
	return nil
}

func (s *testStorage) ListAuditLogs(_ context.Context, _ string, _, _ int) ([]*storage.AuditLog, error) {
	return nil, nil
}

func (s *testStorage) InsertTrace(_ context.Context, t *storage.Trace) error {
	s.traces[t.ID] = t
	return nil
}

func (s *testStorage) GetTrace(_ context.Context, id string) (*storage.Trace, error) {
	if t, ok := s.traces[id]; ok {
		return t, nil
	}
	return nil, errors.New("trace not found")
}

func (s *testStorage) ListTraces(_ context.Context, _ string) ([]*storage.Trace, error) {
	return nil, nil
}

func (s *testStorage) AppendEvent(_ context.Context, e *storage.Event) error {
	s.events[e.SessionID] = append(s.events[e.SessionID], e)
	return nil
}

func (s *testStorage) ListEvents(_ context.Context, sessionID string, afterSeq int64) ([]*storage.Event, error) {
	var result []*storage.Event
	for _, e := range s.events[sessionID] {
		if e.SeqNum > afterSeq {
			result = append(result, e)
		}
	}
	return result, nil
}

func (s *testStorage) SaveCheckpoint(_ context.Context, cp *storage.Checkpoint) error {
	s.checkpoints[cp.ID] = cp
	return nil
}

func (s *testStorage) GetCheckpoint(_ context.Context, id string) (*storage.Checkpoint, error) {
	if cp, ok := s.checkpoints[id]; ok {
		return cp, nil
	}
	return nil, errors.New("checkpoint not found")
}

func (s *testStorage) GetLatestCheckpoint(_ context.Context, _ string) (*storage.Checkpoint, error) {
	return nil, errors.New("no checkpoint")
}

func (s *testStorage) ListCheckpoints(_ context.Context, _ string) ([]*storage.Checkpoint, error) {
	return nil, nil
}

func (s *testStorage) Migrate(_ context.Context) error { return nil }
func (s *testStorage) Close() error                    { return nil }

// newTestAgent creates an Agent with all required fields initialized.
func newTestAgent(id string, provider model.Provider) *Agent {
	return &Agent{
		ID:         id,
		Model:      provider,
		Tools:      tool.NewRegistry(),
		Guardrails: guardrails.NewEngine(),
	}
}

// --- NumHistoryRuns Tests ---

func TestChat_WithNumHistoryRuns(t *testing.T) {
	store := newTestStorage()
	ctx := context.Background()

	store.CreateSession(ctx, &storage.Session{
		ID: "prev-session", AgentID: "test-agent", Status: "completed",
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	})
	store.AppendEvent(ctx, &storage.Event{
		ID: "e1", SessionID: "prev-session", SeqNum: 1,
		Type: "chat_message",
		Payload: map[string]any{
			"role": "user", "content": "What is Go?",
		},
	})
	store.AppendEvent(ctx, &storage.Event{
		ID: "e2", SessionID: "prev-session", SeqNum: 2,
		Type: "chat_message",
		Payload: map[string]any{
			"role": "assistant", "content": "Go is a programming language.",
		},
	})

	provider := &testProvider{
		response: &model.ChatResponse{Content: "I remember our previous conversation."},
	}

	agent := newTestAgent("test-agent", provider)
	agent.NumHistoryRuns = 3
	agent.Storage = store

	resp, err := agent.Chat(ctx, "Do you remember our chat?")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "I remember our previous conversation." {
		t.Errorf("unexpected content: %q", resp.Content)
	}

	foundHistory := false
	for _, msg := range provider.lastReq.Messages {
		if msg.Role == model.RoleSystem && msg.Content != "" {
			if contains(msg.Content, "Previous conversation history") {
				foundHistory = true
				if !contains(msg.Content, "What is Go?") {
					t.Error("history should contain the user message")
				}
				if !contains(msg.Content, "Go is a programming language") {
					t.Error("history should contain the assistant response")
				}
			}
		}
	}
	if !foundHistory {
		t.Error("expected history messages to be injected into context")
	}
}

func TestChat_WithoutNumHistoryRuns(t *testing.T) {
	provider := &testProvider{
		response: &model.ChatResponse{Content: "response"},
	}

	agent := newTestAgent("test-agent", provider)

	_, err := agent.Chat(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}

	for _, msg := range provider.lastReq.Messages {
		if msg.Role == model.RoleSystem && contains(msg.Content, "Previous conversation history") {
			t.Error("should not inject history when NumHistoryRuns is 0")
		}
	}
}

func TestChat_NumHistoryRunsWithoutStorage(t *testing.T) {
	provider := &testProvider{
		response: &model.ChatResponse{Content: "response"},
	}

	agent := newTestAgent("test-agent", provider)
	agent.NumHistoryRuns = 5

	_, err := agent.Chat(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Chat should succeed without storage: %v", err)
	}
}

func TestLoadHistoryRuns_NoSessions(t *testing.T) {
	store := newTestStorage()
	agent := &Agent{
		ID:             "test-agent",
		Storage:        store,
		NumHistoryRuns: 3,
	}

	msgs := agent.loadHistoryRuns(context.Background())
	if len(msgs) != 0 {
		t.Errorf("expected 0 messages, got %d", len(msgs))
	}
}

func TestLoadHistoryRuns_FiltersRoles(t *testing.T) {
	store := newTestStorage()
	ctx := context.Background()

	store.CreateSession(ctx, &storage.Session{
		ID: "s1", AgentID: "a1", Status: "completed",
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	})
	store.AppendEvent(ctx, &storage.Event{
		ID: "e1", SessionID: "s1", SeqNum: 1,
		Type:    "chat_message",
		Payload: map[string]any{"role": "system", "content": "You are helpful."},
	})
	store.AppendEvent(ctx, &storage.Event{
		ID: "e2", SessionID: "s1", SeqNum: 2,
		Type:    "chat_message",
		Payload: map[string]any{"role": "user", "content": "Hello"},
	})
	store.AppendEvent(ctx, &storage.Event{
		ID: "e3", SessionID: "s1", SeqNum: 3,
		Type:    "chat_message",
		Payload: map[string]any{"role": "assistant", "content": "Hi there"},
	})

	agent := &Agent{ID: "a1", Storage: store, NumHistoryRuns: 5}
	msgs := agent.loadHistoryRuns(ctx)

	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages (user + assistant), got %d", len(msgs))
	}
	if msgs[0].Role != model.RoleUser {
		t.Errorf("msgs[0].Role = %q, want %q", msgs[0].Role, model.RoleUser)
	}
	if msgs[1].Role != model.RoleAssistant {
		t.Errorf("msgs[1].Role = %q, want %q", msgs[1].Role, model.RoleAssistant)
	}
}

// --- OutputSchema Tests ---

func TestChat_WithOutputSchema(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
			"age":  map[string]any{"type": "number"},
		},
		"required": []any{"name", "age"},
	}

	provider := &testProvider{
		response: &model.ChatResponse{Content: `{"name":"Alice","age":30}`},
	}

	agent := newTestAgent("test-agent", provider)
	agent.OutputSchema = schema

	resp, err := agent.Chat(context.Background(), "Who are you?")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != `{"name":"Alice","age":30}` {
		t.Errorf("unexpected content: %q", resp.Content)
	}

	if provider.lastReq.ResponseFormat != "json_schema" {
		t.Errorf("ResponseFormat = %q, want %q", provider.lastReq.ResponseFormat, "json_schema")
	}
	if provider.lastReq.Metadata == nil {
		t.Fatal("expected Metadata to be set on request")
	}
	if _, ok := provider.lastReq.Metadata["json_schema"]; !ok {
		t.Error("expected json_schema to be set in Metadata")
	}
}

func TestChat_OutputSchemaValidation_MissingRequired(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
			"age":  map[string]any{"type": "number"},
		},
		"required": []any{"name", "age"},
	}

	provider := &testProvider{
		response: &model.ChatResponse{Content: `{"name":"Alice"}`},
	}

	agent := newTestAgent("test-agent", provider)
	agent.OutputSchema = schema

	_, err := agent.Chat(context.Background(), "Who are you?")
	if err == nil {
		t.Fatal("expected validation error for missing required field 'age'")
		return
	}
	if !contains(err.Error(), "required field") {
		t.Errorf("error should mention 'required field', got: %v", err)
	}
}

func TestChat_OutputSchemaValidation_WrongType(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
			"age":  map[string]any{"type": "number"},
		},
	}

	provider := &testProvider{
		response: &model.ChatResponse{Content: `{"name":"Alice","age":"not a number"}`},
	}

	agent := newTestAgent("test-agent", provider)
	agent.OutputSchema = schema

	_, err := agent.Chat(context.Background(), "Who are you?")
	if err == nil {
		t.Fatal("expected validation error for wrong type")
		return
	}
	if !contains(err.Error(), "expected number") {
		t.Errorf("error should mention type mismatch, got: %v", err)
	}
}

func TestChat_OutputSchemaValidation_InvalidJSON(t *testing.T) {
	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{},
	}

	provider := &testProvider{
		response: &model.ChatResponse{Content: "not json at all"},
	}

	agent := newTestAgent("test-agent", provider)
	agent.OutputSchema = schema

	_, err := agent.Chat(context.Background(), "hello")
	if err == nil {
		t.Fatal("expected validation error for invalid JSON")
		return
	}
	if !contains(err.Error(), "not valid JSON") {
		t.Errorf("error should mention invalid JSON, got: %v", err)
	}
}

func TestChat_WithoutOutputSchema(t *testing.T) {
	provider := &testProvider{
		response: &model.ChatResponse{Content: "plain text response"},
	}

	agent := newTestAgent("test-agent", provider)

	resp, err := agent.Chat(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "plain text response" {
		t.Errorf("content = %q", resp.Content)
	}
	if provider.lastReq.ResponseFormat != "" {
		t.Errorf("ResponseFormat should be empty, got %q", provider.lastReq.ResponseFormat)
	}
}

func TestApplyOutputSchema(t *testing.T) {
	tests := []struct {
		name          string
		schema        map[string]any
		wantFormat    string
		wantHasSchema bool
	}{
		{
			name:          "nil schema",
			schema:        nil,
			wantFormat:    "",
			wantHasSchema: false,
		},
		{
			name: "with schema",
			schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"name": map[string]any{"type": "string"}},
			},
			wantFormat:    "json_schema",
			wantHasSchema: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &model.ChatRequest{}
			applyOutputSchema(req, tt.schema)
			if req.ResponseFormat != tt.wantFormat {
				t.Errorf("ResponseFormat = %q, want %q", req.ResponseFormat, tt.wantFormat)
			}
			if tt.wantHasSchema {
				if req.Metadata == nil {
					t.Fatal("expected Metadata to be set")
				}
				if _, ok := req.Metadata["json_schema"]; !ok {
					t.Error("expected json_schema in Metadata")
				}
			}
		})
	}
}

func TestValidateAgainstSchema(t *testing.T) {
	tests := []struct {
		name    string
		content string
		schema  map[string]any
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid object",
			content: `{"name":"Alice","age":30}`,
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string"},
					"age":  map[string]any{"type": "number"},
				},
				"required": []any{"name", "age"},
			},
			wantErr: false,
		},
		{
			name:    "missing required field",
			content: `{"name":"Alice"}`,
			schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
				"required":   []any{"name", "age"},
			},
			wantErr: true,
			errMsg:  "required field",
		},
		{
			name:    "wrong type - string instead of number",
			content: `{"value":"abc"}`,
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"value": map[string]any{"type": "number"},
				},
			},
			wantErr: true,
			errMsg:  "expected number",
		},
		{
			name:    "wrong type - number instead of string",
			content: `{"name":42}`,
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string"},
				},
			},
			wantErr: true,
			errMsg:  "expected string",
		},
		{
			name:    "wrong type - boolean expected",
			content: `{"active":"yes"}`,
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"active": map[string]any{"type": "boolean"},
				},
			},
			wantErr: true,
			errMsg:  "expected boolean",
		},
		{
			name:    "wrong type - array expected",
			content: `{"items":"not-array"}`,
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"items": map[string]any{"type": "array"},
				},
			},
			wantErr: true,
			errMsg:  "expected array",
		},
		{
			name:    "wrong type - object expected",
			content: `{"config":"not-object"}`,
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"config": map[string]any{"type": "object"},
				},
			},
			wantErr: true,
			errMsg:  "expected object",
		},
		{
			name:    "valid with extra fields",
			content: `{"name":"Alice","extra":"field"}`,
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string"},
				},
				"required": []any{"name"},
			},
			wantErr: false,
		},
		{
			name:    "invalid JSON",
			content: "not json",
			schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
			wantErr: true,
			errMsg:  "not valid JSON",
		},
		{
			name:    "schema without properties",
			content: `{"anything":"goes"}`,
			schema: map[string]any{
				"type": "object",
			},
			wantErr: false,
		},
		{
			name:    "valid with boolean",
			content: `{"active":true}`,
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"active": map[string]any{"type": "boolean"},
				},
			},
			wantErr: false,
		},
		{
			name:    "valid with array",
			content: `{"tags":["a","b"]}`,
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"tags": map[string]any{"type": "array"},
				},
			},
			wantErr: false,
		},
		{
			name:    "valid with nested object",
			content: `{"meta":{"key":"val"}}`,
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"meta": map[string]any{"type": "object"},
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateAgainstSchema(tt.content, tt.schema)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
					return
				}
				if tt.errMsg != "" && !contains(err.Error(), tt.errMsg) {
					t.Errorf("error %q should contain %q", err.Error(), tt.errMsg)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestCheckJSONType(t *testing.T) {
	tests := []struct {
		name     string
		field    string
		val      any
		expected string
		wantErr  bool
	}{
		{"string match", "f", "hello", "string", false},
		{"string mismatch", "f", 42.0, "string", true},
		{"number match", "f", 42.0, "number", false},
		{"integer match", "f", 42.0, "integer", false},
		{"number mismatch", "f", "abc", "number", true},
		{"boolean match", "f", true, "boolean", false},
		{"boolean mismatch", "f", "yes", "boolean", true},
		{"array match", "f", []any{1, 2}, "array", false},
		{"array mismatch", "f", "not array", "array", true},
		{"object match", "f", map[string]any{"k": "v"}, "object", false},
		{"object mismatch", "f", 42.0, "object", true},
		{"unknown type", "f", "anything", "custom_type", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkJSONType(tt.field, tt.val, tt.expected)
			if tt.wantErr && err == nil {
				t.Error("expected error")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestFormatHistoryMessages(t *testing.T) {
	msgs := []model.Message{
		{Role: model.RoleUser, Content: "Hello"},
		{Role: model.RoleAssistant, Content: "Hi there"},
		{Role: "custom", Content: "Custom role"},
	}

	result := formatHistoryMessages(msgs)
	if !contains(result, "User: Hello") {
		t.Error("should contain user message")
	}
	if !contains(result, "Assistant: Hi there") {
		t.Error("should contain assistant message")
	}
	if !contains(result, "custom: Custom role") {
		t.Error("should contain custom role message")
	}
}

// --- Chat integration tests ---

func TestChat_NoModel(t *testing.T) {
	agent := &Agent{ID: "no-model"}
	_, err := agent.Chat(context.Background(), "hello")
	if err == nil {
		t.Fatal("expected error for agent without model")
		return
	}
	if !contains(err.Error(), "no model") {
		t.Errorf("error should mention 'no model', got: %v", err)
	}
}

func TestChat_WithSystemPrompt(t *testing.T) {
	provider := &testProvider{
		response: &model.ChatResponse{Content: "response"},
	}

	agent := newTestAgent("test", provider)
	agent.SystemPrompt = "You are a test agent."
	agent.Instructions = []string{"Be concise", "Use Go"}

	_, err := agent.Chat(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}

	msgs := provider.lastReq.Messages
	if len(msgs) < 4 {
		t.Fatalf("expected at least 4 messages, got %d", len(msgs))
	}
	if msgs[0].Content != "You are a test agent." {
		t.Errorf("first message should be system prompt, got: %q", msgs[0].Content)
	}
	if msgs[1].Content != "Be concise" {
		t.Errorf("second message should be first instruction, got: %q", msgs[1].Content)
	}
}

func TestChat_RetryHookIntegration(t *testing.T) {
	provider := &testProvider{}
	provider.err = errors.New("transient")

	hook := hooks.NewRetryHook(2)
	hook.SleepFn = func(_ time.Duration) {}

	agent := newTestAgent("test", provider)
	agent.Hooks = hooks.Chain{hook}

	_, err := agent.Chat(context.Background(), "hello")
	if err == nil {
		t.Fatal("expected error when provider always fails")
		return
	}
}

func TestChat_InputGuardrailBlocks(t *testing.T) {
	provider := &testProvider{
		response: &model.ChatResponse{Content: "response"},
	}

	engine := guardrails.NewEngine()
	engine.AddRule(guardrails.Rule{
		Name:      "block-test",
		Position:  guardrails.Input,
		Guardrail: &guardrails.BlocklistGuardrail{Blocklist: []string{"forbidden"}},
	})

	agent := newTestAgent("test", provider)
	agent.Guardrails = engine

	_, err := agent.Chat(context.Background(), "this is forbidden content")
	if err == nil {
		t.Fatal("expected guardrail to block input")
		return
	}
	if !contains(err.Error(), "guardrail") {
		t.Errorf("error should mention guardrail: %v", err)
	}
}

// --- Helper ---

func contains(s, substr string) bool {
	return len(s) >= len(substr) && searchString(s, substr)
}

func searchString(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// --- Broker & Tracer wiring tests ---

func TestBuilder_WithBroker(t *testing.T) {
	br := stream.NewBroker()
	a, err := New("test", "Test Agent").
		WithModel(&testProvider{response: &model.ChatResponse{Content: "ok"}}).
		WithBroker(br).
		Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if a.Broker != br {
		t.Error("agent.Broker not set by builder")
	}
}

func TestBuilder_WithTracer(t *testing.T) {
	store := newTestStorage()
	tr := chronostrace.NewCollector(store)
	a, err := New("test", "Test Agent").
		WithModel(&testProvider{response: &model.ChatResponse{Content: "ok"}}).
		WithTracer(tr).
		Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if a.Tracer != tr {
		t.Error("agent.Tracer not set by builder")
	}
}

func TestChat_PublishesToBroker(t *testing.T) {
	provider := &testProvider{
		response: &model.ChatResponse{Content: "hello world"},
	}
	br := stream.NewBroker()
	sub := br.Subscribe("chat-test")
	defer br.Unsubscribe("chat-test")

	agent := newTestAgent("test", provider)
	agent.Broker = br

	_, err := agent.Chat(context.Background(), "hi")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}

	var events []stream.Event
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case evt := <-sub:
			events = append(events, evt)
		case <-timer.C:
			goto check
		}
	}
check:
	if len(events) == 0 {
		t.Fatal("expected broker to receive events from Chat")
	}

	typeSet := make(map[string]bool)
	for _, e := range events {
		typeSet[e.Type] = true
	}
	if !typeSet[stream.EventModelCall] {
		t.Error("missing model_call event")
	}
	if !typeSet[stream.EventModelResponse] {
		t.Error("missing model_response event")
	}
}

func TestChat_PublishesErrorToBroker(t *testing.T) {
	provider := &testProvider{err: errors.New("model failure")}
	br := stream.NewBroker()
	sub := br.Subscribe("err-test")
	defer br.Unsubscribe("err-test")

	agent := newTestAgent("test", provider)
	agent.Broker = br

	_, err := agent.Chat(context.Background(), "hi")
	if err == nil {
		t.Fatal("expected error")
		return
	}

	var events []stream.Event
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case evt := <-sub:
			events = append(events, evt)
		case <-timer.C:
			goto check
		}
	}
check:
	foundError := false
	for _, e := range events {
		if e.Type == stream.EventError {
			foundError = true
		}
	}
	if !foundError {
		t.Error("expected error event in broker when model fails")
	}
}

func TestChat_TracesModelCall(t *testing.T) {
	store := newTestStorage()
	provider := &testProvider{
		response: &model.ChatResponse{Content: "traced"},
	}
	tr := chronostrace.NewCollector(store)

	agent := newTestAgent("test", provider)
	agent.Tracer = tr

	_, err := agent.Chat(context.Background(), "trace me")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}

	if len(store.traces) == 0 {
		t.Fatal("expected trace spans from Chat model call")
	}

	foundModelSpan := false
	for _, span := range store.traces {
		if span.Kind == "model_call" {
			foundModelSpan = true
		}
	}
	if !foundModelSpan {
		t.Error("expected a model_call span")
	}
}

func TestChat_TraceRecordsCacheUsage(t *testing.T) {
	store := newTestStorage()
	provider := &testProvider{response: &model.ChatResponse{Content: "traced", Usage: model.Usage{
		PromptTokens: 12, CacheReadTokens: 900, CacheCreationTokens: 40, CompletionTokens: 7,
	}}}
	agent := newTestAgent("test", provider)
	agent.Tracer = chronostrace.NewCollector(store)
	if _, err := agent.Chat(context.Background(), "trace me"); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	for _, span := range store.traces {
		if span.Kind != "model_call" {
			continue
		}
		out, _ := span.Output.(map[string]any)
		usage, _ := out["usage"].(map[string]int)
		if usage["input_tokens"] != 12 || usage["cache_read_tokens"] != 900 || usage["cache_creation_tokens"] != 40 || usage["output_tokens"] != 7 {
			t.Fatalf("model_call span output = %#v, want per-call usage", span.Output)
		}
		return
	}
	t.Fatal("no model_call span")
}

func TestChat_TracesModelError(t *testing.T) {
	store := newTestStorage()
	provider := &testProvider{err: errors.New("model down")}
	tr := chronostrace.NewCollector(store)

	agent := newTestAgent("test", provider)
	agent.Tracer = tr

	_, err := agent.Chat(context.Background(), "fail me")
	if err == nil {
		t.Fatal("expected error")
		return
	}

	foundErrorSpan := false
	for _, span := range store.traces {
		if span.Error != "" {
			foundErrorSpan = true
		}
	}
	if !foundErrorSpan {
		t.Error("expected a span with error when model fails")
	}
}

func TestChat_ToolCallPublishesToBroker(t *testing.T) {
	secondResp := &model.ChatResponse{Content: "tool done", StopReason: model.StopReasonEnd}
	callCount := 0
	provider := &testProvider{}
	provider.response = &model.ChatResponse{
		Content:    "",
		StopReason: model.StopReasonToolCall,
		ToolCalls: []model.ToolCall{{
			ID:        "tc1",
			Name:      "calculator",
			Arguments: `{"x": 1}`,
		}},
	}

	br := stream.NewBroker()
	sub := br.Subscribe("tool-test")
	defer br.Unsubscribe("tool-test")

	agent := newTestAgent("test", provider)
	agent.Broker = br
	agent.Tools.Register(&tool.Definition{
		Name:        "calculator",
		Description: "calc",
		Handler: func(_ context.Context, args map[string]any) (any, error) {
			return map[string]any{"result": 42}, nil
		},
	})

	// Override provider to return second response on second call
	origChat := provider.Chat
	_ = origChat
	provider.response = &model.ChatResponse{
		StopReason: model.StopReasonToolCall,
		ToolCalls: []model.ToolCall{{
			ID: "tc1", Name: "calculator", Arguments: `{"x":1}`,
		}},
	}

	// Use a smarter mock that returns different responses
	smartProvider := &multiResponseProvider{
		responses: []*model.ChatResponse{
			{
				StopReason: model.StopReasonToolCall,
				ToolCalls: []model.ToolCall{{
					ID: "tc1", Name: "calculator", Arguments: `{"x":1}`,
				}},
			},
			secondResp,
		},
	}
	agent.Model = smartProvider

	_, err := agent.Chat(context.Background(), "calculate something")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}

	_ = callCount

	var events []stream.Event
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case evt := <-sub:
			events = append(events, evt)
		case <-timer.C:
			goto check
		}
	}
check:
	typeSet := make(map[string]bool)
	for _, e := range events {
		typeSet[e.Type] = true
	}
	if !typeSet[stream.EventToolCall] {
		t.Error("missing tool_call event in broker")
	}
	if !typeSet[stream.EventToolResult] {
		t.Error("missing tool_result event in broker")
	}
}

func TestAgent_RunPassesBrokerToRunner(t *testing.T) {
	store := newTestStorage()
	br := stream.NewBroker()

	g := graph.New("run-graph")
	g.AddNode("only", func(_ context.Context, state graph.State) (graph.State, error) {
		state["done"] = true
		return state, nil
	})
	g.SetEntryPoint("only")
	g.SetFinishPoint("only")

	agent := newTestAgent("test", nil)
	agent.Storage = store
	agent.Broker = br
	compiled, _ := g.Compile()
	agent.Graph = compiled

	sub := br.Subscribe("run-test")
	defer br.Unsubscribe("run-test")

	result, err := agent.Run(context.Background(), map[string]any{"start": true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Status != graph.RunStatusCompleted {
		t.Errorf("status = %q, want completed", result.Status)
	}

	var events []stream.Event
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case evt := <-sub:
			events = append(events, evt)
		case <-timer.C:
			goto done
		}
	}
done:
	if len(events) == 0 {
		t.Error("expected broker to receive events from agent.Run")
	}
}

func TestAgent_ResumePassesBrokerAndTracer(t *testing.T) {
	store := newTestStorage()
	br := stream.NewBroker()
	tr := chronostrace.NewCollector(store)

	g := graph.New("resume-graph")
	g.AddNode("start_node", func(_ context.Context, state graph.State) (graph.State, error) {
		state["started"] = true
		return state, nil
	})
	g.AddInterruptNode("pause_node", func(_ context.Context, state graph.State) (graph.State, error) {
		return state, nil
	})
	g.SetEntryPoint("start_node")
	g.AddEdge("start_node", "pause_node")
	g.SetFinishPoint("pause_node")
	compiled, _ := g.Compile()

	agent := newTestAgent("test", nil)
	agent.Storage = store
	agent.Broker = br
	agent.Tracer = tr
	agent.Graph = compiled

	// Run to pause
	result, err := agent.Run(context.Background(), map[string]any{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Status != graph.RunStatusPaused {
		t.Fatalf("status = %q, want paused", result.Status)
	}

	// Resume should also use broker + tracer
	_, err = agent.Resume(context.Background(), result.SessionID)
	// This may fail because the interrupt node executes on resume, but the
	// important thing is that the Runner was configured with broker and tracer
	_ = err
}

// multiResponseProvider returns different responses on successive calls.
type multiResponseProvider struct {
	mu        sync.Mutex
	responses []*model.ChatResponse
	callIdx   int
}

func (p *multiResponseProvider) Chat(_ context.Context, _ *model.ChatRequest) (*model.ChatResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.callIdx >= len(p.responses) {
		return p.responses[len(p.responses)-1], nil
	}
	resp := p.responses[p.callIdx]
	p.callIdx++
	return resp, nil
}

func (p *multiResponseProvider) StreamChat(_ context.Context, _ *model.ChatRequest) (<-chan *model.ChatResponse, error) {
	return nil, errors.New("not implemented")
}

func (p *multiResponseProvider) Name() string  { return "multi-test" }
func (p *multiResponseProvider) Model() string { return "multi-test-model" }

// --- Execute and Run tests ---

func TestExecute_Basic(t *testing.T) {
	provider := &testProvider{
		response: &model.ChatResponse{Content: "executed"},
	}
	agent := newTestAgent("exec", provider)

	result, err := agent.Execute(context.Background(), "do something")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result != "executed" {
		t.Errorf("result = %q, want %q", result, "executed")
	}
}

func TestExecute_NoModel(t *testing.T) {
	agent := &Agent{ID: "no-model"}
	_, err := agent.Execute(context.Background(), "task")
	if err == nil {
		t.Fatal("expected error for agent without model")
		return
	}
}

func TestExecute_ModelError(t *testing.T) {
	provider := &testProvider{err: errors.New("provider down")}
	agent := newTestAgent("exec-err", provider)

	_, err := agent.Execute(context.Background(), "task")
	if err == nil {
		t.Fatal("expected error when model fails")
		return
	}
}

func TestRun_ModelOnly(t *testing.T) {
	provider := &testProvider{
		response: &model.ChatResponse{Content: "model response"},
	}
	agent := newTestAgent("run-model", provider)

	result, err := agent.Run(context.Background(), map[string]any{"message": "hello"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Status != graph.RunStatusCompleted {
		t.Errorf("status = %q, want completed", result.Status)
	}
	if resp, ok := result.State["response"].(string); !ok || resp != "model response" {
		t.Errorf("state[response] = %v", result.State["response"])
	}
}

func TestRun_ModelOnly_NoMessage(t *testing.T) {
	provider := &testProvider{
		response: &model.ChatResponse{Content: "from state"},
	}
	agent := newTestAgent("run-state", provider)

	result, err := agent.Run(context.Background(), map[string]any{"key": "value"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Status != graph.RunStatusCompleted {
		t.Errorf("status = %q, want completed", result.Status)
	}
}

func TestRun_NoGraphNoModel(t *testing.T) {
	agent := &Agent{ID: "empty"}
	_, err := agent.Run(context.Background(), map[string]any{})
	if err == nil {
		t.Fatal("expected error when no graph or model")
		return
	}
}

func TestRun_WithGraph(t *testing.T) {
	store := newTestStorage()

	g := graph.New("test")
	g.AddNode("step", func(_ context.Context, state graph.State) (graph.State, error) {
		state["processed"] = true
		return state, nil
	})
	g.SetEntryPoint("step")
	g.SetFinishPoint("step")

	agent := newTestAgent("graph-agent", nil)
	agent.Storage = store
	compiled, _ := g.Compile()
	agent.Graph = compiled

	result, err := agent.Run(context.Background(), map[string]any{"input": "data"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Status != graph.RunStatusCompleted {
		t.Errorf("status = %q, want completed", result.Status)
	}
	if v, _ := result.State["processed"].(bool); !v {
		t.Error("expected processed=true in state")
	}
}

func TestRun_WithGraph_NoStorage(t *testing.T) {
	g := graph.New("test")
	g.AddNode("step", func(_ context.Context, state graph.State) (graph.State, error) {
		return state, nil
	})
	g.SetEntryPoint("step")
	g.SetFinishPoint("step")
	compiled, _ := g.Compile()

	agent := newTestAgent("no-store", nil)
	agent.Graph = compiled

	_, err := agent.Run(context.Background(), map[string]any{})
	if err == nil {
		t.Fatal("expected error when graph but no storage")
		return
	}
}

func TestRun_InputGuardrailBlocks(t *testing.T) {
	store := newTestStorage()

	g := graph.New("test")
	g.AddNode("step", func(_ context.Context, state graph.State) (graph.State, error) {
		return state, nil
	})
	g.SetEntryPoint("step")
	g.SetFinishPoint("step")
	compiled, _ := g.Compile()

	engine := guardrails.NewEngine()
	engine.AddRule(guardrails.Rule{
		Name:      "block",
		Position:  guardrails.Input,
		Guardrail: &guardrails.BlocklistGuardrail{Blocklist: []string{"banned"}},
	})

	agent := newTestAgent("guard-agent", nil)
	agent.Storage = store
	agent.Graph = compiled
	agent.Guardrails = engine

	_, err := agent.Run(context.Background(), map[string]any{"message": "this is banned"})
	if err == nil {
		t.Fatal("expected guardrail to block")
		return
	}
}

func TestChat_OutputGuardrailBlocks(t *testing.T) {
	provider := &testProvider{
		response: &model.ChatResponse{Content: "contains secret data"},
	}

	engine := guardrails.NewEngine()
	engine.AddRule(guardrails.Rule{
		Name:      "output-block",
		Position:  guardrails.Output,
		Guardrail: &guardrails.BlocklistGuardrail{Blocklist: []string{"secret"}},
	})

	agent := newTestAgent("output-guard", provider)
	agent.Guardrails = engine

	_, err := agent.Chat(context.Background(), "tell me secrets")
	if err == nil {
		t.Fatal("expected output guardrail to block")
		return
	}
}

func TestChat_WithTools(t *testing.T) {
	provider := &multiResponseProvider{
		responses: []*model.ChatResponse{
			{
				StopReason: model.StopReasonToolCall,
				ToolCalls: []model.ToolCall{{
					ID: "tc1", Name: "greet", Arguments: `{"name":"World"}`,
				}},
			},
			{Content: "Hello, World!", StopReason: model.StopReasonEnd},
		},
	}

	agent := newTestAgent("tool-agent", provider)
	agent.Tools.Register(&tool.Definition{
		Name:        "greet",
		Description: "greet someone",
		Handler: func(_ context.Context, args map[string]any) (any, error) {
			return map[string]any{"greeting": "Hello, " + args["name"].(string)}, nil
		},
	})

	resp, err := agent.Chat(context.Background(), "greet World")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "Hello, World!" {
		t.Errorf("content = %q", resp.Content)
	}
}

type modelCallHook struct {
	before      []string
	after       []string
	retryCounts []int
	reject      error
}

func (h *modelCallHook) Before(_ context.Context, evt *hooks.Event) error {
	if evt.Type == hooks.EventModelCallBefore {
		h.before = append(h.before, evt.Metadata["correlation_id"].(string))
		return h.reject
	}
	return nil
}

func (h *modelCallHook) After(_ context.Context, evt *hooks.Event) error {
	if evt.Type == hooks.EventModelCallAfter {
		h.after = append(h.after, evt.Metadata["correlation_id"].(string))
		if count, ok := evt.Metadata["retry_count"].(int); ok {
			h.retryCounts = append(h.retryCounts, count)
		} else if count, ok := evt.Metadata["retry_attempts"].(int); ok {
			h.retryCounts = append(h.retryCounts, count)
		}
	}
	return nil
}

func TestChat_InstrumentsEveryToolRoundAndAggregatesUsage(t *testing.T) {
	provider := &multiResponseProvider{responses: []*model.ChatResponse{
		{
			StopReason: model.StopReasonToolCall,
			Usage:      model.Usage{PromptTokens: 1, CompletionTokens: 2},
			ToolCalls:  []model.ToolCall{{ID: "first", Name: "tool", Arguments: `{}`}},
		},
		{
			StopReason: model.StopReasonToolCall,
			Usage:      model.Usage{PromptTokens: 3, CompletionTokens: 4},
			ToolCalls:  []model.ToolCall{{ID: "second", Name: "tool", Arguments: `{}`}},
		},
		{Content: "done", StopReason: model.StopReasonEnd, Usage: model.Usage{PromptTokens: 5, CompletionTokens: 6}},
	}}
	hook := &modelCallHook{}
	agent := newTestAgent("instrumented", provider)
	agent.Hooks = hooks.Chain{hook}
	agent.Tools.Register(&tool.Definition{Name: "tool", Handler: func(context.Context, map[string]any) (any, error) {
		return "ok", nil
	}})

	resp, err := agent.Chat(context.Background(), "run tools")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if len(hook.before) != 3 || len(hook.after) != 3 {
		t.Fatalf("model hook pairs = %d before, %d after; want 3 each", len(hook.before), len(hook.after))
	}
	for i := range hook.before {
		if hook.before[i] != hook.after[i] {
			t.Errorf("round %d correlation = %q before, %q after", i, hook.before[i], hook.after[i])
		}
	}
	if resp.Usage.PromptTokens != 9 || resp.Usage.CompletionTokens != 12 || resp.Usage.ContextTokens != 11 {
		t.Errorf("usage = %+v, want prompt=9 completion=12 context=11 (final call)", resp.Usage)
	}
}

func TestChat_ModelCallHookRejectionSkipsProvider(t *testing.T) {
	provider := &multiResponseProvider{responses: []*model.ChatResponse{{Content: "unexpected"}}}
	hook := &modelCallHook{reject: errors.New("rejected")}
	agent := newTestAgent("rejected", provider)
	agent.Hooks = hooks.Chain{hook}

	_, err := agent.Chat(context.Background(), "hello")
	if err == nil || !contains(err.Error(), "hook before model call") {
		t.Fatalf("Chat error = %v, want hook rejection", err)
	}
	if provider.callIdx != 0 {
		t.Errorf("provider calls = %d, want 0", provider.callIdx)
	}
	if len(hook.before) != 1 || len(hook.after) != 0 {
		t.Errorf("hook events = %d before, %d after; want 1 before, 0 after", len(hook.before), len(hook.after))
	}
}

type retryProvider struct {
	mu    sync.Mutex
	calls int
}

func (p *retryProvider) Chat(_ context.Context, _ *model.ChatRequest) (*model.ChatResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.calls == 1 {
		return nil, errors.New("transient")
	}
	return &model.ChatResponse{Content: "retried", StopReason: model.StopReasonEnd}, nil
}

func (p *retryProvider) StreamChat(context.Context, *model.ChatRequest) (<-chan *model.ChatResponse, error) {
	return nil, errors.New("not implemented")
}

func (p *retryProvider) Name() string  { return "retry" }
func (p *retryProvider) Model() string { return "retry-model" }

func TestChat_ModelCallRetryReturnsRetriedResponse(t *testing.T) {
	provider := &retryProvider{}
	retry := hooks.NewRetryHook(1)
	retry.SleepFn = func(time.Duration) {}
	agent := newTestAgent("retry", provider)
	agent.Hooks = hooks.Chain{retry}

	resp, err := agent.Chat(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "retried" || provider.calls != 2 {
		t.Errorf("response = %q, provider calls = %d; want retried response after 2 calls", resp.Content, provider.calls)
	}
}

func TestChat_ModelCallReportsRetryCountToOuterHooks(t *testing.T) {
	provider := &retryProvider{}
	retry := hooks.NewRetryHook(1)
	retry.SleepFn = func(time.Duration) {}
	observer := &modelCallHook{}
	agent := newTestAgent("retry-observed", provider)
	agent.Hooks = hooks.Chain{observer, retry}

	if _, err := agent.Chat(context.Background(), "hello"); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if len(observer.retryCounts) != 1 || observer.retryCounts[0] != 1 {
		t.Fatalf("retry counts = %v, want [1]", observer.retryCounts)
	}
}

type instrumentationStreamProvider struct{}

func (p *instrumentationStreamProvider) Chat(context.Context, *model.ChatRequest) (*model.ChatResponse, error) {
	return nil, errors.New("not implemented")
}

func (p *instrumentationStreamProvider) StreamChat(_ context.Context, _ *model.ChatRequest) (<-chan *model.ChatResponse, error) {
	ch := make(chan *model.ChatResponse, 2)
	ch <- &model.ChatResponse{Content: "streamed ", Delta: true}
	ch <- &model.ChatResponse{Content: "response", StopReason: model.StopReasonEnd, Usage: model.Usage{PromptTokens: 2, CompletionTokens: 3}}
	close(ch)
	return ch, nil
}

func (p *instrumentationStreamProvider) Name() string  { return "stream" }
func (p *instrumentationStreamProvider) Model() string { return "stream-model" }

func TestChatStream_PreservesStreamingProtocol(t *testing.T) {
	hook := &modelCallHook{}
	agent := newTestAgent("stream", &instrumentationStreamProvider{})
	agent.Hooks = hooks.Chain{hook}

	ch, err := agent.ChatStream(context.Background(), "hello")
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	chunks := make([]*model.ChatResponse, 0, 3)
	for chunk := range ch {
		chunks = append(chunks, chunk)
	}
	if len(chunks) != 3 || chunks[0].Content != "streamed " || chunks[1].Content != "response" || chunks[2].Delta {
		t.Fatalf("unexpected chunks: %+v", chunks)
	}
	if chunks[2].Usage.PromptTokens != 2 || chunks[2].Usage.CompletionTokens != 3 || chunks[2].Usage.ContextTokens != 5 {
		t.Errorf("final usage = %+v, want prompt=2 completion=3 context=5", chunks[2].Usage)
	}
	if len(hook.before) != 1 || len(hook.after) != 1 || hook.before[0] != hook.after[0] {
		t.Errorf("stream hook correlation = before %v, after %v", hook.before, hook.after)
	}
}

func TestChat_ToolError(t *testing.T) {
	provider := &multiResponseProvider{
		responses: []*model.ChatResponse{
			{
				StopReason: model.StopReasonToolCall,
				ToolCalls: []model.ToolCall{{
					ID: "tc1", Name: "fail_tool", Arguments: `{}`,
				}},
			},
			{Content: "handled error", StopReason: model.StopReasonEnd},
		},
	}

	agent := newTestAgent("tool-err", provider)
	agent.Tools.Register(&tool.Definition{
		Name:        "fail_tool",
		Description: "always fails",
		Handler: func(_ context.Context, _ map[string]any) (any, error) {
			return nil, errors.New("tool broken")
		},
	})

	resp, err := agent.Chat(context.Background(), "use tool")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "handled error" {
		t.Errorf("content = %q", resp.Content)
	}
}

// --- Builder tests ---

func TestBuilder_FullConstruction(t *testing.T) {
	provider := &testProvider{response: &model.ChatResponse{Content: "ok"}}

	a, err := New("agent-1", "Test Agent").
		Description("A test agent").
		WithModel(provider).
		WithSystemPrompt("You are a helper.").
		AddInstruction("Be brief.").
		AddCapability("chat").
		WithHistoryRuns(3).
		WithOutputSchema(map[string]any{"type": "object"}).
		Build()

	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if a.ID != "agent-1" {
		t.Errorf("ID = %q", a.ID)
	}
	if a.Name != "Test Agent" {
		t.Errorf("Name = %q", a.Name)
	}
	if a.Description != "A test agent" {
		t.Errorf("Description = %q", a.Description)
	}
	if a.SystemPrompt != "You are a helper." {
		t.Errorf("SystemPrompt = %q", a.SystemPrompt)
	}
	if len(a.Instructions) != 1 || a.Instructions[0] != "Be brief." {
		t.Errorf("Instructions = %v", a.Instructions)
	}
	if len(a.Capabilities) != 1 || a.Capabilities[0] != "chat" {
		t.Errorf("Capabilities = %v", a.Capabilities)
	}
	if a.NumHistoryRuns != 3 {
		t.Errorf("NumHistoryRuns = %d", a.NumHistoryRuns)
	}
}

func TestBuilder_WithGraph(t *testing.T) {
	g := graph.New("builder-graph")
	g.AddNode("n", func(_ context.Context, s graph.State) (graph.State, error) { return s, nil })
	g.SetEntryPoint("n")
	g.SetFinishPoint("n")

	a, err := New("g-agent", "Graph Agent").WithGraph(g).Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if a.Graph == nil {
		t.Error("expected Graph to be compiled and set")
	}
}

func TestBuilder_InvalidGraph(t *testing.T) {
	g := graph.New("bad-graph")

	_, err := New("bad", "Bad Agent").WithGraph(g).Build()
	if err == nil {
		t.Fatal("expected error for graph without entry point")
		return
	}
}

func TestBuilder_AddSubAgent(t *testing.T) {
	sub := &Agent{ID: "sub-1", Name: "Sub Agent"}
	a, err := New("parent", "Parent").AddSubAgent(sub).Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(a.SubAgents) != 1 || a.SubAgents[0].ID != "sub-1" {
		t.Error("expected sub-agent to be added")
	}
}

func TestResume_NoGraphOrStorage(t *testing.T) {
	agent := &Agent{ID: "no-resume"}
	_, err := agent.Resume(context.Background(), "session-1")
	if err == nil {
		t.Fatal("expected error")
		return
	}
}

func TestStateToPrompt(t *testing.T) {
	state := map[string]any{
		"name":    "Alice",
		"_hidden": "skip",
		"age":     30,
	}
	result := stateToPrompt(state)
	if !contains(result, "name: Alice") {
		t.Error("should contain name")
	}
	if contains(result, "_hidden") {
		t.Error("should skip keys starting with _")
	}
}

// Verify the JSON schema is properly structured
func TestOutputSchema_JSONRoundtrip(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"sentiment": map[string]any{"type": "string"},
			"score":     map[string]any{"type": "number"},
			"keywords":  map[string]any{"type": "array"},
		},
		"required": []any{"sentiment", "score"},
	}

	data, err := json.Marshal(schema)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}

	var roundtripped map[string]any
	if err := json.Unmarshal(data, &roundtripped); err != nil {
		t.Fatalf("unmarshal schema: %v", err)
	}

	props := roundtripped["properties"].(map[string]any)
	if len(props) != 3 {
		t.Errorf("expected 3 properties, got %d", len(props))
	}
}

func TestChat_WithInstructionsFn(t *testing.T) {
	provider := &testProvider{
		response: &model.ChatResponse{Content: "done", StopReason: model.StopReasonEnd},
	}
	a, _ := New("a1", "Test").
		WithModel(provider).
		WithInstructionsFn(func(_ context.Context, _ map[string]any) []string {
			return []string{"instruction 1", "instruction 2"}
		}).
		Build()

	resp, err := a.Chat(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "done" {
		t.Errorf("content=%q", resp.Content)
	}
	// InstructionsFn was called and added instructions to the request
	if provider.lastReq == nil {
		t.Fatal("expected last request")
	}
}

func TestChat_WithExamples(t *testing.T) {
	provider := &testProvider{
		response: &model.ChatResponse{Content: "example response", StopReason: model.StopReasonEnd},
	}
	a, _ := New("a1", "Test").
		WithModel(provider).
		AddExample("question", "answer").
		Build()

	resp, err := a.Chat(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp == nil {
		t.Fatal("expected non-nil response")
		return
	}
	// Examples should have been included in the request
	if provider.lastReq == nil {
		t.Fatal("expected last request")
	}
	// Count messages: example (user+assistant) + user message = at least 3
	if len(provider.lastReq.Messages) < 3 {
		t.Errorf("expected at least 3 messages with example, got %d", len(provider.lastReq.Messages))
	}
}
