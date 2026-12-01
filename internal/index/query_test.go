package index

import (
	"context"
	"fmt"
	"testing"
)

func TestTasksWithTicket(t *testing.T) {
	ix := openTemp(t)
	applyEvents(t, ix, multiDeviceCorpus(t))
	ctx := context.Background()

	for _, tc := range []struct {
		provider, key string
		want          []string
	}{
		{"", "BLA-2", []string{taskA}},
		{"", "bla-2", []string{taskA}},
		{"linear", "BLA-2", []string{taskA}},
		{"jira", "BLA-2", nil},
		{"", "BLA-1", nil}, // unlinked
		{"jira", "ops-12", []string{taskB}},
	} {
		tasks, err := ix.TasksWithTicket(ctx, tc.provider, tc.key)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, task := range tasks {
			got = append(got, task.ID)
		}
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("TasksWithTicket(%q, %q) = %v, want %v", tc.provider, tc.key, got, tc.want)
		}
	}
}

func TestTaskThreads(t *testing.T) {
	ix := openTemp(t)
	applyEvents(t, ix, multiDeviceCorpus(t))
	ctx := context.Background()

	// s1 has segments on A and B, its latest on B; s2 one on C.
	for task, want := range map[string]string{
		taskA: "claude/s1 seg-task " + taskB + " branch ske-3",
		taskB: "claude/s1 seg-task " + taskB + " branch ske-3",
		taskC: "codex/s2 seg-task " + taskC + " branch ",
	} {
		threads, err := ix.TaskThreads(ctx, task)
		if err != nil {
			t.Fatal(err)
		}
		if len(threads) != 1 {
			t.Fatalf("TaskThreads(%s) = %+v", task, threads)
		}
		th := threads[0]
		if got := fmt.Sprintf("%s/%s seg-task %s branch %s", th.Harness, th.Session, th.Task, th.Branch); got != want {
			t.Errorf("TaskThreads(%s) = %q, want %q", task, got, want)
		}
	}
	if threads, err := ix.TaskThreads(ctx, "01JDW8H2C5E9QK7M3T1V6R4XNZ"); err != nil || len(threads) != 0 {
		t.Errorf("TaskThreads of an unknown task = %+v, %v", threads, err)
	}
}
