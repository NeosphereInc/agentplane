package mcptools_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/provider/together"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Exercise audience annotations through the SDK's JSON-RPC decoder.
func TestMCPAudienceAndError(t *testing.T) {
	srv := server.NewMCPServer("observations", "1")
	srv.AddTool(mcp.NewTool("observe"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		modelOnly := &mcp.Annotations{Audience: []mcp.Role{mcp.RoleAssistant}}
		userOnly := &mcp.Annotations{Audience: []mcp.Role{mcp.RoleUser}}
		both := &mcp.Annotations{Audience: []mcp.Role{mcp.RoleUser, mcp.RoleAssistant}}
		modelText := mcp.NewTextContent("model diagnostic")
		modelText.Annotations = modelOnly
		image := mcp.NewImageContent("AQI=", "image/png")
		image.Annotations = modelOnly
		readerText := mcp.NewTextContent("recipient diagnostic")
		readerText.Annotations = userOnly
		video := mcp.NewEmbeddedResource(mcp.BlobResourceContents{URI: "memory://movie", MIMEType: "video/mp4", Blob: "AwQ="})
		video.Annotations = userOnly
		audio := mcp.NewResourceLink("memory://sound", "sound", "", "audio/mpeg")
		audio.Annotations = both
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{modelText, image, readerText, video, audio, mcp.NewTextContent("details"), mcp.NewAudioContent("BQY=", "audio/wav")}}, nil
	})
	tool := discoverOne(t, srv)
	got, err := tool.CallContent(t.Context(), json.RawMessage(`{}`))
	if err == nil || strings.Contains(err.Error(), "recipient diagnostic") || !strings.Contains(err.Error(), "model diagnostic") {
		t.Fatalf("wrong diagnostic: %v", err)
	}
	shared := engine.Block{Type: "audio", MIMEType: "audio/mpeg", URI: "memory://sound"}
	wantModel := []engine.Block{{Type: "text", Text: "model diagnostic"}, {Type: "image", MIMEType: "image/png", Data: []byte{1, 2}}, shared, {Type: "text", Text: "details"}}
	wantUser := []engine.Block{{Type: "text", Text: "recipient diagnostic"}, {Type: "video", MIMEType: "video/mp4", Data: []byte{3, 4}}, shared, {Type: "audio", MIMEType: "audio/wav", Data: []byte{5, 6}}}
	if !reflect.DeepEqual(got.Content, wantModel) || !reflect.DeepEqual(got.Output, wantUser) {
		t.Fatalf("got %+v", got)
	}
}

func TestImageToolCompletesChatRound(t *testing.T) {
	srv := server.NewMCPServer("images", "1")
	toolCalls := 0
	srv.AddTool(mcp.NewTool("draw"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		toolCalls++
		return &mcp.CallToolResult{Content: []mcp.Content{mcp.NewImageContent("AQIDBA==", "image/png")}}, nil
	})
	tool := discoverOne(t, srv)
	requests := 0
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role, Content string
				ID            string                `json:"tool_call_id"`
				Calls         []struct{ ID string } `json:"tool_calls"`
			}
			Tools []struct{ Function struct{ Name string } }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "bad JSON", 400)
			return
		}
		requests++
		switch requests {
		case 1:
			if len(req.Tools) != 1 || req.Tools[0].Function.Name != "draw" {
				t.Error("discovered tool missing from model request")
			}
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"drawing-1","type":"function","function":{"name":"draw","arguments":"{}"}}]}}]}`)
		case 2:
			if len(req.Messages) != 3 {
				http.Error(w, "wrong history size", 400)
				return
			}
			call, result := req.Messages[1], req.Messages[2]
			if call.Role != "assistant" || len(call.Calls) != 1 || call.Calls[0].ID != "drawing-1" || result.Role != "tool" || result.ID != "drawing-1" || result.Content != "Tool returned image/png" {
				t.Errorf("follow-up call/result = %+v, %+v", call, result)
			}
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Ready."}}]}`)
		default:
			http.Error(w, "extra request", 400)
		}
	}))
	defer backend.Close()
	client := engine.NewLocalClient()
	agent, err := client.AddAgent(engine.Config{Model: together.Model{Name: "local", BaseURL: backend.URL, HTTPClient: backend.Client()}, Tools: []engine.Tool{tool}})
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()
	var deliveries []engine.Delivery
	leave, err := client.Join("room", func(_ context.Context, d engine.Delivery) error { deliveries = append(deliveries, d); return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer leave()
	err = client.Deliver(t.Context(), engine.Delivery{Kind: engine.Chat, To: string(agent.AgentID()), From: "reader", Conversation: "room", Text: "draw"})
	if err != nil {
		t.Fatal(err)
	}
	want := []engine.Block{{Type: "image", MIMEType: "image/png", Data: []byte{1, 2, 3, 4}}, {Type: "text", Text: "Ready."}}
	if toolCalls != 1 || requests != 2 || len(deliveries) != 1 || deliveries[0].Text != "Ready." || !reflect.DeepEqual(deliveries[0].Content, want) {
		t.Fatalf("tool calls=%d, requests=%d, recipient=%+v", toolCalls, requests, deliveries)
	}
}
