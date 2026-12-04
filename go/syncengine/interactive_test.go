package syncengine

import (
	"context"
	"testing"
)

// TestOpenFileWithPendingRemoteIsInteractive: a Drive change for a file open in a
// view is queued in the interactive lane, and a change already queued lower is
// promoted when the file is opened.
func TestOpenFileWithPendingRemoteIsInteractive(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, "A", "B")
	a, b := h.Device("A"), h.Device("B")
	h.Edit(a, "open.md", "v1\n")
	h.Edit(a, "later.md", "v1\n")
	h.Settle()

	b.eng.SetOpenPaths([]string{"open.md"}, "open.md")
	h.Edit(a, "open.md", "v2\n")
	h.Edit(a, "later.md", "v2\n")
	h.Step(a)
	if err := b.eng.pollDriveChangesOnce(ctx); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if task := b.eng.tryTakeJob(); task == nil || task.Path != "open.md" || task.Priority != PriorityInteractive {
		t.Fatalf("expected the open file's Drive change first and interactive, got %+v", task)
	} else {
		b.eng.finishJob(ctx, task, b.eng.executeTask(ctx, task))
	}
	if task := b.eng.tryTakeJob(); task == nil || task.Path != "later.md" || task.Priority != PriorityHigh {
		t.Fatalf("expected the closed file's change at High, got %+v", task)
	} else {
		b.eng.finishJob(ctx, task, b.eng.executeTask(ctx, task))
	}

	// Opening a file whose Drive change is already queued at High promotes it.
	h.Edit(a, "later.md", "v3\n")
	h.Step(a)
	if err := b.eng.pollDriveChangesOnce(ctx); err != nil {
		t.Fatalf("poll: %v", err)
	}
	b.eng.SetOpenPaths([]string{"open.md", "later.md"}, "later.md")
	if task := b.eng.tryTakeJob(); task == nil || task.Path != "later.md" || task.Priority != PriorityInteractive {
		t.Fatalf("expected the newly opened file promoted to interactive, got %+v", task)
	} else {
		b.eng.finishJob(ctx, task, b.eng.executeTask(ctx, task))
	}
	h.AssertConverged("v2", "v3")
}
