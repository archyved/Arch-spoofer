// Arch Spoofer — desktop app entry point. Credits: @archyyvv
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/arm/assetmigrator/internal/config"
	"github.com/arm/assetmigrator/internal/migrate"
	"github.com/arm/assetmigrator/internal/roblox"
	"github.com/arm/assetmigrator/internal/server"
)

func main() {
	noWindow := flag.Bool("no-window", false, "do not open the UI window (server only)")
	dataDir := flag.String("data", config.AppDir(), "data directory")
	flag.Parse()

	store, err := config.Open(*dataDir)
	if err != nil {
		fatal("Could not read configuration", err)
	}
	logFile, _ := os.OpenFile(filepath.Join(*dataDir, "app.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if logFile != nil {
		log.SetOutput(logFile)
	}

	cfg := store.Get()
	log.Printf("starting %s, data=%s, port=%d", server.Version, *dataDir, cfg.Port)

	// Bind the configured port; if taken, reuse a running instance of this app
	// or fall back to the next free port (Windows often reserves port ranges
	// for Hyper-V/WSL, which makes bind fail with "access denied").
	var ln net.Listener
	port := cfg.Port
	for p := cfg.Port; p < cfg.Port+20; p++ {
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err == nil {
			ln, port = l, p
			break
		}
		log.Printf("listen 127.0.0.1:%d: %v", p, err)
		if isOurApp(p) {
			url := fmt.Sprintf("http://127.0.0.1:%d/", p)
			log.Printf("already running on %d, opening window", p)
			if !*noWindow {
				openWindow(url, *dataDir)
			}
			return
		}
	}
	if ln == nil {
		fatal("Could not open any local port", fmt.Errorf("ports %d-%d busy or blocked (see app.log)", cfg.Port, cfg.Port+19))
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/", port)

	hist, err := migrate.OpenHistory(filepath.Join(*dataDir, "history.json"))
	if err != nil {
		fatal("Could not read history", err)
	}
	rc := roblox.New()
	// Development only: point the client at a mock Roblox API.
	if v := os.Getenv("ARM_DEV_APIS_URL"); v != "" {
		rc.APIs, rc.Economy = v, v
	}
	eng := migrate.NewEngine(rc, hist)
	srv := server.New(store, eng, platform{})
	srv.Port = port
	httpSrv := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Println("serve:", err)
		}
	}()
	log.Printf("listening on %s", url)
	fmt.Println("Arch Spoofer listening on", url)

	if *noWindow {
		select {}
	}

	// Lifetime follows the UI, not the Edge process: msedge.exe may hand the
	// window to another process and exit immediately.
	started := time.Now()
	windowOK := openWindow(url, *dataDir)
	if !windowOK {
		openBrowser(url)
	}
	fallback := !windowOK
	for {
		time.Sleep(2 * time.Second)
		last, bye, busy := srv.UIState()
		if last.IsZero() {
			if !fallback && time.Since(started) > 25*time.Second {
				log.Println("UI never connected via app window; opening default browser")
				openBrowser(url)
				fallback = true
			}
			if time.Since(started) > 5*time.Minute {
				log.Println("UI never connected; exiting")
				break
			}
			continue
		}
		if busy {
			continue
		}
		if bye.After(last) && time.Since(bye) > 5*time.Second {
			log.Println("window closed; exiting")
			break
		}
		if time.Since(last) > 3*time.Minute {
			log.Println("UI inactive; exiting")
			break
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
}

func isOurApp(port int) bool {
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var v struct {
		App string `json:"app"`
	}
	return json.NewDecoder(resp.Body).Decode(&v) == nil && v.App == "roblox-asset-migrator"
}
