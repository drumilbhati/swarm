package telemetry

import (
	"os"
	"testing"
)

func TestCgroupCPUQuotaAndCPUSet(t *testing.T) {
	for _, tt := range []struct {
		name, members, mounts string
		files                 map[string]string
		want                  float64
		wantError             bool
	}{
		{"v2 parent quota", "0::/worker", "1 0 0:1 / /cg rw - cgroup2 cgroup rw", map[string]string{
			"/cg/worker/cpu.max": "max 100000", "/cg/cpu.max": "150000 100000", "/cg/worker/cpuset.cpus.effective": "0-3",
		}, 1.5, false},
		{"v1 quota", "2:cpu,cpuacct:/worker", "1 0 0:1 / /cg rw - cgroup cgroup rw,cpu,cpuacct", map[string]string{
			"/cg/worker/cpu.cfs_quota_us": "50000", "/cg/worker/cpu.cfs_period_us": "100000",
		}, .5, false},
		{"cpuset tighter than quota", "0::/worker", "1 0 0:1 / /cg rw - cgroup2 cgroup rw", map[string]string{
			"/cg/worker/cpu.max": "800000 100000", "/cg/worker/cpuset.cpus.effective": "1,3-4",
		}, 3, false},
		{"unlimited", "0::/worker", "1 0 0:1 / /cg rw - cgroup2 cgroup rw", map[string]string{
			"/cg/worker/cpu.max": "max 100000",
		}, 0, false},
		{"invalid quota", "0::/worker", "1 0 0:1 / /cg rw - cgroup2 cgroup rw", map[string]string{
			"/cg/worker/cpu.max": "50000 0",
		}, 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readCgroupCPU(tt.members, tt.mounts, func(path string) ([]byte, error) {
				if value, ok := tt.files[path]; ok {
					return []byte(value), nil
				}
				return nil, os.ErrNotExist
			})
			if (err != nil) != tt.wantError || got != tt.want {
				t.Fatalf("got %v, %v; want %v, error=%v", got, err, tt.want, tt.wantError)
			}
		})
	}
}

func TestExplicitCPUConfig(t *testing.T) {
	t.Setenv("WORKER_MEMORY_LIMIT_BYTES", "4294967296")
	for _, value := range []string{"NaN", "+Inf", "-1", "0", "oops"} {
		t.Setenv("WORKER_CPU_CORES", value)
		if _, err := NewMonitor(); err == nil {
			t.Fatalf("accepted invalid CPU config %q", value)
		}
	}
	t.Setenv("WORKER_CPU_CORES", "1.5")
	m, err := NewMonitor()
	if err != nil || m.cpuLimit != 1.5 || m.memoryLimit != 4294967296 {
		t.Fatalf("valid config failed: %+v, %v", m, err)
	}
}
