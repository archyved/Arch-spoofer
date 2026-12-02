//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

const createNoWindow = 0x08000000

type platform struct{}

func hidden(cmd *exec.Cmd) *exec.Cmd {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	return cmd
}

func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

const psPrelude = `[Console]::OutputEncoding=[Text.Encoding]::UTF8;Add-Type -AssemblyName System.Windows.Forms;` +
	`$owner=New-Object System.Windows.Forms.Form -Property @{TopMost=$true;ShowInTaskbar=$false;WindowState='Minimized'};`

const robloxFilter = `'Lugares y modelos de Roblox (*.rbxl;*.rbxlx;*.rbxm;*.rbxmx)|*.rbxl;*.rbxlx;*.rbxm;*.rbxmx|Todos los archivos (*.*)|*.*'`

func runPS(script string) (string, error) {
	out, err := hidden(exec.Command("powershell.exe", "-NoProfile", "-STA", "-NonInteractive", "-Command", script)).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// OpenFileDialog shows the native Windows open dialog.
func (platform) OpenFileDialog() (string, error) {
	return runPS(psPrelude + `$d=New-Object System.Windows.Forms.OpenFileDialog;$d.Filter=` + robloxFilter +
		`;$d.Title='Abrir lugar de Roblox';if($d.ShowDialog($owner) -eq 'OK'){$d.FileName}`)
}

// SaveFileDialog shows the native Windows save dialog.
func (platform) SaveFileDialog(def string) (string, error) {
	return runPS(psPrelude + `$d=New-Object System.Windows.Forms.SaveFileDialog;$d.Filter=` + robloxFilter +
		`;$d.Title='Exportar proyecto migrado';$d.InitialDirectory=` + psQuote(filepath.Dir(def)) +
		`;$d.FileName=` + psQuote(filepath.Base(def)) + `;$d.DefaultExt=` + psQuote(strings.TrimPrefix(filepath.Ext(def), ".")) +
		`;if($d.ShowDialog($owner) -eq 'OK'){$d.FileName}`)
}

// PluginsDir: %LOCALAPPDATA%\Roblox\Plugins (Studio's local plugins folder).
func (platform) PluginsDir() string {
	if d := os.Getenv("LOCALAPPDATA"); d != "" {
		return filepath.Join(d, "Roblox", "Plugins")
	}
	return ""
}

func findEdge() string {
	for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles", "LOCALAPPDATA"} {
		if base := os.Getenv(env); base != "" {
			p := filepath.Join(base, "Microsoft", "Edge", "Application", "msedge.exe")
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	if p, err := exec.LookPath("msedge.exe"); err == nil {
		return p
	}
	return ""
}

// openWindow opens the UI as a standalone app window (Edge --app mode, which
// ships with Windows 10/11). Reports whether Edge was launched.
func openWindow(url, dataDir string) bool {
	edge := findEdge()
	if edge == "" {
		return false
	}
	profile := filepath.Join(dataDir, "window")
	cmd := exec.Command(edge, "--app="+url, "--user-data-dir="+profile, "--window-size=1320,860",
		"--no-first-run", "--no-default-browser-check", "--disable-features=Translate",
		// keep polling while minimized so a long migration keeps the app alive
		"--disable-background-timer-throttling", "--disable-renderer-backgrounding")
	if err := cmd.Start(); err != nil {
		return false
	}
	go cmd.Wait()
	return true
}

func openBrowser(url string) {
	_ = hidden(exec.Command("rundll32", "url.dll,FileProtocolHandler", url)).Start()
}

func fatal(msg string, err error) {
	text := msg + "\n\n" + err.Error()
	user32 := syscall.NewLazyDLL("user32.dll")
	t, _ := syscall.UTF16PtrFromString(text)
	c, _ := syscall.UTF16PtrFromString("Arch Spoofer")
	user32.NewProc("MessageBoxW").Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), 0x10)
	os.Exit(1)
}
