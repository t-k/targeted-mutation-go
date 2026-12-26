package campaign

import (
	"encoding/binary"
	"os"
	"testing"
)

func TestReplayTrace(t *testing.T) {
	path, err := newReplayTrace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) != 8 || binary.NativeEndian.Uint64(data) != 0 {
		t.Fatalf("%x %v", data, err)
	}
	binary.NativeEndian.PutUint64(data, 24)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := readReplayFlags(path); err != nil || got != 24 {
		t.Fatalf("%d %v", got, err)
	}
}
