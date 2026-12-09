package engine

import (
	"context"

	"github.com/NeosphereInc/agentplane/profile"
)

// RunTurn asks the model for a response, delivers public text and media,
// and executes tool calls in response order. After all calls in a response complete, next receives
// their results together. Its first invocation receives nil.
func RunTurn[B interface{ BlockType() string }, R any](
	ctx context.Context,
	next func(context.Context, []R) ([]B, error),
	callTool func(context.Context, B) (R, error),
	emit func(context.Context, B) error,
) error {
	nextCall := profile.NewRecordedFunction("turn.next", next)
	toolCall := profile.NewRecordedFunction("tool.execute", callTool)
	emitCall := profile.NewRecordedFunction("turn.emit", func(ctx context.Context, b B) (struct{}, error) {
		return struct{}{}, emit(ctx, b)
	})
	var results []R
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		blocks, err := nextCall.Call(ctx, results)
		if err != nil {
			return err
		}
		results = nil
		for _, block := range blocks {
			if err := ctx.Err(); err != nil {
				return err
			}
			switch block.BlockType() {
			case "text", "image", "audio", "video":
				if _, err := emitCall.Call(ctx, block); err != nil {
					return err
				}
			case "tool_use":
				result, err := toolCall.Call(ctx, block)
				if err != nil {
					return err
				}
				results = append(results, result)
			}
		}
		if len(results) == 0 {
			return nil
		}
	}
}
