package campaign

import (
	"io/fs"
	"os"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

var testCgroupLimit = sync.OnceValue(func() int64 {
	if runtime.GOOS != "linux" {
		return 0
	}
	return cgroupLimit(os.DirFS("/sys/fs/cgroup"), os.DirFS("/proc"))
})

func cgroupLimit(root, proc fs.FS) int64 {
	read := func(name string) int64 {
		data, err := fs.ReadFile(root, name)
		if err != nil {
			return 0
		}
		n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
		if err != nil || n <= 0 {
			return 0
		}
		return n
	}
	v1, v2 := "/", "/"
	data, _ := fs.ReadFile(proc, "self/cgroup")
	for line := range strings.SplitSeq(string(data), "\n") {
		id, rest, _ := strings.Cut(line, ":")
		controllers, dir, ok := strings.Cut(rest, ":")
		if !ok || !path.IsAbs(dir) {
			continue
		}
		if id == "0" && controllers == "" {
			v2 = path.Clean(dir)
		}
		if slices.Contains(strings.Split(controllers, ","), "memory") {
			v1 = path.Clean(dir)
		}
	}
	minimum := func(dir, root, file string) int64 {
		var limit int64
		for {
			n := read(path.Join(root, strings.TrimPrefix(dir, "/"), file))
			if n > 0 && (limit == 0 || n < limit) {
				limit = n
			}
			if dir == "/" {
				return limit
			}
			dir = path.Dir(dir)
		}
	}
	if limit := minimum(v2, "", "memory.max"); limit != 0 {
		return limit
	}
	limit := minimum(v1, "memory", "memory.limit_in_bytes")
	// cgroup v1 reports an unlimited value near MaxInt64.
	if limit >= 1<<60 {
		return 0
	}
	return limit
}

// serialSession clears workerProcs. A single-package go command can still
// share its memory budget with other individual edits or joint rechecks.
func (s *session) memoryWorkers() int {
	if s.cfg.Jobs == 1 && s.workerProcs == 0 && !s.sharedMemoryBudget {
		return 1
	}
	if s.memWorkers > 0 {
		return s.memWorkers
	}
	return s.cfg.Jobs
}

func (s *session) testMemoryEnv(env []string) []string {
	return memoryEnv(env, testCgroupLimit(), s.memoryWorkers())
}

func memoryEnv(env []string, limit int64, jobs int) []string {
	if limit <= 0 {
		return env
	}
	for _, entry := range env {
		if strings.HasPrefix(entry, "GOMEMLIMIT=") {
			return env
		}
	}
	// Reserve two shares for the coordinator and build processes.
	budget := limit / (int64(max(0, jobs)) + 2)
	if budget < 16<<20 {
		return env
	}
	return append(env, "GOMEMLIMIT="+strconv.FormatInt(budget, 10)+"B")
}
