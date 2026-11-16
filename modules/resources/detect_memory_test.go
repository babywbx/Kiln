package resources

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDetectMemoryBytesHonorsCgroupV2MemoryHigh(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte("max\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.high"), []byte("134217728\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := detectMemoryBytes("1::/none\n", "", []string{dir})
	if got != 134217728 {
		t.Fatalf("detectMemoryBytes() = %d, want 134217728", got)
	}
}

func TestDetectMemoryBytesPicksSmallerOfMaxAndHigh(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte("268435456\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.high"), []byte("201326592\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := detectMemoryBytes("1::/none\n", "", []string{dir})
	if got != 201326592 {
		t.Fatalf("detectMemoryBytes() = %d, want 201326592", got)
	}
}
