package model

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type mockSummarizerProvider struct {
	response string
	err      error
}

func (p *mockSummarizerProvider) Chat(_ context.Context, _ *ChatRequest) (*ChatResponse, error) {
	if p.err != nil {
		return nil, p.err
	}
	return &ChatResponse{Content: p.response}, nil
}

func (p *mockSummarizerProvider) StreamChat(_ context.Context, _ *ChatRequest) (<-chan *ChatResponse, error) {
	return nil, errors.New("not implemented")
}

func (p *mockSummarizerProvider) Name() string  { return "mock" }
func (p *mockSummarizerProvider) Model() string { return "mock" }

func TestNeedsSummarization_UnderThreshold(t *testing.T) {
	s := NewSummarizer(
		&mockSummarizerProvider{response: "summary"},
		NewEstimatingCounter(),
		SummarizationConfig{Threshold: 0.8, PreserveRecentTurns: 5},
	)

	msgs := []Message{{Role: RoleUser, Content: "hello"}}
	if s.NeedsSummarization(10, msgs, 100000) {
		t.Error("should not need summarization for small messages")
	}
}

func TestNeedsSummarization_OverThreshold(t *testing.T) {
	s := NewSummarizer(
		&mockSummarizerProvider{response: "summary"},
		NewEstimatingCounter(),
		SummarizationConfig{Threshold: 0.1, PreserveRecentTurns: 1},
	)

	msgs := make([]Message, 100)
	for i := range msgs {
		msgs[i] = Message{Role: RoleUser, Content: strings.Repeat("word ", 200)}
	}

	if !s.NeedsSummarization(0, msgs, 100) {
		t.Error("should need summarization for large messages")
	}
}

func TestSummarize_Empty(t *testing.T) {
	s := NewSummarizer(
		&mockSummarizerProvider{response: "summary"},
		NewEstimatingCounter(),
		SummarizationConfig{Threshold: 0.8, PreserveRecentTurns: 5},
	)

	result, err := s.Summarize(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.PreservedMessages) != 0 {
		t.Error("should preserve no messages for empty input")
	}
}

func TestSummarize_TooFewMessages(t *testing.T) {
	s := NewSummarizer(
		&mockSummarizerProvider{response: "summary"},
		NewEstimatingCounter(),
		SummarizationConfig{Threshold: 0.8, PreserveRecentTurns: 5},
	)

	msgs := []Message{
		{Role: RoleUser, Content: "hello"},
		{Role: RoleAssistant, Content: "hi"},
	}

	result, err := s.Summarize(context.Background(), "", msgs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.PreservedMessages) != 2 {
		t.Error("should preserve all messages when count < 2*preserveRecent")
	}
	if result.SummarizedCount != 0 {
		t.Error("nothing should be summarized")
	}
}

func TestSummarize_CompressesOlderMessages(t *testing.T) {
	s := NewSummarizer(
		&mockSummarizerProvider{response: "The user asked about Go."},
		NewEstimatingCounter(),
		SummarizationConfig{Threshold: 0.8, PreserveRecentTurns: 1},
	)

	msgs := []Message{
		{Role: RoleUser, Content: "What is Go?"},
		{Role: RoleAssistant, Content: "Go is a programming language."},
		{Role: RoleUser, Content: "How old is it?"},
		{Role: RoleAssistant, Content: "Since 2009."},
		{Role: RoleUser, Content: "Who created it?"},
		{Role: RoleAssistant, Content: "Google engineers."},
	}

	result, err := s.Summarize(context.Background(), "", msgs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.SummarizedCount != 4 {
		t.Errorf("summarized count = %d, want 4", result.SummarizedCount)
	}
	if len(result.PreservedMessages) != 2 {
		t.Errorf("preserved count = %d, want 2", len(result.PreservedMessages))
	}
	if result.Summary != "The user asked about Go." {
		t.Errorf("summary = %q", result.Summary)
	}
}

func TestSummarize_WithExistingSummary(t *testing.T) {
	s := NewSummarizer(
		&mockSummarizerProvider{response: "Extended summary including previous context."},
		NewEstimatingCounter(),
		SummarizationConfig{Threshold: 0.8, PreserveRecentTurns: 1},
	)

	msgs := []Message{
		{Role: RoleUser, Content: "Q1"},
		{Role: RoleAssistant, Content: "A1"},
		{Role: RoleUser, Content: "Q2"},
		{Role: RoleAssistant, Content: "A2"},
	}

	result, err := s.Summarize(context.Background(), "Previous chat about Go", msgs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.Summary, "Extended summary") {
		t.Errorf("summary should incorporate provider response: %q", result.Summary)
	}
}

func TestSummarize_ProviderError(t *testing.T) {
	s := NewSummarizer(
		&mockSummarizerProvider{err: errors.New("model down")},
		NewEstimatingCounter(),
		SummarizationConfig{Threshold: 0.8, PreserveRecentTurns: 1},
	)

	msgs := []Message{
		{Role: RoleUser, Content: "Q1"},
		{Role: RoleAssistant, Content: "A1"},
		{Role: RoleUser, Content: "Q2"},
		{Role: RoleAssistant, Content: "A2"},
	}

	_, err := s.Summarize(context.Background(), "", msgs)
	if err == nil {
		t.Fatal("expected error")
		return
	}
}

func TestEstimateTokens(t *testing.T) {
	msgs := []Message{
		{Role: RoleUser, Content: "hello world"},
		{Role: RoleAssistant, Content: "hi there"},
	}
	tokens := EstimateTokens(msgs)
	if tokens <= 0 {
		t.Error("token estimate should be positive")
	}
}

func TestSummarizationConfig_Defaults(t *testing.T) {
	s := NewSummarizer(
		&mockSummarizerProvider{response: "ok"},
		NewEstimatingCounter(),
		SummarizationConfig{},
	)
	if s.config.Threshold != 0.8 {
		t.Errorf("default threshold = %f, want 0.8", s.config.Threshold)
	}
	if s.config.PreserveRecentTurns != 5 {
		t.Errorf("default preserveRecent = %d, want 5", s.config.PreserveRecentTurns)
	}
}

func TestSummarize_NeverSplitsAToolRound(t *testing.T) {
	s := NewSummarizer(&mockSummarizerProvider{response: "s"}, NewEstimatingCounter(), SummarizationConfig{PreserveRecentTurns: 1})
	msgs := []Message{
		{Role: RoleUser, Content: "task"},
		{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "a", Name: "read"}, {ID: "b", Name: "read"}}},
		{Role: RoleTool, ToolCallID: "a", Content: "one"},
		{Role: RoleTool, ToolCallID: "b", Content: "two"},
	}
	result, err := s.Summarize(context.Background(), "", msgs)
	if err != nil {
		t.Fatal(err)
	}
	if result.SummarizedCount != 1 || len(result.PreservedMessages) != 3 || result.PreservedMessages[0].Role != RoleAssistant {
		t.Fatalf("result = %+v, want the whole tool round preserved", result)
	}
}

// scriptedSummarizerProvider returns one response per call and records requests.
type scriptedSummarizerProvider struct {
	responses []*ChatResponse
	requests  []*ChatRequest
}

func (p *scriptedSummarizerProvider) Chat(_ context.Context, req *ChatRequest) (*ChatResponse, error) {
	p.requests = append(p.requests, req)
	if len(p.responses) == 0 {
		return &ChatResponse{}, nil
	}
	resp := p.responses[0]
	p.responses = p.responses[1:]
	return resp, nil
}

func (p *scriptedSummarizerProvider) StreamChat(context.Context, *ChatRequest) (<-chan *ChatResponse, error) {
	return nil, errors.New("not implemented")
}
func (p *scriptedSummarizerProvider) Name() string  { return "scripted" }
func (p *scriptedSummarizerProvider) Model() string { return "scripted" }

func TestSummarize_ContinuesTruncatedSummary(t *testing.T) {
	tests := []struct {
		name      string
		responses []*ChatResponse
		want      string
		wantCalls int
	}{
		{"complete in one call", []*ChatResponse{{Content: "## Goal\nall", StopReason: StopReasonEnd}}, "## Goal\nall", 1},
		{"continued after max_tokens", []*ChatResponse{
			{Content: "## Goal\nfix ", StopReason: StopReasonMaxTokens},
			{Content: "the bug", StopReason: StopReasonEnd},
		}, "## Goal\nfix the bug", 2},
		{"continuations are bounded", []*ChatResponse{
			{Content: "a", StopReason: StopReasonMaxTokens},
			{Content: "b", StopReason: StopReasonMaxTokens},
			{Content: "c", StopReason: StopReasonMaxTokens},
			{Content: "d", StopReason: StopReasonEnd},
		}, "abc", summaryContinuations + 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &scriptedSummarizerProvider{responses: tt.responses}
			s := NewSummarizer(p, NewEstimatingCounter(), SummarizationConfig{PreserveRecentTurns: 1})
			msgs := []Message{
				{Role: RoleUser, Content: "Q1"}, {Role: RoleAssistant, Content: "A1"},
				{Role: RoleUser, Content: "Q2"}, {Role: RoleAssistant, Content: "A2"},
			}
			result, err := s.Summarize(context.Background(), "", msgs)
			if err != nil {
				t.Fatalf("Summarize: %v", err)
			}
			if result.Summary != tt.want {
				t.Errorf("summary = %q, want %q", result.Summary, tt.want)
			}
			if len(p.requests) != tt.wantCalls {
				t.Fatalf("calls = %d, want %d", len(p.requests), tt.wantCalls)
			}
			if got := p.requests[0].MaxTokens; got < summaryMinTokens {
				t.Errorf("MaxTokens = %d, want >= %d", got, summaryMinTokens)
			}
			if !strings.Contains(p.requests[0].Messages[0].Content, "## Failed approaches") {
				t.Error("summary prompt lacks the structured template")
			}
		})
	}
}

func TestSummaryBudget(t *testing.T) {
	tests := []struct{ history, want int }{
		{0, summaryMinTokens},
		{60000, 6000},
		{1_000_000, summaryMaxTokens},
	}
	for _, tt := range tests {
		if got := summaryBudget(tt.history); got != tt.want {
			t.Errorf("summaryBudget(%d) = %d, want %d", tt.history, got, tt.want)
		}
	}
}

func TestSummarizerBudgetCaps(t *testing.T) {
	tests := []struct {
		name    string
		cfg     SummarizationConfig
		history int
		want    int
	}{
		{"uncapped large history", SummarizationConfig{}, 1_000_000, summaryMaxTokens},
		{"small window caps at 1/20", SummarizationConfig{ContextLimit: 32000}, 1_000_000, 1600},
		{"model output limit", SummarizationConfig{MaxOutputTokens: KnownOutputLimit("claude-3-5-sonnet-20241022")}, 1_000_000, 8192},
		{"floor", SummarizationConfig{ContextLimit: 1000}, 0, summaryFloorTokens},
	}
	for _, tt := range tests {
		s := NewSummarizer(nil, NewEstimatingCounter(), tt.cfg)
		if got := s.budget(tt.history); got != tt.want {
			t.Errorf("%s: budget = %d, want %d", tt.name, got, tt.want)
		}
	}
	if KnownOutputLimit("claude-sonnet-5-5") != 0 || KnownOutputLimit("claude-3-haiku-20240307") != 4096 {
		t.Error("KnownOutputLimit mismatch")
	}
}

func TestSummarize_EmptySummaryIsAnError(t *testing.T) {
	p := &scriptedSummarizerProvider{responses: []*ChatResponse{{Content: "", StopReason: StopReasonMaxTokens}}}
	s := NewSummarizer(p, NewEstimatingCounter(), SummarizationConfig{PreserveRecentTurns: 1})
	msgs := []Message{{Role: RoleUser, Content: "Q1"}, {Role: RoleAssistant, Content: "A1"}, {Role: RoleUser, Content: "Q2"}, {Role: RoleAssistant, Content: "A2"}}
	if _, err := s.Summarize(context.Background(), "", msgs); err == nil {
		t.Fatal("an empty summary must not replace history")
	}
}

func TestAutomaticSummaryPrefersWholeTaskWithinBudget(t *testing.T) {
	history := []Message{
		{Role: RoleUser, Content: "earlier"}, {Role: RoleAssistant, Content: "done"},
		{Role: RoleUser, Content: strings.Repeat("implement these requirements ", 80)},
		{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "read", Name: "read"}}},
		{Role: RoleTool, ToolCallID: "read", Content: "source"},
		{Role: RoleAssistant, Content: "ready"},
	}
	for _, tc := range []struct{ limit, split int }{{8000, 2}, {256, 3}, {0, 3}} {
		s := NewSummarizer(&mockSummarizerProvider{response: "summary"}, NewEstimatingCounter(), SummarizationConfig{PreserveRecentTurns: 1, MaxPreservedTokens: tc.limit})
		result, err := s.Summarize(t.Context(), "", history)
		if err != nil || result.SummarizedCount != tc.split || len(result.PreservedMessages) != len(history)-tc.split {
			t.Fatalf("limit %d: split %d: %v", tc.limit, result.SummarizedCount, err)
		}
	}
}

func TestSummaryKeepsArtifactAndFailure(t *testing.T) {
	text := "artifact_id=abc " + strings.Repeat("試", 800) + "FAILED: 2"
	got := summaryResultExcerpt(text)
	if !strings.HasPrefix(got, "artifact_id=abc") || !strings.HasSuffix(got, "FAILED: 2") || len(got) > summaryToolTextLimit || !strings.Contains(got, "middle omitted") || strings.ToValidUTF8(got, "?") != got {
		t.Fatalf("invalid excerpt: %q", got)
	}
}
