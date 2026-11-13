package coordinator

import (
	"context"
	"fmt"
	"math"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/drumilbhati/swarm/cmd/internal/worker/connection"
	"github.com/drumilbhati/swarm/cmd/internal/worker/executor"
	"github.com/paulmach/orb"
	"github.com/paulmach/orb/quadtree"
)

type OrbTask struct {
	Task        executor.Task
	SubmittedAt time.Time
}

type TaskResult struct {
	TaskID      string    `json:"task_id"`
	Output      string    `json:"output"`
	Error       string    `json:"error,omitempty"`
	CompletedAt time.Time `json:"completed_at"`
}

func (ot OrbTask) Point() orb.Point {
	return orb.Point{
		ot.Task.ResourceRequirement.CPU(),
		ot.Task.ResourceRequirement.Memory(),
	}
}

type Coordinator struct {
	mu          sync.Mutex
	tree        *quadtree.Quadtree
	workers     map[string]time.Time
	workerTasks map[string][]executor.Task
	results     map[string]TaskResult
}

func NewCoordinator() *Coordinator {
	maxCPU := 128.0
	maxMemory := 1024.0 * 1024.0 * 1024.0

	if val, err := strconv.ParseFloat(os.Getenv("MAX_CPU"), 64); err == nil && val > 0 {
		maxCPU = val
	}
	if val, err := strconv.ParseFloat(os.Getenv("MAX_MEMORY"), 64); err == nil && val > 0 {
		maxMemory = val
	}

	maxBound := orb.Bound{
		Min: orb.Point{0, 0},
		Max: orb.Point{maxCPU, maxMemory},
	}
	return &Coordinator{
		tree:        quadtree.New(maxBound),
		workers:     make(map[string]time.Time),
		workerTasks: make(map[string][]executor.Task),
		results:     make(map[string]TaskResult),
	}
}

func (c *Coordinator) StoreResult(taskID string, result TaskResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	result.TaskID = taskID
	result.CompletedAt = time.Now().UTC()
	c.results[taskID] = result
	for worker, tasks := range c.workerTasks {
		for i, task := range tasks {
			if task.ID == taskID {
				c.workerTasks[worker] = append(tasks[:i], tasks[i+1:]...)
				break
			}
		}
	}
}

func (c *Coordinator) Result(taskID string) (TaskResult, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.results[taskID]
	return r, ok
}

func (c *Coordinator) MatchTask(workerHeadroom connection.Headroom, workerId string) (executor.Task, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	K := 50

	if val, err := strconv.Atoi(os.Getenv("MAX_TASKS")); err == nil && val > 0 {
		K = val
	}

	cpu, memory := workerHeadroom.AvailableCPUCores, workerHeadroom.AvailableMemoryBytes
	if workerHeadroom.CapacityVersion == 0 {
		cpu, memory = workerHeadroom.AvailableSystemCPU, workerHeadroom.AvailableSystemMemory
	} else if workerHeadroom.AvailableTaskSlots <= 0 {
		return executor.Task{}, false
	}
	if cpu < 0 || memory < 0 || math.IsNaN(cpu) || math.IsNaN(memory) || math.IsInf(cpu, 0) || math.IsInf(memory, 0) {
		return executor.Task{}, false
	}
	queryPoint := orb.Point{cpu, memory}

	// search in quadtree to find valid matchess
	matches := c.tree.KNearestMatching(
		nil,
		queryPoint,
		K,
		func(p orb.Pointer) bool {
			ot := p.(OrbTask)
			return ot.Task.ResourceRequirement.CPU() <= cpu && ot.Task.ResourceRequirement.Memory() <= memory
		},
	)
	if len(matches) == 0 {
		return executor.Task{}, false
	}

	var bestTask *OrbTask
	for _, ptr := range matches {
		ot := ptr.(OrbTask)
		if ot.Task.ResourceRequirement.CPU() <= cpu && ot.Task.ResourceRequirement.Memory() <= memory {
			// select the oldest timestamp to prevent starvation
			if bestTask == nil || ot.SubmittedAt.Before(bestTask.SubmittedAt) {
				bestTask = &ot
			}
		}
	}

	if bestTask != nil {
		if workerId != "" && len(c.workers) > 0 {
			if _, registered := c.workers[workerId]; !registered {
				// Unregistered worker: preserve task in Quadtree
				return executor.Task{}, false
			}
		}
		c.tree.Remove(*bestTask, func(p orb.Pointer) bool {
			return p.(OrbTask).Task.ID == bestTask.Task.ID
		})
		if workerId != "" {
			c.workerTasks[workerId] = append(c.workerTasks[workerId], bestTask.Task)
		}
		return bestTask.Task, true
	}
	return executor.Task{}, false
}

func (c *Coordinator) CompleteTask(workerID, taskID string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	tasks, exists := c.workerTasks[workerID]
	if !exists {
		return
	}
	for i, t := range tasks {
		if t.ID == taskID {
			c.workerTasks[workerID] = append(tasks[:i], tasks[i+1:]...)
			break
		}
	}
}

func (c *Coordinator) SubmitTask(task executor.Task) error {
	if !task.ResourceRequirement.Valid() {
		return fmt.Errorf("invalid resource requirements")
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	err := c.tree.Add(OrbTask{
		Task:        task,
		SubmittedAt: time.Now(),
	})
	return err
}

// ReleaseTask is idempotent: only an assignment owned by this worker is requeued.
func (c *Coordinator) ReleaseTask(worker, taskID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, task := range c.workerTasks[worker] {
		if task.ID != taskID {
			continue
		}
		if err := c.tree.Add(OrbTask{Task: task, SubmittedAt: time.Now()}); err != nil {
			return err
		}
		c.workerTasks[worker] = append(c.workerTasks[worker][:i], c.workerTasks[worker][i+1:]...)
		return nil
	}
	return nil
}

func (c *Coordinator) EvictDeadWorkers(timeout time.Duration) []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	var evicted []string
	for workerID, lastSeen := range c.workers {
		if now.Sub(lastSeen) > timeout {
			delete(c.workers, workerID)
			evicted = append(evicted, workerID)
		}
	}
	return evicted
}

func (c *Coordinator) StartLivenessSweeper(ctx context.Context, checkInterval time.Duration, livenessTimeout time.Duration) {
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			evicted := c.EvictDeadWorkers(livenessTimeout)
			if len(evicted) > 0 {
				c.RetrieveTasks(evicted)
			}
		}
	}
}

func (c *Coordinator) RetrieveTasks(evicted []string) {
	c.mu.Lock()
	var tasksToReque []executor.Task
	for _, id := range evicted {
		tasksToReque = append(tasksToReque, c.workerTasks[id]...)
		delete(c.workerTasks, id)
	}
	c.mu.Unlock()

	for _, t := range tasksToReque {
		_ = c.SubmitTask(t)
	}
}
