package engine

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/NeosphereInc/agentplane/profile"
)

type Config struct {
	Name           string          // Optional root display label. Children are unnamed.
	AgentID        AgentID         // Trusted host-issued identity. Zero generates one.
	ParentID       AgentID         // Issuing parent, inferred for hierarchical IDs when omitted.
	OnClose        func(*Runner)   // Called once after a successfully constructed runner unregisters.
	ObserveMessage MessageObserver // Optional synchronous callback for the host, given an independent snapshot.
	System         string
	Model          Model
	Tools          []Tool   // Fixed tools, snapshotted at registration.
	ToolSet        *ToolSet // Optional live tools, shared across runners. Mutually exclusive with Tools.
	Logger         MessageLogger[Message]
	Handlers       Handlers[Delivery]
	Profiler       *profile.Profiler // Agent-scoped profiler. Nil leaves capture off for this runner.
}

// ToolSet publishes a collection of tools to one or more runners. Each turn
// uses one snapshot for both model definitions and execution. The zero value
// contains no tools. A ToolSet must not be copied after first use.
type ToolSet struct{ current atomic.Pointer[toolBindings] }

type toolBindings struct {
	byName      map[string]profile.RecordedFunction[json.RawMessage, ToolResult]
	definitions []ToolDefinition
}

// Replace atomically installs tools with unique names, preserving the previous
// collection on error. Active turns keep their original collection.
func (s *ToolSet) Replace(tools []Tool) error {
	next := &toolBindings{}
	if len(tools) > 0 {
		next.byName = make(map[string]profile.RecordedFunction[json.RawMessage, ToolResult], len(tools))
		next.definitions = make([]ToolDefinition, 0, len(tools))
		for _, t := range tools {
			if _, exists := next.byName[t.Name]; exists {
				return fmt.Errorf("duplicate tool name %q", t.Name)
			}
			t.InputSchema = slices.Clone(t.InputSchema)
			next.definitions = append(next.definitions, t.ToolDefinition)
			next.byName[t.Name] = t.Bind()
		}
	}
	s.current.Store(next)
	return nil
}

type Runner struct {
	agentID    AgentID
	parentID   AgentID
	name       string
	observe    MessageObserver
	system     string
	logger     MessageLogger[Message]
	handlers   Handlers[Delivery]
	profiler   *profile.Profiler
	generate   profile.RecordedFunction[Request, []Block]
	tools      *ToolSet
	transport  Transport
	ctx        context.Context
	stop       context.CancelFunc
	unregister func()
	onClose    func(*Runner)
	closeOnce  sync.Once
	mu         sync.Mutex
	pending    map[string]chan Delivery
}

// NewRunner sends through transport, which calls Handle for incoming traffic.
func NewRunner(cfg Config, transport Transport) (*Runner, error) {
	return newRunner(cfg, transport, nil)
}

func newRunner(cfg Config, transport Transport, history *GroupHistory) (*Runner, error) {
	if transport == nil {
		return nil, fmt.Errorf("runner requires a transport")
	}
	if cfg.AgentID == "" {
		cfg.AgentID = cfg.ParentID.NewChildID()
	} else if parent, ok := cfg.AgentID.Parent(); ok {
		if cfg.ParentID != "" && cfg.ParentID != parent {
			return nil, fmt.Errorf("configured parent %q conflicts with parent %q encoded in agent ID", cfg.ParentID, parent)
		}
		cfg.ParentID = parent
	}
	if cfg.ParentID != "" {
		cfg.Name = ""
	}
	if cfg.Handlers.Group == nil || cfg.Handlers.Query == nil {
		if cfg.Model == nil {
			return nil, fmt.Errorf("default handlers require a model")
		}
		if cfg.Logger == nil {
			cfg.Logger = NewMemoryLogger(100, 32)
		}
	}
	tools := cfg.ToolSet
	if tools == nil {
		tools = new(ToolSet)
		if err := tools.Replace(cfg.Tools); err != nil {
			return nil, err
		}
	} else if len(cfg.Tools) > 0 {
		return nil, fmt.Errorf("configure Tools or ToolSet, not both")
	}
	ctx, stop := context.WithCancel(context.Background())
	r := &Runner{
		agentID: cfg.AgentID, parentID: cfg.ParentID, name: cfg.Name,
		system: cfg.System, logger: cfg.Logger, handlers: cfg.Handlers, profiler: cfg.Profiler,
		tools:     tools,
		transport: transport, ctx: ctx, stop: stop, onClose: cfg.OnClose, pending: make(map[string]chan Delivery),
	}
	if history != nil || cfg.ObserveMessage != nil {
		observer := cfg.ObserveMessage
		r.observe = func(ctx context.Context, key GroupAgentKey, msg Message) {
			if !key.valid() {
				return
			}
			if history != nil {
				history.Record(key, msg)
			}
			if observer != nil {
				msg.Content = cloneBlocks(msg.Content)
				observer(ctx, key, msg)
			}
		}
	}
	if cfg.Model != nil {
		r.generate = profile.NewRecordedFunction("model.generate", cfg.Model.Generate)
	}
	if r.handlers.Group == nil {
		r.handlers.Group = r.respond
	}
	if r.handlers.Query == nil {
		r.handlers.Query = r.respond
	}
	r.handlers.Group = recordedHandler("group.handle", r.handlers.Group)
	r.handlers.Query = recordedHandler("query.handle", r.handlers.Query)
	return r, nil
}

// AgentID returns the runner's immutable identity.
func (r *Runner) AgentID() AgentID { return r.agentID }

// ParentID returns the parent identity for a delegated runner, or zero for a root.
func (r *Runner) ParentID() AgentID { return r.parentID }

// Name returns the optional display label.
func (r *Runner) Name() string { return r.name }

func recordedHandler(name string, handle func(context.Context, Delivery) error) func(context.Context, Delivery) error {
	call := profile.NewRecordedFunction(name, func(ctx context.Context, d Delivery) (struct{}, error) {
		return struct{}{}, handle(ctx, d)
	})
	return func(ctx context.Context, d Delivery) error {
		_, err := call.Call(ctx, d)
		return err
	}
}

// Close cancels active calls and removes this runner's local registration.
func (r *Runner) Close() {
	var onClose func(*Runner)
	r.closeOnce.Do(func() {
		r.stop()
		if r.unregister != nil {
			r.unregister()
		}
		onClose = r.onClose
		r.onClose = nil
	})
	if onClose != nil {
		onClose(r)
	}
}

func (r *Runner) callContext(parent context.Context) (context.Context, func()) {
	parent = profile.WithProfiler(parent, r.profiler)
	ctx, cancel := context.WithCancel(parent)
	release := context.AfterFunc(r.ctx, cancel)
	if r.ctx.Err() != nil {
		cancel()
	}
	return ctx, func() {
		release()
		cancel()
	}
}

func (r *Runner) Handle(parent context.Context, d Delivery) error {
	ctx, cancel := r.callContext(parent)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	switch d.Kind {
	case Chat, Query:
		scope := messageScope{key: GroupAgentKey{GroupID: d.Conversation, AgentID: r.agentID}, observe: r.observe}
		ctx = context.WithValue(ctx, messageScopeContextKey{}, scope)
		if d.Kind == Query {
			return r.handlers.Query(ctx, d)
		}
		return r.handlers.Group(ctx, d)
	case Answer:
		r.mu.Lock()
		ch := r.pending[d.QueryID]
		delete(r.pending, d.QueryID)
		r.mu.Unlock()
		if ch != nil {
			ch <- d
		}
		return nil
	default:
		return fmt.Errorf("unexpected message kind %q", d.Kind)
	}
}

// Query sends a request to another agent and waits for its matching answer.
// The conversation selects history at the receiver. Each request gets its own ID.
func (r *Runner) Query(parent context.Context, to, conversation, text string) (Delivery, error) {
	return r.QueryContent(parent, to, conversation, textContent(text))
}

// QueryContent sends ordered text and media and returns the correlated answer.
func (r *Runner) QueryContent(parent context.Context, to, conversation string, blocks []Block) (Delivery, error) {
	content, err := publicContent(blocks)
	if err != nil {
		return Delivery{}, err
	}
	ctx, cancel := r.callContext(parent)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return Delivery{}, err
	}
	id := rand.Text()
	ch := make(chan Delivery, 1)
	r.mu.Lock()
	r.pending[id] = ch
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.pending, id)
		r.mu.Unlock()
	}()
	d := Delivery{Kind: Query, From: string(r.agentID), To: to, Conversation: conversation, QueryID: id, Content: content, Text: contentText(content)}
	if err := r.transport.SendQuery(ctx, d); err != nil {
		return Delivery{}, err
	}
	select {
	case answer := <-ch:
		return answer.withContent()
	case <-ctx.Done():
		return Delivery{}, ctx.Err()
	}
}

func (r *Runner) respond(ctx context.Context, d Delivery) error {
	bindings := r.tools.current.Load()
	if bindings == nil {
		bindings = &toolBindings{}
	}
	req := Request{
		System: r.system, Tools: bindings.definitions,
		Messages: slices.Clip(r.logger.Messages(d.Conversation, 0)),
	}
	d, err := d.withContent()
	if err != nil {
		return err
	}
	key := GroupAgentKey{GroupID: d.Conversation, AgentID: r.agentID}
	turn := make([]Message, 0, 2)
	addMessage := func(ctx context.Context, msg Message) {
		req.Messages = append(req.Messages, msg)
		turn = append(turn, msg)
		if r.observe != nil {
			r.observe(ctx, key, msg)
		}
	}
	addMessage(ctx, Message{Role: "user", Content: d.Content})
	next := func(ctx context.Context, results []Block) ([]Block, error) {
		if len(results) > 0 {
			addMessage(ctx, Message{Role: "tool", Content: results})
		}
		blocks, err := r.generate.Call(ctx, req)
		if err != nil {
			return nil, err
		}
		assistant := Message{Role: "assistant"}
		for _, b := range blocks {
			switch b.Type {
			case "text", "image", "audio", "video":
				block, err := publicBlock(b)
				if err != nil {
					return nil, err
				}
				assistant.Content = append(assistant.Content, block)
			case "tool_use":
				assistant.Content = append(assistant.Content, Block{Type: b.Type, ID: b.ID, Name: b.Name, Input: b.Input})
			}
		}
		addMessage(ctx, assistant)
		return assistant.Content, nil
	}
	var output []Block
	callTool := func(ctx context.Context, b Block) (Block, error) {
		result, artifacts, err := bindings.callTool(ctx, b)
		output = append(output, artifacts...)
		return result, err
	}
	emit := func(_ context.Context, block Block) error {
		output = append(output, block)
		return nil
	}
	if err := RunTurn(ctx, next, callTool, emit); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.logger.Append(d.Conversation, turn...)
	return d.RespondContent(ctx, r.transport, string(r.agentID), output)
}

func (tools *toolBindings) callTool(ctx context.Context, b Block) (Block, []Block, error) {
	result := Block{Type: "tool_result", ID: b.ID, Name: b.Name}
	if tool, exists := tools.byName[b.Name]; exists {
		feedback, err := tool.Call(ctx, b.Input)
		if err != nil {
			if ctx.Err() != nil {
				return Block{}, nil, ctx.Err()
			}
			result.IsError = true
			if len(feedback.Content) == 0 {
				feedback.Content = textContent(err.Error())
			}
		}
		result.Content, err = publicContent(feedback.Content)
		if err != nil {
			return Block{}, nil, err
		}
		output, err := publicContent(feedback.Output)
		if err != nil {
			return Block{}, nil, err
		}
		result.Text = contentText(result.Content)
		return result, output, nil
	}
	result.IsError = true
	result.Text = fmt.Sprintf("unknown tool %q", b.Name)
	result.Content = textContent(result.Text)
	return result, nil, nil
}
