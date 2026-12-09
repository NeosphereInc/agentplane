# Agent Manager

<img src="assets/agentplane-logo.png" width="512" alt="AgentPlane">

## Product vision

Agent Manager is the first sandbox agent manager that is built from first principles to be light, fast and debuggable for the enterprise.

The control plane is the state AgentPlane maintains in the engine process. It tracks the agent tree, conversation history, and which tools each agent can call. It also keeps any generated workspace encryption keys in a private directory outside the workspace. The LLM provider is the brain for hire. It uses the context the engine supplies to decide how to respond and which tools to call.

AgentPlane is designed to coordinate thousands of data plane nodes per user session. Each data plane node, such as an MCP server or a sandbox server, exposes tools an agent can call. A compute sandbox exposes file tools. A Gmail MCP server exposes mail tools.

Using a fully composable, bottom-up, first-principles-based design for an agent runtime, we are able to achieve the following qualities in our agent runtime:

1) **Sandbox.** Isolate each agent’s workspace. The operator decides which resources an agent can access and what it can do with them.
2) **Spawn.** Make delegation work the same way at every level. Give each child a defined task and keep its authority within its parent’s.
3) **Tracing.** Make each run explainable. Operators should be able to follow work across agents, diagnose failures, evaluate results and account for cost without exposing private content.
4) **Compliance Ready.** Shorten the path to production for teams and enterprises running mission-critical workloads in compliance-heavy regulated environments. AgentPlane provides workspace permissions, encryption at rest, scoped tool access, and execution traces. These give your teams controls and evidence they can reuse when addressing FedRAMP, GDPR, or PCI DSS requirements.

Today you can embed the standard-library Go core to build agents that call tools, exchange messages and return text or media. The native CLI serves an OpenAI-compatible Chat Completions endpoint, so you can keep your existing eval cases and grader.

[Sandbox and sub-agent design](docs/subagent-processes.md) · [Tracing PRD](docs/agent-tracing-prd.md) · [Federal deployment milestone](#next-design-milestone--us-federal-deployments)

## Quick start

Run the agent as a non-root user. From this directory, build it with Go 1.25 or later and create an empty workspace for the first run.

```sh
(cd cmd/agent-engine && go build -o ../../agent-engine .)
mkdir -p ~/agentplane-demo
```

The bundled [examples/agent.json](examples/agent.json) runs `my-agent` on Together AI with Microsoft Learn tools, child agents and read/write access to the workspace.

```json
{
  "name": "my-agent",
  "model": "Qwen/Qwen3.5-9B",
  "api_key_env": "TOGETHER_API_KEY",
  "spawn_agent_tools_enabled": true,
  "mcp_servers": [{"url": "https://learn.microsoft.com/api/mcp"}],
  "sandbox": {"root": "~/agentplane-demo", "permissions": ["read", "write"]}
}
```

`name` is the agent name you select in your chat client. `model` is the model the provider runs. `api_key_env` names the environment variable that holds your key and selects Together AI’s endpoint.

The engine encrypts local file contents and keeps the workspace key in the engine account’s configuration directory. The same workspace and key can be reused on subsequent runs. [Key storage and recovery](docs/subagent-processes.md#local-sandbox-configuration)

From the source directory, set your provider key and start the agent.

```sh
export TOGETHER_API_KEY="your-together-api-key"
./agent-engine -config examples/agent.json
```

Open the **Chat** URL printed at startup. Turn on **Profile this turn** before sending a message, then click **Agent Trace** to open that turn in a new Perfetto tab or use the arrow to download its trace.

![Profiling is on. Hovering over the second turn’s Agent Trace shows the first words of that message.](docs/agent-chat.png)

## AgentPlane design

<img src="assets/agentplane-mark.png" width="72" alt="AgentPlane mesh above isolated sandboxes">

### Sandbox

In this example, the host grants each agent its own workspace. A child can use E2B while its parent uses a local on-premises directory. Runtime and Vercel are also cloud options. With capture enabled on the sandbox server, a separate trace shows which workspace-relative path the agent read, how long the read took and whether it succeeded. The trace omits file contents.

The Go library and CLI load the same agent JSON. Today its sandbox fields grant access to a local `root` with the specified `permissions`. The Go E2B adapter can already attach to an existing sandbox. This **proposed configuration** would let either host attach by ID and seed a remote working directory.

```json
{
  "sandbox": {
    "api_key_env": "E2B_API_KEY",
    "workspace_id": "<existing E2B sandbox ID>",
    "workdir": "/work/research",
    "copy_local_workdir": "~/research-starter",
    "permissions": ["read", "write"]
  }
}
```

If `/work/research` were missing, the host would create it and copy the contents of `~/research-starter` into it once. An existing remote directory would keep its contents untouched.

![Each agent has its own workspace route. A separate arrow carries file-operation traces to audit.](assets/agentplane-sandboxes.svg)

### Observability

With capture enabled, the session isolation layer records model calls, the MCP tool adapter records tool calls, and the sandbox isolation layer records file reads and writes. The illustrative charts show how an operator can compare input and output tokens, follow a tool call into a file operation, and compare request durations across runs.

To export traces from startup, add these fields to the agent JSON and point `endpoint` at your running collector’s OTLP/HTTP trace receiver.

```json
{
  "profiler_enabled": true,
  "trace_output": {
    "kind": "otlp_http",
    "endpoint": "http://127.0.0.1:4318/v1/traces"
  }
}
```

![Three recording points feed example charts for token usage, nested tool calls and request duration.](assets/agentplane-audit.svg)

### Inference

Each agent sends its own request to the model endpoint configured for its tree and receives the reply directly. The examples use Together AI or endpoints compatible with the OpenAI Chat Completions API. When group history is enabled, it shows who said what across agents. With profiling enabled, each model call also reports its duration, outcome and any input or output token counts the provider returns.

To use OpenAI, set `OPENAI_API_KEY` in your shell and replace these two fields in the quick-start JSON. Keep selecting `my-agent` in your chat client.

```json
{
  "api_key_env": "OPENAI_API_KEY",
  "model": "gpt-4.1-mini"
}
```

The host selects the endpoint from the key’s environment variable name. For a custom OpenAI-compatible endpoint, set `base_url` to its API base URL and `api_key_env` to the name of the variable holding that endpoint’s key.

![Requests and replies cross the session history boundary in opposite directions for each agent.](assets/agentplane-inference.svg)

## Interfaces

**Chat endpoint.** Send the agent’s model name and conversation messages to `POST /v1/chat/completions`. Your client can receive a complete reply or request a stream.

**MCP tools.** An agent can call tools exposed by a connected Model Context Protocol (MCP) server. For workspace files, the host grants the agent permission to read, write, or both.

**Embedding in Go.** Read the same JSON with `host.LoadConfig(reader)`, then pass the resulting configuration to `host.Open(ctx, cfg)`. Call `runtime.AddTo(engine.NewLocalClient())` to run the configured agent in your process or serve `runtime.Handler()` over HTTP. When spawning is enabled, pass the absolute path of the trusted `agent-engine` executable built with your host using `host.WithWorkerExecutable(path)`. `Open` fails without it and never searches `PATH`. Close the runtime when your application finishes. [Go example](host/example_test.go)

### Connect Gmail tools

Add this server to `mcp_servers` to use Gmail’s `list_labels` tool. Use the client ID from your Google Desktop OAuth app and put its client secret in the environment variable named below.

```json
{
  "name": "gmail",
  "url": "https://gmailmcp.googleapis.com/mcp/v1self",
  "oauth": {
    "issuer": "https://accounts.google.com",
    "client_id": "<your-desktop-client-id>",
    "client_secret_env": "GOOGLE_DESKTOP_CLIENT_SECRET",
    "scopes": ["https://www.googleapis.com/auth/gmail.labels.readonly"]
  }
}
```

Start the host, open its Chat URL and select **Connect** beside **gmail**. After you authorize the app, the next turn can use the connected tools. Credentials stay in memory for that root runtime. In Go, pass `host.WithOpenURL(func(context.Context, string) error)` to `host.Open` and call `runtime.ConnectMCP(ctx, "gmail")` on the user’s request. Use a separate runtime for each Google user.

## Next design milestone — U.S. federal deployments

A downloadable open-source binary cannot earn a FedRAMP designation. For an in-scope cloud service, assessment covers the specific offering and its deployment boundary. An agency that operates the engine in its own system makes its own authorization decision. [Federal policy on FedRAMP scope](https://www.fedramp.gov/resources/documents/FedRAMP_Policy_Memo.pdf#page=5)

The next design will map LLM providers’ inference endpoints, sandbox providers, trace destinations and credential handling to the controls and evidence a deployment needs. Two concrete targets are restricting connections to approved destinations and shipping a software bill of materials with signed build provenance. [NIST SP 800-53 Rev. 5](https://csrc.nist.gov/pubs/sp/800/53/r5/upd1/final)

For the public repository, a separate goal is to publish the project’s self-assessment against the OpenSSF Best Practices passing criteria so anyone can inspect the evidence. [OpenSSF Best Practices](https://www.bestpractices.dev/en)

## Applications

Each engine is one agent behind an OpenAI-compatible endpoint, with its own config, tools, workspace and traces. That makes it a building block for these system designs.

- **Model evals.** Point an eval harness such as Inspect AI, promptfoo, OpenAI Evals or Braintrust at the engine’s `/v1/chat/completions` URL. You grade the whole agent, including its tool calls and sub-agents, not just the model, and every case leaves a trace.
- **Reinforcement learning environments.** Use the engine as the agent under training in an RL environment for agentic fine-tuning. Each rollout runs in its own sandbox, and the trace records the tool calls and token counts a reward function can score.
- **LLM gateway with tracing.** Put the engine between your apps and providers such as OpenAI, Together AI or any OpenAI-compatible endpoint, the way teams use LiteLLM or Portkey. Send OTLP traces to Langfuse, Arize Phoenix, Datadog, Honeycomb or Grafana Tempo.
- **Personal agent fleets.** Run one engine per employee or customer, each with its own agent config, OAuth connections such as Gmail, and encrypted workspace. This is the “AI assistant for every employee” or per-tenant agent in a multi-tenant SaaS product.
- **Agent swarms and multi-agent systems.** Run one engine per pod or VM behind a local proxy or sidecar, and run many on one host or a Kubernetes cluster. The engine accepts loopback connections only. Inside one engine, a root agent can spawn child agents with narrower permissions, similar to orchestrator-worker patterns in CrewAI, AutoGen, LangGraph or the OpenAI Agents SDK.
- **Background coding and research agents.** From a Go host, give an agent a cloud sandbox on E2B, Vercel or Runtime and let it read, write and delegate work without touching your machine, like Codex, Claude Code or Devin-style agents.
- **Private and on-premises AI.** Keep files in an encrypted local workspace, route inference to a self-hosted OpenAI-compatible server such as vLLM or Ollama, and keep traces in your own collector for regulated or air-gapped environments.
- **Chat front ends.** Any client that speaks the OpenAI API, such as Open WebUI or LibreChat, can select the agent by name and gain its MCP tools. Run the client on the same host, or reach the engine through a local proxy or sidecar.

## Contributing

[Run the tests and build release binaries](docs/contributing.md). To embed the source from another local module, add a Go `replace` for `github.com/NeosphereInc/agentplane` pointing to this directory. [MIT license](LICENSE)
