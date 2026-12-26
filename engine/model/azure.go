package model

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
)

// AzureOpenAI implements Provider for Azure-hosted OpenAI models. Standard
// requests use the deployment-scoped Chat Completions endpoint; native
// reasoning requests use /openai/v1/responses so reasoning and tools can be
// combined without the Chat Completions API restriction.
type AzureOpenAI struct {
	config     ProviderConfig
	deployment string
	apiVersion string
	http       *httpClient
	// maxCompletionTokens is set once the deployment rejects "max_tokens"
	// (newer OpenAI models), so later requests send "max_completion_tokens"
	// directly. Deployment names are arbitrary, so this is learned from the
	// API error rather than inferred from the name.
	maxCompletionTokens atomic.Bool
	// Azure may accept the routing hint on only one of its two v1 surfaces.
	chatCacheKeyRejected      atomic.Bool
	responsesCacheKeyRejected atomic.Bool
}

// AzureConfig extends ProviderConfig with Azure-specific fields.
type AzureConfig struct {
	ProviderConfig
	Deployment string `json:"deployment"`
	APIVersion string `json:"api_version"`
}

// NewAzureOpenAI creates a new Azure OpenAI provider.
// endpoint is the Azure resource endpoint (e.g., "https://myresource.openai.azure.com").
// apiKey is the Azure API key.
// deployment is the model deployment name.
func NewAzureOpenAI(endpoint, apiKey, deployment string) *AzureOpenAI {
	return NewAzureOpenAIWithConfig(AzureConfig{
		ProviderConfig: ProviderConfig{
			APIKey:  apiKey,
			BaseURL: endpoint,
			Model:   deployment,
		},
		Deployment: deployment,
		APIVersion: "2024-10-21",
	})
}

// NewAzureOpenAIWithConfig creates an Azure OpenAI provider with full configuration.
func NewAzureOpenAIWithConfig(cfg AzureConfig) *AzureOpenAI {
	if cfg.APIVersion == "" {
		cfg.APIVersion = "2024-10-21"
	}
	headers := map[string]string{
		"api-key": cfg.APIKey,
	}
	return &AzureOpenAI{
		config:     cfg.ProviderConfig,
		deployment: cfg.Deployment,
		apiVersion: cfg.APIVersion,
		http:       newHTTPClient(cfg.BaseURL, cfg.TimeoutSec, headers, withMaxRetries(cfg.MaxRetries)),
	}
}

func (a *AzureOpenAI) Name() string  { return "azure" }
func (a *AzureOpenAI) Model() string { return a.deployment }

// usesV1API reports whether this resource's configured api-version selects
// Azure's newer unified "v1" surface (docs call the version string
// "preview") rather than the classic dated api-versions. The v1 surface
// serves every deployment from one path with the deployment name in the
// request body's "model" field; the classic surface scopes the deployment
// into the URL path itself and 404s if a "preview"-style api-version is
// sent to it, so the two must not be mixed.
func (a *AzureOpenAI) usesV1API() bool {
	return a.apiVersion == "preview"
}

func (a *AzureOpenAI) chatPath() string {
	if a.usesV1API() {
		return fmt.Sprintf("/openai/v1/chat/completions?api-version=%s", a.apiVersion)
	}
	return fmt.Sprintf("/openai/deployments/%s/chat/completions?api-version=%s", a.deployment, a.apiVersion)
}

func (a *AzureOpenAI) responsesPath() string { return "/openai/v1/responses" }

func (a *AzureOpenAI) usesResponsesAPI(req *ChatRequest) bool {
	return req != nil && nativeReasoningEnabled(req.Reasoning)
}

func azureReasoningToolConflict(status int, body string, req *ChatRequest) bool {
	return status == http.StatusBadRequest && req != nil && len(req.Tools) > 0 &&
		strings.Contains(strings.ToLower(body), "function tools with reasoning_effort are not supported")
}

// Only an explicit parameter rejection indicates a missing capability. A bad
// key value or an unrelated validation error must not disable future routing.
func azureCacheKeyRejected(status int, body string) bool {
	if status != http.StatusBadRequest {
		return false
	}
	var envelope struct {
		Error responsesAPIError `json:"error"`
	}
	message := body
	if json.Unmarshal([]byte(body), &envelope) == nil {
		e := envelope.Error
		if e.Param != "" && e.Param != "prompt_cache_key" {
			return false
		}
		if e.Param == "prompt_cache_key" && (e.Code == "unsupported_parameter" || e.Code == "unknown_parameter") {
			return true
		}
		message = e.Message
	}
	// Some deployments only return a message. Match the whole parameter
	// name, not a similarly named option or an unsupported value.
	words := strings.FieldsFunc(strings.ToLower(message), func(r rune) bool {
		return strings.ContainsRune(" \t\n'\"`:.,", r)
	})
	message = " " + strings.Join(words, " ") + " "
	for _, phrase := range []string{
		"unsupported parameter prompt_cache_key", "unknown parameter prompt_cache_key",
		"unrecognized request argument supplied prompt_cache_key", "unrecognized parameter prompt_cache_key",
		"prompt_cache_key is not supported", "prompt_cache_key is unsupported",
		"prompt_cache_key not supported", "does not support prompt_cache_key",
	} {
		if strings.Contains(message, " "+phrase+" ") {
			return true
		}
	}
	return false
}

// chatRequest returns the rejection flag for the selected surface, or nil
// for dated Chat Completions, which never receives a routing key.
func (a *AzureOpenAI) chatRequest(req *ChatRequest, stream, responses bool) (path string, body map[string]any, rejected *atomic.Bool) {
	if responses {
		return a.responsesPath(), buildResponsesRequestBody(req, a.deployment, stream), &a.responsesCacheKeyRejected
	}
	body = buildOpenAIRequestBody(req, a.deployment, stream)
	if stream {
		// Request the final, choices-free usage chunk.
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	if a.maxCompletionTokens.Load() {
		useMaxCompletionTokens(body)
	}
	if a.usesV1API() {
		return a.chatPath(), body, &a.chatCacheKeyRejected
	}
	delete(body, "model") // classic surface uses the deployment name in the URL
	return a.chatPath(), body, nil
}

// postChat negotiates Azure's API surface and supported parameters before
// either decoder starts consuming a successful response.
func (a *AzureOpenAI) postChat(ctx context.Context, req *ChatRequest, stream bool) (*http.Response, bool, error) {
	post := a.http.post
	if stream {
		post = a.http.postStream
	}
	responses := a.usesResponsesAPI(req)
	path, body, rejected := a.chatRequest(req, stream, responses)
	for {
		if rejected != nil {
			if rejected.Load() {
				delete(body, "prompt_cache_key")
			} else {
				setOpenAIPromptCacheKey(body, req)
			}
		}
		resp, err := post(ctx, path, body)
		if err != nil || resp.StatusCode == http.StatusOK {
			return resp, responses, err
		}
		errMsg := readErrorBody(resp)
		drainAndClose(resp.Body)
		errBody := strings.TrimPrefix(errMsg, resp.Status+": ")
		if rejected != nil && body["prompt_cache_key"] != nil && azureCacheKeyRejected(resp.StatusCode, errBody) {
			rejected.Store(true)
			continue
		}
		if !responses && azureReasoningToolConflict(resp.StatusCode, errMsg, req) {
			responses = true
			path, body, rejected = a.chatRequest(req, stream, responses)
			continue
		}
		if !responses && maxTokensParamRejected(resp.StatusCode, errMsg) && useMaxCompletionTokens(body) {
			a.maxCompletionTokens.Store(true)
			continue
		}
		return nil, responses, fmt.Errorf("%s", errMsg)
	}
}

func (a *AzureOpenAI) Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
	resp, responses, err := a.postChat(ctx, req, false)
	if err != nil {
		if responses {
			return nil, fmt.Errorf("azure openai responses: %w", err)
		}
		return nil, fmt.Errorf("azure openai chat: %w", err)
	}
	defer drainAndClose(resp.Body)
	if responses {
		var raw responsesAPIResponse
		if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
			return nil, fmt.Errorf("azure openai responses decode: %w", err)
		}
		if err := responsesError(&raw); err != nil {
			return nil, fmt.Errorf("azure openai responses: %w", err)
		}
		return convertResponsesResponse(&raw), nil
	}
	var oaiResp openAIChatResponse
	if err := json.NewDecoder(resp.Body).Decode(&oaiResp); err != nil {
		return nil, fmt.Errorf("azure openai chat decode: %w", err)
	}
	return convertOpenAIResponse(&oaiResp), nil
}

func (a *AzureOpenAI) StreamChat(ctx context.Context, req *ChatRequest) (<-chan *ChatResponse, error) {
	resp, responsesMode, err := a.postChat(ctx, req, true)
	if err != nil {
		return nil, fmt.Errorf("azure openai stream: %w", err)
	}

	ch := make(chan *ChatResponse, 64)
	go func() {
		defer resp.Body.Close()
		defer close(ch)
		if responsesMode {
			readResponsesSSEStream(ctx, resp, ch)
			return
		}
		readOpenAISSEStream(ctx, resp, ch)
	}()
	return ch, nil
}
