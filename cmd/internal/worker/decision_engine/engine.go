package decisionengine

import (
	"github.com/drumilbhati/swarm/cmd/internal/worker/executor"
	"github.com/drumilbhati/swarm/cmd/internal/worker/telemetry"
)

type DecisionEngine interface {
	// Called by Telemetry
	UpdateTelemetry(stats telemetry.UsageStats)

	// Called by Connection loop
	Capacity() Capacity

	// Called by Executor
	Submit(task executor.Task, executor executor.Executor, done func(executor.Result, error)) bool
}
