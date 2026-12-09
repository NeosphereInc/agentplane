package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	engine "github.com/NeosphereInc/agentplane"
)

func TestMediaThroughModelToolAndRecipient(t *testing.T) {
	for _, kind := range []engine.Kind{engine.Chat, engine.Query} {
		t.Run(string(kind), func(t *testing.T) {
			c := engine.NewLocalClient()
			photo := engine.Block{Type: "image", MIMEType: "image/png", Data: []byte{1, 2, 3}}
			audio := engine.Block{Type: "audio", MIMEType: "audio/wav", URI: "https://media.example/sample.wav"}
			video := engine.Block{Type: "video", MIMEType: "video/mp4", Data: []byte{4, 5, 6}}
			caption := engine.Block{Type: "text", Text: "caption"}
			private := engine.Block{Type: "text", Text: "model feedback"}
			visible := engine.Block{Type: "text", Text: "for recipient"}
			wantInput := []engine.Block{photo, caption, audio}
			wantOutput := []engine.Block{audio, caption, video, visible, photo, audio}
			logger := engine.NewMemoryLogger(2, 4)
			model := engine.ModelFunc(func(_ context.Context, req engine.Request) ([]engine.Block, error) {
				if len(req.Messages) == 1 {
					if !reflect.DeepEqual(req.Messages[0].Content, wantInput) {
						t.Fatalf("user content %#v", req.Messages[0].Content)
					}
					return []engine.Block{
						{Type: "thinking", Text: "hidden reasoning"},
						audio, caption, {Type: "tool_use", ID: "asset-3", Name: "make"}, photo,
					}, nil
				}
				if len(req.Messages) != 3 || req.Messages[2].Role != "tool" || len(req.Messages[2].Content) != 1 {
					t.Fatalf("followup history %#v", req.Messages)
				}
				result := req.Messages[2].Content[0]
				if result.ID != "asset-3" || result.Name != "make" || result.Text != private.Text ||
					!reflect.DeepEqual(result.Content, []engine.Block{photo, private}) {
					t.Fatalf("tool result supplied to model %#v", result)
				}
				return []engine.Block{{Type: "provider_control", Text: "hidden control"}, audio}, nil
			})
			tool := engine.Tool{
				ToolDefinition: engine.ToolDefinition{Name: "make"},
				CallContent: func(context.Context, json.RawMessage) (engine.ToolResult, error) {
					return engine.ToolResult{Content: []engine.Block{photo, private}, Output: []engine.Block{video, visible}}, nil
				},
			}
			b := add(t, c, engine.Config{Model: model, Tools: []engine.Tool{tool}, Logger: logger})
			var got engine.Delivery
			var err error
			if kind == engine.Chat {
				join(t, c, "g", func(_ context.Context, d engine.Delivery) error { got = d; return nil })
				err = c.Deliver(t.Context(), engine.Delivery{Kind: kind, To: string(b.AgentID()), From: "reader", Conversation: "g", Content: wantInput, Text: "stale projection"})
			} else {
				a := add(t, c, engine.Config{Model: model})
				got, err = a.QueryContent(t.Context(), string(b.AgentID()), "g", wantInput)
				if got.QueryID == "" || got.Kind != engine.Answer || got.To != string(a.AgentID()) {
					t.Fatalf("answer addressing %#v", got)
				}
			}
			if err != nil || got.Text != "caption\nfor recipient" || !reflect.DeepEqual(got.Content, wantOutput) {
				t.Fatalf("recipient saw %#v, %v", got, err)
			}
			h := logger.Messages("g", 0)
			if len(h) != 4 || !reflect.DeepEqual(h[0].Content, wantInput) || len(h[1].Content) != 4 ||
				h[1].Content[0].Type != "audio" || !reflect.DeepEqual(h[2].Content[0].Content, []engine.Block{photo, private}) ||
				!reflect.DeepEqual(h[3].Content, []engine.Block{audio}) {
				t.Fatalf("saved model transcript %#v", h)
			}
		})
	}
}

func TestMediaOnlyReplyAndInvalidExplicitOutput(t *testing.T) {
	c := engine.NewLocalClient()
	video := engine.Block{Type: "video", URI: "urn:example:movie"}
	model := engine.ModelFunc(func(context.Context, engine.Request) ([]engine.Block, error) {
		return []engine.Block{video}, nil
	})
	r := add(t, c, engine.Config{Model: model})
	answer, err := r.Query(t.Context(), string(r.AgentID()), "g", "show me")
	if err != nil || answer.Text != "" || !reflect.DeepEqual(answer.Content, []engine.Block{video}) {
		t.Fatalf("media-only answer %#v, %v", answer, err)
	}
	var reply engine.Delivery
	join(t, c, "screen", func(_ context.Context, d engine.Delivery) error { reply = d; return nil })
	if err := c.Deliver(t.Context(), engine.Delivery{Kind: engine.Chat, To: string(r.AgentID()), Conversation: "screen", Text: "show me"}); err != nil ||
		reply.Text != "" || !reflect.DeepEqual(reply.Content, []engine.Block{video}) {
		t.Fatalf("media-only group reply %#v, %v", reply, err)
	}
	request := engine.Delivery{Kind: engine.Chat, Conversation: "g"}
	join(t, c, "g", func(context.Context, engine.Delivery) error { t.Fatal("invalid content delivered"); return nil })
	for _, bad := range []engine.Block{
		{Type: "thinking", Text: "secret payload"},
		{Type: "image", MIMEType: "image/png"},
		{Type: "audio", Data: []byte{1}},
		{Type: "image", MIMEType: "image/png", URI: "urn:example:x", Data: []byte{1}},
	} {
		err := request.RespondContent(t.Context(), c, string(r.AgentID()), []engine.Block{bad})
		if err == nil || strings.Contains(err.Error(), "secret payload") {
			t.Fatalf("unsafe or missing error: %v", err)
		}
	}
}

func TestToolErrorPreservesRecipientOnlyArtifact(t *testing.T) {
	c := engine.NewLocalClient()
	preview := engine.Block{Type: "image", URI: "urn:preview"}
	model := engine.ModelFunc(func(_ context.Context, req engine.Request) ([]engine.Block, error) {
		last := req.Messages[len(req.Messages)-1]
		if last.Role == "user" {
			return []engine.Block{{Type: "tool_use", ID: "render-1", Name: "render"}}, nil
		}
		result := last.Content[0]
		if !result.IsError || result.ID != "render-1" || !reflect.DeepEqual(result.Content, text("render interrupted")) {
			t.Fatalf("model feedback %#v", result)
		}
		return text("Here is the preview"), nil
	})
	tool := engine.Tool{
		ToolDefinition: engine.ToolDefinition{Name: "render"},
		CallContent: func(context.Context, json.RawMessage) (engine.ToolResult, error) {
			return engine.ToolResult{Output: []engine.Block{preview}}, errors.New("render interrupted")
		},
	}
	r := add(t, c, engine.Config{Model: model, Tools: []engine.Tool{tool}})
	got, err := r.Query(t.Context(), string(r.AgentID()), "g", "render")
	if err != nil || !reflect.DeepEqual(got.Content, []engine.Block{preview, {Type: "text", Text: "Here is the preview"}}) {
		t.Fatalf("recipient %#v, %v", got, err)
	}
}
