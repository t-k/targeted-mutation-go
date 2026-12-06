package campaign

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/t-k/targeted-mutation-go/internal/analysis"
	"github.com/t-k/targeted-mutation-go/internal/target"
)

type sourceAnchor struct {
	key        string
	occurrence int
	indent     int
}

func sourceAnchors(data []byte, owners []target.Declaration) []sourceAnchor {
	type anchorKey struct{ owner, code string }
	seen := make(map[anchorKey]int)
	keys := make(map[anchorKey]string)
	var anchors []sourceAnchor
	for line := range strings.SplitSeq(string(data), "\n") {
		number := len(anchors) + 1
		for len(owners) != 0 && owners[0].End < number {
			owners = owners[1:]
		}
		key := anchorKey{code: strings.TrimSpace(line)}
		if len(owners) != 0 && owners[0].Start <= number {
			key.owner = owners[0].Name
		}
		id, exists := keys[key]
		if !exists {
			hash := sha256.Sum256([]byte(key.owner + "\x00" + key.code))
			id = hex.EncodeToString(hash[:16])
			keys[key] = id
		}
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		anchors = append(anchors, sourceAnchor{key: id, occurrence: seen[key], indent: indent})
		seen[key]++
	}
	return anchors
}

func resolveIdentityRoot(ctx context.Context, dir string, env goEnvironment) string {
	if filepath.IsAbs(env.GOWORK) {
		root := filepath.Dir(env.GOWORK)
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			root = resolved
		}
		if isDirWithinOrEqual(root, dir) {
			return root
		}
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel")
	cmd.Env = cleanEnv()
	if out, err := cmd.Output(); err == nil {
		root := strings.TrimSpace(string(out))
		if root != "" {
			if resolved, evalErr := filepath.EvalSymlinks(root); evalErr == nil {
				root = resolved
			}
			if isDirWithinOrEqual(root, dir) {
				return root
			}
		}
	}
	return dir
}

func isDirWithinOrEqual(root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return false
	}
	clean := filepath.Clean(rel)
	return clean == "." || filepath.IsLocal(clean)
}

func (s *session) identityPath(relFile string) string {
	if s.idRoot == "" || s.idRoot == s.cfg.Dir {
		return relFile
	}
	abs := relFile
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(s.cfg.Dir, filepath.FromSlash(relFile))
	}
	if rel, err := filepath.Rel(s.idRoot, abs); err == nil {
		clean := filepath.Clean(rel)
		if filepath.IsLocal(clean) {
			return filepath.ToSlash(clean)
		}
	}
	return relFile
}

func computeFindingID(file string, f Finding, anchor sourceAnchor) string {
	data, _ := json.Marshal([]any{file, f.Rule, f.Expression, f.Mutation, anchor.key,
		anchor.occurrence, max(0, f.Column-anchor.indent)})
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:16])
}

func (s *session) identify(f *Finding) {
	var anchor sourceAnchor
	if lines := s.anchors[f.File]; f.Line > 0 && f.Line <= len(lines) {
		anchor = lines[f.Line-1]
	} else {
		anchor.occurrence = f.Line
	}
	idPath := s.identityPath(f.File)
	f.IdentityFile = idPath
	f.ID = computeFindingID(idPath, *f, anchor)
	if idPath != f.File {
		f.LegacyID = computeFindingID(f.File, *f, anchor)
	} else {
		f.LegacyID = ""
	}
}

var knownRules = []string{
	"affix-contains",
	"affix-end",
	"boolean-literal",
	"boolean-operand",
	"boundary",
	"condition-constant",
	"condition-negation",
	"discard-assignment",
	"empty-block",
	"empty-case",
	"error-check",
	"errorf-unwrap",
	"float-step",
	"integer-rounding-order",
	"integer-step",
	"margin",
	"min-max",
	"negation",
	"operator-grouping",
	"range-break",
	"remove-not",
	"replacement-count",
	"return-boolean",
	"return-nil",
	"return-zero",
	"revert",
	"rounding-mode",
	"search-direction",
	"slice-element-remove",
	"source-operator",
	"statement-remove",
	"string-literal",
	"threshold",
	"weakened-test",
}

var knownRuleCategories = map[string][]string{
	"string-literal": {"messages"},
}

// IsIgnoreableRule reports whether rule can be suppressed via // tmt:ignore[rule].
func IsIgnoreableRule(rule string) bool {
	return rule != "" && (slices.Contains(knownRules, rule) || rule == "unreached")
}

func validateExcludeRules(rules []string) error {
	for _, raw := range rules {
		if strings.TrimSpace(raw) == "" {
			return fmt.Errorf("invalid --exclude-rule %q: rule name must not be empty", raw)
		}
		base, cat, hasCat := strings.Cut(raw, ":")
		if !slices.Contains(knownRules, base) {
			if suggestion := closestString(base, knownRules); suggestion != "" {
				return fmt.Errorf("unknown --exclude-rule %q; did you mean %q?", raw, suggestion)
			}
			return fmt.Errorf("unknown --exclude-rule %q", raw)
		}
		if hasCat {
			cats := knownRuleCategories[base]
			if !slices.Contains(cats, cat) {
				if len(cats) > 0 {
					return fmt.Errorf("unknown category %q for --exclude-rule %q (supported: %s)", cat, base, strings.Join(cats, ", "))
				}
				return fmt.Errorf("rule %q does not support categories in --exclude-rule %q", base, raw)
			}
		}
	}
	return nil
}

func closestString(input string, candidates []string) string {
	best := ""
	bestDist := 4 // suggest only within edit distance <= 3
	for _, cand := range candidates {
		d := editDistance(input, cand)
		if d < bestDist {
			bestDist = d
			best = cand
		}
	}
	return best
}

func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr := make([]int, len(rb)+1)
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			curr[j] = min(curr[j-1]+1, min(prev[j]+1, prev[j-1]+cost))
		}
		prev = curr
	}
	return prev[len(rb)]
}

type shardSelection struct{ index, total uint64 }

func parseShard(raw string) (shardSelection, error) {
	if raw == "" {
		return shardSelection{}, nil
	}
	first, second, found := strings.Cut(raw, "/")
	index, indexErr := strconv.ParseUint(first, 10, 32)
	total, totalErr := strconv.ParseUint(second, 10, 32)
	if !found || indexErr != nil || totalErr != nil || index >= total {
		return shardSelection{}, fmt.Errorf("invalid shard %q: expected K/N with 0 <= K < N", raw)
	}
	return shardSelection{index: index, total: total}, nil
}

func (s *session) enabled(f Finding) bool {
	if !s.ruleEnabled(f) {
		return false
	}
	return s.inShard(f)
}

// ruleEnabled applies --exclude-rule without the --shard partition.
func (s *session) ruleEnabled(f Finding) bool {
	if slices.Contains(s.cfg.ExcludeRules, f.Rule) {
		return false
	}
	return f.RuleCategory == "" || !slices.Contains(s.cfg.ExcludeRules, f.Rule+":"+f.RuleCategory)
}

// inShard reports whether f's ID belongs to this --shard.
func (s *session) inShard(f Finding) bool {
	if s.shard.total <= 1 {
		return true
	}
	hash := sha256.Sum256([]byte(f.ID))
	return binary.BigEndian.Uint64(hash[:8])%s.shard.total == s.shard.index
}

func (s *session) comparisonEnabled(kind string) bool {
	return s.cfg.Comparison == "" || s.cfg.Comparison == "all" || s.cfg.Comparison == kind
}

func (s *session) preview(report *Report) {
	report.Evaluation = "listed"
	for _, site := range s.sites {
		if site.String || site.IsSchemata() {
			continue
		}
		for _, candidate := range analysis.PreviewSite(site.Op, site.Domain, site.Margin, site.Float, !s.cfg.Conventional) {
			f := s.describe(probeJob{site: site, candidate: candidate}, analysis.Summary{})
			if s.comparisonEnabled(candidate.Kind) && s.enabled(f) {
				if s.isIgnored(f) {
					report.Suppressed++
					continue
				}
				f.Status = "candidate"
				report.Findings = append(report.Findings, f)
			}
		}
	}
	for _, source := range s.sources {
		f := source.finding
		if s.isIgnored(f) {
			report.Suppressed++
			continue
		}
		f.Status = "candidate"
		report.Findings = append(report.Findings, f)
	}
	slices.SortStableFunc(report.Findings, compareFindings)
}
