package spawn

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/NeosphereInc/agentplane"
)

func TestObservationFramesPreserveWorkResult(t *testing.T) {
	const limit = 1024
	var pipe bytes.Buffer
	id := engine.NewAgentID()
	input := json.RawMessage(" {broken ")
	observations := []engine.Message{
		{Role: "assistant", Content: []engine.Block{{Type: "tool_use", ID: "attempt", Input: input}}},
		{Role: "tool", Content: []engine.Block{{Type: "tool_result", Content: []engine.Block{{Type: "text", Text: strings.Repeat("x", limit)}}}}},
		{Role: "assistant", Content: []engine.Block{{Type: "text", Text: "finished"}}},
	}
	for _, msg := range observations {
		if err := writeObservation(&pipe, id, msg, limit); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeFrame(&pipe, result{Blocks: observations[2].Content}); err != nil {
		t.Fatal(err)
	}
	for i, wantType := range []string{"tool_use", "observation_omitted", "text"} {
		var frame result
		if err := readFrame(&pipe, &frame); err != nil {
			t.Fatal(err)
		}
		event := frame.Observation
		if event == nil || event.AgentID != id || event.Role != observations[i].Role || len(event.Content) != 1 {
			t.Fatalf("frame %d lost observation metadata: %+v", i, event)
		}
		block := messageBlocks(event.Content)[0]
		if block.Type != wantType || (i == 0 && !bytes.Equal(block.Input, input)) {
			t.Fatalf("frame %d has unexpected content: %+v", i, block)
		}
	}
	var reply result
	if err := readFrame(&pipe, &reply); err != nil || reply.Failed || len(reply.Blocks) != 1 || reply.Blocks[0].Text != "finished" {
		t.Fatalf("unexpected final result: %+v, %v", reply, err)
	}
}
