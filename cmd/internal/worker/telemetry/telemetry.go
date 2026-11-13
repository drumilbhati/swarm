package telemetry

type UsageStats struct {
	TotalCPUCores         float64
	WorkerCPUCores        float64
	WorkerMemoryBytes     float64
	WorkerRSS             float64
	SystemCPUUsage        float64
	SystemMemoryUsage     float64
	ProcessCPUUsage       float64
	ProcessMemoryUsage    float64
	TotalSystemMemory     float64
	AvailableSystemMemory float64
	// MemoryHeadroom is the remaining explicit/cgroup budget in bytes.
	MemoryHeadroom float64
	MemoryLimited  bool
}

type Telemetry interface {
	GetUsage() (UsageStats, error)
}
