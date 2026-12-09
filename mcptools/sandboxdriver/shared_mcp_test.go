package sandboxdriver_test

import (
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/NeosphereInc/agentplane/mcptools"
	"github.com/NeosphereInc/agentplane/mcptools/sandboxdriver"
)

// Both sessions for the team workspace share one host-owned attachment. The
// MCP servers gate each agent, while the vendor selects files by workspace ID.
func TestMCPSharedCloudWorkspace(t *testing.T) {
	t.Setenv("RUNTIME_API_KEY", "fixture-token")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	attaches := map[string]int{}
	contents := map[string]string{}
	fileCalls := 0
	http.DefaultTransport = runtimeFixture(func(r *http.Request) (*http.Response, error) {
		id, endpoint, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v2/workspaces/"), "/")
		if r.URL.Host != "api.withruntime.com" || (id != "team" && id != "isolated") {
			return nil, fmt.Errorf("unexpected fixture URL %s", r.URL)
		}
		var response string
		switch {
		case endpoint == "" && r.Method == http.MethodGet:
			attaches[id]++
			response = fmt.Sprintf(`{"id":%q,"object":"workspace","state":"running"}`, id)
		case endpoint == "files" && r.URL.Query().Get("path") == "/draft.txt":
			fileCalls++
			switch r.Method {
			case http.MethodGet:
				response = contents[id]
			case http.MethodPut:
				data, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				contents[id] = string(data)
				response = fmt.Sprintf(`{"path":"/draft.txt","size":%d}`, len(data))
			default:
				return nil, fmt.Errorf("unexpected file method %s", r.Method)
			}
		default:
			return nil, fmt.Errorf("unexpected fixture endpoint %s", r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response))}, nil
	})
	open := func(id string) *sandboxdriver.Workspace {
		t.Helper()
		w, err := sandboxdriver.Open(t.Context(), "RUNTIME_API_KEY", id, "/")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { w.Close() })
		return w
	}
	team := open("team")
	reviewer := newSandboxSession(t, team, mcptools.SandboxPermissions{Read: true})
	other := newSandboxSession(t, open("isolated"), mcptools.SandboxPermissions{Read: true, Write: true})
	t.Run("writer connected", func(t *testing.T) {
		writer := newSandboxSession(t, team, mcptools.SandboxPermissions{Write: true})
		requireToolText(t, writer, writeDraft("team draft 🌿"), "File written.")
		requireToolText(t, reviewer, readDraft(), "team draft 🌿")
		before := fileCalls
		if reply, err := reviewer.CallTool(t.Context(), writeDraft("overwrite")); err == nil && !reply.IsError {
			t.Fatal("read-only reviewer wrote to the shared workspace")
		}
		if reply, err := writer.CallTool(t.Context(), readDraft()); err == nil && !reply.IsError {
			t.Fatal("write-only writer read the shared workspace")
		}
		switchWorkspace := readDraft()
		switchWorkspace.Params.Arguments = map[string]any{"path": "draft.txt", "workspace_id": "isolated"}
		if reply, err := reviewer.CallTool(t.Context(), switchWorkspace); err == nil && !reply.IsError {
			t.Fatal("reviewer selected a different workspace in tool arguments")
		}
		if fileCalls != before {
			t.Fatal("denied calls reached the provider")
		}
	})
	// The writer's client has closed. The reviewer still owns its own grant.
	requireToolText(t, other, writeDraft("independent draft"), "File written.")
	requireToolText(t, reviewer, readDraft(), "team draft 🌿")
	requireToolText(t, other, readDraft(), "independent draft")
	if !maps.Equal(attaches, map[string]int{"team": 1, "isolated": 1}) {
		t.Fatalf("provider attaches = %v", attaches)
	}
}
