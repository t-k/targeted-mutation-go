package campaign

import (
	"os"
	"path/filepath"
	"testing"
)

// With --since, a module that probes skip counts only if the run had to look at
// it: because its code changed, or because tests of the module changed.
func TestMixedWorkspaceSince(t *testing.T) {
	skipSlowInShort(t)
	const production, test = "\nfunc Small(x int) bool { return x < 3 }\n", "\nfunc TestMore(t *testing.T) { Big(9) }\n"
	for name, tc := range map[string]struct {
		file, added string
		sites       int
	}{
		"new code":  {"new/a.go", production, 0},
		"new tests": {"new/a_test.go", test, 0},
		"old code":  {"old/a.go", production, 1},
		"old tests": {"old/a_test.go", test, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			fixture(t, dir, "go.work", "go 1.26.0\n\nuse (\n\t./new\n\t./old\n)\n")
			for module, version := range map[string]string{"new": "1.26.0", "old": "1.17"} {
				fixture(t, dir, module+"/go.mod", "module example.org/"+module+"\n\ngo "+version+"\n")
				fixture(t, dir, module+"/a.go", "package "+module+"\n\nfunc Big(x int) bool { return x > 5 }\n")
				fixture(t, dir, module+"/a_test.go", "package "+module+"\n\nimport \"testing\"\n\nfunc TestBig(t *testing.T) {\n\tif Big(5) || !Big(6) {\n\t\tt.Fatal(\"bounds\")\n\t}\n}\n")
			}
			commitPRBase(t, dir)
			data, err := os.ReadFile(filepath.Join(dir, tc.file))
			if err != nil {
				t.Fatal(err)
			}
			fixture(t, dir, tc.file, string(data)+tc.added)
			cfg := batch1Config(dir, 2)
			cfg.Patterns, cfg.Since = nil, "HEAD"
			report, err := Run(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			sites := 0
			if report.UnsupportedGo != nil {
				sites = report.UnsupportedGo.Sites
			}
			if sites != tc.sites || report.Incomplete != tc.sites || report.Unevaluated != tc.sites {
				t.Errorf("%d site(s) not evaluated, want %d: %+v", sites, tc.sites, report)
			}
		})
	}
}
