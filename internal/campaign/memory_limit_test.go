package campaign

import (
	"slices"
	"strconv"
	"testing"
	"testing/fstest"
)

func TestCgroupLimit(t *testing.T) {
	for _, tc := range []struct {
		path, value string
		want        int64
	}{
		{"memory.max", "4294967296\n", 4 << 30},
		{"memory.max", "max", 0},
		{"memory.max", "bad", 0},
		{"memory/memory.limit_in_bytes", "9223372036854771712", 0},
		{"memory/memory.limit_in_bytes", "1024", 1024},
		{"other", "123", 0},
	} {
		if got := cgroupLimit(fstest.MapFS{tc.path: &fstest.MapFile{Data: []byte(tc.value)}}, fstest.MapFS{}); got != tc.want {
			t.Error(tc, got)
		}
	}
}

func TestMemoryEnv(t *testing.T) {
	for _, tc := range []struct {
		limit int64
		jobs  int
		want  string
	}{
		{4 << 30, 2, "1073741824B"},
		{1 << 30, 20, "48806446B"},
		{128 << 20, 2, "33554432B"},
		{1 << 30, 8, "107374182B"},
		{32 << 30, 1, "11453246122B"},
	} {
		if got := memoryEnv(nil, tc.limit, tc.jobs); !slices.Equal(got, []string{"GOMEMLIMIT=" + tc.want}) {
			t.Error(tc, got)
		}
	}
	for _, v := range []string{"GOMEMLIMIT=", "GOMEMLIMIT=off", "GOMEMLIMIT=1GiB"} {
		if got := memoryEnv([]string{v}, 4<<30, 2); !slices.Equal(got, []string{v}) {
			t.Error(got)
		}
	}
	if len(memoryEnv(nil, 0, 1)) != 0 {
		t.Fatal("limit without cgroup")
	}
}

func TestNestedCgroupLimit(t *testing.T) {
	root := fstest.MapFS{
		"memory.max":                   {Data: []byte("900")},
		"a/memory.max":                 {Data: []byte("500")},
		"a/b/memory.max":               {Data: []byte("700")},
		"memory/memory.limit_in_bytes": {Data: []byte("800")},
	}
	proc := fstest.MapFS{"self/cgroup": {Data: []byte("1:cpu:/other\n0::/a/b\n")}}
	for _, tc := range []struct {
		file, value string
		want        int64
	}{
		{"a/b/memory.max", "700", 500}, {"a/b/memory.max", "300", 300}, {"memory.max", "200", 200},
		{"memory.max", "max", 300}, {"a/b/memory.max", "max", 500}, {"a/memory.max", "max", 800},
	} {
		root[tc.file].Data = []byte(tc.value)
		if got := cgroupLimit(root, proc); got != tc.want {
			t.Error(tc, got)
		}
	}
}
func TestIndividualMemoryWorkers(t *testing.T) {
	s := session{cfg: Config{Jobs: 8}, memWorkers: 8, workerProcs: 2}
	individual := s.individualSession()
	if individual.cfg.Jobs != 1 || individual.memoryWorkers() != 8 || s.serialSession().memoryWorkers() != 1 || s.serialSession().individualSession().memoryWorkers() != 1 {
		t.Fatal("wrong memory concurrency")
	}
	if len(memoryEnv(nil, 128<<20, 8)) != 0 {
		t.Fatal("tiny budget")
	}
}

func TestCgroupV1Hierarchy(t *testing.T) {
	for _, row := range loadPICTTable(t, "cgroup-v1.tsv", "Controller", "Root", "Parent", "Child") {
		controllers := map[string]string{"memory": "memory", "combined": "cpu,memory,io", "other": "memory_extra,cpu"}[row[0]]
		proc := fstest.MapFS{"self/cgroup": {Data: []byte("0::/unified\n4:" + controllers + ":/parent/child\n")}}
		root := fstest.MapFS{}
		want := int64(0)
		for i, prefix := range []string{"memory/", "memory/parent/", "memory/parent/child/"} {
			v := row[i+1]
			if v == "missing" {
				continue
			}
			if v == "unlimited" {
				v = "9223372036854771712"
			}
			root[prefix+"memory.limit_in_bytes"] = &fstest.MapFile{Data: []byte(v)}
			if i == 0 || row[0] != "other" {
				if n, err := strconv.ParseInt(row[i+1], 10, 64); err == nil && (want == 0 || n < want) {
					want = n
				}
			}
		}
		if got := cgroupLimit(root, proc); got != want {
			t.Errorf("%v: got %d, want %d", row, got, want)
		}
	}
}
