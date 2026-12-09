package spawn

import (
	"encoding/json"
	"io"

	"github.com/NeosphereInc/agentplane"
)

// An accepted worker may send observations before its final result. Group
// membership comes from the launch context, never from a worker message.
type observation struct {
	AgentID engine.AgentID
	Role    string
	Content []wireBlock
}

// Tool arguments are opaque bytes to the runner. Preserve even malformed JSON
// passed to a tool, instead of interpreting RawMessage while framing history.
type wireBlock struct {
	engine.Block
	Input   []byte
	Content []wireBlock
}

func wireBlocks(blocks []engine.Block) []wireBlock {
	if blocks == nil {
		return nil
	}
	out := make([]wireBlock, len(blocks))
	for i, b := range blocks {
		out[i] = wireBlock{Block: b, Input: b.Input, Content: wireBlocks(b.Content)}
	}
	return out
}

func messageBlocks(blocks []wireBlock) []engine.Block {
	if blocks == nil {
		return nil
	}
	out := make([]engine.Block, len(blocks))
	for i, b := range blocks {
		out[i] = b.Block
		out[i].Input, out[i].Content = b.Input, messageBlocks(b.Content)
	}
	return out
}

// Keep an oversized worker observation’s position, author and role. Its
// payload marker is visible only in host history; execution uses the original.
func writeObservation(w io.Writer, id engine.AgentID, msg engine.Message, limit int) error {
	event := observation{AgentID: id, Role: msg.Role, Content: wireBlocks(msg.Content)}
	frame := result{Observation: &event}
	body, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	if len(body) > limit {
		event.Content = wireBlocks([]engine.Block{{Type: "observation_omitted", Text: "Worker message exceeded the IPC frame limit."}})
		return writeFrame(w, frame)
	}
	return writeBody(w, body)
}
