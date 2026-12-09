package engine

import (
	"slices"
	"sync"
)

// LoggedMessage is an observed model-facing message. Sequence is assigned by
// the owning GroupHistory and increases across all of its groups.
type LoggedMessage struct {
	Sequence uint64
	Key      GroupAgentKey
	Message  Message
}

// GroupHistory retains recent observations from the agents in each group.
// It is safe for concurrent use. It never supplies a runner's model context.
type GroupHistory struct {
	mu       sync.Mutex
	sequence uint64
	groups   recentRows[LoggedMessage]
}

// NewGroupHistory bounds the number of groups and the messages per group.
// Past its bounds, including historyBytes, it drops rows oldest first from the
// least recently recorded group, always keeping the newest row.
func NewGroupHistory(maxGroups, maxMessages int) *GroupHistory {
	return &GroupHistory{groups: newRecentRows(maxGroups, maxMessages, func(row LoggedMessage) int {
		return blocksBytes(row.Message.Content)
	})}
}

func cloneBlocks(blocks []Block) []Block {
	copied := slices.Clone(blocks)
	for i := range copied {
		copied[i].Data = slices.Clone(copied[i].Data)
		copied[i].Input = slices.Clone(copied[i].Input)
		if copied[i].Content != nil {
			copied[i].Content = cloneBlocks(copied[i].Content)
		}
	}
	return copied
}

// Record snapshots a message at observation time, including messages from
// turns that may subsequently fail. A missing group or agent has no history.
// Caller-owned blocks can be reused on return.
func (h *GroupHistory) Record(key GroupAgentKey, msg Message) {
	if !key.valid() {
		return
	}
	msg.Content = cloneBlocks(msg.Content)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sequence++
	h.groups.append(key.GroupID, LoggedMessage{Sequence: h.sequence, Key: key, Message: msg})
}

// GroupMessages returns the group's retained messages in observation order.
func (h *GroupHistory) GroupMessages(groupID string) []LoggedMessage {
	return h.messages(groupID, nil)
}

// AgentMessages returns messages matching both parts of key in observation order.
func (h *GroupHistory) AgentMessages(key GroupAgentKey) []LoggedMessage {
	return h.messages(key.GroupID, &key.AgentID)
}

func (h *GroupHistory) messages(groupID string, agentID *AgentID) []LoggedMessage {
	h.mu.Lock()
	var rows []LoggedMessage
	for _, row := range h.groups.rows[groupID] {
		if agentID == nil || row.Key.AgentID == *agentID {
			rows = append(rows, row)
		}
	}
	h.mu.Unlock()
	// Stored payloads are immutable. Copy their bytes outside the lock so a
	// reader taking a large media snapshot does not hold up other groups.
	for i := range rows {
		rows[i].Message.Content = cloneBlocks(rows[i].Message.Content)
	}
	return rows
}
