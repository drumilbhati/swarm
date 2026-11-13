package telemetry

import (
	"fmt"
	"math"
	"os"
	"strconv"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"
	"github.com/shirou/gopsutil/v4/process"
)

type Monitor struct {
	p           *process.Process
	memoryLimit uint64
	cpuLimit    float64
}

func NewMonitor() (*Monitor, error) {
	p, err := process.NewProcess(int32(os.Getpid()))
	if err != nil {
		return nil, err
	}
	var limit uint64
	if value := os.Getenv("WORKER_MEMORY_LIMIT_BYTES"); value != "" {
		limit, err = strconv.ParseUint(value, 10, 64)
		if err != nil || limit == 0 {
			return nil, fmt.Errorf("WORKER_MEMORY_LIMIT_BYTES must be a positive integer in bytes")
		}
	}
	var cpuLimit float64
	if value := os.Getenv("WORKER_CPU_CORES"); value != "" {
		cpuLimit, err = strconv.ParseFloat(value, 64)
		if err != nil || cpuLimit <= 0 || math.IsNaN(cpuLimit) || math.IsInf(cpuLimit, 0) {
			return nil, fmt.Errorf("WORKER_CPU_CORES must be a positive finite number")
		}
	}
	return &Monitor{p: p, memoryLimit: limit, cpuLimit: cpuLimit}, nil
}

func (m *Monitor) GetUsage() (UsageStats, error) {
	usage := UsageStats{}

	systemMemory, err := GetSystemMemory()
	if err != nil {
		return UsageStats{}, err
	}
	usage.SystemMemoryUsage = systemMemory.UsedPercent

	systemCPU, err := GetSystemCPU()
	if err != nil {
		return UsageStats{}, err
	}
	usage.SystemCPUUsage = systemCPU[0]

	processMemory, err := GetProcessMemory(m.p)
	if err != nil {
		return UsageStats{}, err
	}
	usage.ProcessMemoryUsage = 100.0 * (float64(processMemory.RSS) / float64(systemMemory.Total))

	processCPU, err := GetProcessCPU(m.p)
	if err != nil {
		return UsageStats{}, err
	}
	usage.ProcessCPUUsage = processCPU

	usage.TotalSystemMemory = float64(systemMemory.Total)
	usage.AvailableSystemMemory = float64(systemMemory.Available)
	cores, err := cpu.Counts(true)
	if err != nil {
		return UsageStats{}, err
	}
	usage.TotalCPUCores = float64(cores)
	usage.WorkerCPUCores = float64(cores)
	if m.cpuLimit > 0 {
		usage.WorkerCPUCores = math.Min(usage.WorkerCPUCores, m.cpuLimit)
	}
	cgroupCPU, err := cgroupCPULimit()
	if err != nil {
		return UsageStats{}, err
	}
	if cgroupCPU > 0 {
		usage.WorkerCPUCores = math.Min(usage.WorkerCPUCores, cgroupCPU)
	}
	usage.WorkerRSS = float64(processMemory.RSS)
	usage.WorkerMemoryBytes = usage.TotalSystemMemory
	if m.memoryLimit > 0 {
		usage.WorkerMemoryBytes = math.Min(usage.WorkerMemoryBytes, float64(m.memoryLimit))
	}
	if m.memoryLimit > 0 {
		usage.MemoryLimited = true
		usage.MemoryHeadroom = math.Max(0, float64(m.memoryLimit)-float64(processMemory.RSS))
	}
	budgets, err := cgroupMemoryBudgets()
	if err != nil {
		return UsageStats{}, fmt.Errorf("read cgroup memory: %w", err)
	}
	for _, budget := range budgets {
		usage.WorkerMemoryBytes = math.Min(usage.WorkerMemoryBytes, float64(budget.limit))
		// v1 represents unlimited memory with a page-aligned LONG_MAX;
		// v2 uses "max". Neither should create a synthetic worker limit.
		if budget.limit >= 1<<60 && !(m.memoryLimit > 0 && budget.leaf) {
			continue
		}
		remaining := math.Max(0, float64(budget.limit)-float64(budget.used))
		if m.memoryLimit > 0 && budget.leaf {
			remaining = math.Min(remaining, math.Max(0, float64(m.memoryLimit)-float64(budget.used)))
		}
		if !usage.MemoryLimited || remaining < usage.MemoryHeadroom {
			usage.MemoryHeadroom = remaining
		}
		usage.MemoryLimited = true
	}

	return usage, nil
}

func GetProcessMemory(p *process.Process) (*process.MemoryInfoStat, error) {
	return p.MemoryInfo()
}

func GetProcessCPU(p *process.Process) (float64, error) {
	return p.CPUPercent()
}

func GetSystemMemory() (*mem.VirtualMemoryStat, error) {
	return mem.VirtualMemory()
}

func GetSystemCPU() ([]float64, error) {
	return cpu.Percent(0, false)
}
