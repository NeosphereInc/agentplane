package together

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/NeosphereInc/agentplane"
)

// Together accepts multipart user messages. Some compatible endpoints also
// return and accept assistant content arrays. Tool messages remain strings.
type contentPart struct {
	Type       string      `json:"type"`
	Text       string      `json:"text,omitempty"`
	ImageURL   *mediaURL   `json:"image_url,omitempty"`
	AudioURL   *mediaURL   `json:"audio_url,omitempty"`
	VideoURL   *mediaURL   `json:"video_url,omitempty"`
	InputAudio *inputAudio `json:"input_audio,omitempty"`
}
type mediaURL struct {
	URL string `json:"url"`
}
type inputAudio struct {
	Data   []byte `json:"data"`
	Format string `json:"format"`
}

func stringContent(s string) json.RawMessage {
	raw, _ := json.Marshal(s)
	return raw
}

func messagesFor(req engine.Request) ([]message, error) {
	var messages []message
	if req.System != "" {
		messages = append(messages, message{Role: "system", Content: stringContent(req.System)})
	}
	for _, turn := range req.Messages {
		if turn.Role == "tool" {
			for _, b := range turn.Content {
				if b.Type != "tool_result" {
					return nil, fmt.Errorf("unexpected %q in tool history", b.Type)
				}
				text := b.Text
				if len(b.Content) != 0 {
					var parts []string
					for _, part := range b.Content {
						if part.Type != "text" {
							return nil, fmt.Errorf("chat completions tool feedback must be text; tool %q supplied %s", b.Name, part.Type)
						}
						parts = append(parts, part.Text)
					}
					text = strings.Join(parts, "\n")
				}
				messages = append(messages, message{Role: "tool", ToolCallID: b.ID, Content: stringContent(text)})
			}
			continue
		}
		var parts []contentPart
		var text []string
		var hasMedia bool
		msg := message{Role: turn.Role}
		for _, b := range turn.Content {
			if b.Type == "tool_use" {
				msg.ToolCalls = append(msg.ToolCalls, toolCall{ID: b.ID, Type: "function", Function: functionCall{Name: b.Name, Arguments: string(b.Input)}})
				continue
			}
			if b.Type == "text" && b.Text == "" {
				continue
			}
			p, err := asPart(b, turn.Role)
			if err != nil {
				return nil, err
			}
			parts = append(parts, p)
			if b.Type == "text" {
				text = append(text, b.Text)
			} else {
				hasMedia = true
			}
		}
		if hasMedia {
			if turn.Role != "user" && turn.Role != "assistant" {
				return nil, fmt.Errorf("unsupported multimodal chat role %q", turn.Role)
			}
			raw, err := json.Marshal(parts)
			if err != nil {
				return nil, err
			}
			msg.Content = raw
		} else {
			msg.Content = stringContent(strings.Join(text, ""))
		}
		messages = append(messages, msg)
	}
	return messages, nil
}

func asPart(b engine.Block, role string) (contentPart, error) {
	if b.Type == "text" {
		return contentPart{Type: "text", Text: b.Text}, nil
	}
	switch b.Type {
	case "image", "audio", "video":
	default:
		return contentPart{}, fmt.Errorf("unsupported chat content type %q", b.Type)
	}
	if (len(b.Data) > 0) == (b.URI != "") || (b.MIMEType != "" && !strings.HasPrefix(b.MIMEType, b.Type+"/")) {
		return contentPart{}, fmt.Errorf("invalid %s content", b.Type)
	}
	address := b.URI
	if len(b.Data) > 0 {
		if b.MIMEType == "" {
			return contentPart{}, fmt.Errorf("missing inline %s MIME type", b.Type)
		}
		if b.Type == "audio" && role == "user" {
			if b.MIMEType != "audio/wav" && b.MIMEType != "audio/x-wav" {
				return contentPart{}, fmt.Errorf("inline chat input_audio requires WAV, got %q", b.MIMEType)
			}
			return contentPart{Type: "input_audio", InputAudio: &inputAudio{Data: b.Data, Format: "wav"}}, nil
		}
		address = "data:" + b.MIMEType + ";base64," + base64.StdEncoding.EncodeToString(b.Data)
	}
	p := contentPart{Type: b.Type + "_url"}
	link := &mediaURL{URL: address}
	switch b.Type {
	case "image":
		p.ImageURL = link
	case "audio":
		p.AudioURL = link
	case "video":
		p.VideoURL = link
	}
	return p, nil
}

func (p contentPart) block() (engine.Block, error) {
	var link *mediaURL
	var kind string
	switch p.Type {
	case "text":
		return engine.Block{Type: "text", Text: p.Text}, nil
	case "image_url":
		kind, link = "image", p.ImageURL
	case "audio_url":
		kind, link = "audio", p.AudioURL
	case "video_url":
		kind, link = "video", p.VideoURL
	case "input_audio":
		if p.InputAudio == nil || p.InputAudio.Format != "wav" || len(p.InputAudio.Data) == 0 {
			return engine.Block{}, fmt.Errorf("unsupported audio content")
		}
		return engine.Block{Type: "audio", MIMEType: "audio/wav", Data: p.InputAudio.Data}, nil
	default:
		return engine.Block{}, fmt.Errorf("unsupported chat completion content part %q", p.Type)
	}
	if link == nil || link.URL == "" {
		return engine.Block{}, fmt.Errorf("%s has no URL", p.Type)
	}
	if !strings.HasPrefix(link.URL, "data:") {
		return engine.Block{Type: kind, URI: link.URL}, nil
	}
	header, encoded, ok := strings.Cut(strings.TrimPrefix(link.URL, "data:"), ",")
	mime, base64Encoding := strings.CutSuffix(header, ";base64")
	if !ok || !base64Encoding || !strings.HasPrefix(mime, kind+"/") {
		return engine.Block{}, fmt.Errorf("invalid %s data URI", kind)
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data) == 0 {
		return engine.Block{}, fmt.Errorf("invalid %s base64 data", kind)
	}
	return engine.Block{Type: kind, MIMEType: mime, Data: data}, nil
}

// DecodeAssistantContent reads public Chat Completions text and media blocks.
// Provider reasoning is excluded, including spans split across text parts.
func DecodeAssistantContent(raw json.RawMessage) ([]engine.Block, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var parts []contentPart
	if raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, err
		}
		parts = []contentPart{{Type: "text", Text: text}}
	} else if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, err
	}
	var out []engine.Block
	thinking := false
	for i := 0; i < len(parts); i++ {
		p := parts[i]
		switch p.Type {
		case "thinking", "reasoning", "reasoning_content", "redacted_thinking":
			continue
		case "text":
			// DeepSeek-style messages can inline private reasoning (including
			// incomplete output truncated before the closing tag).
			// A delimited span may start or end across adjacent text parts.
			for i+1 < len(parts) && parts[i+1].Type == "text" {
				start := strings.LastIndexByte(p.Text, '<')
				if start < 0 || !(strings.HasPrefix("<think>", p.Text[start:]) || strings.HasPrefix("</think>", p.Text[start:])) {
					break
				}
				i++
				p.Text += parts[i].Text
			}
			var public strings.Builder
			for len(p.Text) > 0 {
				tag := "<think>"
				if thinking {
					tag = "</think>"
				}
				prefix, suffix, found := strings.Cut(p.Text, tag)
				if !thinking {
					if strings.Contains(prefix, "</think>") {
						return nil, fmt.Errorf("unmatched reasoning delimiter in chat completion")
					}
					public.WriteString(prefix)
				}
				if !found {
					break
				}
				thinking = !thinking
				p.Text = suffix
			}
			p.Text = public.String()
			if p.Text == "" {
				continue
			}
		default:
			if thinking {
				continue
			}
		}
		b, err := p.block()
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}
