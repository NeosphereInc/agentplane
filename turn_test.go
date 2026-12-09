package engine_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/NeosphereInc/agentplane"
)

type turnBlock struct{ kind, value string }

func (b turnBlock) BlockType() string { return b.kind }

func TestRunTurnProcessesWholeToolBatchBeforeFollowUp(t *testing.T) {
	var events []string
	calls := 0
	next := func(_ context.Context, results []string) ([]turnBlock, error) {
		calls++
		switch calls {
		case 1:
			if results != nil {
				t.Fatalf("initial results = %v", results)
			}
			return []turnBlock{{"text", "start"}, {"image", "image"}, {"thinking", "hidden"}, {"tool_use", "a"}, {"text", "between"}, {"tool_use", "b"}}, nil
		case 2:
			if !slices.Equal(results, []string{"a-result", "b-result"}) {
				t.Fatalf("first batch = %v", results)
			}
			return []turnBlock{{"audio", "audio"}, {"tool_use", "c"}}, nil
		case 3:
			if !slices.Equal(results, []string{"c-result"}) {
				t.Fatalf("second batch = %v", results)
			}
			return []turnBlock{{"video", "video"}, {"text", "done"}}, nil
		}
		t.Fatal("unexpected model call")
		return nil, nil
	}
	call := func(_ context.Context, b turnBlock) (string, error) {
		events = append(events, b.value)
		return b.value + "-result", nil
	}
	emit := func(_ context.Context, b turnBlock) error {
		events = append(events, b.value)
		return nil
	}
	if err := engine.RunTurn(context.Background(), next, call, emit); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(events, []string{"start", "image", "a", "between", "b", "audio", "c", "video", "done"}) {
		t.Fatalf("events = %v", events)
	}
}

func TestRunTurnStopsOnErrors(t *testing.T) {
	failure := errors.New("failed")
	for _, step := range []string{"model", "tool", "emit", "cancel"} {
		t.Run(step, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if step == "cancel" {
				cancel()
			}
			next := func(_ context.Context, results []string) ([]turnBlock, error) {
				if step == "cancel" || results != nil {
					t.Fatal("unexpected model call")
				}
				if step == "model" {
					return nil, failure
				}
				return []turnBlock{{"text", ""}, {"tool_use", ""}}, nil
			}
			call := func(context.Context, turnBlock) (string, error) {
				if step != "tool" {
					t.Fatal("unexpected tool call")
				}
				return "", failure
			}
			emit := func(context.Context, turnBlock) error {
				if step == "emit" {
					return failure
				}
				return nil
			}
			want := failure
			if step == "cancel" {
				want = context.Canceled
			}
			if err := engine.RunTurn(ctx, next, call, emit); !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
		})
	}
}
