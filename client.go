package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
)

type Kind string

const (
	Chat   Kind = "chat"
	Reply  Kind = "reply"
	Query  Kind = "query"
	Answer Kind = "answer"
)

type Delivery struct {
	Kind         Kind
	From         string
	To           string
	Conversation string
	QueryID      string
	Text         string
	Content      []Block // When present, authoritative; Text is the text-only projection.
}

// withContent expands the plain-text form, a Delivery with only Text, and
// derives Text from structured deliveries. Only public content crosses the
// default recipient boundary.
func (d Delivery) withContent() (Delivery, error) {
	if d.Content == nil {
		d.Content = textContent(d.Text)
		return d, nil
	}
	content, err := publicContent(d.Content)
	if err != nil {
		return Delivery{}, err
	}
	d.Content = content
	d.Text = contentText(content)
	return d, nil
}

// Respond addresses chat output to its conversation and a query answer to its
// requester with the original correlation ID.
func (d Delivery) Respond(ctx context.Context, client Client, responder, text string) error {
	return d.RespondContent(ctx, client, responder, textContent(text))
}

// RespondContent delivers ordered public blocks in one reply or correlated answer.
func (d Delivery) RespondContent(ctx context.Context, client Client, responder string, blocks []Block) error {
	content, err := publicContent(blocks)
	if err != nil {
		return err
	}
	reply := Delivery{From: responder, Conversation: d.Conversation, Content: content, Text: contentText(content)}
	switch d.Kind {
	case Chat:
		reply.Kind = Reply
		reply.To = d.Conversation
	case Query:
		reply.Kind = Answer
		reply.To = d.From
		reply.QueryID = d.QueryID
	default:
		return fmt.Errorf("cannot respond to %q", d.Kind)
	}
	return client.DeliverReply(ctx, reply)
}

// Handlers holds the replaceable group and query handlers for an agent.
// A transport can retain its own message type and capture its own client.
type Handlers[M any] struct {
	Group func(context.Context, M) error
	Query func(context.Context, M) error
}

// Client delivers an agent's group reply or correlated answer.
type Client interface {
	DeliverReply(context.Context, Delivery) error
}

// Transport also initiates queries for a Runner. It routes the remote answer
// back to that runner's Handle method with the original query ID.
type Transport interface {
	Client
	SendQuery(context.Context, Delivery) error
}

type subscription struct {
	receive func(context.Context, Delivery) error
}

// LocalClient routes requests and answers directly and broadcasts group replies.
type LocalClient struct {
	history   *GroupHistory
	mu        sync.RWMutex
	receivers map[string]func(context.Context, Delivery) error
	groups    map[string][]*subscription
}

func NewLocalClient() *LocalClient {
	return &LocalClient{
		history:   NewGroupHistory(100, 256),
		receivers: make(map[string]func(context.Context, Delivery) error),
		groups:    make(map[string][]*subscription),
	}
}

// History holds this client's observations from all agents added with AddAgent.
func (c *LocalClient) History() *GroupHistory { return c.history }

// Register binds a direct recipient until the returned function is called.
func (c *LocalClient) Register(id string, receive func(context.Context, Delivery) error) (func(), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id == "" || receive == nil || c.receivers[id] != nil {
		return nil, fmt.Errorf("invalid or already registered recipient %q", id)
	}
	c.receivers[id] = receive
	return sync.OnceFunc(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.receivers, id)
	}), nil
}

// Join subscribes to replies in one conversation until the returned function is called.
func (c *LocalClient) Join(conversation string, receive func(context.Context, Delivery) error) (func(), error) {
	if conversation == "" || receive == nil {
		return nil, fmt.Errorf("invalid subscription to %q", conversation)
	}
	member := &subscription{receive: receive}
	c.mu.Lock()
	c.groups[conversation] = append(c.groups[conversation], member)
	c.mu.Unlock()
	return sync.OnceFunc(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		members := slices.DeleteFunc(c.groups[conversation], func(other *subscription) bool { return other == member })
		if len(members) == 0 {
			delete(c.groups, conversation)
		} else {
			c.groups[conversation] = members
		}
	}), nil
}

func (c *LocalClient) DeliverReply(ctx context.Context, reply Delivery) error {
	return c.Deliver(ctx, reply)
}

func (c *LocalClient) SendQuery(ctx context.Context, query Delivery) error {
	return c.Deliver(ctx, query)
}

// Deliver injects a message into the in-process router.
func (c *LocalClient) Deliver(ctx context.Context, d Delivery) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.Kind == Reply {
		d, err := d.withContent()
		if err != nil {
			return err
		}
		c.mu.RLock()
		members := slices.Clone(c.groups[d.Conversation])
		c.mu.RUnlock()
		var errs []error
		for _, member := range members {
			if err := member.receive(ctx, d); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	c.mu.RLock()
	receive := c.receivers[d.To]
	c.mu.RUnlock()
	if receive == nil {
		return fmt.Errorf("unknown recipient %q", d.To)
	}
	return receive(ctx, d)
}

// AddAgent creates a runner and registers it for direct delivery until Close.
func (c *LocalClient) AddAgent(cfg Config) (*Runner, error) {
	r, err := newRunner(cfg, c, c.history)
	if err != nil {
		return nil, err
	}
	r.unregister, err = c.Register(string(r.AgentID()), r.Handle)
	if err != nil {
		// Construction failed before the caller owned a registered runner.
		r.stop()
		return nil, err
	}
	return r, nil
}
