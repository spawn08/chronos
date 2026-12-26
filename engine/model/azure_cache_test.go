package model

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

const (
	azureChatV1      = "/openai/v1/chat/completions"
	azureResponses   = "/openai/v1/responses"
	azureClassic     = "/openai/deployments/d/chat/completions"
	cacheUnsupported = `{"error":{"param":"prompt_cache_key","code":"unsupported_parameter"}}`
)

type azureCacheAttempt struct {
	path    string
	key     bool
	failure string
}

type azureCacheTransport struct {
	t    *testing.T
	want []azureCacheAttempt
}

func (tr *azureCacheTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	if len(tr.want) == 0 {
		return nil, fmt.Errorf("unexpected extra request to %s", r.URL.Path)
	}
	want := tr.want[0]
	tr.want = tr.want[1:]
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("decode request: %w", err)
	}
	key, present := body["prompt_cache_key"]
	if r.URL.Path != want.path || present != want.key || (present && key != "chronos-abc") {
		tr.t.Errorf("path=%s key=%v, want path=%s keyed=%v", r.URL.Path, key, want.path, want.key)
	}
	status := http.StatusOK
	payload := `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
	if want.failure != "" {
		status, payload = http.StatusBadRequest, want.failure
	} else if want.path == azureResponses {
		payload = `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}`
		if body["stream"] == true {
			payload = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\ndata: {\"type\":\"response.completed\",\"response\":" + payload + "}\n\ndata: [DONE]\n\n"
		}
	} else if body["stream"] == true {
		payload = "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	}
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader(payload))}, nil
}

func azureCacheProvider(t *testing.T, version string, attempts ...azureCacheAttempt) *AzureOpenAI {
	t.Helper()
	p := NewAzureOpenAIWithConfig(AzureConfig{ProviderConfig: ProviderConfig{BaseURL: "https://example.invalid"}, Deployment: "d", APIVersion: version})
	tr := &azureCacheTransport{t: t, want: attempts}
	p.http.client.Transport, p.http.streamClient.Transport = tr, tr
	t.Cleanup(func() {
		if len(tr.want) != 0 {
			t.Errorf("missing requests: %+v", tr.want)
		}
	})
	return p
}

func callAzureCache(t *testing.T, p *AzureOpenAI, req *ChatRequest, stream bool) error {
	t.Helper()
	var resp *ChatResponse
	var err error
	if stream {
		ch, streamErr := p.StreamChat(t.Context(), req)
		if streamErr != nil {
			return streamErr
		}
		resp, err = AggregateStream(t.Context(), ch)
	} else {
		resp, err = p.Chat(t.Context(), req)
	}
	if err == nil && resp.Content != "ok" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	return err
}

func TestAzurePromptCacheRouting(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			version, path string
		}{
			{"2024-12-01-preview", azureClassic},
			{"preview", azureChatV1},
			{"2024-10-21", azureResponses},
		} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.path, stream), func(t *testing.T) {
				p := azureCacheProvider(t, tc.version,
					azureCacheAttempt{path: tc.path, key: tc.path != azureClassic},
					azureCacheAttempt{path: tc.path}, azureCacheAttempt{path: tc.path})
				req := &ChatRequest{CacheKey: "chronos-abc"}
				if tc.path == azureResponses {
					req.Reasoning = &ReasoningConfig{Enabled: true, Effort: "high"}
				}
				if err := callAzureCache(t, p, req, stream); err != nil {
					t.Fatal(err)
				}
				req.DisablePromptCache = true
				if err := callAzureCache(t, p, req, stream); err != nil {
					t.Fatal(err)
				}
				req.DisablePromptCache, req.CacheKey = false, ""
				if err := callAzureCache(t, p, req, stream); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestAzurePromptCacheFallback(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, path := range []string{azureChatV1, azureResponses} {
			t.Run(fmt.Sprintf("%s/stream=%v", path, stream), func(t *testing.T) {
				other := azureResponses
				rejection := cacheUnsupported
				if path == azureResponses {
					other = azureChatV1
					rejection = `{"error":{"message":"Unrecognized request argument supplied: prompt_cache_key"}}`
				}
				p := azureCacheProvider(t, "preview",
					azureCacheAttempt{path, true, rejection}, azureCacheAttempt{path: path},
					azureCacheAttempt{path: path}, azureCacheAttempt{other, true, ""})
				req := &ChatRequest{CacheKey: "chronos-abc", Reasoning: &ReasoningConfig{Enabled: path == azureResponses}}
				if err := callAzureCache(t, p, req, stream); err != nil {
					t.Fatal(err)
				}
				// Remember a rejection across streaming modes, but not across APIs.
				if err := callAzureCache(t, p, req, !stream); err != nil {
					t.Fatal(err)
				}
				req.Reasoning.Enabled = !req.Reasoning.Enabled
				if err := callAzureCache(t, p, req, stream); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestAzurePromptCacheErrorHandling(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			p := azureCacheProvider(t, "preview",
				azureCacheAttempt{azureChatV1, true, `{"error":{"param":"temperature","code":"unsupported_parameter"}}`},
				azureCacheAttempt{azureChatV1, true, `{"error":{"message":"Invalid value for prompt_cache_key"}}`},
				azureCacheAttempt{azureChatV1, true, cacheUnsupported}, azureCacheAttempt{azureChatV1, false, cacheUnsupported})
			for i := range 3 {
				if err := callAzureCache(t, p, &ChatRequest{CacheKey: "chronos-abc"}, stream); err == nil || !strings.Contains(err.Error(), "Bad Request") {
					t.Fatalf("call %d: %v", i, err)
				}
			}
		})
	}
}

func TestAzureCacheKeyRejectionSpecificity(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{400, `{"error":{"message":"Unsupported parameter: 'prompt_cache_key'."}}`, true},
		{400, "'prompt_cache_key' is not supported with this model", true},
		{400, `{"error":{"message":"Unsupported parameter: 'prompt_cache_key_other'."}}`, false},
		{400, `{"error":{"param":"prompt_cache_key","code":"invalid_value"}}`, false},
		{401, cacheUnsupported, false},
		{500, cacheUnsupported, false},
	} {
		if got := azureCacheKeyRejected(tc.status, tc.body); got != tc.want {
			t.Errorf("status %d body %s: rejected=%v, want %v", tc.status, tc.body, got, tc.want)
		}
	}
}

func TestAzurePromptCacheOnResponsesSwitch(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			p := azureCacheProvider(t, "preview",
				azureCacheAttempt{azureChatV1, true, cacheUnsupported},
				azureCacheAttempt{azureChatV1, false, `{"error":{"message":"Function tools with reasoning_effort are not supported"}}`},
				azureCacheAttempt{azureResponses, true, ""})
			req := &ChatRequest{CacheKey: "chronos-abc", Tools: []ToolDefinition{{Type: "function", Function: FunctionDef{Name: "lookup"}}}}
			if err := callAzureCache(t, p, req, stream); err != nil {
				t.Fatal(err)
			}
		})
	}
}
