package campaign

import "testing"

// skipSlowInShort skips a test that builds and mutates fixture modules for two
// seconds or more, so go test -short ./... stays a quick development loop. CI and
// make test run without -short.
func skipSlowInShort(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("slow fixture campaign; run without -short")
	}
}
