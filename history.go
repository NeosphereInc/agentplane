package engine

import (
	"slices"
	"sync"
)

// historyBytes bounds the payload bytes each MemoryLogger or GroupHistory
// retains. A process normally holds one of each, so history stays under
// 128 MiB while a store still fits dozens of full text contexts or several
// inline media turns.
const historyBytes = 64 << 20

// MessageLogger stores entries by conversation. Append accepts one batch, so
// trimming old turns can keep each assistant tool call with all its results.
// Messages returns a snapshot. A positive limit requests the newest entries;
// MemoryLogger includes the entire oldest selected batch. Zero reads all.
type MessageLogger[T any] interface {
	Append(conversation string, entries ...T)
	Messages(conversation string, limit int) []T
}

type MemoryLogger struct {
	mu      sync.Mutex
	batches recentRows[[]Message]
}

// NewMemoryLogger keeps the newest batches per conversation. Past its bounds,
// including historyBytes, it drops whole batches oldest first from the least
// recently appended conversation, always keeping the newest batch. Entries
// are immutable after Append.
func NewMemoryLogger(maxConversations, maxBatches int) *MemoryLogger {
	return &MemoryLogger{batches: newRecentRows(maxConversations, maxBatches, messagesBytes)}
}

func (l *MemoryLogger) Append(conversation string, entries ...Message) {
	if len(entries) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.batches.append(conversation, slices.Clone(entries))
}

func (l *MemoryLogger) Messages(conversation string, limit int) []Message {
	l.mu.Lock()
	defer l.mu.Unlock()
	batches := l.batches.rows[conversation]
	if limit > 0 {
		first := len(batches)
		for first > 0 && limit > 0 {
			first--
			limit -= len(batches[first])
		}
		batches = batches[first:]
	}
	return slices.Concat(batches...)
}

// recentRows keeps rows by key in append order. It is not safe for concurrent use.
type recentRows[T any] struct {
	maxKeys, maxRows int
	size             func(T) int
	bytes            int
	order            []string // least recently appended first
	rows             map[string][]T
}

func newRecentRows[T any](maxKeys, maxRows int, size func(T) int) recentRows[T] {
	return recentRows[T]{maxKeys: max(1, maxKeys), maxRows: max(1, maxRows), size: size, rows: make(map[string][]T)}
}

func (r *recentRows[T]) append(key string, row T) {
	if i := slices.Index(r.order, key); i >= 0 {
		r.order = slices.Delete(r.order, i, i+1)
	}
	r.order = append(r.order, key)
	r.rows[key] = append(r.rows[key], row)
	r.bytes += r.size(row)
	if len(r.rows[key]) > r.maxRows {
		r.dropOldest(key)
	}
	for len(r.order) > r.maxKeys || r.bytes > historyBytes && (len(r.order) > 1 || len(r.rows[key]) > 1) {
		r.dropOldest(r.order[0])
	}
}

func (r *recentRows[T]) dropOldest(key string) {
	rows := r.rows[key]
	r.bytes -= r.size(rows[0])
	if rows = slices.Delete(rows, 0, 1); len(rows) > 0 {
		r.rows[key] = rows
		return
	}
	delete(r.rows, key)
	r.order = slices.DeleteFunc(r.order, func(k string) bool { return k == key })
}

func messagesBytes(messages []Message) int {
	n := 0
	for _, m := range messages {
		n += blocksBytes(m.Content)
	}
	return n
}

func blocksBytes(blocks []Block) int {
	n := 0
	for _, b := range blocks {
		n += len(b.Text) + len(b.ID) + len(b.Name) + len(b.Input) + len(b.MIMEType) + len(b.Data) + len(b.URI) + blocksBytes(b.Content)
	}
	return n
}
