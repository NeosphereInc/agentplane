# AgentPlane

<img src="assets/agentplane-logo.png" width="512" alt="AgentPlane">

## Product vision

AgentPlane is the first sandbox agent manager that is built from first principles to be light, fast and debuggable for the enterprise.

The control plane is the state AgentPlane maintains in the engine process. It tracks the agent mesh, conversation history, and which tools each agent can call. It also holds any generated workspace encryption keys, in memory only. The LLM provider is the brain for hire. It uses the context the engine supplies to decide how to respond and which tools to call.

AgentPlane is designed to coordinate thousands of data plane nodes per user session. Each data plane node is an agent the control plane spawns. Data plane agents can take on a variety of tasks, but they always reach external services, such as MCP servers and sandboxes, through the control plane gateway.

Using a fully composable, bottom-up, first-principles-based design for an agent runtime, we are able to achieve the following qualities in our agent runtime:

1) **Sandbox.** Isolate each agent’s workspace. The operator decides which resources an agent can access and what it can do with them.
2) **Spawn.** Let agents work as named peers. Any agent can start another and message any agent in its group by name, with no more authority than the host grants. The host runs every agent’s tool calls, so agents hold no credential but the model key.
3) **Tracing.** Make each run explainable. Operators should be able to follow work across agents, diagnose failures, evaluate results and account for cost without exposing private content.
4) **Compliance Ready.** Shorten the path to production for teams and enterprises running mission-critical workloads in compliance-heavy regulated environments. AgentPlane provides workspace permissions, encryption at rest, scoped tool access, and execution traces. These give your teams controls and evidence they can reuse when addressing FedRAMP, GDPR, or PCI DSS requirements.

Today the signed macOS binary runs agents that call tools, exchange messages and return text or media. It serves an OpenAI-compatible Chat Completions endpoint, so you can keep your existing eval cases and grader.

## Quick start

Download for Apple silicon:

```sh
curl -fL -o agent-engine https://github.com/NeosphereInc/agentplane/releases/latest/download/agent-engine-darwin-arm64 && chmod +x agent-engine
```

Or for Intel:

```sh
curl -fL -o agent-engine https://github.com/NeosphereInc/agentplane/releases/latest/download/agent-engine-darwin-amd64 && chmod +x agent-engine
```

Run it:

```sh
./agent-engine
```

Open the Chat link it prints, `http://127.0.0.1:8080/?token=…` by default, and fill in the agent form.

![The chat UI with a turn's agent messages folded above the reply and its trace on the right.](assets/agent-chat.png)

### Example: profile a fact-checker

Let's say you add a fact checker to your agent and want to see its overhead and track its performance. Just turn on **Profiling** and start chatting.

![Left: the chat with the turn's fold open, listing each agent message. Right: the same turn in Perfetto. The fact-checker track points to its message in the fold, and my-agent's second turn, woken by that reply, points to the final answer.](assets/profile-fact-checker.jpg)

## AgentPlane design

<img src="assets/agentplane-mark.png" width="72" alt="AgentPlane mesh above isolated sandboxes">

![Genesis Gateway is the control plane. It holds the MCP connection to external services, sends spans to the telemetry hub, owns each group's workspace and the optional audit files, and routes every message in each group's mesh of agents. Each group appears as a chat session and can be replayed into a model eval that uses telemetry hub data.](assets/agentplane-planes.svg)

AgentPlane runs one Genesis Gateway as the control plane: it owns every MCP connection, file tool and message route, while each group's agents call the model API directly and talk to each other in their own mesh in the data plane, with a workspace kept apart in the storage plane. The same groups surface as chat sessions, and their replays plus telemetry hub data drive model evals.

### Sandbox

One `sandbox` configuration serves every session. With profiling on, a trace shows which workspace-relative path each file call used, how long it took and whether it succeeded. The trace omits file contents.

The agent form’s **Workspace** section sets the `sandbox` object: a `provider` (`local`, `e2b`, `vercel` or `runtime`), its `api_key` and existing sandbox `id` for a cloud provider, an `encryption_key` and `workdir` for kept local workspaces, a `copy_local_workdir` folder of starting text files (hidden files and folders skipped, 64 MiB at most) and the granted `permissions`. Each session gets its own local workspace, shared with the agents it spawns. A cloud sandbox serves every session, and the folder is copied into its `workdir` once.

### Observability

With capture enabled, the session isolation layer records model calls, the MCP tool adapter records tool calls, and the sandbox isolation layer records file reads and writes.

To export traces, switch on **Profiling** in the agent form, or send these fields in the agent configuration, and point `endpoint` at your running collector’s OTLP/HTTP trace receiver.

```json
{
  "profiling": true,
  "trace_output": {
    "kind": "otlp_http",
    "endpoint": "http://127.0.0.1:4318/v1/traces"
  }
}
```

With `profiling_token` set, a script can switch profiling without the browser: `PUT /admin/profiling` with `Authorization: Bearer <profiling_token>` and the body `{"enabled":true}` or `{"enabled":false}`. The route refuses browser requests and answers `404` when no token is set.

### Inference

Each agent sends its own request to the model endpoint configured for its host and receives the reply directly. The examples use Together AI or endpoints compatible with the OpenAI Chat Completions API. When group history is enabled, it shows who said what across agents. With profiling enabled, each model call also reports its duration, outcome and any input or output token counts the provider returns.

To use OpenAI, choose **OpenAI** as the provider in the agent form and enter a model such as `gpt-4.1-mini` with your OpenAI key. For another OpenAI-compatible endpoint, choose **Custom endpoint** and enter its API base URL and key.

To send a request once to a second model when `model` is missing (HTTP 404) or fails with HTTP 429, 500, 502 or 503 or a network error, set `fallback_model`. Agents retry those failures first; the chat endpoint does not.

## Applications

Each engine is one agent behind an OpenAI-compatible endpoint, with its own config, tools, workspace and traces. That makes it a building block for these system designs.

- **Model evals.** Point an eval harness such as Inspect AI, promptfoo, OpenAI Evals or Braintrust at the engine’s `/groups/{id}/v1/chat/completions` URL, one session per case. You grade the whole agent, including its tool calls and sub-agents, not just the model, and every case leaves a trace.
- **Reinforcement learning environments.** Use the engine as the agent under training in an RL environment for agentic fine-tuning. Each rollout runs in its own sandbox, and the trace records the tool calls and token counts a reward function can score.
- **LLM gateway with tracing.** Put the engine between your apps and providers such as OpenAI, Together AI or any OpenAI-compatible endpoint, the way teams use LiteLLM or Portkey. Send OTLP traces to Langfuse, Arize Phoenix, Datadog, Honeycomb or Grafana Tempo.
- **Personal agent fleets.** Run one engine per employee or customer, each with its own agent config, OAuth connections such as Gmail, and encrypted workspace. This is the “AI assistant for every employee” or per-tenant agent in a multi-tenant SaaS product.
- **Agent swarms and multi-agent systems.** Run one engine per pod or VM behind a local proxy or sidecar, and run many on one host or a Kubernetes cluster. The engine accepts loopback connections only. Inside one engine, agents spawn named peers that message each other, similar to orchestrator-worker patterns in CrewAI, AutoGen, LangGraph or the OpenAI Agents SDK.
- **Background coding and research agents.** Give an agent a cloud sandbox on E2B, Vercel or Runtime and let it read, write and delegate work without touching your machine, like Codex, Claude Code or Devin-style agents.
- **Private and on-premises AI.** Keep files in an encrypted local workspace, route inference to a self-hosted OpenAI-compatible server such as vLLM or Ollama, and keep traces in your own collector for regulated or air-gapped environments.
- **Chat front ends.** Any client that speaks the OpenAI API, such as Open WebUI or LibreChat, can select the agent as model `agent` and gain its MCP tools. Run the client on the same host, or reach the engine through a local proxy or sidecar.

## License

[Apache License 2.0](LICENSE)
