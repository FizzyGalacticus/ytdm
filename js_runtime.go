package main

import (
	"bytes"
	"log"
	"os/exec"
	"sync"
)

// jsRuntimeSupport remembers, per yt-dlp path, whether that yt-dlp has --js-runtimes.
var jsRuntimeSupport sync.Map

// findRuntime is a variable so tests can choose which runtimes are installed.
var findRuntime = exec.LookPath

// jsRuntimeArgs lets yt-dlp use Node for YouTube's JavaScript challenges when Deno, the only
// runtime it enables by default, isn't installed.
func jsRuntimeArgs(ytDlpPath string) []string {
	if _, err := findRuntime("deno"); err == nil {
		return nil
	}
	if _, err := findRuntime("node"); err != nil {
		return nil
	}
	supported, known := jsRuntimeSupport.Load(ytDlpPath)
	if !known {
		// Older versions fail on the unknown option. The help text is the way to tell, since
		// yt-dlp accepts any option together with --version.
		help, err := exec.Command(ytDlpPath, "--ignore-config", "--help").Output()
		if err != nil {
			return nil
		}
		supported = bytes.Contains(help, []byte("--js-runtimes"))
		jsRuntimeSupport.Store(ytDlpPath, supported)
		if supported == true {
			log.Println("Deno isn't installed, so yt-dlp will use Node for YouTube's JavaScript challenges")
		}
	}
	if supported != true {
		return nil
	}
	return []string{"--js-runtimes", "node"}
}
