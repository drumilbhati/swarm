package connection

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"math/rand"
	"net/http"
	"sync"
	"time"

	decisionengine "github.com/drumilbhati/swarm/cmd/internal/worker/decision_engine"
	"github.com/drumilbhati/swarm/cmd/internal/worker/executor"
	"github.com/drumilbhati/swarm/cmd/internal/worker/telemetry"
)

const (
	colorReset  = "\033[0m"
	colorCyan   = "\033[1;36m" // Bold Cyan: task received from coordinator
	colorGreen  = "\033[1;32m" // Bold Green: task result sent to coordinator
	colorYellow = "\033[1;33m" // Bold Yellow: worker headroom
)

type Connection struct {
	coordinatorURLs    []string // Changed to slice of URLs for work stealing
	httpClient         *http.Client
	pollInterval       time.Duration
	failCount          int
	logMu              sync.Mutex
	lastHeadroomLog    time.Time
	claimedCoordinator string
	pendingRelease     string

	telemetry telemetry.Telemetry
	decision  *decisionengine.DecisionEngineData
	exec      executor.Executor
}

type Headroom struct {
	CapacityVersion        int     `json:"capacity_version,omitempty"`
	AvailableCPUCores      float64 `json:"available_cpu_cores"`
	AvailableMemoryBytes   float64 `json:"available_memory_bytes"`
	AvailableTaskSlots     int64   `json:"available_task_slots"`
	AvailableSystemCPU     float64 `json:"available_system_cpu"`
	AvailableSystemMemory  float64 `json:"available_system_memory"` // in bytes
	AvailableProcessCPU    float64 `json:"available_process_cpu"`
	AvailableProcessMemory float64 `json:"available_process_memory"` // in bytes
}

func (c *Connection) reportResult(ctx context.Context, taskID string, result executor.Result) error {
	return c.reportResultTo(ctx, taskID, result, c.coordinatorURLs)
}

func (c *Connection) reportResultTo(ctx context.Context, taskID string, result executor.Result, coordinators []string) error {
	body, err := json.Marshal(result)
	if err != nil {
		return err
	}
	for _, base := range coordinators {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/tasks/%s/result", base, taskID), bytes.NewReader(body))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.httpClient.Do(req)
		if err != nil {
			continue
		}
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			log.Printf("%s[RESULT SENT] Successfully sent result for task %s to coordinator %s%s",
				colorGreen, taskID, base, colorReset)
			return nil
		}
	}
	return fmt.Errorf("no coordinator accepted result")
}

func NewConnection(urls []string, poll time.Duration, tel telemetry.Telemetry, dec *decisionengine.DecisionEngineData, exe executor.Executor) *Connection {
	return &Connection{
		coordinatorURLs: urls,
		httpClient:      &http.Client{Timeout: 5 * time.Second},
		pollInterval:    poll,
		telemetry:       tel,
		decision:        dec,
		exec:            exe,
	}
}

func (c *Connection) Start(ctx context.Context, cancel context.CancelFunc) {
	go c.heartbeatLoop(ctx, cancel)

	ticker := time.NewTicker(c.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.pollAndSubmit(ctx)
		}
	}
}

func (c *Connection) heartbeatLoop(ctx context.Context, cancel context.CancelFunc) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, delivered, err := c.SubmitHeartBeat(ctx)
			if err != nil || !delivered {
				c.failCount++
				fmt.Printf("Heartbeat error (consecutive failures: %d): %v\n", c.failCount, err)
				if c.failCount >= 3 {
					fmt.Println("CRITICAL: Partition Guard 1 triggered! 3 consecutive heartbeats failed. Self-terminating worker...")
					if cancel != nil {
						cancel()
					}
					return
				}
			} else {
				c.failCount = 0
			}
		}
	}
}

func (c *Connection) pollAndSubmit(ctx context.Context) {
	if c.pendingRelease != "" {
		if err := c.releaseTask(ctx, c.pendingRelease); err != nil {
			log.Printf("Task release pending: %v", err)
			return
		}
		c.pendingRelease = ""
	}
	stats, err := c.telemetry.GetUsage()
	if err != nil {
		fmt.Printf("Telemetry error: %v\n", err)
		return
	}

	headroom := c.calculateHeadroom(stats)
	if headroom.AvailableTaskSlots == 0 {
		return
	}

	task, found, err := c.pollCoordinator(ctx, headroom)
	if err != nil {
		fmt.Printf("Poll error: %v\n", err)
		return
	}
	if !found {
		return
	}

	// Refresh measured headroom after the request, then reserve atomically.
	fresh, refreshErr := c.telemetry.GetUsage()
	if refreshErr == nil {
		c.decision.UpdateTelemetry(fresh)
	}
	owner := c.claimedCoordinator
	accepted := refreshErr == nil && c.decision.SubmitContext(ctx, task, c.exec, func(result executor.Result, err error) {
		if reportErr := c.reportResultTo(context.Background(), task.ID, result, []string{owner}); reportErr != nil {
			log.Printf("Result report failed for %s: %v", task.ID, reportErr)
		}
	})
	if !accepted {
		c.pendingRelease = task.ID
		if err := c.releaseTask(ctx, task.ID); err != nil {
			log.Printf("Task release pending: %v", err)
		} else {
			c.pendingRelease = ""
		}
	}
}

func (c *Connection) releaseTask(ctx context.Context, id string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/tasks/%s/release", c.claimedCoordinator, id), nil)
	if err != nil {
		return err
	}
	worker, err := workerID()
	if err != nil {
		return err
	}
	req.Header.Set("X-Worker-ID", worker)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("release task %s: HTTP %d", id, resp.StatusCode)
	}
	return nil
}

func (c *Connection) calculateHeadroom(stats telemetry.UsageStats) Headroom {
	c.decision.UpdateTelemetry(stats)
	capacity := c.decision.Capacity()

	return Headroom{
		CapacityVersion:        1,
		AvailableCPUCores:      capacity.CPUCores,
		AvailableMemoryBytes:   capacity.MemoryBytes,
		AvailableTaskSlots:     capacity.Slots,
		AvailableSystemCPU:     math.Max(0, (100-stats.SystemCPUUsage)*stats.TotalCPUCores/100),
		AvailableSystemMemory:  math.Max(0, stats.AvailableSystemMemory),
		AvailableProcessCPU:    capacity.CPUCores,
		AvailableProcessMemory: capacity.MemoryBytes,
	}
}

func (c *Connection) pollCoordinator(ctx context.Context, headroom Headroom) (executor.Task, bool, error) {
	jsonBytes, err := json.Marshal(headroom)
	if err != nil {
		return executor.Task{}, false, err
	}

	n := len(c.coordinatorURLs)
	if n == 0 {
		return executor.Task{}, false, fmt.Errorf("no coordinator URLs configured")
	}

	// Choose a random starting offset to distribute initial poll requests evenly
	offset := rand.Intn(n)

	// Work-stealing loop: poll coordinators starting from a random index
	for i := 0; i < n; i++ {
		targetIdx := (offset + i) % n
		coordURL := c.coordinatorURLs[targetIdx]

		c.logMu.Lock()
		if time.Since(c.lastHeadroomLog) >= 10*time.Second {
			log.Printf("%s[HEADROOM] %s | System: CPU %.2f cores, RAM %.1f MiB (%.0f B) | Worker: CPU %.2f cores, RAM %.1f MiB (%.0f B), slots %d%s",
				colorYellow,
				coordURL,
				headroom.AvailableSystemCPU,
				headroom.AvailableSystemMemory/(1024*1024),
				headroom.AvailableSystemMemory,
				headroom.AvailableCPUCores,
				headroom.AvailableMemoryBytes/(1024*1024),
				headroom.AvailableMemoryBytes,
				headroom.AvailableTaskSlots,
				colorReset,
			)
			c.lastHeadroomLog = time.Now()
		}
		c.logMu.Unlock()

		url := fmt.Sprintf("%s/tasks/poll", coordURL)
		req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(jsonBytes))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		id, idErr := workerID()
		if idErr != nil {
			return executor.Task{}, false, idErr
		}
		req.Header.Set("X-Worker-ID", id)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			// Resilient fallback: log warning and try stealing from next coordinator
			fmt.Printf("Warning: coordinator %s unreachable, attempting steal...\n", coordURL)
			continue
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusNoContent {
			// No tasks fit on this coordinator: try next coordinator
			continue
		}

		if resp.StatusCode != http.StatusOK {
			continue
		}

		var task executor.Task
		if err := json.NewDecoder(resp.Body).Decode(&task); err != nil {
			continue
		}

		// Task successfully claimed!
		c.claimedCoordinator = coordURL
		log.Printf("%s[TASK RECEIVED] Received task %s (image: %s) from coordinator %s%s",
			colorCyan, task.ID, task.Image, coordURL, colorReset)
		return task, true, nil
	}

	// Checked all coordinators, none had matching pending tasks
	return executor.Task{}, false, nil
}
