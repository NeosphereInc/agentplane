package chatapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/profile"
	"github.com/NeosphereInc/agentplane/provider/together"
)

type localCall struct {
	id   string
	name string
	args string
}

func (localCall) BlockType() string { return "tool_use" }

type wireCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// managedTools holds the server's fixed registrations. A schema error is returned
// only when a request actually asks the server to manage its tools.
type managedTools struct {
	byName      map[string]profile.RecordedFunction[json.RawMessage, engine.ToolResult]
	definitions json.RawMessage
	err         error
}

func bindManagedTools(tools []engine.Tool) (*managedTools, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	byName := make(map[string]profile.RecordedFunction[json.RawMessage, engine.ToolResult], len(tools))
	defs := make([]any, 0, len(tools))
	for _, t := range tools {
		if _, exists := byName[t.Name]; exists {
			return nil, fmt.Errorf("duplicate tool name %q", t.Name)
		}
		parameters := t.InputSchema
		if len(parameters) == 0 {
			parameters = json.RawMessage(`{"type":"object"}`)
		}
		defs = append(defs, map[string]any{"type": "function", "function": map[string]any{
			"name": t.Name, "description": t.Description, "parameters": parameters,
		}})
		byName[t.Name] = t.Bind()
	}
	encoded, err := json.Marshal(defs)
	if err != nil {
		return &managedTools{err: requestError{500, "Configured tool has an invalid schema."}}, nil
	}
	return &managedTools{byName: byName, definitions: encoded}, nil
}

// managed executes only server-owned tool calls. The caller supplies the
// complete transcript for this request; subsequent calls start from scratch.
func (s *server) managed(ctx context.Context, w http.ResponseWriter, body object, messages []json.RawMessage, streaming bool) (bool, error) {
	var n int
	if body["n"] != nil && (json.Unmarshal(body["n"], &n) != nil || n != 1) {
		return false, requestError{400, "Configured tools require n=1."}
	}
	var options struct {
		IncludeUsage bool `json:"include_usage"`
	}
	if body["stream_options"] != nil && json.Unmarshal(body["stream_options"], &options) != nil {
		return false, requestError{400, "Invalid stream_options."}
	}
	body["stream"] = raw(false)
	delete(body, "stream_options")
	if s.tools.err != nil {
		return false, s.tools.err
	}
	body["tools"] = s.tools.definitions
	var result, choice, message object
	var output []json.RawMessage
	var rounds int
	var usages []json.RawMessage
	next := func(ctx context.Context, results []json.RawMessage) ([]localCall, error) {
		if len(results) != 0 {
			messages = append(messages, results...)
			// A choice forced on the initial request has now been satisfied.
			delete(body, "tool_choice")
		}
		rounds++
		body["messages"] = raw(messages)
		var err error
		result, err = s.jsonAttempt.Call(ctx, body)
		if err != nil {
			return nil, err
		}
		usages = append(usages, result["usage"])
		// Each upstream completion is independent, even when optional fields disappear.
		choice, message = nil, nil
		var choices []object
		if json.Unmarshal(result["choices"], &choices) != nil ||
			len(choices) != 1 || json.Unmarshal(choices[0]["message"], &message) != nil || message == nil {
			return nil, errors.New("invalid upstream completion")
		}
		choice = choices[0]
		var calls []wireCall
		if data := message["tool_calls"]; data != nil && json.Unmarshal(data, &calls) != nil {
			return nil, errors.New("invalid upstream tool_calls")
		}
		if len(calls) == 0 {
			return nil, nil
		}
		// A tool is eligible only if its results can go back to the model.
		if rounds == 32 {
			return nil, managedError("Configured tools reached the 32-round limit.")
		}
		parts, err := messageParts(message)
		if err != nil {
			return nil, err
		}
		output = append(output, parts...)
		messages = append(messages, choice["message"])
		requests := make([]localCall, 0, len(calls))
		for _, call := range calls {
			if call.Type != "function" || call.ID == "" || call.Function.Name == "" {
				return nil, errors.New("invalid upstream function call")
			}
			requests = append(requests, localCall{call.ID, call.Function.Name, call.Function.Arguments})
		}
		return requests, nil
	}
	callTool := func(ctx context.Context, call localCall) (json.RawMessage, error) {
		tool, known := s.tools.byName[call.name]
		var feedback engine.ToolResult
		var err error
		switch {
		case !json.Valid([]byte(call.args)):
			err = errors.New("invalid tool arguments")
		case !known:
			err = errors.New("unknown configured tool")
		default:
			feedback, err = tool.Call(ctx, json.RawMessage(call.args))
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var texts []string
		for _, b := range feedback.Content {
			if b.Type != "text" {
				return nil, managedError("The configured upstream accepts only text feedback in tool messages.")
			}
			texts = append(texts, b.Text)
		}
		if err != nil && len(texts) == 0 {
			texts = append(texts, "Tool failed.")
		}
		for _, b := range feedback.Output {
			part, err := publicPart(b)
			if err != nil {
				return nil, err
			}
			output = append(output, part)
		}
		return raw(map[string]string{"role": "tool", "tool_call_id": call.id, "content": strings.Join(texts, "\n")}), nil
	}
	if err := engine.RunTurn(ctx, next, callTool, func(context.Context, localCall) error { return nil }); err != nil {
		return false, err
	}
	result["model"] = raw(s.id)
	result["usage"], result["usage_per_call"] = managedUsage(usages)
	// Upstream extensions can contain internal traces. This response summarizes
	// a managed turn; forward only public completion and assistant fields.
	for key, value := range result {
		switch key {
		case "id", "object", "created", "model", "choices", "service_tier", "system_fingerprint":
		case "usage", "usage_per_call":
			if value == nil {
				delete(result, key)
			}
		default:
			delete(result, key)
		}
	}
	for key := range choice {
		switch key {
		case "index", "finish_reason", "message", "logprobs":
		default:
			delete(choice, key)
		}
	}
	for key := range message {
		switch key {
		case "role", "content", "audio", "images", "refusal", "annotations":
		default:
			delete(message, key)
		}
	}
	parts, err := messageParts(message)
	if err != nil {
		return false, err
	}
	output = append(output, parts...)
	var texts []string
	for _, part := range output {
		var p struct{ Type, Text string }
		_ = json.Unmarshal(part, &p)
		if p.Type == "text" {
			texts = append(texts, p.Text)
		}
	}
	projected := raw(strings.Join(texts, "\n"))
	if string(projected) != string(message["content"]) {
		delete(choice, "logprobs") // Token positions refer to the unassembled text.
	}
	if len(output) != 0 || (message["content"] != nil && string(message["content"]) != "null") {
		message["content"] = projected
	}
	if len(texts) != len(output) {
		message["content_parts"] = raw(output)
	}
	choice["message"] = raw(message)
	result["choices"] = raw([]object{choice})
	if streaming {
		return true, bufferedStream(w, result, choice, message, options.IncludeUsage)
	}
	return true, writeJSON(w, 200, result)
}

// managedUsage reports the usage of a managed request from each upstream
// call's raw usage. A single call's usage is forwarded unchanged. Otherwise
// usage sums every number that all calls reported at the same path, so a
// caller never sees an undercount. When anything reported was left out,
// perCall lists every call's raw usage, with null for a call that had none.
func managedUsage(calls []json.RawMessage) (usage, perCall json.RawMessage) {
	if len(calls) == 1 {
		return calls[0], nil
	}
	values := make([]any, len(calls))
	var reported bool
	for i, b := range calls {
		decoder := json.NewDecoder(bytes.NewReader(b))
		decoder.UseNumber()
		if decoder.Decode(&values[i]) == nil && values[i] != nil {
			reported = true
		}
	}
	if !reported {
		return nil, nil
	}
	sum, complete := sumUsage(values)
	if sum != nil {
		usage = raw(sum)
	}
	if !complete {
		perCall = raw(calls)
	}
	return usage, perCall
}

// sumUsage adds the values every call reported at one usage path: numbers, or
// objects summed field by field. A path that is null in every call reports
// nothing. It reports whether nothing was left out.
func sumUsage(values []any) (any, bool) {
	switch values[0].(type) {
	case nil:
		for _, v := range values {
			if v != nil {
				return nil, false
			}
		}
		return nil, true
	case json.Number:
		var sum float64
		for _, v := range values {
			n, ok := v.(json.Number)
			if !ok {
				return nil, false
			}
			f, err := n.Float64()
			if err != nil {
				return nil, false
			}
			sum += f
		}
		if math.IsInf(sum, 0) {
			return nil, false // raw() panics on Inf.
		}
		return sum, true
	case map[string]any:
		reports := map[string]int{}
		for _, v := range values {
			fields, ok := v.(map[string]any)
			if !ok {
				return nil, false
			}
			for key := range fields {
				reports[key]++
			}
		}
		sum, complete := map[string]any{}, true
		for key, n := range reports {
			if n < len(values) {
				complete = false
				continue
			}
			field := make([]any, len(values))
			for i, v := range values {
				field[i] = v.(map[string]any)[key]
			}
			s, ok := sumUsage(field)
			complete = complete && ok
			if s != nil {
				sum[key] = s
			}
		}
		if len(sum) == 0 {
			return nil, complete
		}
		return sum, complete
	}
	return nil, false
}

func publicPart(b engine.Block) (json.RawMessage, error) {
	switch b.Type {
	case "text":
		return raw(map[string]string{"type": "text", "text": b.Text}), nil
	case "image", "audio", "video":
		url := b.URI
		if len(b.Data) > 0 {
			if url != "" || b.MIMEType == "" {
				return nil, errors.New("invalid tool media")
			}
			encoded := base64.StdEncoding.EncodeToString(b.Data)
			if b.Type == "audio" && b.MIMEType == "audio/wav" {
				return raw(map[string]any{"type": "input_audio", "input_audio": map[string]string{"format": "wav", "data": encoded}}), nil
			}
			url = "data:" + b.MIMEType + ";base64," + encoded
		}
		if url == "" {
			return nil, errors.New("missing tool media")
		}
		kind := b.Type + "_url"
		return raw(map[string]any{"type": kind, kind: map[string]string{"url": url}}), nil
	default:
		return nil, fmt.Errorf("invalid tool output type %q", b.Type)
	}
}

func messageParts(msg object) ([]json.RawMessage, error) {
	blocks, err := together.DecodeAssistantContent(msg["content"])
	if err != nil {
		return nil, err
	}
	var parts []json.RawMessage
	for _, b := range blocks {
		p, err := publicPart(b)
		if err != nil {
			return nil, err
		}
		parts = append(parts, p)
	}
	if images := msg["images"]; images != nil && string(images) != "null" {
		blocks, err := together.DecodeAssistantContent(images)
		if err != nil {
			return nil, err
		}
		var imageParts []json.RawMessage
		for _, b := range blocks {
			if b.Type != "image" {
				return nil, errors.New("invalid assistant images")
			}
			p, err := publicPart(b)
			if err != nil {
				return nil, err
			}
			imageParts = append(imageParts, p)
		}
		msg["images"] = raw(imageParts)
		parts = append(parts, imageParts...)
	}
	if data := msg["audio"]; data != nil && string(data) != "null" {
		// The native audio result specifies no encoding. Preserve its documented
		// public fields instead of guessing a MIME type or resolving the audio ID.
		var audio struct {
			ID         string `json:"id,omitempty"`
			Data       string `json:"data,omitempty"`
			Transcript string `json:"transcript,omitempty"`
			ExpiresAt  *int64 `json:"expires_at,omitempty"`
		}
		if err := json.Unmarshal(data, &audio); err != nil || (audio.ID == "" && audio.Data == "" && audio.Transcript == "") {
			return nil, managedError("The upstream assistant returned an invalid native audio object.")
		}
		msg["audio"] = raw(audio)
		parts = append(parts, raw(map[string]any{"type": "audio", "audio": audio}))
	}
	return parts, nil
}
