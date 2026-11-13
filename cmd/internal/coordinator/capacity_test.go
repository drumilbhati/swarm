package coordinator

import (
	"github.com/drumilbhati/swarm/cmd/internal/worker/connection"
	"github.com/drumilbhati/swarm/cmd/internal/worker/executor"
	"testing"
)

func TestWorkerCapacityAndRelease(t *testing.T) {
	c := NewCoordinator()
	task := executor.Task{ID: "budget-task", ResourceRequirement: executor.ResourceRequirement{CPUCores: 1, MemoryBytes: 1024}}
	if err := c.SubmitTask(task); err != nil {
		t.Fatal(err)
	}
	hr := connection.Headroom{CapacityVersion: 1, AvailableCPUCores: 2, AvailableMemoryBytes: 512, AvailableTaskSlots: 1, AvailableSystemMemory: 1e9}
	if _, found := c.MatchTask(hr, "worker"); found {
		t.Fatal("machine availability bypassed worker budget")
	}
	hr.AvailableMemoryBytes = 2048
	hr.AvailableTaskSlots = 0
	if _, found := c.MatchTask(hr, "worker"); found {
		t.Fatal("assigned task with no slots")
	}
	hr.AvailableTaskSlots = 1
	if _, found := c.MatchTask(hr, "worker"); !found {
		t.Fatal("matching task not assigned")
	}
	if err := c.ReleaseTask("other-worker", task.ID); err != nil {
		t.Fatal(err)
	}
	if _, found := c.MatchTask(hr, "worker"); found {
		t.Fatal("another worker released assignment")
	}
	for i := 0; i < 2; i++ {
		if err := c.ReleaseTask("worker", task.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, found := c.MatchTask(hr, "worker"); !found {
		t.Fatal("released task lost")
	}
	if _, found := c.MatchTask(hr, "worker"); found {
		t.Fatal("duplicate release duplicated task")
	}
}
