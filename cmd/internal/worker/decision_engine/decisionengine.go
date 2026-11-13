package decisionengine

import (
	"context"
	"log"
	"math"
	"sync"

	"github.com/drumilbhati/swarm/cmd/internal/worker/executor"
	"github.com/drumilbhati/swarm/cmd/internal/worker/telemetry"
)

type DecisionEngineData struct {
	mu                          sync.RWMutex
	Threshold                   telemetry.UsageStats
	Stats                       telemetry.UsageStats
	ActiveTasks                 int64
	ConcurrencyLimit            int64
	reservedCPU, reservedMemory float64
}

type Capacity struct {
	CPUCores    float64
	MemoryBytes float64
	Slots       int64
}

func (d *DecisionEngineData) UpdateTelemetry(stats telemetry.UsageStats) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Stats = stats
}

func (d *DecisionEngineData) Capacity() Capacity {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.capacity()
}

// Measured headroom and reservation headroom are independent upper bounds.
// Do not subtract reservations from measured headroom: that double counts
// running containers already reflected in host/cgroup usage.
func (d *DecisionEngineData) capacity() Capacity {
	s := d.Stats
	cpuBudget := s.WorkerCPUCores
	if cpuBudget == 0 {
		cpuBudget = s.TotalCPUCores
	}
	memoryBudget := s.WorkerMemoryBytes
	if memoryBudget == 0 {
		memoryBudget = s.TotalSystemMemory
	}
	cpuThreshold := d.Threshold.SystemCPUUsage
	if cpuThreshold <= 0 {
		cpuThreshold = 100
	}
	memThreshold := d.Threshold.SystemMemoryUsage
	if memThreshold <= 0 {
		memThreshold = 100
	}
	cpuHeadroom := math.Max(0, (cpuThreshold-s.SystemCPUUsage)*s.TotalCPUCores/100)
	memoryHeadroom := math.Max(0, (memThreshold-s.SystemMemoryUsage)*s.TotalSystemMemory/100)
	memoryHeadroom = math.Min(memoryHeadroom, s.AvailableSystemMemory)
	if s.MemoryLimited {
		memoryHeadroom = math.Min(memoryHeadroom, s.MemoryHeadroom)
	}
	return Capacity{
		CPUCores:    math.Max(0, math.Min(cpuBudget-d.reservedCPU, cpuHeadroom)),
		MemoryBytes: math.Max(0, math.Min(memoryBudget-s.WorkerRSS-d.reservedMemory, memoryHeadroom)),
		Slots:       max(0, d.ConcurrencyLimit-d.ActiveTasks),
	}
}

func (d *DecisionEngineData) canFit(task executor.Task) bool {
	c := d.capacity()
	r := task.ResourceRequirement
	return r.Valid() && c.Slots > 0 && r.CPU() <= c.CPUCores && r.Memory() <= c.MemoryBytes
}

func (d *DecisionEngineData) Submit(task executor.Task, exec executor.Executor, done func(executor.Result, error)) bool {
	return d.SubmitContext(context.Background(), task, exec, done)
}

func (d *DecisionEngineData) SubmitContext(ctx context.Context, task executor.Task, exec executor.Executor, done func(executor.Result, error)) bool {
	d.mu.Lock()
	if !d.canFit(task) {
		d.mu.Unlock()
		return false
	}
	d.ActiveTasks++
	d.reservedCPU += task.ResourceRequirement.CPU()
	d.reservedMemory += task.ResourceRequirement.Memory()
	d.mu.Unlock()
	go func() {
		log.Printf("Starting execution of task %s (image: %s)...", task.ID, task.Image)
		result, err := exec.Execute(ctx, task)
		// Release before network reporting; delivery latency consumes no capacity.
		d.mu.Lock()
		d.ActiveTasks--
		d.reservedCPU = math.Max(0, d.reservedCPU-task.ResourceRequirement.CPU())
		d.reservedMemory = math.Max(0, d.reservedMemory-task.ResourceRequirement.Memory())
		d.mu.Unlock()
		if err != nil {
			result.Error = err.Error()
		}
		if done != nil {
			done(result, err)
		}
		if err != nil {
			log.Printf("Task %s failed: %v", task.ID, err)
		} else {
			log.Printf("Task %s completed successfully", task.ID)
		}
	}()
	return true
}
