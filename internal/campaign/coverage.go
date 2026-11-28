package campaign

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type coverBlock struct {
	startLine, endLine int
	count              int
}

type coverageIndex struct {
	blocks map[string][]coverBlock
}

func parseCoverProfile(path string) coverageIndex {
	data, err := os.ReadFile(path)
	if err != nil {
		return coverageIndex{}
	}
	idx := coverageIndex{blocks: make(map[string][]coverBlock)}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	first := true
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if first {
			first = false
			if strings.HasPrefix(line, "mode:") {
				continue
			}
		}
		if line == "" {
			continue
		}
		// Format: file.go:startLine.startCol,endLine.endCol numStmt count
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		count, err := strconv.Atoi(fields[2])
		if err != nil {
			continue
		}
		colon := strings.LastIndexByte(fields[0], ':')
		if colon <= 0 {
			continue
		}
		fileKey := fields[0][:colon]
		rangeSpec := fields[0][colon+1:]
		startSpec, endSpec, ok := strings.Cut(rangeSpec, ",")
		if !ok {
			continue
		}
		startLineStr, _, ok := strings.Cut(startSpec, ".")
		if !ok {
			continue
		}
		endLineStr, _, ok := strings.Cut(endSpec, ".")
		if !ok {
			continue
		}
		startLine, err1 := strconv.Atoi(startLineStr)
		endLine, err2 := strconv.Atoi(endLineStr)
		if err1 != nil || err2 != nil || startLine <= 0 || endLine < startLine {
			continue
		}
		idx.blocks[fileKey] = append(idx.blocks[fileKey], coverBlock{
			startLine: startLine,
			endLine:   endLine,
			count:     count,
		})
	}
	return idx
}

// isUncovered reports true only when at least one coverprofile block overlaps
// [startLine, endLine] and every overlapping block has count == 0.
func (c coverageIndex) isUncovered(pkgPath, filePath string, startLine, endLine int) bool {
	if len(c.blocks) == 0 || pkgPath == "" || filePath == "" || startLine <= 0 {
		return false
	}
	if endLine < startLine {
		endLine = startLine
	}
	key := pkgPath + "/" + filepath.Base(filePath)
	blocks := c.blocks[key]
	if len(blocks) == 0 {
		return false
	}
	matched := false
	for _, b := range blocks {
		if b.startLine <= endLine && startLine <= b.endLine {
			matched = true
			if b.count > 0 {
				return false
			}
		}
	}
	return matched
}

// resolveTestPackageDeps maps each target package path to the set of test packages
// whose transitive test dependencies include that target package, plus the union of all tested deps.
func (s *session) resolveTestPackageDeps(ctx context.Context) (map[string]bool, map[string][]string) {
	args := append([]string{"list", "-deps", "-test", "-json"}, s.buildFlags()...)
	args = append(args, s.testPatterns()...)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Env, cmd.Dir = cleanEnv(), s.cfg.Dir
	configureProcessGrace(cmd, s.killGrace())
	out, err := cmd.Output()
	cleanupProcessGrace(cmd, 0)
	if err != nil {
		return nil, nil
	}
	deps := make(map[string]bool)
	testDeps := make(map[string]map[string]bool) // targetPkg -> set of testPkgs
	addDep := func(targetPkg, testPkg string) {
		if targetPkg == "" || testPkg == "" {
			return
		}
		if testDeps[targetPkg] == nil {
			testDeps[targetPkg] = make(map[string]bool)
		}
		testDeps[targetPkg][testPkg] = true
	}
	decoder := json.NewDecoder(bytes.NewReader(out))
	for {
		var pkg struct {
			ImportPath string
			ForTest    string
			Deps       []string
		}
		if err := decoder.Decode(&pkg); err != nil {
			break
		}
		if pkg.ImportPath != "" {
			deps[pkg.ImportPath] = true
		}
		if pkg.ForTest != "" {
			addDep(pkg.ForTest, pkg.ForTest)
			for _, d := range pkg.Deps {
				// Strip " [pkg.test]" suffix if present.
				if base, _, hasBracket := strings.Cut(d, " ["); hasBracket {
					d = base
				}
				addDep(d, pkg.ForTest)
			}
		}
	}
	result := make(map[string][]string, len(testDeps))
	for targetPkg, set := range testDeps {
		list := make([]string, 0, len(set))
		for tp := range set {
			list = append(list, tp)
		}
		slices.Sort(list)
		// Put targetPkg itself first so fast local unit tests kill mutants before external importers.
		if idx := slices.Index(list, targetPkg); idx > 0 {
			list = slices.Delete(list, idx, idx+1)
			list = append([]string{targetPkg}, list...)
		}
		result[targetPkg] = list
	}
	return deps, result
}
