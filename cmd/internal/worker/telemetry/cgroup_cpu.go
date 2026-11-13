package telemetry

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

func cgroupCPULimit() (float64, error) {
	if runtime.GOOS != "linux" {
		return 0, nil
	}
	members, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return 0, err
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return 0, err
	}
	return readCgroupCPU(string(members), string(mounts), os.ReadFile)
}

func readCgroupCPU(members, mounts string, read func(string) ([]byte, error)) (float64, error) {
	limit := math.Inf(1)
	for _, member := range strings.Split(members, "\n") {
		parts := strings.SplitN(member, ":", 3)
		if len(parts) != 3 {
			continue
		}
		v2 := parts[0] == "0" && parts[1] == ""
		if !v2 && !hasController(parts[1], "cpu") && !hasController(parts[1], "cpuset") {
			continue
		}
		for _, mount := range strings.Split(mounts, "\n") {
			halves := strings.SplitN(mount, " - ", 2)
			if len(halves) != 2 {
				continue
			}
			left, right := strings.Fields(halves[0]), strings.Fields(halves[1])
			if len(left) < 5 || len(right) < 3 {
				continue
			}
			cpuMount := hasController(right[2], "cpu") && hasController(parts[1], "cpu")
			setMount := hasController(right[2], "cpuset") && hasController(parts[1], "cpuset")
			if v2 && right[0] != "cgroup2" || !v2 && (right[0] != "cgroup" || !cpuMount && !setMount) {
				continue
			}
			root, base := unescapeMount(left[3]), unescapeMount(left[4])
			rel, err := filepath.Rel(root, parts[2])
			if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
				continue
			}
			for dir := filepath.Join(base, rel); ; dir = filepath.Dir(dir) {
				if v2 || cpuMount {
					file := "cpu.cfs_quota_us"
					if v2 {
						file = "cpu.max"
					}
					data, err := read(filepath.Join(dir, file))
					if err != nil && !os.IsNotExist(err) {
						return 0, err
					}
					if err == nil {
						fields := strings.Fields(string(data))
						if !v2 {
							period, err := read(filepath.Join(dir, "cpu.cfs_period_us"))
							if err != nil {
								return 0, err
							}
							fields = append(fields, strings.TrimSpace(string(period)))
						}
						if len(fields) != 2 {
							return 0, fmt.Errorf("invalid %s", file)
						}
						if fields[0] != "max" && fields[0] != "-1" {
							quota, e1 := strconv.ParseUint(fields[0], 10, 64)
							period, e2 := strconv.ParseUint(fields[1], 10, 64)
							if e1 != nil || e2 != nil || quota == 0 || period == 0 {
								return 0, fmt.Errorf("invalid CPU quota")
							}
							limit = math.Min(limit, float64(quota)/float64(period))
						}
					}
				}
				if v2 || setMount {
					file := "cpuset.cpus"
					if v2 {
						file = "cpuset.cpus.effective"
					}
					data, err := read(filepath.Join(dir, file))
					if err != nil && !os.IsNotExist(err) {
						return 0, err
					}
					if err == nil && strings.TrimSpace(string(data)) != "" {
						count := 0
						for _, item := range strings.Split(strings.TrimSpace(string(data)), ",") {
							rangeParts := strings.Split(item, "-")
							start, err := strconv.Atoi(rangeParts[0])
							if err != nil || start < 0 || len(rangeParts) > 2 {
								return 0, fmt.Errorf("invalid cpuset")
							}
							end := start
							if len(rangeParts) == 2 {
								end, err = strconv.Atoi(rangeParts[1])
							}
							if err != nil || end < start {
								return 0, fmt.Errorf("invalid cpuset range")
							}
							count += end - start + 1
						}
						limit = math.Min(limit, float64(count))
					}
				}
				if dir == base {
					break
				}
			}
		}
	}
	if math.IsInf(limit, 1) {
		return 0, nil
	}
	return limit, nil
}
