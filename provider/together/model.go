// Package together calls the Together chat completions API and compatible
// endpoints that support structured function calls and multimodal messages.
package together

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/profile"
)

type Model struct {
	Name       string
	APIKey     string
	BaseURL    string // Defaults to the Together v1 API.
	HTTPClient *http.Client
}

// Options are per-request settings read from engine.Request.Options. Zero
// values are not sent, leaving Together's defaults.
type Options struct {
	Temperature     *float64
	ReasoningEffort string // For example "low", "medium" or "high".
	MaxTokens       int
	Reasoning       *bool // Toggles thinking on hybrid models.
}

const togetherBaseURL = "https://api.together.xyz/v1"

// ResolveBaseURL selects the Chat Completions API base for a host credential
// reference. An explicit base supports gateways and self-hosted models.
func ResolveBaseURL(provider, baseURL, keyEnv string) (string, error) {
	switch provider {
	case "", "together", "openai-compatible":
	default:
		return "", fmt.Errorf("unsupported provider %q", provider)
	}
	if baseURL != "" {
		return baseURL, nil
	}

	var endpoint string
	switch keyEnv {
	case "TOGETHER_API_KEY":
		return togetherBaseURL, nil
	case "OPENAI_API_KEY":
		endpoint = "https://api.openai.com/v1"
	case "GEMINI_API_KEY":
		endpoint = "https://generativelanguage.googleapis.com/v1beta/openai"
	case "ANTHROPIC_API_KEY":
		endpoint = "https://api.anthropic.com/v1"
	default:
		if provider == "together" || (provider == "" && keyEnv == "") {
			return togetherBaseURL, nil
		}
		return "", fmt.Errorf("set base_url or use a recognized api_key_env")
	}
	if provider == "together" {
		return "", fmt.Errorf("provider %q conflicts with api_key_env %q", provider, keyEnv)
	}
	return endpoint, nil
}

// ChatCompletionsURL returns the request URL for this model.
func (m Model) ChatCompletionsURL() string {
	base := m.BaseURL
	if base == "" {
		base = togetherBaseURL
	}
	return strings.TrimRight(base, "/") + "/chat/completions"
}

// Complete posts an encoded chat completion request. Callers that already
// have provider-native history and sampling parameters can send them intact.
func (m Model) Complete(ctx context.Context, body []byte) ([]byte, error) {
	url := m.ChatCompletionsURL()
	client := m.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 90 * time.Second}
	}
	// A logical completion may make several provider calls. Bind the scope to
	// one actual HTTP attempt, including consumption of its response.
	type response struct {
		data  []byte
		retry bool
	}
	send := profile.NewRecordedFunction("model.attempt", func(ctx context.Context, req *http.Request) (response, error) {
		recording := profile.Recording(ctx)
		if recording || profile.Recording(req.Context()) {
			req = req.WithContext(ctx)
		}
		resp, err := client.Do(req)
		if err != nil {
			return response{retry: true}, err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return response{retry: true}, err
		}
		if recording {
			var reply struct {
				Usage struct {
					Input  *int64 `json:"prompt_tokens"`
					Output *int64 `json:"completion_tokens"`
				} `json:"usage"`
			}
			if json.Unmarshal(data, &reply) == nil {
				profile.SetUsage(ctx, reply.Usage.Input, reply.Usage.Output)
			}
		}
		if resp.StatusCode == http.StatusOK {
			return response{data: data}, nil
		}
		retry := resp.StatusCode == 429 || resp.StatusCode == 500 || resp.StatusCode == 502 || resp.StatusCode == 503
		return response{retry: retry}, fmt.Errorf("chat completions returned HTTP %d: %s", resp.StatusCode, data)
	})
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		if m.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+m.APIKey)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := send.Call(ctx, req)
		if err == nil {
			return resp.data, nil
		}
		if !resp.retry || attempt == 3 {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second << attempt):
		}
	}
}

type functionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type toolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function functionCall `json:"function"`
}

type message struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  []toolCall      `json:"tool_calls,omitempty"`
}

func (m Model) Generate(ctx context.Context, req engine.Request) ([]engine.Block, error) {
	messages, err := messagesFor(req)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"model": m.Name, "messages": messages}
	opts, _ := req.Options.(Options)
	if opts.Temperature != nil {
		payload["temperature"] = *opts.Temperature
	}
	if opts.ReasoningEffort != "" {
		payload["reasoning_effort"] = opts.ReasoningEffort
	}
	if opts.MaxTokens > 0 {
		payload["max_tokens"] = opts.MaxTokens
	}
	if opts.Reasoning != nil {
		payload["reasoning"] = map[string]bool{"enabled": *opts.Reasoning}
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, tool := range req.Tools {
			function := map[string]any{"name": tool.Name, "description": tool.Description}
			if len(tool.InputSchema) > 0 {
				function["parameters"] = tool.InputSchema
			}
			tools = append(tools, map[string]any{"type": "function", "function": function})
		}
		payload["tools"] = tools
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	data, err := m.Complete(ctx, body)
	if err != nil {
		return nil, err
	}
	var result struct {
		Choices []struct {
			Message struct {
				message
				Audio  json.RawMessage
				Images []contentPart
			}
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, err
	}
	if len(result.Choices) == 0 {
		return nil, fmt.Errorf("chat completions returned no choices")
	}
	reply := result.Choices[0].Message
	if len(reply.Audio) > 0 && string(reply.Audio) != "null" {
		return nil, fmt.Errorf("unsupported chat completion attachment outside message.content")
	}
	blocks, err := DecodeAssistantContent(reply.Content)
	if err != nil {
		return nil, err
	}
	for _, image := range reply.Images {
		if image.Type != "image_url" {
			return nil, fmt.Errorf("unsupported chat completion image type %q", image.Type)
		}
		b, err := image.block()
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, b)
	}
	for _, call := range reply.ToolCalls {
		blocks = append(blocks, engine.Block{Type: "tool_use", ID: call.ID, Name: call.Function.Name, Input: json.RawMessage(call.Function.Arguments)})
	}
	return blocks, nil
}
