package host

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Each endpoint has a host-bound identity on the same physically rooted workspace.
type sandboxFiles struct {
	root  *os.Root
	grant mcptools.SandboxPermissions
}

func (f sandboxFiles) ReadFile(_ context.Context, path string) (string, error) {
	if !f.grant.Read {
		return "", errors.New("write-only identity")
	}
	b, err := f.root.ReadFile(path)
	return string(b), err
}

func (f sandboxFiles) WriteFile(_ context.Context, path, content string) error {
	if !f.grant.Write {
		return errors.New("read-only identity")
	}
	return f.root.WriteFile(path, []byte(content), 0600)
}

func TestBuiltCLIChildUsesHostTools(t *testing.T) {
	binary := buildTestCLI(t)
	t.Run("read only", func(t *testing.T) { testHostTools(t, binary, false) })
	t.Run("read and write", func(t *testing.T) { testHostTools(t, binary, true) })
}

func testHostTools(t *testing.T, binary string, writable bool) {
	const draft = "Approve the second draft."
	const read, write = "sandbox_read_file", "sandbox_write_file"
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	grant := mcptools.SandboxPermissions{Read: true, Write: writable}
	initial := draft
	if writable {
		initial = "Unedited."
	}
	if err := root.WriteFile("draft.txt", []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	var surplusCalls atomic.Int32
	const surplus = "other_host_tool"
	const search = "internet_search"
	t.Setenv("TEST_HOST_MCP", "fixture-workspace")
	rpc := mcptools.NewSandboxServer(sandboxFiles{root, grant}, grant)
	rpc.AddTool(mcp.NewTool(surplus), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		surplusCalls.Add(1)
		return mcp.NewToolResultText("surplus invoked"), nil
	})
	rpc.AddTool(mcp.NewTool(search, mcp.WithString("query", mcp.Required())), func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("Search result for " + r.GetString("query", "")), nil
	})
	handler := server.NewStreamableHTTPServer(rpc)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-workspace" {
			http.Error(w, "wrong workspace credential", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer endpoint.Close()
	workspaceEndpoint := MCPServer{URL: endpoint.URL, BearerTokenEnv: "TEST_HOST_MCP"}

	const writerPrompt = "Delegate the draft review."
	const editorPrompt = "Read the file, then delegate an independent wording check."
	const reviewerPrompt = "Check wording. Return the supplied draft."
	const editorTask = "Read draft.txt and review it."
	const modelName = "shared-model"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string
			Tools    []struct{ Function struct{ Name string } }
			Messages []struct {
				Role, Content string
				ToolID        string `json:"tool_call_id"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			http.Error(w, "invalid request", 400)
			return
		}
		last := req.Messages[len(req.Messages)-1]
		var names []string
		for _, tool := range req.Tools {
			names = append(names, tool.Function.Name)
		}
		slices.Sort(names)
		if req.Model != modelName || req.Messages[0].Role != "system" {
			t.Errorf("incorrect inherited model/system: %s", req.Model)
			http.Error(w, "unexpected model", 400)
			return
		}
		role := req.Messages[0].Content
		want := []string{read, search}
		if writable {
			want = append(want, write)
		}
		switch role {
		case writerPrompt:
			want = append(want, surplus, "spawn_agent")
		case editorPrompt:
			want = append(want, "spawn_agent")
		case reviewerPrompt:
		default:
			t.Error("unexpected system prompt")
		}
		slices.Sort(want)
		if !slices.Equal(names, want) {
			t.Errorf("tools for %q: %v, want %v", role, names, want)
		}
		message := map[string]any{"role": "assistant"}
		call := func(id, name string, args map[string]any) {
			b, _ := json.Marshal(args)
			message["tool_calls"] = []any{map[string]any{"id": id, "type": "function", "function": map[string]string{"name": name, "arguments": string(b)}}}
		}
		switch {
		case role == writerPrompt && last.Role == "user":
			call("invalid-tools", "spawn_agent", map[string]any{"agent": map[string]any{"prompt": "must never run", "tools": []string{read}}, "task": "must never run"})
		case role == writerPrompt && last.ToolID == "invalid-tools" && strings.Contains(last.Content, "agent prompt"):
			call("invalid-perms", "spawn_agent", map[string]any{"agent": map[string]any{"prompt": "must never run", "permissions": []string{"write"}}, "task": "must never run"})
		case role == writerPrompt && last.ToolID == "invalid-perms" && strings.Contains(last.Content, "agent prompt"):
			call("review-1", "spawn_agent", map[string]any{"agent": map[string]any{"prompt": editorPrompt}, "task": editorTask})
		case role == editorPrompt && last.Role == "user" && last.Content == editorTask:
			call("surplus-1", surplus, map[string]any{})
		case role == editorPrompt && last.ToolID == "surplus-1" && strings.Contains(last.Content, "unknown tool"):
			content := draft
			if !writable {
				content = "unauthorized change"
			}
			call("write-1", write, map[string]any{"path": "draft.txt", "content": content})
		case role == editorPrompt && last.ToolID == "write-1" && (writable && last.Content == "File written." || !writable && strings.Contains(last.Content, "unknown tool")):
			call("read-1", read, map[string]any{"path": "draft.txt"})
		case role == editorPrompt && last.ToolID == "read-1":
			call("search-1", search, map[string]any{"query": last.Content})
		case role == editorPrompt && last.ToolID == "search-1":
			call("wording-1", "spawn_agent", map[string]any{"agent": map[string]any{"prompt": reviewerPrompt}, "task": last.Content})
		case role == reviewerPrompt && last.Role == "user" && last.Content == "Search result for "+draft:
			call("too-deep", "spawn_agent", map[string]any{"agent": map[string]any{"prompt": "never run"}, "task": "never run"})
		case role == reviewerPrompt && last.ToolID == "too-deep" && strings.Contains(last.Content, "unknown tool"):
			message["content"] = "Reviewer checked: " + req.Messages[1].Content
		case role == editorPrompt && last.ToolID == "wording-1":
			message["content"] = "Editor reviewed: " + last.Content
		case role == writerPrompt && last.ToolID == "review-1":
			message["content"] = last.Content
		default:
			t.Errorf("unexpected model turn with prompt %q, role %q and call %q", role, last.Role, last.ToolID)
			http.Error(w, "unexpected model turn", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": message}}})
	}))
	defer upstream.Close()
	dir := t.TempDir()
	writer := Config{Name: "writer", Model: modelName, System: writerPrompt, BaseURL: upstream.URL, SpawnEnabled: true, MCPServers: []MCPServer{workspaceEndpoint}}
	writer.AllowedWorkerTools = WorkerPatterns{regexp.MustCompile(read), regexp.MustCompile(search)}
	if writable {
		writer.AllowedWorkerTools = append(writer.AllowedWorkerTools, regexp.MustCompile(write))
	}
	writeAgent(t, filepath.Join(dir, "writer.json"), writer)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-config", filepath.Join(dir, "writer.json"), "-port", "0")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Signal(os.Interrupt)
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	_, base, ok := strings.Cut(strings.TrimSpace(line), " at ")
	if !ok {
		t.Fatal("no serving address")
	}
	req, err := http.NewRequestWithContext(ctx, "POST", base+"/chat/completions", strings.NewReader(`{"model":"writer","messages":[{"role":"user","content":"Write the draft and ask Editor to review it."}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var final struct {
		Choices []struct{ Message struct{ Content string } }
	}
	if err := json.NewDecoder(resp.Body).Decode(&final); err != nil || resp.StatusCode != 200 || len(final.Choices) != 1 || final.Choices[0].Message.Content != "Editor reviewed: Reviewer checked: Search result for "+draft {
		t.Fatalf("recipient got HTTP %d %+v, err %v", resp.StatusCode, final, err)
	}

	// Independently call the same editor endpoint with its genuine role credential.
	// An MCP caller that ignores tools/list must also be denied by tools/call.
	if actual, err := root.ReadFile("draft.txt"); err != nil || string(actual) != draft {
		t.Fatalf("workspace content: %q, %v", actual, err)
	}
	if surplusCalls.Load() != 0 {
		t.Fatal("unrelated tool ran")
	}
	if writable {
		return
	}
	origin, err := url.Parse(workspaceEndpoint.URL)
	if err != nil {
		t.Fatal(err)
	}
	probe, err := client.NewStreamableHttpClient(workspaceEndpoint.URL, transport.WithHTTPBasicClient(&http.Client{Transport: bearerTransport{origin, os.Getenv(workspaceEndpoint.BearerTokenEnv)}}))
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := probe.Start(ctx); err != nil {
		t.Fatal(err)
	}
	list, err := initializeTools(ctx, probe)
	if err != nil || len(list) != 3 || !slices.ContainsFunc(list, func(tool engine.Tool) bool { return tool.Name == read }) || !slices.ContainsFunc(list, func(tool engine.Tool) bool { return tool.Name == surplus }) {
		t.Fatalf("editor probe discovery: %v, %v", list, err)
	}
	_, err = probe.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: write, Arguments: map[string]any{"path": "draft.txt", "content": "changed"}}})
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("editor direct write should be unregistered, got %v", err)
	}
	if actual, err := root.ReadFile("draft.txt"); err != nil || string(actual) != draft {
		t.Fatalf("draft changed: %q, %v", actual, err)
	}
}
