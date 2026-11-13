package connection

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	decisionengine "github.com/drumilbhati/swarm/cmd/internal/worker/decision_engine"
	"github.com/drumilbhati/swarm/cmd/internal/worker/executor"
	"github.com/drumilbhati/swarm/cmd/internal/worker/telemetry"
)

type safeLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *safeLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// MockTelemetry implements telemetry.Telemetry interface
type MockTelemetry struct {
	Stats telemetry.UsageStats
}

type changingTelemetry struct{ calls int }

func (m *changingTelemetry) GetUsage() (telemetry.UsageStats, error) {
	m.calls++
	stats := telemetry.UsageStats{TotalCPUCores: 4, WorkerCPUCores: 2, TotalSystemMemory: 8192, AvailableSystemMemory: 8192, WorkerMemoryBytes: 2048}
	if m.calls > 1 {
		stats.AvailableSystemMemory = 0
	}
	return stats, nil
}

func TestStaleCapacityReturnsTaskToOwner(t *testing.T) {
	t.Setenv("WORKER_ID", "capacity-worker")
	released := make(chan struct{}, 1)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Worker-ID") != "capacity-worker" {
			t.Error("missing assignment identity")
		}
		switch r.URL.Path {
		case "/tasks/poll":
			var h Headroom
			if err := json.NewDecoder(r.Body).Decode(&h); err != nil {
				t.Error(err)
			}
			if h.AvailableMemoryBytes != 2048 || h.AvailableTaskSlots != 1 {
				t.Errorf("incorrect advertisement: %+v", h)
			}
			json.NewEncoder(w).Encode(executor.Task{ID: "stale-task", ResourceRequirement: executor.ResourceRequirement{CPUCores: 1, MemoryBytes: 1024}})
		case "/tasks/stale-task/release":
			released <- struct{}{}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
		}
	}))
	defer server.Close()
	engine := &decisionengine.DecisionEngineData{ConcurrencyLimit: 1}
	conn := NewConnection([]string{server.URL}, time.Second, &changingTelemetry{}, engine, nil)
	conn.pollAndSubmit(context.Background())
	select {
	case <-released:
	default:
		t.Fatal("stale assignment was not returned")
	}
	if conn.pendingRelease != "" || engine.Capacity().Slots != 1 {
		t.Fatal("stale assignment was not safely returned")
	}
}

func (m *MockTelemetry) GetUsage() (telemetry.UsageStats, error) {
	return m.Stats, nil
}

// MockExecutor implements executor.Executor interface
type MockExecutor struct {
	LastExecutedTask executor.Task
	ExecuteCalled    chan bool
}

func (m *MockExecutor) Execute(ctx context.Context, task executor.Task) (executor.Result, error) {
	m.LastExecutedTask = task
	m.ExecuteCalled <- true
	return executor.Result{Output: "ok"}, nil
}

func TestConnection_CalculateHeadroom(t *testing.T) {
	dec := &decisionengine.DecisionEngineData{
		Threshold: telemetry.UsageStats{
			SystemCPUUsage:    70.0,
			SystemMemoryUsage: 80.0,
		},
	}

	conn := &Connection{decision: dec}

	// Case 1: System is using 50% CPU and 60% Memory of 16GB Total Memory
	stats := telemetry.UsageStats{
		TotalCPUCores:         8,
		AvailableSystemMemory: 6 * 1024 * 1024 * 1024,
		SystemCPUUsage:        50.0,
		SystemMemoryUsage:     60.0,
		TotalSystemMemory:     16 * 1024 * 1024 * 1024, // 16 GB
	}

	headroom := conn.calculateHeadroom(stats)

	if headroom.AvailableSystemCPU != 4 || headroom.AvailableCPUCores != 1.6 {
		t.Errorf("Unexpected CPU headroom: %+v", headroom)
	}

	// Available Memory Percent = 80.0 - 60.0 = 20.0%
	// 20% of 16GB = 3.2GB = 3,435,973,836.8 bytes
	expectedMemory := float64(6 * 1024 * 1024 * 1024)
	if headroom.AvailableSystemMemory != expectedMemory {
		t.Errorf("Expected AvailableSystemMemory to be %f, got %f", expectedMemory, headroom.AvailableSystemMemory)
	}
}

func TestConnection_MemoryHeadroomBoundedBySystem(t *testing.T) {
	const totalMemory = 16 * 1024 * 1024 * 1024
	conn := &Connection{decision: &decisionengine.DecisionEngineData{
		Threshold: telemetry.UsageStats{SystemMemoryUsage: 80, ProcessMemoryUsage: 60},
	}}
	for _, tt := range []struct {
		name                      string
		systemUsage, processUsage float64
		systemFree, workerFree    float64
	}{
		{"system limits worker", 60, 1, 40, 20},
		{"process percentage no longer a budget", 20, 55, 80, 60},
		{"system over threshold", 90, 1, 10, 0},
		{"system safety threshold", 20, 70, 80, 60},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hr := conn.calculateHeadroom(telemetry.UsageStats{
				TotalSystemMemory:     totalMemory,
				AvailableSystemMemory: totalMemory * tt.systemFree / 100,
				SystemMemoryUsage:     tt.systemUsage, ProcessMemoryUsage: tt.processUsage,
			})
			if hr.AvailableSystemMemory != totalMemory*tt.systemFree/100 ||
				hr.AvailableProcessMemory != totalMemory*tt.workerFree/100 {
				t.Fatalf("unexpected memory headroom: %+v", hr)
			}
		})
	}
}

func TestConnection_ExplicitOrCgroupMemoryHeadroom(t *testing.T) {
	conn := &Connection{decision: &decisionengine.DecisionEngineData{
		Threshold: telemetry.UsageStats{SystemMemoryUsage: 80, ProcessMemoryUsage: 60},
	}}
	for _, remaining := range []float64{0, 1024, -100} {
		hr := conn.calculateHeadroom(telemetry.UsageStats{
			AvailableSystemMemory: 8 * 1024 * 1024 * 1024,
			TotalSystemMemory:     16 * 1024 * 1024 * 1024,
			SystemMemoryUsage:     20, ProcessMemoryUsage: 1,
			MemoryLimited: true, MemoryHeadroom: remaining,
		})
		want := remaining
		if want < 0 {
			want = 0
		}
		if hr.AvailableSystemMemory != 8*1024*1024*1024 || hr.AvailableMemoryBytes != want {
			t.Fatalf("budget %v not respected: %+v", remaining, hr)
		}
	}
}

func TestConnection_PollCoordinator_NoContent(t *testing.T) {
	// Start in-memory mock HTTP server
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tasks/poll" {
			t.Errorf("Unexpected request path: %s", r.URL.Path)
		}
		if r.Method != "POST" {
			t.Errorf("Unexpected HTTP method: %s", r.Method)
		}

		// Decode the headroom payload sent by the client
		var hr Headroom
		if err := json.NewDecoder(r.Body).Decode(&hr); err != nil {
			t.Errorf("Failed to decode request body: %v", err)
		}

		// Respond with 204 No Content (no tasks fit)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	conn := NewConnection([]string{ts.URL}, 100*time.Millisecond, nil, nil, nil)
	headroom := Headroom{
		AvailableSystemCPU:    10.0,
		AvailableSystemMemory: 1024 * 1024,
	}

	task, found, err := conn.pollCoordinator(context.Background(), headroom)
	if err != nil {
		t.Fatalf("pollCoordinator failed: %v", err)
	}
	if found {
		t.Fatal("expected found to be false for StatusNoContent")
	}
	if task.ID != "" {
		t.Errorf("expected empty task, got ID %s", task.ID)
	}
}

func TestConnection_PollCoordinator_TaskFound(t *testing.T) {
	expectedTask := executor.Task{
		ID:    "task-123",
		Image: "ubuntu",
		Cmd:   []string{"echo", "hello"},
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(expectedTask)
	}))
	defer ts.Close()

	conn := NewConnection([]string{ts.URL}, 100*time.Millisecond, nil, nil, nil)
	task, found, err := conn.pollCoordinator(context.Background(), Headroom{})
	if err != nil {
		t.Fatalf("pollCoordinator failed: %v", err)
	}
	if !found {
		t.Fatal("expected found to be true")
	}
	if task.ID != "task-123" || task.Image != "ubuntu" {
		t.Errorf("decoded task mismatch: %+v", task)
	}
}

func TestConnection_PollAndSubmit_Integration(t *testing.T) {
	expectedTask := executor.Task{
		ID:    "task-456",
		Image: "alpine",
		Cmd:   []string{"sleep", "1"},
	}

	// 1. Mock HTTP server returning task
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(expectedTask)
	}))
	defer ts.Close()

	// 2. Mock Telemetry Stats
	mockTel := &MockTelemetry{
		Stats: telemetry.UsageStats{
			SystemCPUUsage:    20.0,
			SystemMemoryUsage: 30.0,
			TotalSystemMemory: 8 * 1024 * 1024 * 1024,
		},
	}

	// 3. Initialize Decision Engine
	dec := &decisionengine.DecisionEngineData{
		ConcurrencyLimit: 2,
		Threshold: telemetry.UsageStats{
			SystemCPUUsage:    80.0,
			SystemMemoryUsage: 80.0,
		},
	}

	// 4. Mock Executor
	mockExec := &MockExecutor{
		ExecuteCalled: make(chan bool, 1),
	}

	// 5. Instantiate Connection Client
	conn := NewConnection([]string{ts.URL}, 50*time.Millisecond, mockTel, dec, mockExec)

	// Execute pollAndSubmit once
	conn.pollAndSubmit(context.Background())

	// Assert task was executing in background
	select {
	case <-mockExec.ExecuteCalled:
		// Success: Executor Execute was triggered!
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Timeout waiting for mock executor to be called")
	}

	if mockExec.LastExecutedTask.ID != "task-456" {
		t.Errorf("Expected executor to receive task-456, got %s", mockExec.LastExecutedTask.ID)
	}
}

func TestConnection_PollCoordinator_LogsHeadroom(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	var logBuf safeLogBuffer
	log.SetOutput(&logBuf)
	defer log.SetOutput(os.Stderr)

	conn := NewConnection([]string{ts.URL}, 100*time.Millisecond, nil, nil, nil)
	headroom := Headroom{
		AvailableSystemCPU:     25.0,
		AvailableSystemMemory:  100 * 1024 * 1024, // 100 MB
		AvailableProcessCPU:    15.0,
		AvailableCPUCores:      15,
		AvailableMemoryBytes:   50 * 1024 * 1024,
		AvailableProcessMemory: 50 * 1024 * 1024, // 50 MB
	}

	_, _, err := conn.pollCoordinator(context.Background(), headroom)
	if err != nil {
		t.Fatalf("pollCoordinator failed: %v", err)
	}
	_, _, err = conn.pollCoordinator(context.Background(), headroom)
	if err != nil {
		t.Fatalf("second pollCoordinator failed: %v", err)
	}

	output := logBuf.String()
	expectedSubstrings := []string{
		colorYellow + "[HEADROOM] " + ts.URL,
		"System: CPU 25.00 cores, RAM 100.0 MiB (104857600 B)",
		"Worker: CPU 15.00 cores, RAM 50.0 MiB (52428800 B)",
		colorReset,
	}

	for _, expected := range expectedSubstrings {
		if !strings.Contains(output, expected) {
			t.Errorf("Expected log output to contain %q, but got: %s", expected, output)
		}
	}
	if count := strings.Count(output, "[HEADROOM]"); count != 1 {
		t.Errorf("Expected headroom to be logged once within the 10-second interval, got %d entries", count)
	}
}

func TestConnection_TaskReceived_ColorLogging(t *testing.T) {
	expectedTask := executor.Task{
		ID:    "color-task-1",
		Image: "alpine",
		Cmd:   []string{"echo", "hi"},
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(expectedTask)
	}))
	defer ts.Close()

	var logBuf safeLogBuffer
	log.SetOutput(&logBuf)
	defer log.SetOutput(os.Stderr)

	conn := NewConnection([]string{ts.URL}, 100*time.Millisecond, nil, nil, nil)
	_, found, err := conn.pollCoordinator(context.Background(), Headroom{})
	if err != nil || !found {
		t.Fatalf("pollCoordinator failed: err=%v, found=%v", err, found)
	}

	output := logBuf.String()
	expectedLog := colorCyan + "[TASK RECEIVED] Received task color-task-1 (image: alpine) from coordinator " + ts.URL + colorReset
	if !strings.Contains(output, expectedLog) {
		t.Errorf("Expected log to contain %q, but got: %s", expectedLog, output)
	}
}

func TestConnection_ReportResult_ColorLogging(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tasks/color-task-2/result" && r.Method == http.MethodPost {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	var logBuf safeLogBuffer
	log.SetOutput(&logBuf)
	defer log.SetOutput(os.Stderr)

	conn := NewConnection([]string{ts.URL}, 100*time.Millisecond, nil, nil, nil)
	err := conn.reportResult(context.Background(), "color-task-2", executor.Result{Output: "done"})
	if err != nil {
		t.Fatalf("reportResult failed: %v", err)
	}

	output := logBuf.String()
	expectedLog := colorGreen + "[RESULT SENT] Successfully sent result for task color-task-2 to coordinator " + ts.URL + colorReset
	if !strings.Contains(output, expectedLog) {
		t.Errorf("Expected log to contain %q, but got: %s", expectedLog, output)
	}
}
