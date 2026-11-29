package common

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExpandPathsNoMatch(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.yaml"), []byte("x: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ExpandPaths(dir, []string{"*.yaml"})
	if err != nil || len(got) != 1 {
		t.Fatalf("got %v, %v", got, err)
	}
	_, err = ExpandPaths(dir, []string{"*.yaml", "export/rules.yaml"})
	if err == nil || !strings.Contains(err.Error(), filepath.Join(dir, "export/rules.yaml")) || !strings.Contains(err.Error(), "weir.yaml") {
		t.Fatalf("want a no-match error naming the resolved path, got %v", err)
	}
}
