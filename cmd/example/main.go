package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	engine "github.com/NeosphereInc/agentplane"
)

type arguments struct {
	Text string `json:"text"`
}

func main() {
	ctx := context.Background()
	client := engine.NewLocalClient()
	leave, err := client.Join("workshop", func(_ context.Context, msg engine.Delivery) error {
		fmt.Printf("Alex heard in %s: %s\n", msg.Conversation, msg.Text)
		return nil
	})
	if err != nil {
		log.Fatal(err)
	}
	defer leave()

	// This local model asks for a tool, then reads its result. Substitute your
	// own Model to use the same runner with a different provider.
	model := engine.ModelFunc(func(_ context.Context, req engine.Request) ([]engine.Block, error) {
		last := req.Messages[len(req.Messages)-1]
		if last.Role == "user" && last.Content[0].Type == "image" {
			return last.Content, nil
		}
		if last.Role == "tool" {
			return []engine.Block{{Type: "text", Text: last.Content[0].Text}}, nil
		}
		input, err := json.Marshal(arguments{Text: last.Content[0].Text})
		if err != nil {
			return nil, err
		}
		return []engine.Block{{Type: "tool_use", ID: rand.Text(), Name: "uppercase", Input: input}}, nil
	})
	uppercase := engine.Tool{
		ToolDefinition: engine.ToolDefinition{Name: "uppercase", Description: "Capitalize text", InputSchema: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`)},
		Call: func(_ context.Context, input json.RawMessage) (string, error) {
			var args arguments
			err := json.Unmarshal(input, &args)
			return strings.ToUpper(args.Text), err
		},
	}
	writer, err := client.AddAgent(engine.Config{Name: "writer", Model: model, Tools: []engine.Tool{uppercase}})
	if err != nil {
		log.Fatal(err)
	}
	defer writer.Close()
	if err := client.Deliver(ctx, engine.Delivery{Kind: engine.Chat, From: "Alex", To: string(writer.AgentID()), Conversation: "workshop", Text: "hello group"}); err != nil {
		log.Fatal(err)
	}
	reader, err := client.AddAgent(engine.Config{Name: "reader", Model: model, Tools: []engine.Tool{uppercase}})
	if err != nil {
		log.Fatal(err)
	}
	defer reader.Close()
	answer, err := reader.Query(ctx, string(writer.AgentID()), "workshop", "hello reader")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s received from %s: %s\n", reader.Name(), writer.Name(), answer.Text)
	postcard := engine.Block{Type: "image", URI: "urn:example:postcard"}
	answer, err = reader.QueryContent(ctx, string(writer.AgentID()), "workshop", []engine.Block{postcard})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s received an image reference: %s\n", reader.Name(), answer.Content[0].URI)
}
