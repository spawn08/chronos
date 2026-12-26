package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/spawn08/chronos/engine/model"
	"github.com/spawn08/chronos/storage"
	"github.com/spawn08/chronos/storage/adapters/memory"
)

func TestRunIdentityContextReturnsValueCopy(t *testing.T) {
	want := RunIdentity{TaskID: "task", RoleID: "coder", InvocationID: "run-1", ParentInvocationID: "run-0"}
	ctx := WithRunIdentity(context.Background(), want)
	got, ok := RunIdentityFromContext(ctx)
	if !ok || got != want {
		t.Fatalf("RunIdentityFromContext() = %+v, %v, want %+v", got, ok, want)
	}
	got.RoleID = "changed"
	again, _ := RunIdentityFromContext(ctx)
	if again.RoleID != want.RoleID {
		t.Fatalf("context identity was mutated: %+v", again)
	}
}

func TestEvictLargeResult_SmallResult(t *testing.T) {
	store := memory.New()
	ctx := context.Background()
	result, err := EvictLargeResult(ctx, store, "sess1", "tool1", "small")
	if err != nil {
		t.Fatal(err)
	}
	if result != nil {
		t.Error("small results should not be evicted")
	}
}

func TestEvictLargeResult_LargeResult(t *testing.T) {
	store := memory.New()
	ctx := context.Background()

	largeData := strings.Repeat("x", 2000)
	result, err := EvictLargeResult(ctx, store, "sess1", "tool1", largeData)
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("large result should be evicted")
		return
	}
	if result.StorageKey == "" {
		t.Error("storage key should not be empty")
	}
	if result.FullSize != len(`"`+largeData+`"`) {
		t.Errorf("full size mismatch: got %d", result.FullSize)
	}

	retrieved, err := ReadStoredResult(ctx, store, "sess1", result.StorageKey)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(retrieved, "xxx") {
		t.Error("retrieved result should contain original data")
	}
}

func TestReadStoredResult_NotFound(t *testing.T) {
	store := memory.New()
	_, err := ReadStoredResult(context.Background(), store, "sess1", "nonexistent")
	if err == nil {
		t.Error("expected error for nonexistent key")
	}
}

func TestCompressToolCalls_BelowLimit(t *testing.T) {
	messages := []model.Message{
		{Role: model.RoleUser, Content: "hello"},
		{Role: model.RoleAssistant, Content: "hi", ToolCalls: []model.ToolCall{{ID: "1", Name: "search"}}},
		{Role: model.RoleTool, Content: "result", ToolCallID: "1"},
	}
	result := CompressToolCalls(messages, 5)
	if len(result) != 3 {
		t.Errorf("got %d messages, want 3 (under limit)", len(result))
	}
}

func TestCompressToolCalls_AboveLimit(t *testing.T) {
	messages := []model.Message{
		{Role: model.RoleSystem, Content: "system prompt"},
		{Role: model.RoleUser, Content: "q1"},
		{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "1", Name: "t1"}}},
		{Role: model.RoleTool, Content: "r1", ToolCallID: "1"},
		{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "2", Name: "t2"}}},
		{Role: model.RoleTool, Content: "r2", ToolCallID: "2"},
		{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "3", Name: "t3"}}},
		{Role: model.RoleTool, Content: "r3", ToolCallID: "3"},
		{Role: model.RoleUser, Content: "q2"},
	}

	result := CompressToolCalls(messages, 1)

	hasSystem := false
	hasQ1 := false
	hasQ2 := false
	for _, m := range result {
		if m.Role == model.RoleSystem {
			hasSystem = true
		}
		if m.Content == "q1" {
			hasQ1 = true
		}
		if m.Content == "q2" {
			hasQ2 = true
		}
	}
	if !hasSystem {
		t.Error("system message should be preserved")
	}
	if !hasQ1 {
		t.Error("user message q1 should be preserved")
	}
	if !hasQ2 {
		t.Error("user message q2 should be preserved")
	}
	if len(result) >= len(messages) {
		t.Errorf("compressed should have fewer messages: %d >= %d", len(result), len(messages))
	}
}

func TestCompressToolCalls_EmptyMessages(t *testing.T) {
	result := CompressToolCalls(nil, 5)
	if result != nil {
		t.Error("nil input should return nil")
	}
}

func TestCompressToolCalls_ZeroLimit(t *testing.T) {
	messages := []model.Message{{Role: model.RoleUser, Content: "test"}}
	result := CompressToolCalls(messages, 0)
	if len(result) != 1 {
		t.Error("zero limit should return original")
	}
}

func TestEnforceContextBudgetKeepsUserTurnAfterToolOrphans(t *testing.T) {
	counter := model.NewEstimatingCounter()
	large := strings.Repeat("token ", 2000)
	messages := []model.Message{
		{Role: model.RoleSystem, Content: "system"},
		{Role: model.RoleUser, Content: "do the task"},
		{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "1", Name: "read"}}},
		{Role: model.RoleTool, Content: large, ToolCallID: "1"},
		{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "2", Name: "read"}}},
		{Role: model.RoleTool, Content: large, ToolCallID: "2"},
	}
	got := enforceContextBudget(counter, messages, 1, 200)
	if !hasUserOrAssistant(got, 1) {
		t.Fatalf("budget trim left no user/assistant turn")
	}
}

func TestReadStoredResult_NonStringValue(t *testing.T) {
	store := memory.New()
	ctx := context.Background()
	// Store a large string (>1000 bytes) and retrieve it
	largeData := strings.Repeat("abc", 400)
	evicted, err := EvictLargeResult(ctx, store, "sess2", "mytool", largeData)
	if err != nil {
		t.Fatalf("evict: %v", err)
	}
	if evicted == nil {
		t.Fatal("expected eviction for large data")
		return
	}
	result, err := ReadStoredResult(ctx, store, "sess2", evicted.StorageKey)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if result == "" {
		t.Error("expected non-empty result")
	}
}

// Dropping old turns edits the history later thinking was produced against:
// bound models lose that thinking, others keep it, and an untrimmed request
// is never touched.
func TestEnforceRequestBudgetStripsBoundThinkingOnlyWhenTrimmed(t *testing.T) {
	thinking := []map[string]any{{"type": "thinking", "thinking": "", "signature": "sig"}}
	counter := model.NewTokenCounter("gpt-4")
	var messages []model.Message
	for i := 0; i < 10; i++ {
		messages = append(messages,
			model.Message{Role: model.RoleUser, Content: strings.Repeat("question ", 200)},
			model.Message{Role: model.RoleAssistant, Content: "answer", ProviderState: thinking})
	}
	kept := func(msgs []model.Message) bool {
		for _, m := range msgs {
			if m.ProviderState != nil {
				return true
			}
		}
		return false
	}
	if got := enforceRequestBudget("claude-opus-5-5", counter, messages, 0, 1000); len(got) == len(messages) || kept(got) {
		t.Fatalf("bound model after trim: %d of %d messages, thinking kept=%v", len(got), len(messages), kept(got))
	}
	if got := enforceRequestBudget("claude-opus-4-8", counter, messages, 0, 1000); !kept(got) {
		t.Fatal("unbound model lost its thinking")
	}
	if got := enforceRequestBudget("claude-opus-5-5", counter, messages, 0, 1_000_000); !kept(got) {
		t.Fatal("untrimmed request lost its thinking")
	}
}

func TestPromptCacheKeyOpaqueAndTenantScoped(t *testing.T) {
	a := &Agent{ID: "private-agent"}
	ctx := storage.WithTenant(t.Context(), "private-tenant")
	if key := a.promptCacheKey(ctx); key != "" {
		t.Fatal("expected no routing key without a session")
	}
	ctx = storage.WithSession(ctx, "private-session")
	key := a.promptCacheKey(ctx)
	if key == "" || key != a.promptCacheKey(ctx) || strings.Contains(key, "private-") {
		t.Fatal("expected a stable opaque routing key")
	}
	if key == a.promptCacheKey(storage.WithTenant(ctx, "other-tenant")) {
		t.Fatal("same session and agent shared a routing key across tenants")
	}
}
