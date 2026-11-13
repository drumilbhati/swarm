package telemetry

import (
	"os"
	"testing"
)

func TestReadCgroupBudgets(t *testing.T) {
	for _, tt := range []struct {
		name, membership, mounts string
		files                    map[string]string
		want                     []memoryBudget
	}{
		{
			name:       "v2 nested group and parent limit",
			membership: "0::/workers/a\n",
			mounts:     "29 23 0:26 / /sys/fs/cgroup rw - cgroup2 cgroup rw\n",
			files: map[string]string{
				"/sys/fs/cgroup/workers/a/memory.max":     "max\n",
				"/sys/fs/cgroup/workers/a/memory.current": "100\n",
				"/sys/fs/cgroup/workers/memory.max":       "1000\n",
				"/sys/fs/cgroup/workers/memory.current":   "900\n",
			},
			want: []memoryBudget{{^uint64(0), 100, true}, {1000, 900, false}},
		},
		{
			name:       "v1 subtree mount",
			membership: "5:cpu:/other\n7:memory:/workers/a\n",
			mounts:     "29 23 0:26 /workers /sys/fs/cgroup/memory rw - cgroup cgroup rw,memory\n",
			files: map[string]string{
				"/sys/fs/cgroup/memory/a/memory.limit_in_bytes": "2000",
				"/sys/fs/cgroup/memory/a/memory.usage_in_bytes": "500",
			},
			want: []memoryBudget{{2000, 500, true}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readCgroupBudgets(tt.membership, tt.mounts, func(path string) ([]byte, error) {
				if text, ok := tt.files[path]; ok {
					return []byte(text), nil
				}
				return nil, os.ErrNotExist
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got %+v, want %+v", got, tt.want)
				}
			}
		})
	}
}

func TestInvalidExplicitMemoryLimit(t *testing.T) {
	for _, value := range []string{"0", "-1", "4GB", "abc"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("WORKER_MEMORY_LIMIT_BYTES", value)
			if _, err := NewMonitor(); err == nil {
				t.Fatal("expected invalid limit error")
			}
		})
	}
}
