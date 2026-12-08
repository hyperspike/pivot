package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadPassword(t *testing.T) {
	f := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(f, []byte("from-file\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PIVOT_PASSWD", "from-env")
	if got, _ := readPassword(f); got != "from-file" {
		t.Errorf("file: got %q", got)
	}
	if got, _ := readPassword(""); got != "from-env" {
		t.Errorf("env: got %q", got)
	}
	t.Setenv("PIVOT_PASSWD", "")
	if got, _ := readPassword(""); len(got) != 16 {
		t.Errorf("generated: got %q", got)
	}
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPassword(empty); err == nil {
		t.Error("expected an error for an empty password file")
	}
}
