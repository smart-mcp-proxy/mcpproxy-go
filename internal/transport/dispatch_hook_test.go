package transport

import (
	"context"
	"testing"
)

// TestDispatchHook_RunsAtEveryHandOff: MarkDispatched runs the hook on ctx at
// each hand-off, with or without a call recorder; a ctx without a hook is
// unaffected.
func TestDispatchHook_RunsAtEveryHandOff(t *testing.T) {
	n := 0
	ctx := WithDispatchHook(context.Background(), func() { n++ })
	MarkDispatched(ctx)
	ctx, rec := WithCallRecorder(ctx)
	MarkDispatched(ctx)
	if n != 2 {
		t.Fatalf("hook ran %d times, want 2", n)
	}
	if got := rec.Snapshot().Dispatches; got != 1 {
		t.Fatalf("dispatches = %d, want 1", got)
	}
	MarkDispatched(context.Background()) // no hook: nothing to run
	if WithDispatchHook(ctx, nil) != ctx {
		t.Fatal("a nil hook must leave ctx unchanged")
	}
}
