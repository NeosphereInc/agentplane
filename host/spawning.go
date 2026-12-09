package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"sync"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/mcptools"
	"github.com/NeosphereInc/agentplane/profile"
	"github.com/NeosphereInc/agentplane/spawn"
	"github.com/mark3labs/mcp-go/client"
)

// The parent constructs this plan for a single launch from its own discovered
// capabilities. It contains credential references; the exact required values
// travel separately in the worker environment.
type workerPlan struct {
	Agent         Config
	Grants        []toolGrant
	BrowserSocket string `json:",omitempty"`
}

func isSandboxFileTool(name string) bool {
	return name == "sandbox_read_file" || name == "sandbox_write_file"
}

func (tools boundTools) child(parent Config, spec mcptools.AgentSpec, browserSocket string) (spawn.Child, error) {
	// Only provider settings and the currently active trace output are inherited.
	// Every worker gets a fresh runner and fresh conversation for this one task.
	plan := workerPlan{BrowserSocket: browserSocket, Agent: Config{
		System:   spec.Prompt,
		Provider: parent.Provider, Model: parent.Model, BaseURL: parent.BaseURL, APIKeyEnv: parent.APIKeyEnv,
		TraceOutput: parent.TraceOutput, ProfilerEnabled: parent.ProfilerEnabled,
		AllowedWorkerTools: parent.AllowedWorkerTools,
	}}
	var excludedWorkspace []MCPServer
	byServer := make(map[MCPServer]int)
	envNames := []string{parent.APIKeyEnv}
	for _, tool := range tools {
		if !parent.allowedWorkerTool(tool.Name) {
			if isSandboxFileTool(tool.Name) {
				excludedWorkspace = append(excludedWorkspace, tool.server)
			}
			continue
		}
		i, ok := byServer[tool.server]
		if !ok {
			i = len(plan.Grants)
			byServer[tool.server] = i
			plan.Grants = append(plan.Grants, toolGrant{Server: tool.server})
			envNames = append(envNames, tool.server.BearerTokenEnv)
		}
		plan.Grants[i].Names = append(plan.Grants[i].Names, tool.Name)
	}
	var child spawn.Child
	passedCredentials := make(map[string]bool)
	slices.Sort(envNames)
	for _, name := range slices.Compact(envNames) {
		if name == "" {
			continue
		}
		value, err := envValue(name)
		if err != nil {
			return spawn.Child{}, err
		}
		child.Env = append(child.Env, name+"="+value)
		passedCredentials[value] = true
	}
	for _, server := range excludedWorkspace {
		_, shared := byServer[server]
		if shared || passedCredentials[os.Getenv(server.BearerTokenEnv)] {
			return spawn.Child{}, mcptools.ErrSandboxToolGrant
		}
	}
	data, err := json.Marshal(plan)
	if err != nil {
		return spawn.Child{}, err
	}
	child.Config = data
	return child, nil
}

type delegation struct {
	agent mcptools.AgentSpec
	task  string
}

// The bundled tool is injected independently of the external tool grant.
func spawnTools(ctx context.Context, tree *spawn.Tree, parent Config, available func() boundTools, capture *captureControl, executable string) ([]engine.Tool, func(), error) {
	if tree == nil || tree.Depth() >= spawn.MaxDepth {
		return nil, func() {}, nil
	}
	launch := profile.NewRecordedFunction("agent.spawn", func(ctx context.Context, in delegation) ([]engine.Block, error) {
		correlation := profile.TraceParentFrom(ctx)
		settings := parent
		settings.TraceOutput = nil
		var browserSocket string
		if correlation.SpanID != "" {
			if output, ok := ctx.Value(browserTraceOutputKey{}).(TraceOutput); ok {
				browserSocket = output.Endpoint
			} else if capture != nil {
				settings.TraceOutput = &capture.output
			}
		}
		settings.ProfilerEnabled = settings.TraceOutput != nil
		child, err := available().child(settings, in.agent, browserSocket)
		if err != nil {
			return nil, err
		}
		child.Executable = executable
		return tree.Spawn(ctx, child, in.task, correlation.Dispatch(ctx))
	})
	server := mcptools.NewSpawnServer(func(ctx context.Context, spec mcptools.AgentSpec, task string) ([]engine.Block, error) {
		return launch.Call(ctx, delegation{spec, task})
	})
	session, err := client.NewInProcessClient(server)
	if err != nil {
		return nil, func() {}, err
	}
	closeSession := func() { session.Close() }
	if err := session.Start(ctx); err != nil {
		return nil, closeSession, err
	}
	tools, err := initializeTools(ctx, session)
	if err == nil {
		// mcp-go represents listed schemas using a subset of JSON Schema and
		// omits top-level additionalProperties. Use the local tool's full schema.
		for i := range tools {
			tools[i].InputSchema = server.GetTool(tools[i].Name).Tool.RawInputSchema
		}
	}
	return tools, closeSession, err
}

// RunWorker runs the private worker subcommand on its inherited IPC descriptors.
func RunWorker(ctx context.Context) error {
	var cleanup []func()
	defer func() {
		for i := len(cleanup) - 1; i >= 0; i-- {
			cleanup[i]()
		}
	}()
	return spawn.Worker(ctx, func(process context.Context, tree *spawn.Tree, raw json.RawMessage, parent profile.TraceParent) (func(context.Context, string) ([]engine.Block, error), error) {
		// A plan field this build does not know, such as a tool grant, is an error.
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		var plan workerPlan
		if err := decoder.Decode(&plan); err != nil {
			return nil, err
		}
		cfg := plan.Agent
		model, err := cfg.model()
		if err != nil {
			return nil, err
		}
		if plan.BrowserSocket != "" {
			cfg.TraceOutput = &TraceOutput{Kind: "perfetto", Endpoint: plan.BrowserSocket}
			cfg.ProfilerEnabled = true
		}
		capture, err := cfg.capture(process)
		if err != nil {
			if plan.BrowserSocket == "" {
				return nil, err
			}
			// The tab may have discarded this transient collector since dispatch.
			// Finish the delegated task even when its trace can no longer be saved.
			tree.ReportIncompleteTrace()
		}
		var profiler *profile.Profiler
		closeCapture := func() {}
		if capture != nil {
			profiler = capture.profiler
			closeCapture = sync.OnceFunc(func() {
				if err := capture.close(); err != nil {
					tree.ReportIncompleteTrace()
				}
			})
			cleanup = append(cleanup, closeCapture)
		}
		for _, grant := range plan.Grants {
			if len(grant.Names) == 0 {
				return nil, errors.New("worker endpoint requires an explicit tool grant")
			}
		}
		tools, closeTools, err := discoverTools(process, plan.Grants, true, nil)
		cleanup = append(cleanup, closeTools)
		if err != nil {
			return nil, err
		}
		delegate, closeSpawn, err := spawnTools(process, tree, cfg, func() boundTools { return tools }, capture, "")
		cleanup = append(cleanup, closeSpawn)
		if err != nil {
			return nil, err
		}
		local := engine.NewLocalClient()
		worker := tree.AgentConfig()
		worker.System = cfg.System
		worker.Model = model
		worker.Tools = append(tools.engineTools(), delegate...)
		worker.Profiler = profiler
		r, err := engine.NewRunner(worker, local)
		if err != nil {
			return nil, err
		}
		cleanup = append(cleanup, r.Close)
		return func(ctx context.Context, task string) ([]engine.Block, error) {
			// Drain before writing the result frame. A telemetry warning has no
			// effect on the accepted task’s answer or exit status.
			defer closeCapture()
			ctx = profile.WithTraceParent(profile.WithProfiler(ctx, profiler), parent)
			if capture != nil && plan.BrowserSocket != "" {
				ctx = context.WithValue(ctx, browserTraceOutputKey{}, capture.output)
			}
			conversation := tree.GroupID()
			if conversation == "" {
				conversation = string(worker.AgentID)
			}
			var answer []engine.Block
			leave, err := local.Join(conversation, func(_ context.Context, d engine.Delivery) error { answer = d.Content; return nil })
			if err != nil {
				return nil, err
			}
			defer leave()
			err = r.Handle(ctx, engine.Delivery{Kind: engine.Chat, From: string(worker.ParentID), To: string(worker.AgentID), Conversation: conversation, Text: task})
			return answer, err
		}, nil
	})
}
