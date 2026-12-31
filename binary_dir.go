package main

import (
	"log"
	"os"
	"path/filepath"
	"strings"
)

// useBinaryDir makes the folder ytdm's binary is in the working directory, so data/ and
// downloads/ live next to it wherever it's started from. A working directory that already
// holds ytdm's data is kept, as is one the binary's folder can't replace.
func useBinaryDir() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	// "go run" builds into a temporary folder that's deleted afterwards.
	if strings.Contains(exe, "go-build") {
		return
	}
	useDir(filepath.Dir(exe))
}

func useDir(dir string) {
	for _, name := range []string{"config.json", "data.db", "data.json"} {
		if _, err := os.Stat(filepath.Join("data", name)); err == nil {
			return
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0755); err != nil {
		log.Printf("Warning: can't keep data next to the ytdm binary, using the current directory: %v", err)
		return
	}
	// Set relative to where ytdm was started, so it has to be resolved before moving.
	if path := strings.TrimSpace(os.Getenv(envSQLitePath)); path != "" {
		if abs, err := filepath.Abs(path); err == nil {
			_ = os.Setenv(envSQLitePath, abs)
		}
	}
	if err := os.Chdir(dir); err != nil {
		log.Printf("Warning: can't use the ytdm binary's folder: %v", err)
	}
}
