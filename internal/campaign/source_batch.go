package campaign

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/target"
)

type batchCase struct {
	bin *consumer
	id  int
}
type batchPlan struct {
	cases  map[*target.Edit]batchCase
	builds int
}
type batchKey struct{ scratch, pkg string }

// Session copies share the source slice and scratch directory. Keep the plan
// only as long as the jobs live, without retaining the session in the cache.
var sourceBatches sync.Map

func (s *session) sourceBatch(ctx context.Context, job sourceJob, base commandResult) (batchCase, int) {
	if s.requiresIndividual(job.finding) || s.cfg.SourceOnly || job.edit == nil || job.edit.Site != nil || job.edit.StaticNonViable() != "" || s.subprocessTestedPkgs[job.pkgPath] || len(s.sources) == 0 || s.scratch == "" || s.focus != nil || len(s.testOverlays) != 0 || s.weakenedActive {
		return batchCase{}, 0
	}
	tests := s.relevantTestPackages(job.pkgPath, base)
	if len(tests) != 1 || tests[0] != job.pkgPath {
		return batchCase{}, 0
	}
	key := batchKey{s.scratch, job.pkgPath}
	value, loaded := sourceBatches.Load(key)
	if !loaded {
		if s.cfg.TestRun != "" {
			return batchCase{}, 0
		}
		if s.runCtx != nil {
			ctx = s.runCtx
		}
		value, loaded = sourceBatches.LoadOrStore(key, sync.OnceValue(func() batchPlan { return s.buildBatch(ctx, key.pkg, base) }))
	}
	plan := value.(func() batchPlan)()
	if !loaded {
		runtime.AddCleanup(&s.sources[0], func(k batchKey) { sourceBatches.Delete(k) }, key)
		return plan.cases[job.edit], plan.builds
	}
	return plan.cases[job.edit], 0
}

func (s *session) buildBatch(ctx context.Context, pkg string, base commandResult) batchPlan {
	var plan batchPlan
	i := slices.IndexFunc(s.packages, func(p target.Package) bool { return p.Path == pkg })
	if i < 0 {
		return plan
	}
	p := s.packages[i]
	helper := filepath.Join(p.Dir, "0-tmtgo-batch.go")
	if _, err := os.Lstat(helper); !os.IsNotExist(err) {
		return plan
	}
	var jobs []sourceJob
	for _, j := range s.sources {
		if j.pkgPath == pkg && j.edit != nil && j.edit.Site == nil && j.edit.StaticNonViable() == "" && !s.requiresIndividual(j.finding) && !s.hasCachedEdit(j.finding, nil, nil) {
			jobs = append(jobs, j)
		}
	}
	if len(jobs) == 0 {
		return plan
	}
	batch := target.NewBatch(p)
	if batch == nil {
		return plan
	}
	plan.cases = make(map[*target.Edit]batchCase)
	var try func([]sourceJob, bool) bool
	try = func(group []sourceJob, diagnose bool) bool {
		if len(group) == 0 || plan.builds >= 7 || ctx.Err() != nil {
			return true
		}
		byFile := map[string][]*target.Edit{}
		for _, j := range group {
			byFile[j.edit.File] = append(byFile[j.edit.File], j.edit)
		}
		files := []target.Replacement{{Path: helper, Data: batch.Runtime(p.Name)}}
		remaining := target.MaxBatchBytes - len(files[0].Data)
		ids := map[*target.Edit]int{}
		for _, j := range group {
			path := j.edit.File
			if edits := byFile[path]; edits != nil {
				delete(byFile, path)
				if data := batch.Schemata(j.source, edits, ids, diagnose, remaining); data != nil {
					remaining -= len(data)
					files = append(files, target.Replacement{Path: path, Data: data})
				}
			}
		}
		// A compile-only group must never start TestMain, even for the control.
		if !slices.ContainsFunc(group, func(j sourceJob) bool { return ids[j.edit] != 0 && !s.compileOnlySource(j) }) {
			return true
		}
		dir, err := os.MkdirTemp(s.scratch, "batch-")
		if err != nil {
			return false
		}
		overlay, err := makeOverlay(dir, files)
		if err != nil {
			return false
		}
		bin := &consumer{pkg: pkg, dir: p.Dir, binary: filepath.Join(dir, "batch.test"+exeSuffix()), tests: base.inventory[pkg]}
		args := []string{"test", "-json", "-c", "-vet=off", "-gcflags=-e", "-overlay=" + overlay, "-o", bin.binary}
		args = append(args, s.buildFlags()...)
		plan.builds++
		build := s.recordKillGrace(runCommandGrace(ctx, s.cfg.BuildTimeout, s.killGrace(), s.cfg.Dir, s.workerEnv(), "go", append(args, pkg)...))
		if diagnose {
			bad := map[int]bool{}
			for _, d := range build.diagnostics {
				name := filepath.Base(d.path)
				if strings.HasPrefix(name, "tmt-batch-") {
					id, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "tmt-batch-"), ".go"))
					if err == nil {
						bad[id] = true
					}
				}
			}
			if len(bad) > 0 {
				good := slices.DeleteFunc(group, func(j sourceJob) bool { return bad[ids[j.edit]] })
				if len(good) < len(group) {
					return try(good, false)
				}
			}
		}
		if build.kind != "passed" || diagnose {
			if len(ids) == 1 || build.kind == "timeout" {
				return true
			}
			if !diagnose && plan.builds == 1 {
				return try(group, true)
			}
			mid := len(group) / 2
			return try(group[:mid], false) && try(group[mid:], false)
		}
		control := *s
		control.watchTests = false
		if !batchControlOK(control.runBatchBinary(ctx, batchCase{bin, 0}), bin.tests) {
			return false
		}
		for e, id := range ids {
			plan.cases[e] = batchCase{bin, id}
		}
		return true
	}
	if !try(jobs, false) {
		plan.cases = nil
	}
	return plan
}

func batchControlOK(run commandResult, tests []string) bool {
	return run.kind == "passed" && sameInventory(tests, run.events)
}

// Mirror runBinaryOptionsWithTimeout with an independent selector. The probe
// environment must stay empty for ordinary source mutations.
func (s *session) runBatchBinary(ctx context.Context, c batchCase) commandResult {
	args := []string{"-test.v=test2json", "-test.timeout=" + s.cfg.Timeout.String()}
	if c.id != 0 && s.useFailfast(c.bin.pkg) {
		args = append(args, "-test.failfast")
	}
	if s.cfg.TestRun != "" {
		args = append(args, "-test.run="+s.cfg.TestRun)
	}
	if s.cfg.SkipTest != "" {
		args = append(args, "-test.skip="+s.cfg.SkipTest)
	}
	env := append(binaryEnv(s.env, "", ""), "TMT_GO_BATCH_MUTANT="+strconv.Itoa(c.id))
	run := runCommandWatched(ctx, s.cfg.Timeout+2*time.Second, s.killGrace(), s.cfg.Network == "none", s.newHangWatch(c.bin.pkg), c.bin.dir, s.testMemoryEnv(env), c.bin.binary, args...)
	if c.id != 0 {
		s.attributeInitPanic(&run)
	}
	return s.recordTestResult(run)
}
