// Package chatapi serves a configured local agent through Chat Completions.
package chatapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/profile"
	"github.com/NeosphereInc/agentplane/provider/together"
)

type object = map[string]json.RawMessage

type server struct {
	id            string
	model         together.Model
	instructions  string
	origins       []string
	tools         *managedTools
	client        http.Client
	completion    profile.RecordedFunction[completionRequest, bool]
	jsonAttempt   profile.RecordedFunction[object, object]
	streamAttempt profile.RecordedFunction[streamRequest, bool]
}

// New fails if two tools share a name. An invalid tool schema is reported only
// by requests that ask the server to manage its tools. Browsers may call it
// from the same origin or from one of origins.
func New(id string, model together.Model, instructions string, tools []engine.Tool, origins []string) (http.Handler, error) {
	managed, err := bindManagedTools(tools)
	if err != nil {
		return nil, err
	}
	s := &server{id: id, model: model, instructions: instructions, origins: origins, tools: managed}
	if model.HTTPClient != nil {
		s.client = *model.HTTPClient
	}
	s.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	s.completion = profile.NewRecordedFunction("agent.request", s.runCompletion)
	s.jsonAttempt = profile.NewRecordedFunction("model.attempt", s.readCompletion)
	s.streamAttempt = profile.NewRecordedFunction("model.attempt", s.streamCompletion)
	return s, nil
}

// LoopbackRequest checks the TCP peer and Host independently. Proxy headers
// do not grant access to a locally served agent.
func LoopbackRequest(r *http.Request) bool {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	return err == nil && peer.Addr().Unmap().IsLoopback() && LoopbackHost(r.Host)
}

// LoopbackHost restricts both the chat and operator routes to local hostnames.
func LoopbackHost(host string) bool {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	ip, _ := netip.ParseAddr(strings.Trim(host, "[]"))
	return strings.EqualFold(host, "localhost") || ip.IsLoopback()
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !LoopbackHost(r.Host) {
		writeError(w, http.StatusForbidden, "Use a loopback host.")
		return
	}
	origin := r.Header.Get("Origin")
	if origin != "" {
		w.Header().Add("Vary", "Origin")
		if origin != "http://"+r.Host && !slices.Contains(s.origins, origin) {
			writeError(w, http.StatusForbidden, "Browser origin is not allowed.")
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", origin)
		if w.Header().Get("X-Trace-ID") != "" {
			w.Header().Set("Access-Control-Expose-Headers", "X-Trace-ID")
		}
	}
	var method string
	switch r.URL.Path {
	case "/v1/models":
		method = http.MethodGet
	case "/v1/chat/completions":
		method = http.MethodPost
	default:
		writeError(w, http.StatusNotFound, "Unknown endpoint.")
		return
	}
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Methods", method+", OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", r.Header.Get("Access-Control-Request-Headers"))
		w.Header().Add("Vary", "Access-Control-Request-Headers")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != method {
		w.Header().Set("Allow", method+", OPTIONS")
		writeError(w, http.StatusMethodNotAllowed, "Unsupported method.")
		return
	}
	if method == http.MethodGet {
		writeJSON(w, 200, map[string]any{"object": "list", "data": []any{map[string]any{
			"id": s.id, "object": "model", "created": 0, "owned_by": "local",
		}}})
		return
	}
	s.complete(w, r)
}

func (s *server) complete(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<20))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "Request exceeds 64 MiB.")
		return
	}
	var body object
	var model string
	var messages []json.RawMessage
	var streaming bool
	if err != nil || json.Unmarshal(data, &body) != nil ||
		json.Unmarshal(body["model"], &model) != nil || model == "" ||
		json.Unmarshal(body["messages"], &messages) != nil || len(messages) == 0 ||
		(body["stream"] != nil && json.Unmarshal(body["stream"], &streaming) != nil) {
		writeError(w, 400, "Provide a model, a nonempty messages array and a boolean stream option.")
		return
	}
	if model != s.id {
		writeError(w, 404, "Unknown model; use GET /v1/models.")
		return
	}
	started, err := s.completion.Call(r.Context(), completionRequest{w, body, messages, streaming})
	if err != nil && !started {
		replyError(w, err)
	}
}

type completionRequest struct {
	writer    http.ResponseWriter
	body      object
	messages  []json.RawMessage
	streaming bool
}

func (s *server) runCompletion(ctx context.Context, req completionRequest) (bool, error) {
	w, body, messages := req.writer, req.body, req.messages
	body["model"] = raw(s.model.Name)
	if s.instructions != "" {
		messages = append([]json.RawMessage{raw(map[string]string{"role": "system", "content": s.instructions})}, messages...)
		body["messages"] = raw(messages)
	}
	if s.tools != nil && body["tools"] == nil && body["functions"] == nil {
		return s.managed(ctx, w, body, messages, req.streaming)
	}
	if req.streaming {
		return s.streamAttempt.Call(ctx, streamRequest{body, w})
	}
	result, err := s.jsonAttempt.Call(ctx, body)
	if err != nil {
		return false, err
	}
	result["model"] = raw(s.id)
	return true, writeJSON(w, http.StatusOK, result)
}

func (s *server) readCompletion(ctx context.Context, body object) (object, error) {
	resp, err := s.open(ctx, body, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var result object
	if json.NewDecoder(resp.Body).Decode(&result) != nil {
		return nil, managedError("Invalid upstream completion.")
	}
	recordUsage(ctx, result["usage"])
	if result["choices"] == nil {
		return nil, managedError("Invalid upstream completion.")
	}
	return result, nil
}

func recordUsage(ctx context.Context, b json.RawMessage) {
	if len(b) == 0 || !profile.Recording(ctx) {
		return
	}
	var usage struct {
		Input  *int64 `json:"prompt_tokens"`
		Output *int64 `json:"completion_tokens"`
	}
	if json.Unmarshal(b, &usage) == nil {
		profile.SetUsage(ctx, usage.Input, usage.Output)
	}
}

type streamRequest struct {
	body   object
	writer http.ResponseWriter
}

// The boolean indicates whether the response headers have already been sent.
func (s *server) streamCompletion(ctx context.Context, req streamRequest) (bool, error) {
	resp, err := s.open(ctx, req.body, true)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaType != "text/event-stream" {
		return false, managedError("Upstream did not return a Chat Completions event stream.")
	}
	return true, relayStream(ctx, req.writer, resp.Body, s.id)
}

type upstreamError struct{ status int }

func (e upstreamError) Error() string { return fmt.Sprintf("Upstream returned HTTP %d.", e.status) }

func (s *server) open(ctx context.Context, body object, stream bool) (*http.Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.model.ChatCompletionsURL(), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	if s.model.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.model.APIKey)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		if profile.Recording(ctx) {
			recordErrorUsage(ctx, resp.Body)
		}
		resp.Body.Close()
		if resp.StatusCode < 400 {
			return nil, upstreamError{http.StatusBadGateway}
		}
		return nil, upstreamError{resp.StatusCode}
	}
	return resp, nil
}

// Some providers report billed usage even on a failed request. Bound both
// bytes and wait time before returning the original sanitized HTTP error.
func recordErrorUsage(ctx context.Context, body io.ReadCloser) {
	stop := time.AfterFunc(250*time.Millisecond, func() { body.Close() })
	defer stop.Stop()
	var reply struct{ Usage json.RawMessage }
	if json.NewDecoder(io.LimitReader(body, 64<<10)).Decode(&reply) == nil {
		recordUsage(ctx, reply.Usage)
	}
}

func raw(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // Internal values and already-decoded JSON only.
	}
	return b
}

// managedError contains a static diagnostic safe to return to the API caller.
type managedError string

func (e managedError) Error() string { return string(e) }

type requestError struct {
	status  int
	message string
}

func (e requestError) Error() string { return e.message }

func replyError(w http.ResponseWriter, err error) {
	var invalid requestError
	if errors.As(err, &invalid) {
		writeError(w, invalid.status, invalid.message)
		return
	}
	var m managedError
	if errors.As(err, &m) {
		writeError(w, 502, m.Error())
		return
	}
	var up upstreamError
	if errors.As(err, &up) {
		writeError(w, up.status, up.Error())
		return
	}
	writeError(w, 502, "Unable to complete the upstream request.")
}

func writeJSON(w http.ResponseWriter, code int, value any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	return json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, code int, message string) {
	kind := "invalid_request_error"
	if code >= 500 {
		kind = "api_error"
	}
	writeJSON(w, code, map[string]any{"error": map[string]string{"message": message, "type": kind}})
}
