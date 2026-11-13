package decisionengine

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drumilbhati/swarm/cmd/internal/worker/executor"
	"github.com/drumilbhati/swarm/cmd/internal/worker/telemetry"
)

type blockingExecutor struct {
	release <-chan struct{}
	fail    bool
}

func (e blockingExecutor) Execute(ctx context.Context, task executor.Task) (executor.Result, error) {
	select {
	case <-e.release:
	case <-ctx.Done():
		return executor.Result{}, ctx.Err()
	}
	if e.fail {
		return executor.Result{}, errors.New("execution failed")
	}
	return executor.Result{}, nil
}

func TestConcurrentReservationsAndRelease(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "failure"}[fail], func(t *testing.T) {
			d := &DecisionEngineData{ConcurrencyLimit: 10}
			d.UpdateTelemetry(telemetry.UsageStats{
				TotalCPUCores: 8, WorkerCPUCores: 2,
				TotalSystemMemory: 8192, AvailableSystemMemory: 8192,
				WorkerMemoryBytes: 2048,
			})
			release := make(chan struct{})
			done := make(chan struct{}, 20)
			var wg sync.WaitGroup
			var accepted atomic.Int32
			for i := 0; i < 20; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if d.Submit(executor.Task{ResourceRequirement: executor.ResourceRequirement{CPUCores: 1, MemoryBytes: 1024}}, blockingExecutor{release, fail}, func(executor.Result, error) { done <- struct{}{} }) {
						accepted.Add(1)
					}
				}()
			}
			wg.Wait()
			if accepted.Load() != 2 {
				t.Fatalf("accepted %d tasks; budget permits two", accepted.Load())
			}
			if c := d.Capacity(); c.CPUCores != 0 || c.MemoryBytes != 0 || c.Slots != 8 {
				t.Fatalf("incorrect reservations: %+v", c)
			}
			close(release)
			for i := 0; i < 2; i++ {
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Fatal("task did not finish")
				}
			}
			if c := d.Capacity(); c.CPUCores != 2 || c.MemoryBytes != 2048 || c.Slots != 10 {
				t.Fatalf("capacity leaked: %+v", c)
			}
		})
	}
}

func TestMeasuredHeadroomIsNotDoubleCharged(t *testing.T) {
	d := &DecisionEngineData{ConcurrencyLimit: 2, reservedMemory: 1024, reservedCPU: 1, ActiveTasks: 1}
	d.UpdateTelemetry(telemetry.UsageStats{
		TotalCPUCores: 4, WorkerCPUCores: 2, SystemCPUUsage: 25,
		TotalSystemMemory: 4096, WorkerMemoryBytes: 2048,
		AvailableSystemMemory: 3072, SystemMemoryUsage: 25,
		MemoryLimited: true, MemoryHeadroom: 1024,
	})
	if c := d.Capacity(); c.MemoryBytes != 1024 || c.CPUCores != 1 {
		t.Fatalf("double charged task usage: %+v", c)
	}
}

func TestCancellationReleasesReservations(t *testing.T) {
	d := &DecisionEngineData{ConcurrencyLimit: 1}
	d.UpdateTelemetry(telemetry.UsageStats{TotalCPUCores: 2, WorkerCPUCores: 2, TotalSystemMemory: 2048, AvailableSystemMemory: 2048})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	if !d.SubmitContext(ctx, executor.Task{ResourceRequirement: executor.ResourceRequirement{CPUCores: 1, MemoryBytes: 1024}}, blockingExecutor{release: make(chan struct{})}, func(executor.Result, error) { close(done) }) {
		t.Fatal("task rejected")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancellation not propagated")
	}
	if d.Capacity().Slots != 1 || d.Capacity().MemoryBytes != 2048 {
		t.Fatal("cancellation leaked reservations")
	}
}
