package syncengine

import (
	"context"
	"testing"
	"time"
)

// TestQueueInteractiveLaneOrder covers rewrite plan P4.4 at the queue level:
// interactive tasks run before High and Bulk ones, the active file first, and a
// queued task is upgraded to the interactive lane, never downgraded.
func TestQueueInteractiveLaneOrder(t *testing.T) {
	now := time.Unix(1000, 0)
	cases := []struct {
		name   string
		active string
		setup  func(q *workQueue)
		want   []string
	}{
		{
			name: "interactive before high before bulk",
			setup: func(q *workQueue) {
				q.Enqueue("bulk.md", PriorityBulk, "fullscan", now, 0)
				q.Enqueue("high.md", PriorityHigh, "modify", now, 0)
				q.Enqueue("open.md", PriorityInteractive, "open", now, 0)
			},
			want: []string{"open.md", "high.md", "bulk.md"},
		},
		{
			name:   "active file first within the interactive lane",
			active: "b.md",
			setup: func(q *workQueue) {
				q.Enqueue("a.md", PriorityInteractive, "open", now, 0)
				q.Enqueue("b.md", PriorityInteractive, "open", now, 0)
			},
			want: []string{"b.md", "a.md"},
		},
		{
			name: "a high task is upgraded and never downgraded",
			setup: func(q *workQueue) {
				q.Enqueue("x.md", PriorityHigh, "drive-change", now, 0)
				q.Enqueue("y.md", PriorityHigh, "modify", now, 0)
				q.Enqueue("y.md", PriorityInteractive, "open", now, 0)
				q.Enqueue("y.md", PriorityBulk, "fullscan", now, 0)
			},
			want: []string{"y.md", "x.md"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := newWorkQueue()
			q.active = tc.active
			tc.setup(q)
			var got []string
			for task, ok := q.PopNext(false); ok; task, ok = q.PopNext(false) {
				got = append(got, task.Path)
				q.FinishTask(task)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("popped %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("popped %v, want %v", got, tc.want)
				}
			}
		})
	}
}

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

// TestQueueDedupesEmptyFolderChecks: repeated empty-folder checks for one
// folder collapse into the one already waiting (B2.14), so they can't pile up
// in the FIFO action lane ahead of other work.
func TestQueueDedupesEmptyFolderChecks(t *testing.T) {
	q := newWorkQueue()
	for range 5 {
		q.EnqueueAction(SyncTask{Kind: TaskTrashEmptyFolder, Path: "Docs"})
	}
	q.EnqueueAction(SyncTask{Kind: TaskTrashEmptyFolder, Path: "Other"})
	q.EnqueueAction(SyncTask{Kind: TaskLocalRename, OldPath: "a.md", Path: "b.md"})
	q.EnqueueAction(SyncTask{Kind: TaskLocalRename, OldPath: "b.md", Path: "c.md"})
	if n := len(q.actionLane); n != 4 {
		t.Fatalf("action lane holds %d tasks, want 4 (one check per folder, every rename kept)", n)
	}
}
