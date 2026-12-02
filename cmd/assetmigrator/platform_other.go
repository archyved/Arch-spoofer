//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

type platform struct{}

var errNoDialog = errors.New("native dialog not available on this system: paste the path or drag the file")

func (platform) OpenFileDialog() (string, error)           { return "", errNoDialog }
func (platform) SaveFileDialog(def string) (string, error) { return def, nil }

func (platform) PluginsDir() string {
	if runtime.GOOS == "darwin" {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, "Documents", "Roblox", "Plugins")
		}
	}
	return ""
}

func openWindow(url, dataDir string) bool { return false }

func openBrowser(url string) {
	cmd := "xdg-open"
	if runtime.GOOS == "darwin" {
		cmd = "open"
	}
	_ = exec.Command(cmd, url).Start()
}

func fatal(msg string, err error) {
	fmt.Fprintln(os.Stderr, msg+":", err)
	os.Exit(1)
}
