package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// Other tests count or inspect every yt-dlp run, so they don't depend on this machine's
// runtimes.
func init() {
	findRuntime = func(string) (string, error) { return "", exec.ErrNotFound }
}

func TestJSRuntimeArgs(t *testing.T) {
	disabled := findRuntime
	findRuntime = exec.LookPath
	t.Cleanup(func() { findRuntime = disabled })
	const current, old = "echo '    --js-runtimes RUNTIME[:PATH]'", "echo '    --version'"
	tests := map[string]struct {
		runtimes []string
		ytDlp    string
		want     []string
	}{
		"only node":            {[]string{"node"}, current, []string{"--js-runtimes", "node"}},
		"deno and node":        {[]string{"deno", "node"}, current, nil},
		"neither":              {nil, current, nil},
		"yt-dlp too old":       {[]string{"node"}, old, nil},
		"yt-dlp doesn't start": {[]string{"node"}, "exit 1", nil},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, body string) string {
				path := filepath.Join(dir, name)
				if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
					t.Fatal(err)
				}
				return path
			}
			for _, runtime := range tt.runtimes {
				write(runtime, "")
			}
			t.Setenv("PATH", dir)
			cfg := DefaultConfig()
			cfg.YtDlp.Path = write("yt-dlp", tt.ytDlp)

			for range 2 { // the second answer comes from the remembered check
				if got := jsRuntimeArgs(cfg.YtDlp.Path); !slices.Equal(got, tt.want) {
					t.Fatalf("args = %v, want %v", got, tt.want)
				}
			}
			args := NewDownloader(cfg).buildYtDlpCommandNoCookies("https://example.com").Args
			if slices.Contains(args, "--js-runtimes") != (tt.want != nil) {
				t.Errorf("command = %v", args)
			}
		})
	}
}
