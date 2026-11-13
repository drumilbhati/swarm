package executor

import "math"

type ResourceRequirement struct {
	CPUCores              float64 `json:"cpu_cores,omitempty"`
	MemoryBytes           float64 `json:"memory_bytes,omitempty"`
	RequiredProcessCPU    float64 `json:"required_process_cpu"`
	RequiredProcessMemory float64 `json:"required_process_memory"`
	RequiredSystemCPU     float64 `json:"required_system_cpu"`
	RequiredSystemMemory  float64 `json:"required_system_memory"`
}

// CPU and Memory also accept the legacy resource fields during migration.
func (r ResourceRequirement) CPU() float64 {
	return math.Max(r.CPUCores, math.Max(r.RequiredSystemCPU, r.RequiredProcessCPU))
}
func (r ResourceRequirement) Memory() float64 {
	return math.Max(r.MemoryBytes, math.Max(r.RequiredSystemMemory, r.RequiredProcessMemory))
}
func (r ResourceRequirement) Valid() bool {
	for _, v := range []float64{r.CPUCores, r.MemoryBytes, r.RequiredSystemCPU, r.RequiredProcessCPU, r.RequiredSystemMemory, r.RequiredProcessMemory} {
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}
