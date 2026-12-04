package syncengine

import (
	"slices"
	"testing"
	"time"
)

func TestWorkQueuePriorityAndInFlightSerialization(t *testing.T) {
	q := newWorkQueue()
	now := time.Unix(1000, 0)

	q.Enqueue("bulk-a.md", PriorityBulk, "fullscan", now, 0)
	q.Enqueue("bulk-b.md", PriorityBulk, "fullscan", now, 0)
	q.Enqueue("high-1.md", PriorityHigh, "file-open", now, 0)

	t1, ok := q.PopNext(false)
	if !ok || t1.Path != "high-1.md" || t1.Priority != PriorityHigh {
		t.Fatalf("expected PriorityHigh task first, got %+v (ok=%v)", t1, ok)
	}
	q.Finish(t1.Path)

	t2, ok := q.PopNext(false)
	if !ok || t2.Path != "bulk-a.md" {
		t.Fatalf("expected bulk-a.md, got %+v", t2)
	}
	// While bulk-a.md is in-flight AND re-queued at PriorityHigh, PopNext holds
	// bulk-b.md because PriorityHigh strictly preempts PriorityBulk, while
	// another unrelated PriorityHigh path CAN run concurrently.
	q.Enqueue("bulk-a.md", PriorityHigh, "modify", now, 0)
	q.Enqueue("high-2.md", PriorityHigh, "open", now, 0)
	t3, ok := q.PopNext(false)
	if !ok || t3.Path != "high-2.md" {
		t.Fatalf("expected concurrent high-2.md while bulk-a.md is in-flight, got %+v", t3)
	}
	q.Finish("high-2.md")
	if _, ok := q.PopNext(false); ok {
		t.Fatalf("expected neither re-queued bulk-a.md (in-flight) nor bulk-b.md (preempted by highLane) to pop")
	}

	q.Finish("bulk-a.md")
	t4, ok := q.PopNext(false)
	if !ok || t4.Path != "bulk-a.md" || t4.Priority != PriorityHigh {
		t.Fatalf("expected re-queued bulk-a.md at PriorityHigh after Finish, got %+v", t4)
	}
	q.Finish("bulk-a.md")
	t5, ok := q.PopNext(false)
	if !ok || t5.Path != "bulk-b.md" {
		t.Fatalf("expected bulk-b.md after highLane emptied, got %+v", t5)
	}
	q.Finish("bulk-b.md")
}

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
			if !slices.Equal(got, tc.want) {
				t.Fatalf("popped %v, want %v", got, tc.want)
			}
		})
	}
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

// TestRequeueKeepsOpenedPriority covers Phase 6 review finding 7: an opened task
// sent back onto a path queued again at a lower priority keeps its place in
// the interactive lane.
func TestRequeueKeepsOpenedPriority(t *testing.T) {
	q := newWorkQueue()
	now := time.Now()
	q.Enqueue("n.md", PriorityInteractive, sourceOpen, now, 0)
	q.MarkOpened("n.md", now)
	task, _ := q.PopNext(false)
	q.FinishTask(task)
	q.Enqueue("n.md", PriorityHigh, "drive-change", now, 7) // queued again by the drain
	q.Requeue(task)
	got := q.queued["n.md"]
	if got.Priority != PriorityInteractive || !slices.Contains(q.interactiveLane, "n.md") || slices.Contains(q.highLane, "n.md") {
		t.Fatalf("priority %v, interactive %v, high %v: want the interactive lane only", got.Priority, q.interactiveLane, q.highLane)
	}
	if !slices.Contains(got.BatchIDs, 7) || got.OpenedAt.IsZero() {
		t.Fatalf("merge lost the batch or the open time: %+v", got)
	}
}
