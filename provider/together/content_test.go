package together_test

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
)

func TestMultipartChatAndAssistantReplay(t *testing.T) {
	var requests int
	var originalUser json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string
				Content json.RawMessage
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			t.Error("invalid request", err)
			http.Error(w, "bad request", 400)
			return
		}
		requests++
		switch requests {
		case 1:
			if len(req.Messages) != 1 || req.Messages[0].Role != "user" {
				t.Errorf("wrong initial history: %s", req.Messages)
			}
			originalUser = req.Messages[0].Content
			want := `[{"type":"text","text":"inspect"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AQI="}},{"type":"input_audio","input_audio":{"data":"AwQ=","format":"wav"}},{"type":"video_url","video_url":{"url":"https://example.test/opaque"}}]`
			if string(originalUser) != want {
				t.Errorf("user content = %s", originalUser)
			}
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","reasoning":"private","content":[{"type":"reasoning","text":"private"},{"type":"text","text":"<think>hidden</think>Done"},{"type":"audio_url","audio_url":{"url":"https://example.test/sound"}},{"type":"video_url","video_url":{"url":"data:video/mp4;base64,BQY="}}],"images":[{"type":"image_url","image_url":{"url":"https://example.test/image"}}]}}]}`)
		case 2:
			if len(req.Messages) != 3 || string(req.Messages[0].Content) != string(originalUser) || req.Messages[1].Role != "assistant" || string(req.Messages[2].Content) != `"again"` {
				t.Error("unexpected second-turn history")
				http.Error(w, "bad history", 400)
				return
			}
			want := `[{"type":"text","text":"Done"},{"type":"audio_url","audio_url":{"url":"https://example.test/sound"}},{"type":"video_url","video_url":{"url":"data:video/mp4;base64,BQY="}},{"type":"image_url","image_url":{"url":"https://example.test/image"}}]`
			if string(req.Messages[1].Content) != want {
				t.Errorf("assistant replay = %s", req.Messages[1].Content)
			}
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Again"}}]}`)
		default:
			http.Error(w, "extra request", 400)
		}
	}))
	defer srv.Close()
	client := engine.NewLocalClient()
	agent, err := client.AddAgent(engine.Config{Model: together.Model{Name: "local", BaseURL: srv.URL, HTTPClient: srv.Client()}})
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()
	var replies []engine.Delivery
	leave, err := client.Join("room", func(_ context.Context, d engine.Delivery) error { replies = append(replies, d); return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer leave()
	d := engine.Delivery{Kind: engine.Chat, From: "reader", To: string(agent.AgentID()), Conversation: "room", Content: []engine.Block{
		{Type: "text", Text: "inspect"}, {Type: "image", MIMEType: "image/png", Data: []byte{1, 2}}, {Type: "audio", MIMEType: "audio/wav", Data: []byte{3, 4}}, {Type: "video", URI: "https://example.test/opaque"},
	}}
	if err := client.Deliver(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	d.Content = nil
	d.Text = "again"
	if err := client.Deliver(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	want := []engine.Block{{Type: "text", Text: "Done"}, {Type: "audio", URI: "https://example.test/sound"}, {Type: "video", MIMEType: "video/mp4", Data: []byte{5, 6}}, {Type: "image", URI: "https://example.test/image"}}
	if len(replies) != 2 || !reflect.DeepEqual(replies[0].Content, want) || replies[0].Text != "Done" || replies[1].Text != "Again" {
		t.Fatalf("recipient got %+v", replies)
	}
}

func TestExplicitModelMediaFeedbackFailsBeforeHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("sent unrepresentable history")
		http.Error(w, "unexpected", 400)
	}))
	defer srv.Close()
	m := together.Model{BaseURL: srv.URL, HTTPClient: srv.Client()}
	_, err := m.Generate(t.Context(), engine.Request{Messages: []engine.Message{{Role: "tool", Content: []engine.Block{{Type: "tool_result", ID: "id", Name: "inspect", Content: []engine.Block{{Type: "image", MIMEType: "image/png", Data: []byte("private")}}}}}}})
	if err == nil || !strings.Contains(err.Error(), "tool feedback must be text") || strings.Contains(err.Error(), "private") {
		t.Fatalf("unexpected error %v", err)
	}
}

func TestReasoningAndUnsupportedAttachments(t *testing.T) {
	for _, tc := range []struct {
		name, message, want string
		wantErr             bool
	}{
		{"typed and inline", `{"reasoning":"private","content":[{"type":"thinking","text":"private"},{"type":"text","text":"<"},{"type":"text","text":"think>private"},{"type":"image_url","image_url":{"url":"https://example.test/private"}},{"type":"text","text":"</thi"},{"type":"text","text":"nk>Only public text"}]}`, "Only public text", false},
		{"truncated", `{"content":"Public<think>private"}`, "Public", false},
		{"orphan closing delimiter", `{"content":"private</think>public"}`, "", true},
		{"literal tool example", `{"content":"Print <|tool_calls_section_begin|> as text."}`, "Print <|tool_calls_section_begin|> as text.", false},
		{"unknown multipart body", `{"content":[{"type":"unknown","text":"private"}]}`, "", true},
		{"audio without format", `{"content":"hello","audio":{"data":"private","transcript":"private"}}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, `{"choices":[{"message":`+tc.message+`}]}`)
			}))
			defer srv.Close()
			blocks, err := (together.Model{BaseURL: srv.URL, HTTPClient: srv.Client()}).Generate(t.Context(), engine.Request{})
			if tc.wantErr {
				if err == nil || len(blocks) != 0 || strings.Contains(err.Error(), "private") {
					t.Fatalf("expected clean failure, got %+v, %v", blocks, err)
				}
			} else if err != nil || len(blocks) != 1 || blocks[0].Type != "text" || blocks[0].Text != tc.want {
				t.Fatalf("got %+v, %v", blocks, err)
			}
		})
	}
}
