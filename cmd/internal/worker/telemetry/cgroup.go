package telemetry

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

type memoryBudget struct {
	limit uint64
	used  uint64
	leaf  bool
}

func cgroupMemoryBudgets() ([]memoryBudget, error) {
	if runtime.GOOS != "linux" {
		return nil, nil
	}
	membership, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil, err
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	return readCgroupBudgets(string(membership), string(mounts), os.ReadFile)
}

func readCgroupBudgets(membership, mounts string, read func(string) ([]byte, error)) ([]memoryBudget, error) {
	for _, member := range strings.Split(membership, "\n") {
		parts := strings.SplitN(member, ":", 3)
		if len(parts) != 3 {
			continue
		}
		v2 := parts[0] == "0" && parts[1] == ""
		if !v2 && !hasController(parts[1], "memory") {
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
			if v2 && right[0] != "cgroup2" {
				continue
			}
			if !v2 && (right[0] != "cgroup" || !hasController(right[2], "memory")) {
				continue
			}
			root, mountpoint := unescapeMount(left[3]), unescapeMount(left[4])
			rel, err := filepath.Rel(root, parts[2])
			if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
				continue
			}
			dir := filepath.Join(mountpoint, rel)
			limitFile, usedFile := "memory.limit_in_bytes", "memory.usage_in_bytes"
			if v2 {
				limitFile, usedFile = "memory.max", "memory.current"
			}
			var budgets []memoryBudget
			leaf := true
			for {
				data, err := read(filepath.Join(dir, limitFile))
				if err != nil && !os.IsNotExist(err) {
					return nil, err
				}
				if err == nil {
					limit := ^uint64(0)
					text := strings.TrimSpace(string(data))
					if text != "max" {
						limit, err = strconv.ParseUint(text, 10, 64)
						if err != nil {
							return nil, fmt.Errorf("%s: %w", limitFile, err)
						}
					}
					data, err = read(filepath.Join(dir, usedFile))
					if err != nil {
						return nil, err
					}
					used, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
					if err != nil {
						return nil, err
					}
					budgets = append(budgets, memoryBudget{limit: limit, used: used, leaf: leaf})
				}
				if dir == mountpoint {
					return budgets, nil
				}
				dir = filepath.Dir(dir)
				leaf = false
			}
		}
	}
	return nil, nil
}

func hasController(list, controller string) bool {
	for _, item := range strings.Split(list, ",") {
		if item == controller {
			return true
		}
	}
	return false
}

func unescapeMount(value string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\").Replace(value)
}
