package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
)

type fileConfig struct {
	Patterns               []string
	TestPatterns           []string
	Lines                  []string
	Rules                  []string
	ExcludeRules           []string
	ExcludeFiles           []string
	TestRun                *string
	SkipTest               *string
	Comparison             *string
	Tags                   *string
	Jobs                   *int
	Timeout                *time.Duration
	TimeoutRecheck         *string
	BuildTimeout           *time.Duration
	BaselineTimeout        *time.Duration
	KillGrace              *time.Duration
	AfterAbnormalExit      *string
	Verbose                *bool
	Quiet                  *bool
	NoWeakenedTests        *bool
	InfraRetries           *int
	Network                *string
	ReportOnly             *bool
	Full                   *bool
	SourceOnly             *bool
	IncludeGenerated       *bool
	Conventional           *bool
	VerifySurvivors        *bool
	VerifyWitnesses        *bool
	SuggestAssertions      *bool
	ShowUnreached          *bool
	UndoChanges            *bool
	KilledFindings         *bool
	ShowNonViable          *bool
	RequireTests           *bool
	RequireReached         *bool
	Audit                  *int
	Format                 *string
	MarkdownSummary        *bool
	IgnoreLikelyEquivalent *bool
	FailOnGaps             *bool
	Baseline               *string
	Checkpoint             *string
	CheckpointReset        *bool
	WitnessPackage         *string
	CheckpointInclude      []string
	CheckpointExclude      []string

	hasPatterns     bool
	hasTestPatterns bool
	hasLines        bool
	hasRules        bool
	hasExcludeRules bool
	hasExcludeFiles bool

	hasCheckpointInclude bool
	hasCheckpointExclude bool

	dir string
}

func loadConfigFile(path string) (fileConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return fileConfig{}, fmt.Errorf("read config %s: %w", path, err)
	}
	cfg, err := parseTOMLConfig(path, string(data))
	if err != nil {
		return fileConfig{}, err
	}
	cfg.dir = filepath.Dir(path)
	return cfg, nil
}

// configCandidates are the files of --dir that are loaded without --config.
var configCandidates = []string{"tmt.toml", filepath.Join(".config", "tmt.toml"), ".tmt.toml"}

// findConfigFile returns the configuration file of dir, or "" if it has none.
// Several files are an error, because ignoring one would silently drop settings, and
// so is a file that cannot be examined.
func findConfigFile(dir string) (string, error) {
	var found []string
	for _, name := range configCandidates {
		path := filepath.Join(dir, name)
		switch _, err := os.Stat(path); {
		case err == nil:
			found = append(found, path)
		case !meansNoFile(err):
			return "", fmt.Errorf("look for config %s: %w; pass --no-config to run without it", path, err)
		}
	}
	switch len(found) {
	case 0:
		return "", nil
	case 1:
		return found[0], nil
	}
	return "", fmt.Errorf("several configuration files found: %s; keep one, or select it with --config", strings.Join(found, ", "))
}

// meansNoFile reports whether err, returned by os.Stat, says that there is no such
// file. Any other error, such as a missing permission, leaves open whether there is one.
func meansNoFile(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) // .config may be a file
}

// languageSection holds the settings of this tool in a file shared with the other
// TMT tools, whose sections are otherLanguageSections. analyzeSection is the older
// name for top-level settings.
const (
	languageSection = "go"
	analyzeSection  = "analyze"
)

var otherLanguageSections = []string{"rust", "c", "kotlin", "swift", "python", "ts", "fstar"}

// configSection reads a section header. skipped is true for a section of another
// language, including its subsections.
func configSection(header string) (name string, skipped bool, err error) {
	inner, ok := strings.CutPrefix(header, "[")
	inner, closed := strings.CutSuffix(inner, "]")
	table, isArray := strings.CutPrefix(inner, "[")
	if isArray {
		inner, isArray = strings.CutSuffix(table, "]")
		closed = closed && isArray
	}
	keys, valid := splitTableName(inner)
	if !ok || !closed || !valid {
		return "", false, fmt.Errorf("invalid section header")
	}
	name = strings.TrimSpace(inner)
	switch {
	case slices.Contains(otherLanguageSections, keys[0]):
		return name, true, nil
	case isArray:
		return "", false, fmt.Errorf("invalid section header")
	case len(keys) == 1 && (keys[0] == languageSection || keys[0] == analyzeSection):
		return keys[0], false, nil
	}
	return "", false, fmt.Errorf("unknown config section [%s]; known sections are [%s], [%s] and, ignored here, [%s]",
		name, languageSection, analyzeSection, strings.Join(otherLanguageSections, "], ["))
}

// splitTableName returns the keys of a table name such as rust."a.b". Quotes are only
// another way to write a key: ["go"] is the same table as [go].
func splitTableName(name string) (keys []string, ok bool) {
	for more := true; more; {
		part := name
		dot := unquotedIndex(name, ".")
		if more = dot >= 0; more {
			part, name = name[:dot], name[dot+1:]
		}
		part = strings.Trim(part, " \t")
		if strings.HasPrefix(part, `"`) || strings.HasPrefix(part, "'") {
			key, err := parseTOMLString(part)
			if err != nil {
				return nil, false
			}
			keys = append(keys, key)
			continue
		}
		if part == "" || strings.ContainsFunc(part, func(r rune) bool { return !isBareKeyChar(r) }) {
			return nil, false
		}
		keys = append(keys, part)
	}
	return keys, true
}

// isBareKeyChar reports whether a TOML key may contain r without quotes.
func isBareKeyChar(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-'
}

// tomlScanner follows the strings and brackets of TOML text line by line, so that
// the content of a string is never taken for structure.
type tomlScanner struct {
	quote string // delimiter of the open string, or ""
	depth int    // open brackets and braces outside strings
}

// open reports whether the value scanned last continues on the next line.
func (t *tomlScanner) open() bool { return t.quote != "" || t.depth > 0 }

// scan reads one line without its newline.
func (t *tomlScanner) scan(line string) error {
	for i := 0; i < len(line); {
		rest := line[i:]
		switch {
		case t.quote == "" && rest[0] == '#':
			return nil
		case t.quote == "" && (rest[0] == '"' || rest[0] == '\''):
			t.quote = rest[:1]
			if triple := strings.Repeat(t.quote, 3); strings.HasPrefix(rest, triple) {
				t.quote = triple
			}
			i += len(t.quote)
		case t.quote == "":
			switch rest[0] {
			case '[', '{':
				t.depth++
			case ']', '}':
				t.depth--
			}
			if t.depth < 0 {
				return fmt.Errorf("unexpected %q", rest[0])
			}
			i++
		case t.quote[0] == '"' && rest[0] == '\\':
			i += 2 // at the end of the line, this escapes the newline
		case strings.HasPrefix(rest, t.quote):
			i += len(t.quote)
			// Up to two quotes may stand directly before the closing three.
			for extra := 0; len(t.quote) == 3 && extra < 2 && i < len(line) && line[i] == t.quote[0]; extra++ {
				i++
			}
			t.quote = ""
		default:
			i++
		}
	}
	if len(t.quote) == 1 {
		return fmt.Errorf("unterminated string")
	}
	return nil
}

// skipSetting returns the index of the last line of the setting that starts at
// lines[start] in a section of another tool.
func skipSetting(lines []string, start int) (int, error) {
	var scanner tomlScanner
	for i := start; i < len(lines); i++ {
		if err := scanner.scan(lines[i]); err != nil {
			return i, err
		}
		if !scanner.open() {
			return i, nil
		}
	}
	if scanner.quote != "" {
		return start, fmt.Errorf("unterminated string")
	}
	return start, fmt.Errorf("unterminated array or table")
}

// unquotedIndex returns the index of the first of chars in s outside quotes, or -1.
func unquotedIndex(s, chars string) int {
	quote := byte(0)
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case quote == 0 && strings.IndexByte(chars, c) >= 0:
			return i
		case quote == 0 && (c == '"' || c == '\''):
			quote = c
		case quote == '"' && c == '\\':
			i++
		case c == quote:
			quote = 0
		}
	}
	return -1
}

// parseTOMLConfig reads the settings of this tool. Those of [go] replace the
// top-level ones, wherever the section is; sections of other TMT tools are skipped.
func parseTOMLConfig(path, input string) (fileConfig, error) {
	var cfg fileConfig
	type setting struct {
		key, val string
		line     int
	}
	var own []setting // settings of [go], applied last
	seen := make(map[string]bool)
	lines := strings.Split(strings.ReplaceAll(input, "\r\n", "\n"), "\n")
	section, skipped, hasLanguage := "", false, false
	for i := 0; i < len(lines); i++ {
		lineNum := i + 1
		raw := strings.TrimSpace(stripTOMLComment(lines[i]))
		if raw == "" {
			continue
		}
		if strings.HasPrefix(raw, "[") {
			var err error
			if section, skipped, err = configSection(raw); err != nil {
				return cfg, fmt.Errorf("%s:%d: %w", path, lineNum, err)
			}
			if section == languageSection {
				if hasLanguage {
					return cfg, fmt.Errorf("%s:%d: duplicate config section [%s]", path, lineNum, languageSection)
				}
				hasLanguage = true
			}
			continue
		}
		if skipped {
			end, err := skipSetting(lines, i)
			if err != nil {
				return cfg, fmt.Errorf("%s:%d: %w in section [%s]", path, end+1, err, section)
			}
			i = end
			continue
		}
		eq := unquotedIndex(raw, "=")
		if eq <= 0 {
			return cfg, fmt.Errorf("%s:%d: expected key = value", path, lineNum)
		}
		key := strings.TrimSpace(raw[:eq])
		val := strings.TrimSpace(raw[eq+1:])
		if key == "" {
			return cfg, fmt.Errorf("%s:%d: empty config key", path, lineNum)
		}
		scoped := key
		if section == languageSection {
			scoped = languageSection + "." + key
		}
		if seen[scoped] {
			return cfg, fmt.Errorf("%s:%d: duplicate config key %q", path, lineNum, key)
		}
		seen[scoped] = true

		// Support multi-line string arrays.
		if strings.HasPrefix(val, "[") && !arrayClosed(val) {
			var buf strings.Builder
			buf.WriteString(val)
			closed := false
			for i+1 < len(lines) {
				i++
				part := strings.TrimSpace(stripTOMLComment(lines[i]))
				if part == "" {
					continue
				}
				buf.WriteByte(' ')
				buf.WriteString(part)
				if arrayClosed(buf.String()) {
					closed = true
					break
				}
			}
			if !closed {
				return cfg, fmt.Errorf("%s:%d: unterminated array for %q", path, lineNum, key)
			}
			val = buf.String()
		}

		if section == languageSection {
			own = append(own, setting{key, val, lineNum})
		} else if err := assignConfigKey(&cfg, key, val); err != nil {
			return cfg, fmt.Errorf("%s:%d: %w", path, lineNum, err)
		}
	}
	for _, s := range own {
		if err := assignConfigKey(&cfg, s.key, s.val); err != nil {
			return cfg, fmt.Errorf("%s:%d: %w", path, s.line, err)
		}
	}
	return cfg, nil
}

func assignConfigKey(cfg *fileConfig, key, val string) error {
	switch key {
	case "patterns":
		list, err := parseTOMLStringArray(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.Patterns, cfg.hasPatterns = list, true
	case "test_packages":
		list, err := parseTOMLStringArray(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.TestPatterns, cfg.hasTestPatterns = list, true
	case "lines":
		list, err := parseTOMLStringArray(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.Lines, cfg.hasLines = list, true
	case "rules":
		list, err := parseTOMLStringArray(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.Rules, cfg.hasRules = list, true
	case "exclude_rules":
		list, err := parseTOMLStringArray(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.ExcludeRules, cfg.hasExcludeRules = list, true
	case "exclude_files":
		list, err := parseTOMLStringArray(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.ExcludeFiles, cfg.hasExcludeFiles = list, true
	case "checkpoint_include":
		list, err := parseTOMLStringArray(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.CheckpointInclude, cfg.hasCheckpointInclude = list, true
	case "checkpoint_exclude":
		list, err := parseTOMLStringArray(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.CheckpointExclude, cfg.hasCheckpointExclude = list, true
	case "test":
		s, err := parseTOMLString(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.TestRun = &s
	case "skip_test":
		s, err := parseTOMLString(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.SkipTest = &s
	case "comparison":
		s, err := parseTOMLString(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.Comparison = &s
	case "tags":
		s, err := parseTOMLString(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.Tags = &s
	case "timeout_recheck":
		s, err := parseTOMLString(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.TimeoutRecheck = &s
	case "format":
		s, err := parseTOMLString(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.Format = &s
	case "markdown_summary":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.MarkdownSummary = &b
	case "ignore_likely_equivalent":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.IgnoreLikelyEquivalent = &b
	case "fail_on_gaps":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.FailOnGaps = &b
	case "baseline":
		s, err := parseTOMLString(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.Baseline = &s
	case "checkpoint":
		s, err := parseTOMLString(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.Checkpoint = &s
	case "witness_package":
		s, err := parseTOMLString(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.WitnessPackage = &s
	case "timeout":
		s, err := parseTOMLString(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("%s: invalid duration %q: %w", key, s, err)
		}
		cfg.Timeout = &d
	case "build_timeout":
		s, err := parseTOMLString(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("%s: invalid duration %q: %w", key, s, err)
		}
		cfg.BuildTimeout = &d
	case "baseline_timeout":
		s, err := parseTOMLString(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("%s: invalid duration %q: %w", key, s, err)
		}
		cfg.BaselineTimeout = &d
	case "kill_grace":
		s, err := parseTOMLString(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("%s: invalid duration %q: %w", key, s, err)
		}
		cfg.KillGrace = &d
	case "after_abnormal_exit":
		s, err := parseTOMLString(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.AfterAbnormalExit = &s
	case "verbose":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.Verbose = &b
	case "quiet":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.Quiet = &b
	case "no_weakened_tests":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.NoWeakenedTests = &b
	case "infra_retries":
		n, err := parseTOMLInt(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.InfraRetries = &n
	case "network":
		s, err := parseTOMLString(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.Network = &s
	case "checkpoint_reset_on_mismatch":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.CheckpointReset = &b
	case "report_only":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.ReportOnly = &b
	case "jobs":
		n, err := parseTOMLInt(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.Jobs = &n
	case "audit":
		n, err := parseTOMLInt(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.Audit = &n
	case "full":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.Full = &b
	case "source_only":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.SourceOnly = &b
	case "include_generated":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.IncludeGenerated = &b
	case "conventional":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.Conventional = &b
	case "verify_survivors":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.VerifySurvivors = &b
	case "verify_witnesses":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.VerifyWitnesses = &b
	case "suggest_assertions":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.SuggestAssertions = &b
	case "show_unreached":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.ShowUnreached = &b
	case "undo_changes":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.UndoChanges = &b
	case "show_killed":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.KilledFindings = &b
	case "show_non_viable":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.ShowNonViable = &b
	case "require_tests":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.RequireTests = &b
	case "require_reached":
		b, err := parseTOMLBool(val)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		cfg.RequireReached = &b
	default:
		return fmt.Errorf("unknown config key %q (%s)", key, version())
	}
	return nil
}

func (fc fileConfig) apply(cfg *campaign.Config, format, baselinePath *string, showNonViable, markdownSummary, ignoreLikelyEquiv *bool, setFlags map[string]bool) {
	resolvePath := func(p string) string {
		if p == "" || filepath.IsAbs(p) || fc.dir == "" {
			return p
		}
		return filepath.Join(fc.dir, p)
	}
	if fc.hasTestPatterns && !setFlags["test-package"] {
		cfg.TestPatterns = fc.TestPatterns
	}
	if fc.hasLines && !setFlags["lines"] {
		cfg.Lines = fc.Lines
	}
	if fc.hasRules && !setFlags["rule"] {
		cfg.Rules = fc.Rules
	}
	if fc.hasExcludeRules && !setFlags["exclude-rule"] {
		cfg.ExcludeRules = fc.ExcludeRules
	}
	if fc.hasExcludeFiles && !setFlags["exclude-file"] {
		cfg.ExcludeFiles = fc.ExcludeFiles
	}
	if fc.hasCheckpointExclude && !setFlags["checkpoint-exclude"] {
		cfg.CheckpointExclude = fc.CheckpointExclude
	}
	if fc.hasCheckpointInclude && !setFlags["checkpoint-include"] {
		cfg.CheckpointInclude = make([]string, 0, len(fc.CheckpointInclude))
		for _, raw := range fc.CheckpointInclude {
			path := resolvePath(raw)
			// The campaign resolves relative paths against --dir. Make the
			// config-relative path absolute so --dir is not applied to it.
			if path != "" && fc.dir != "" {
				if abs, err := filepath.Abs(path); err == nil {
					path = abs
				}
			}
			cfg.CheckpointInclude = append(cfg.CheckpointInclude, path)
		}
	}
	if fc.TestRun != nil && !setFlags["test"] {
		cfg.TestRun = *fc.TestRun
	}
	if fc.SkipTest != nil && !setFlags["skip-test"] {
		cfg.SkipTest = *fc.SkipTest
	}
	if fc.Comparison != nil && !setFlags["comparison"] {
		cfg.Comparison = *fc.Comparison
	}
	if fc.Tags != nil && !setFlags["tags"] {
		cfg.Tags = *fc.Tags
	}
	if fc.Jobs != nil && !setFlags["jobs"] {
		cfg.Jobs = *fc.Jobs
	}
	if fc.Timeout != nil && !setFlags["timeout"] {
		cfg.Timeout = *fc.Timeout
		cfg.TimeoutExplicit = true
	}
	if fc.TimeoutRecheck != nil && !setFlags["timeout-recheck"] {
		cfg.TimeoutRecheck = *fc.TimeoutRecheck
	}
	if fc.BuildTimeout != nil && !setFlags["build-timeout"] {
		cfg.BuildTimeout = *fc.BuildTimeout
	}
	if fc.BaselineTimeout != nil && !setFlags["baseline-timeout"] {
		cfg.BaselineTimeout = *fc.BaselineTimeout
		cfg.BaselineTimeoutExplicit = true
	}
	if fc.KillGrace != nil && !setFlags["kill-grace"] {
		cfg.KillGrace = *fc.KillGrace
		cfg.KillGraceExplicit = true
	}
	if fc.AfterAbnormalExit != nil && !setFlags["after-abnormal-exit"] {
		cfg.AfterAbnormalExit = *fc.AfterAbnormalExit
	}
	if fc.Verbose != nil && !setFlags["verbose"] {
		cfg.Verbose = *fc.Verbose
	}
	if fc.Quiet != nil && !setFlags["quiet"] {
		cfg.Quiet = *fc.Quiet
	}
	if fc.NoWeakenedTests != nil && !setFlags["no-weakened-tests"] {
		cfg.NoWeakenedTests = *fc.NoWeakenedTests
	}
	if fc.InfraRetries != nil && !setFlags["infra-retries"] {
		cfg.InfraRetries = *fc.InfraRetries
	}
	if fc.Network != nil && !setFlags["network"] {
		cfg.Network = *fc.Network
	}
	if fc.CheckpointReset != nil && !setFlags["checkpoint-reset-on-mismatch"] {
		cfg.CheckpointReset = *fc.CheckpointReset
	}
	if fc.ReportOnly != nil && !setFlags["report-only"] {
		cfg.ReportOnly = *fc.ReportOnly
	}
	if fc.Full != nil && !setFlags["full"] {
		cfg.Full = *fc.Full
	}
	if fc.SourceOnly != nil && !setFlags["source-only"] {
		cfg.SourceOnly = *fc.SourceOnly
	}
	if fc.IncludeGenerated != nil && !setFlags["include-generated"] {
		cfg.IncludeGenerated = *fc.IncludeGenerated
	}
	if fc.Conventional != nil && !setFlags["conventional"] {
		cfg.Conventional = *fc.Conventional
	}
	if fc.VerifySurvivors != nil && !setFlags["verify-survivors"] {
		cfg.VerifySurvivors = *fc.VerifySurvivors
	}
	if fc.VerifyWitnesses != nil && !setFlags["verify-witnesses"] {
		cfg.VerifyWitnesses = *fc.VerifyWitnesses
	}
	if fc.SuggestAssertions != nil && !setFlags["suggest-assertions"] {
		cfg.SuggestAssertions = *fc.SuggestAssertions
	}
	if fc.ShowUnreached != nil && !setFlags["show-unreached"] {
		cfg.ShowUnreached = *fc.ShowUnreached
	}
	if fc.UndoChanges != nil && !setFlags["undo-changes"] {
		cfg.UndoChanges = *fc.UndoChanges
	}
	if fc.KilledFindings != nil && !setFlags["show-killed"] {
		cfg.KilledFindings = *fc.KilledFindings
	}
	if fc.ShowNonViable != nil && !setFlags["show-non-viable"] {
		*showNonViable = *fc.ShowNonViable
	}
	if fc.RequireTests != nil && !setFlags["require-tests"] {
		cfg.RequireTests = *fc.RequireTests
	}
	if fc.RequireReached != nil && !setFlags["require-reached"] {
		cfg.RequireReached = *fc.RequireReached
	}
	if fc.Audit != nil && !setFlags["audit"] {
		cfg.Audit = *fc.Audit
	}
	if fc.Format != nil && !setFlags["format"] {
		*format = *fc.Format
	}
	// markdown_summary only applies to markdown output. When the effective
	// format (CLI flags win over the file) is not markdown, a file-provided
	// value is dropped silently instead of failing the run; an explicit
	// --markdown-summary on the command line is still validated by the caller.
	if fc.MarkdownSummary != nil && !setFlags["markdown-summary"] {
		if *format == "markdown" {
			*markdownSummary = *fc.MarkdownSummary
		} else {
			*markdownSummary = false
		}
	}
	if fc.IgnoreLikelyEquivalent != nil && !setFlags["ignore-likely-equivalent"] {
		*ignoreLikelyEquiv = *fc.IgnoreLikelyEquivalent
	}
	if fc.Baseline != nil && !setFlags["baseline"] {
		*baselinePath = resolvePath(*fc.Baseline)
	}
	if fc.Checkpoint != nil && !setFlags["checkpoint"] {
		cfg.Checkpoint = resolvePath(*fc.Checkpoint)
	}
	if fc.WitnessPackage != nil && !setFlags["witness-package"] {
		cfg.WitnessPackage = *fc.WitnessPackage
	}
}

func stripTOMLComment(line string) string {
	inDouble, inSingle, escaped := false, false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return line[:i]
		}
	}
	return line
}

func arrayClosed(s string) bool {
	inDouble, inSingle, escaped := false, false, false
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return strings.TrimSpace(s[i+1:]) == ""
			}
		}
	}
	return false
}

func parseTOMLString(val string) (string, error) {
	if len(val) >= 2 && val[0] == '\'' && val[len(val)-1] == '\'' {
		inner := val[1 : len(val)-1]
		if strings.ContainsRune(inner, '\'') {
			return "", fmt.Errorf("invalid literal string %s", val)
		}
		if err := checkTOMLStringChars(inner); err != nil {
			return "", fmt.Errorf("invalid literal string %q: %w", val, err)
		}
		return inner, nil
	}
	if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
		s, err := decodeTOMLBasicString(val[1 : len(val)-1])
		if err != nil {
			return "", fmt.Errorf("invalid string %q: %w", val, err)
		}
		return s, nil
	}
	return "", fmt.Errorf("expected string, got %q", val)
}

// checkTOMLStringChars rejects characters TOML forbids unescaped in single-line
// strings (control characters other than tab) and invalid UTF-8.
func checkTOMLStringChars(s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("invalid UTF-8")
	}
	for _, r := range s {
		if (r < 0x20 && r != '\t') || r == 0x7f {
			return fmt.Errorf("control character U+%04X must be escaped", r)
		}
	}
	return nil
}

// decodeTOMLBasicString decodes the body of a TOML 1.1 basic string. Only the
// escapes defined by TOML are accepted (\b \t \n \f \r \e \" \\ \xHH
// \uHHHH \UHHHHHHHH); Go-only escapes such as \a, \v, and octal are rejected.
// U+0000 is rejected even when escaped so it never reaches campaign settings.
func decodeTOMLBasicString(body string) (string, error) {
	if err := checkTOMLStringChars(body); err != nil {
		return "", err
	}
	var b strings.Builder
	b.Grow(len(body))
	for i := 0; i < len(body); {
		c := body[i]
		if c == '"' {
			return "", fmt.Errorf("unescaped quote")
		}
		if c != '\\' {
			b.WriteByte(c)
			i++
			continue
		}
		if i+1 >= len(body) {
			return "", fmt.Errorf("trailing backslash")
		}
		esc := body[i+1]
		i += 2
		var r rune
		switch esc {
		case 'b':
			r = '\b'
		case 't':
			r = '\t'
		case 'n':
			r = '\n'
		case 'f':
			r = '\f'
		case 'r':
			r = '\r'
		case 'e':
			r = 0x1b
		case '"':
			r = '"'
		case '\\':
			r = '\\'
		case 'x', 'u', 'U':
			width := map[byte]int{'x': 2, 'u': 4, 'U': 8}[esc]
			if i+width > len(body) {
				return "", fmt.Errorf("short \\%c escape", esc)
			}
			hexDigits := body[i : i+width]
			for j := 0; j < len(hexDigits); j++ {
				if !isHexDigit(hexDigits[j]) {
					return "", fmt.Errorf("invalid \\%c escape %q", esc, hexDigits)
				}
			}
			n, err := strconv.ParseUint(hexDigits, 16, 32)
			if err != nil {
				return "", fmt.Errorf("invalid \\%c escape %q", esc, hexDigits)
			}
			r = rune(n)
			if !utf8.ValidRune(r) {
				return "", fmt.Errorf("escape \\%c%s is not a Unicode scalar value", esc, hexDigits)
			}
			i += width
		default:
			return "", fmt.Errorf("unsupported escape \\%c", esc)
		}
		if r == 0 {
			return "", fmt.Errorf("NUL character is not allowed")
		}
		b.WriteRune(r)
	}
	return b.String(), nil
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func parseTOMLBool(val string) (bool, error) {
	switch val {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("expected boolean, got %q", val)
	}
}

// parseTOMLInt parses a TOML integer: decimal with an optional sign and no
// leading zeros, or unsigned 0x/0o/0b forms. Underscores must sit between digits.
func parseTOMLInt(val string) (int, error) {
	bad := fmt.Errorf("expected integer, got %q", val)
	digits := val
	base := 10
	if len(val) > 2 && val[0] == '0' && (val[1] == 'x' || val[1] == 'o' || val[1] == 'b') {
		base = map[byte]int{'x': 16, 'o': 8, 'b': 2}[val[1]]
		digits = val[2:]
	} else {
		unsigned := strings.TrimLeft(val, "+-")
		if len(val)-len(unsigned) > 1 || unsigned == "" {
			return 0, bad
		}
		if len(unsigned) > 1 && unsigned[0] == '0' {
			return 0, bad
		}
		digits = unsigned
	}
	if digits == "" || digits[0] == '_' || digits[len(digits)-1] == '_' || strings.Contains(digits, "__") {
		return 0, bad
	}
	clean := strings.ReplaceAll(digits, "_", "")
	for i := 0; i < len(clean); i++ {
		c := clean[i]
		ok := false
		switch base {
		case 16:
			ok = isHexDigit(c)
		case 10:
			ok = c >= '0' && c <= '9'
		case 8:
			ok = c >= '0' && c <= '7'
		case 2:
			ok = c == '0' || c == '1'
		}
		if !ok {
			return 0, bad
		}
	}
	if base == 10 && val[0] == '-' {
		clean = "-" + clean
	}
	n, err := strconv.ParseInt(clean, base, strconv.IntSize)
	if err != nil {
		return 0, bad
	}
	return int(n), nil
}

func parseTOMLStringArray(val string) ([]string, error) {
	if !strings.HasPrefix(val, "[") || !strings.HasSuffix(val, "]") {
		return nil, fmt.Errorf("expected array, got %q", val)
	}
	inner := strings.TrimSpace(val[1 : len(val)-1])
	if inner == "" {
		return nil, nil
	}
	var out []string
	start := 0
	inDouble, inSingle, escaped := false, false, false
	for i := 0; i <= len(inner); i++ {
		if i < len(inner) {
			c := inner[i]
			if escaped {
				escaped = false
				continue
			}
			if inDouble {
				if c == '\\' {
					escaped = true
				} else if c == '"' {
					inDouble = false
				}
				continue
			}
			if inSingle {
				if c == '\'' {
					inSingle = false
				}
				continue
			}
			if c == '"' {
				inDouble = true
				continue
			}
			if c == '\'' {
				inSingle = true
				continue
			}
			if c != ',' {
				continue
			}
		}
		item := strings.TrimSpace(inner[start:i])
		start = i + 1
		if item == "" {
			if i == len(inner) {
				break
			}
			return nil, fmt.Errorf("empty array element")
		}
		s, err := parseTOMLString(item)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}
