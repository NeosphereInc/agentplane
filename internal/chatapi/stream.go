package chatapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

func beginStream(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_ = http.NewResponseController(w).Flush()
}

func event(w http.ResponseWriter, data []byte) error {
	if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

func relayStream(ctx context.Context, w http.ResponseWriter, source io.Reader, id string) error {
	beginStream(w)
	lines := bufio.NewReader(source)
	var data []string
	for {
		line, err := lines.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(line[5:], " "))
		}
		if (line == "" || err != nil) && len(data) > 0 {
			payload := strings.Join(data, "\n")
			data = nil
			if strings.TrimSpace(payload) == "[DONE]" {
				return event(w, []byte("[DONE]"))
			}
			var chunk object
			err := json.Unmarshal([]byte(payload), &chunk)
			if err == nil {
				recordUsage(ctx, chunk["usage"])
			}
			if err != nil || chunk["choices"] == nil || chunk["error"] != nil {
				_ = event(w, []byte(`{"error":{"type":"api_error","message":"Invalid or failed upstream stream."}}`))
				_ = event(w, []byte("[DONE]"))
				return errors.New("invalid upstream stream")
			}
			chunk["model"] = raw(id)
			if err := event(w, raw(chunk)); err != nil {
				return err
			}
		}
		if err != nil {
			_ = event(w, []byte(`{"error":{"type":"api_error","message":"Upstream stream ended before completion."}}`))
			_ = event(w, []byte("[DONE]"))
			return err
		}
	}
}

func bufferedStream(w http.ResponseWriter, result object, choice, message object, includeUsage bool) error {
	beginStream(w)
	chunk := object{
		"id": result["id"], "model": result["model"], "created": result["created"],
		"object": raw("chat.completion.chunk"),
	}
	delta := object{"role": raw("assistant")}
	for _, key := range []string{"content", "content_parts", "audio", "images", "refusal"} {
		if message[key] != nil {
			delta[key] = message[key]
		}
	}
	chunk["choices"] = raw([]any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}})
	if err := event(w, raw(chunk)); err != nil {
		return err
	}
	chunk["choices"] = raw([]any{map[string]any{"index": 0, "delta": object{}, "finish_reason": choice["finish_reason"]}})
	if err := event(w, raw(chunk)); err != nil {
		return err
	}
	if includeUsage && (result["usage"] != nil || result["usage_per_call"] != nil) {
		chunk["choices"] = raw([]any{})
		for _, key := range []string{"usage", "usage_per_call"} {
			if result[key] != nil {
				chunk[key] = result[key]
			}
		}
		if err := event(w, raw(chunk)); err != nil {
			return err
		}
	}
	return event(w, []byte("[DONE]"))
}
