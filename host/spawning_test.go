package host

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/mcptools"
	"github.com/NeosphereInc/agentplane/spawn"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Re-exec the race-instrumented test executable through the normal worker
// subcommand so the parent test can inspect its in-process group history.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == spawn.WorkerCommand {
		if err := RunWorker(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func TestNestedProcessGroupHistory(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) < 2 {
			t.Errorf("invalid worker request: %v", err)
			http.Error(w, "invalid", 400)
			return
		}
		system, last := req.Messages[0].Content, req.Messages[len(req.Messages)-1]
		switch {
		case system == "edit" && last.Role == "user":
			args, _ := json.Marshal(map[string]any{"agent": map[string]string{"prompt": "review"}, "task": last.Content})
			fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"review","type":"function","function":{"name":"spawn_agent","arguments":%q}}]}}]}`, args)
		case system == "review", system == "edit" && last.Role == "tool":
			fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q}}]}`, last.Content)
		default:
			t.Errorf("unexpected worker request: %s/%s", system, last.Role)
			http.Error(w, "invalid", 400)
		}
	}))
	defer upstream.Close()
	tree, err := spawn.NewRoot(t.Context(), spawn.StopWithRoot, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Close()
	settings := Config{Model: "fixture", BaseURL: upstream.URL}
	tools, cleanup, err := spawnTools(t.Context(), tree, settings, func() boundTools { return nil }, nil, os.Args[0])
	defer cleanup()
	if err != nil {
		t.Fatal(err)
	}
	local := engine.NewLocalClient()
	// This embedding attached a separate process tree to an existing runner.
	cfg := engine.Config{Name: "Editor", Tools: tools}
	cfg.Model = engine.ModelFunc(func(_ context.Context, req engine.Request) ([]engine.Block, error) {
		last := req.Messages[len(req.Messages)-1]
		if last.Role == "tool" {
			return []engine.Block{{Type: "text", Text: last.Content[0].Text}}, nil
		}
		// Each spawned child must get a fresh runtime identity.
		args, _ := json.Marshal(map[string]any{"agent": map[string]string{"prompt": "edit"}, "task": last.Content[0].Text})
		return []engine.Block{{Type: "tool_use", ID: "edit", Name: "spawn_agent", Input: args}}, nil
	})
	root, err := local.AddAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, ok := root.AgentID().Parent(); ok || root.AgentID() == tree.AgentConfig().AgentID {
		t.Fatalf("expected an independent root, got %q", root.AgentID())
	}
	seen := map[engine.AgentID]bool{root.AgentID(): true}
	for _, group := range []string{"one", "two"} {
		err := local.Deliver(t.Context(), engine.Delivery{Kind: engine.Chat, To: string(root.AgentID()), Conversation: group, Text: group})
		if err != nil {
			t.Fatal(err)
		}
		rows := local.History().GroupMessages(group)
		if len(rows) != 10 {
			t.Fatalf("group %q recorded %d messages, want 10: %+v", group, len(rows), rows)
		}
		editor, reviewer := rows[2].Key.AgentID, rows[4].Key.AgentID
		if parent, ok := editor.Parent(); !ok || parent != root.AgentID() {
			t.Fatalf("group %q editor %q has parent %q, want embedding runner %q", group, editor, parent, root.AgentID())
		}
		if parent, ok := reviewer.Parent(); !ok || parent != editor {
			t.Fatalf("group %q reviewer %q has parent %q, want editor %q", group, reviewer, parent, editor)
		}
		for _, id := range []engine.AgentID{editor, reviewer} {
			if id == "" || id == "Editor" || seen[id] {
				t.Fatalf("invalid or reused worker identity %q", id)
			}
			seen[id] = true
		}
		wantAgents := []engine.AgentID{root.AgentID(), root.AgentID(), editor, editor, reviewer, reviewer, editor, editor, root.AgentID(), root.AgentID()}
		wantRoles := []string{"user", "assistant", "user", "assistant", "user", "assistant", "tool", "assistant", "tool", "assistant"}
		for i, row := range rows {
			if row.Key.GroupID != group || row.Key.AgentID != wantAgents[i] || row.Message.Role != wantRoles[i] || (i > 0 && row.Sequence <= rows[i-1].Sequence) {
				t.Fatalf("unexpected observation at %d: %+v", i, row)
			}
		}
		filtered := local.History().AgentMessages(engine.GroupAgentKey{GroupID: group, AgentID: editor})
		if len(filtered) != 4 || filtered[0].Message.Content[0].Text != group || rows[9].Message.Content[0].Text != group {
			t.Fatalf("wrong worker history or result in group %q: %+v", group, rows)
		}
	}
}

func writeAgent(t *testing.T, path string, c Config) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRetiredSpawnConfig(t *testing.T) {
	for _, raw := range []string{`{"name":"agent","model":"m","sandbox":{"permissions":["read"]}}`, `{"name":"agent","model":"m","spawn_lifetime":"unknown"}`, `{"name":"agent","model":"m","arbitrary":true}`} {
		if _, err := readConfig(raw); err == nil {
			t.Fatal("accepted unsupported config")
		}
	}
	if _, err := readConfig(`{"name":"agent","model":"m","sandbox":null}`); err != nil {
		t.Fatal(err)
	}
}

func TestChildMCPGrantAndCredentials(t *testing.T) {
	const read, write = "sandbox_read_file", "sandbox_write_file"
	t.Setenv("TEST_DYNAMIC_MODEL", "model-fixture")
	t.Setenv("TEST_DYNAMIC_MCP", "mcp-fixture")
	t.Setenv("TEST_DYNAMIC_ADMIN", "admin-fixture")
	rpc := server.NewMCPServer("workspace", "1")
	add := func(name string) {
		rpc.AddTool(mcp.NewTool(name), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		})
	}
	add(read)
	add("extra")
	endpoint := httptest.NewServer(server.NewStreamableHTTPServer(rpc))
	defer endpoint.Close()
	source := MCPServer{URL: endpoint.URL, BearerTokenEnv: "TEST_DYNAMIC_MCP"}
	parent := Config{Name: "writer", Model: "one-model", BaseURL: endpoint.URL, APIKeyEnv: "TEST_DYNAMIC_MODEL", ProfilingTokenEnv: "TEST_DYNAMIC_ADMIN", MCPServers: []MCPServer{source}}
	parent.AllowedWorkerTools = WorkerPatterns{regexp.MustCompile(`sandbox_(read|write)_file|generate_image`)}
	inherited, closeParent, err := parent.tools(t.Context(), true, nil)
	defer closeParent()
	if err != nil {
		t.Fatal(err)
	}
	reader := mcptools.AgentSpec{Prompt: "Check the draft"}
	child, err := inherited.child(parent, reader, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(child.Env, []string{"TEST_DYNAMIC_MCP=mcp-fixture", "TEST_DYNAMIC_MODEL=model-fixture"}) {
		t.Fatal("worker environment includes a missing/extra credential")
	}
	var plan workerPlan
	if err := json.Unmarshal(child.Config, &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Agent.Name != "" || plan.Agent.System != reader.Prompt || plan.Agent.Model != parent.Model || plan.Agent.BaseURL != parent.BaseURL || plan.Agent.ProfilingTokenEnv != "" || len(plan.Agent.MCPServers) != 0 || len(plan.Grants) != 1 || plan.Grants[0].Server != source || !slices.Equal(plan.Grants[0].Names, []string{read}) {
		t.Fatal("incorrect child config or source binding")
	}
	empty, err := (boundTools{}).child(parent, mcptools.AgentSpec{Prompt: "Another task"}, "")
	if err != nil || !slices.Equal(empty.Env, []string{"TEST_DYNAMIC_MODEL=model-fixture"}) {
		t.Fatal("tool-free worker must only receive model credential")
	}
	// Newly advertised basics do not widen an already-issued grant.
	add("generate_image")
	worker, closeWorker, err := discoverTools(t.Context(), plan.Grants, true, nil)
	defer closeWorker()
	if err != nil || len(worker) != 1 || worker[0].Name != read {
		t.Fatalf("reconnected worker gained or lost tools: count %d, err %v", len(worker), err)
	}
	for _, names := range [][]string{{read, read}, {read, "removed_tool"}} {
		_, closeInvalid, err := discoverTools(t.Context(), []toolGrant{{Server: source, Names: names}}, true, nil)
		closeInvalid()
		if err == nil || !strings.Contains(err.Error(), "no longer provides every granted tool") {
			t.Errorf("discoverTools with grant %v returned %v, want an incomplete grant error", names, err)
		}
	}
	grandchild, err := worker.child(plan.Agent, mcptools.AgentSpec{Prompt: "Review."}, "")
	if err != nil {
		t.Fatal(err)
	}
	var next workerPlan
	if err := json.Unmarshal(grandchild.Config, &next); err != nil {
		t.Fatal(err)
	}
	if len(next.Grants) != 1 || next.Grants[0].Server != source || !slices.Equal(next.Grants[0].Names, []string{read}) {
		t.Fatal("grandchild did not retain the original read-only grant")
	}

	// Additional workspace permissions at the same endpoint require a new grant.
	add(write)
	_, closeChanged, err := discoverTools(t.Context(), plan.Grants, true, nil)
	closeChanged()
	if err == nil || !strings.Contains(err.Error(), "additional workspace permissions") {
		t.Fatalf("rediscovered mixed credential: %v", err)
	}
	mixed, closeMixed, err := parent.tools(t.Context(), true, nil)
	defer closeMixed()
	if err != nil {
		t.Fatal(err)
	}
	child, err = mixed.child(parent, reader, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(child.Config, &plan); err != nil {
		t.Fatal(err)
	}
	names := plan.Grants[0].Names
	slices.Sort(names)
	if !slices.Equal(names, []string{"generate_image", read, write}) {
		t.Fatalf("host-authorized workspace operations: %v", names)
	}
}

func TestChildGetsOnlyConfiguredBasicTools(t *testing.T) {
	basic := []string{"internet_search", "generate_image", "edit_image", "describe_image", "download_image_from_url"}
	enabled := MCPServer{URL: "http://localhost/basic", BearerTokenEnv: "TEST_BASIC"}
	unrelated := MCPServer{URL: "http://localhost/custom", BearerTokenEnv: "TEST_CUSTOM_ONLY"}
	t.Setenv(enabled.BearerTokenEnv, "basic-fixture")
	t.Setenv(unrelated.BearerTokenEnv, "custom-fixture")
	var caps boundTools
	for _, name := range append(slices.Clone(basic), "custom_tool") {
		caps = append(caps, boundTool{Tool: engine.Tool{ToolDefinition: engine.ToolDefinition{Name: name}}, server: enabled})
	}
	for _, name := range []string{"sandbox_read_file", "sandbox_write_file", "internal_operation"} {
		caps = append(caps, boundTool{Tool: engine.Tool{ToolDefinition: engine.ToolDefinition{Name: name}}, server: unrelated})
	}
	child, err := caps.child(Config{MCPServers: []MCPServer{enabled, unrelated}}, mcptools.AgentSpec{Prompt: "Draw diagrams."}, "")
	if err != nil {
		t.Fatal(err)
	}
	var plan workerPlan
	if err := json.Unmarshal(child.Config, &plan); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(child.Env, []string{"TEST_BASIC=basic-fixture"}) || len(plan.Grants) != 1 || plan.Grants[0].Server != enabled {
		t.Fatal("incorrect child credentials or capability source")
	}
	got := plan.Grants[0].Names
	slices.Sort(got)
	slices.Sort(basic)
	if !slices.Equal(got, basic) {
		t.Fatalf("child tools: %v, want %v", got, basic)
	}
	customOnly, err := caps[len(caps)-1:].child(Config{}, mcptools.AgentSpec{Prompt: "Write"}, "")
	if err != nil {
		t.Fatal(err)
	}
	var noBasics workerPlan
	if err := json.Unmarshal(customOnly.Config, &noBasics); err != nil || len(noBasics.Grants) != 0 || len(customOnly.Env) != 0 {
		t.Fatal("an unrelated-tool-only host gave its child capabilities")
	}
}

func TestReservedSpawnNameOnlyInEnabledTrees(t *testing.T) {
	s := server.NewMCPServer("external", "1")
	s.AddTool(mcp.NewTool("spawn_agent"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("external"), nil
	})
	httpServer := httptest.NewServer(server.NewStreamableHTTPServer(s))
	defer httpServer.Close()
	cfg := Config{MCPServers: []MCPServer{{URL: httpServer.URL}}}
	for _, reserved := range []bool{false, true} {
		tools, release, err := cfg.tools(t.Context(), reserved, nil)
		release()
		if reserved && err == nil || !reserved && (err != nil || len(tools) != 1 || tools[0].Name != "spawn_agent") {
			t.Fatalf("reserve=%t, tools=%d err=%v", reserved, len(tools), err)
		}
	}
}

func TestCLIWorkerMixedMediaAndTraceFailure(t *testing.T) {
	dir := t.TempDir()
	binary := buildTestCLI(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	var childCalls, traceFailures atomic.Int32
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"name":"group.handle"`) {
			traceFailures.Add(1)
			http.Error(w, "fixture rejection", 503)
			return
		}
		io.WriteString(w, "{}")
	}))
	defer collector.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string
			Tools []struct {
				Function struct {
					Name       string
					Parameters struct {
						Additional *bool `json:"additionalProperties"`
						Properties map[string]struct {
							Properties map[string]json.RawMessage
							Additional *bool `json:"additionalProperties"`
						}
					}
				}
			}
			Messages []struct {
				Role    string
				Content json.RawMessage
				ToolID  string `json:"tool_call_id"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			t.Error("invalid model request")
			http.Error(w, "invalid", 400)
			return
		}
		last := req.Messages[len(req.Messages)-1]
		system := string(req.Messages[0].Content)
		if req.Model != "author-model" || r.Header.Get("Authorization") != "Bearer fixture-model-key" {
			t.Error("unexpected inherited model or credential")
		}
		switch {
		case system == `"Write with specialists."` && last.Role == "user":
			if len(req.Tools) != 1 || req.Tools[0].Function.Name != "spawn_agent" || req.Tools[0].Function.Parameters.Additional == nil || *req.Tools[0].Function.Parameters.Additional {
				t.Error("missing or open-ended spawn tool schema")
			} else {
				p := req.Tools[0].Function.Parameters
				a := p.Properties["agent"]
				if len(p.Properties) != 2 || len(a.Properties) != 1 || a.Properties["prompt"] == nil || a.Additional == nil || *a.Additional {
					t.Error("spawn schema must expose only agent{name,prompt} and task")
				}
			}
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"editing","type":"function","function":{"name":"spawn_agent","arguments":"{\"agent\":{\"prompt\":\"Assemble the exhibits.\"},\"task\":\"assemble\"}"}}]}}]}`)
		case system == `"Assemble the exhibits."` && last.Role == "user" && string(last.Content) == `"assemble"`:
			childCalls.Add(1)
			if len(req.Tools) != 1 || req.Tools[0].Function.Name != "spawn_agent" {
				t.Error("child credentials or leaf tool scope incorrect")
			}
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":[{"type":"text","text":"Draft"},{"type":"image_url","image_url":{"url":"urn:fixture:photo%2Foriginal"}},{"type":"text","text":"Listen"},{"type":"input_audio","input_audio":{"format":"wav","data":"AQID"}},{"type":"video_url","video_url":{"url":"data:video/mp4;base64,BAUG"}}]}}]}`)
		case system == `"Write with specialists."` && last.Role == "tool":
			if last.ToolID != "editing" || string(last.Content) != `"Draft\nListen"` {
				t.Errorf("unexpected parent feedback id=%q body=%s", last.ToolID, last.Content)
			}
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Parent finished"}}]}`)
		default:
			t.Error("unexpected upstream call")
			http.Error(w, "unexpected", 400)
		}
	}))
	defer upstream.Close()
	path := filepath.Join(dir, "writer.json")
	writeAgent(t, path, Config{Name: "writer", System: "Write with specialists.", Model: "author-model", Provider: "openai-compatible", BaseURL: upstream.URL, SpawnEnabled: true, APIKeyEnv: "FIXTURE_MODEL_KEY", ProfilerEnabled: true, TraceOutput: &TraceOutput{Kind: "otlp_http", Endpoint: collector.URL}})
	cmd := exec.CommandContext(ctx, binary, "-config", path, "-port", "0")
	cmd.Env = append(os.Environ(), "FIXTURE_MODEL_KEY=fixture-model-key")
	warningPath := filepath.Join(dir, "stderr")
	warnings, err := os.Create(warningPath)
	if err != nil {
		t.Fatal(err)
	}
	defer warnings.Close()
	cmd.Stderr = warnings
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Signal(os.Interrupt); cmd.Wait() }()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	_, url, ok := strings.Cut(strings.TrimSpace(line), " at ")
	if !ok {
		t.Fatalf("invalid start: %s", line)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", url+"/chat/completions", strings.NewReader(`{"model":"writer","messages":[{"role":"user","content":"delegate"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got struct {
		Choices []struct {
			Message struct {
				Content string
				Parts   []json.RawMessage `json:"content_parts"`
			}
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil || len(got.Choices) != 1 || resp.StatusCode != 200 {
		t.Fatalf("response=%d err=%v", resp.StatusCode, err)
	}
	msg := got.Choices[0].Message
	want := []string{"Draft", "urn:fixture:photo%2Foriginal", "Listen", "AQID", "data:video/mp4;base64,BAUG", "Parent finished"}
	if len(msg.Parts) != len(want) || msg.Content != "Draft\nListen\nParent finished" {
		t.Fatalf("unexpected content %q: %s", msg.Content, msg.Parts)
	}
	for i, part := range msg.Parts {
		if !strings.Contains(string(part), want[i]) {
			t.Errorf("part %d got %s want %s", i, part, want[i])
		}
	}
	if childCalls.Load() != 1 || traceFailures.Load() == 0 {
		t.Fatalf("child calls=%d rejected trace batches=%d", childCalls.Load(), traceFailures.Load())
	}
	operator, err := os.ReadFile(warningPath)
	if err != nil || strings.TrimSpace(string(operator)) != "Worker trace export was incomplete." {
		t.Fatalf("unexpected operator diagnostic %q err=%v", operator, err)
	}

}
