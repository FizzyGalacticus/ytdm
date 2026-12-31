package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUseDir(t *testing.T) {
	realPath := func(path string) string {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			t.Fatal(err)
		}
		return resolved
	}
	cwd := func() string {
		dir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		return realPath(dir)
	}
	start, binary := realPath(t.TempDir()), realPath(t.TempDir())
	t.Chdir(start)
	t.Setenv(envSQLitePath, "my.db")

	useDir(binary)
	if cwd() != binary {
		t.Errorf("working directory = %s, want the binary's %s", cwd(), binary)
	}
	if got := os.Getenv(envSQLitePath); got != filepath.Join(start, "my.db") {
		t.Errorf("%s = %s", envSQLitePath, got)
	}
	if _, err := os.Stat("data"); err != nil {
		t.Errorf("data folder: %v", err)
	}

	// Existing data stays in use.
	if err := os.WriteFile(filepath.Join("data", "config.json"), []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	useDir(start)
	if cwd() != binary {
		t.Errorf("left the folder with existing data for %s", cwd())
	}
}
