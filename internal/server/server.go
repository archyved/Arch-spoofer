// Package server is the local HTTP server: it serves the UI and talks to the
// Roblox Studio plugin. It binds to 127.0.0.1 only.
//
// Protocol with the plugin (same polling model as Asset-Reuploader, where the
// plugin polls GET / every second for {oldId,newId} pairs):
//
//	POST /plugin/hello    plugin announces the open place
//	GET  /plugin/poll     -> {command, options, mappings}
//	POST /plugin/scan     plugin uploads scanned references (chunked)
//	POST /plugin/applied  plugin reports replacements
package server

import (
	"bytes"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arm/assetmigrator/internal/config"
	"github.com/arm/assetmigrator/internal/migrate"
	"github.com/arm/assetmigrator/internal/project"
	"github.com/arm/assetmigrator/internal/roblox"
)

const Version = "1.0.0"

//go:embed web
var webFS embed.FS

//go:embed plugin/ArchReuploader.server.luau
var pluginSource string

// Platform hooks (native dialogs) provided by main.
type Platform interface {
	OpenFileDialog() (string, error)
	SaveFileDialog(defaultPath string) (string, error)
	PluginsDir() string
}

type Server struct {
	Cfg      *config.Store
	Engine   *migrate.Engine
	Platform Platform
	Token    string

	mu     sync.Mutex
	source string // "file" | "studio" | ""
	proj   *project.Project
	studio *studioProject
	job    *migrate.Job
	plugin pluginState
	lastUI time.Time
	byeAt  time.Time
	// Port actually bound (may differ from config if the port was taken).
	Port    int
	message string
}

type studioProject struct {
	PlaceName string        `json:"placeName"`
	PlaceID   int64         `json:"placeId"`
	Refs      []project.Ref `json:"refs"`
	partial   []project.Ref
}

type pluginState struct {
	Connected   bool      `json:"connected"`
	LastSeen    time.Time `json:"lastSeen"`
	Version     string    `json:"version"`
	PlaceID     int64     `json:"placeId"`
	PlaceName   string    `json:"placeName"`
	CreatorID   int64     `json:"creatorId"`
	CreatorType string    `json:"creatorType"`
	Replaced    int       `json:"replaced"`
	Failed      int       `json:"failed"`
	Errors      []string  `json:"errors,omitempty"`

	pendingScan bool
	pending     []pair
}

type pair struct {
	OldID int64 `json:"oldId"`
	NewID int64 `json:"newId"`
}

func New(cfg *config.Store, eng *migrate.Engine, p Platform) *Server {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return &Server{Cfg: cfg, Engine: eng, Platform: p, Token: hex.EncodeToString(b)}
}

// UIState reports the last UI poll and the last "window closed" beacon.
// Zero lastUI means the UI never connected.
func (s *Server) UIState() (lastUI, bye time.Time, busy bool) {
	s.mu.Lock()
	lastUI, bye = s.lastUI, s.byeAt
	j := s.job
	s.mu.Unlock()
	return lastUI, bye, j != nil && j.Busy()
}

func (s *Server) port() int {
	if s.Port != 0 {
		return s.Port
	}
	return s.Cfg.Get().Port
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(webFS, "web")
	mux.HandleFunc("GET /{$}", s.index)
	// Identifies this app when a second instance probes the port.
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"app": "roblox-asset-migrator", "version": Version, "port": s.port()})
	})
	// Window closed (navigator.sendBeacon cannot set headers: token in query).
	mux.HandleFunc("POST /bye", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("t") != s.Token {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		s.mu.Lock()
		s.byeAt = time.Now()
		s.mu.Unlock()
	})
	mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServer(http.FS(static))))

	api := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-ARM-Token") != s.Token {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			s.mu.Lock()
			s.lastUI = time.Now()
			s.mu.Unlock()
			h(w, r)
		})
	}
	api("GET /api/status", s.status)
	api("GET /api/config", s.getConfig)
	api("POST /api/config", s.setConfig)
	api("POST /api/introspect", s.introspect)
	api("POST /api/project/open", s.openProject)
	api("POST /api/project/dialog", s.openDialog)
	api("POST /api/project/upload", s.uploadProject)
	api("POST /api/project/rescan", s.rescan)
	api("POST /api/resolve", s.resolve)
	api("POST /api/migrate", s.migrateHandler)
	api("POST /api/pause", s.pause)
	api("POST /api/cancel", s.cancel)
	api("POST /api/export", s.export)
	api("GET /api/export/download", s.exportDownload)
	api("GET /api/run.json", s.runJSON)
	api("GET /api/history", s.history)
	api("GET /api/history.csv", s.historyCSV)
	api("POST /api/history/clear", s.historyClear)
	api("POST /api/studio/scan", s.studioScan)
	api("POST /api/studio/apply", s.studioApply)
	api("POST /api/plugin/install", s.installPlugin)
	api("GET /api/plugin/download", s.downloadPlugin)

	plug := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			// Studio's HttpService sends no Origin; browsers always do on
			// cross-site requests. Reject them so web pages can't drive us.
			if r.Header.Get("Origin") != "" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			h(w, r)
		})
	}
	plug("POST /plugin/hello", s.pluginHello)
	plug("GET /plugin/poll", s.pluginPoll)
	plug("POST /plugin/scan", s.pluginScan)
	plug("POST /plugin/applied", s.pluginApplied)
	return securityHeaders(mux)
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// DNS-rebinding guard: only accept our own host names.
		host := r.Host
		if i := strings.LastIndex(host, ":"); i >= 0 {
			host = host[:i]
		}
		if host != "127.0.0.1" && host != "localhost" {
			http.Error(w, "bad host", http.StatusForbidden)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		h.ServeHTTP(w, r)
	})
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	b, _ := webFS.ReadFile("web/index.html")
	b = bytes.ReplaceAll(b, []byte("{{TOKEN}}"), []byte(s.Token))
	b = bytes.ReplaceAll(b, []byte("{{VERSION}}"), []byte(Version))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(b)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 32<<20)).Decode(v)
}

// ---------------------------------------------------------------- status

func (s *Server) pluginConnected() bool {
	return s.plugin.Connected && time.Since(s.plugin.LastSeen) < 5*time.Second
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	out := map[string]any{"source": s.source, "version": Version, "message": s.message,
		"port": s.port(), "configPort": s.Cfg.Get().Port}
	ps := s.plugin
	ps.Connected = s.pluginConnected()
	out["plugin"] = ps
	switch {
	case s.source == "file" && s.proj != nil:
		out["project"] = map[string]any{"name": filepath.Base(s.proj.Path), "path": s.proj.Path,
			"format": s.proj.Format, "refs": len(s.proj.Refs), "unique": len(s.proj.UniqueIDs())}
	case s.source == "studio" && s.studio != nil:
		uniq := map[int64]bool{}
		for _, r := range s.studio.Refs {
			uniq[r.ID] = true
		}
		out["project"] = map[string]any{"name": s.studio.PlaceName, "format": "studio",
			"placeId": s.studio.PlaceID, "refs": len(s.studio.Refs), "unique": len(uniq)}
	}
	job := s.job
	s.mu.Unlock()
	if job != nil {
		out["job"] = job.Snapshot()
	}
	writeJSON(w, out)
}

// ---------------------------------------------------------------- config

func mask(k string) string {
	if k == "" {
		return ""
	}
	if len(k) <= 8 {
		return "••••"
	}
	return "••••" + k[len(k)-4:]
}

func (s *Server) getConfig(w http.ResponseWriter, r *http.Request) {
	c := s.Cfg.Get()
	c.Settings.Destination.APIKey = mask(c.Settings.Destination.APIKey)
	for i := range c.Settings.Sources {
		c.Settings.Sources[i].APIKey = mask(c.Settings.Sources[i].APIKey)
	}
	writeJSON(w, map[string]any{"config": c, "pluginsDir": s.Platform.PluginsDir(), "dataDir": s.Cfg.Dir})
}

// setConfig: masked/empty keys keep the stored value of the same slot.
func (s *Server) setConfig(w http.ResponseWriter, r *http.Request) {
	var in config.Config
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	old := s.Cfg.Get()
	keep := func(newKey, oldKey string) string {
		if newKey == "" || strings.HasPrefix(newKey, "••••") {
			return oldKey
		}
		return strings.TrimSpace(newKey)
	}
	in.Settings.Destination.APIKey = keep(in.Settings.Destination.APIKey, old.Settings.Destination.APIKey)
	for i := range in.Settings.Sources {
		oldKey := ""
		if i < len(old.Settings.Sources) {
			oldKey = old.Settings.Sources[i].APIKey
		}
		in.Settings.Sources[i].APIKey = keep(in.Settings.Sources[i].APIKey, oldKey)
	}
	if in.Port == 0 {
		in.Port = old.Port
	}
	if len(in.Settings.Kinds) == 0 {
		in.Settings.Kinds = []string{"Animation"}
	}
	if err := s.Cfg.Set(in); err != nil {
		writeErr(w, 500, err)
		return
	}
	s.getConfig(w, r)
}

// introspect validates a key (typed, or a stored one by slot).
func (s *Server) introspect(w http.ResponseWriter, r *http.Request) {
	var in struct {
		APIKey string `json:"apiKey"`
		Slot   string `json:"slot"` // "dest" | "src:N"
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	key := strings.TrimSpace(in.APIKey)
	if key == "" || strings.HasPrefix(key, "••••") {
		c := s.Cfg.Get()
		if in.Slot == "dest" {
			key = c.Settings.Destination.APIKey
		} else {
			var n int
			if _, err := fmt.Sscanf(in.Slot, "src:%d", &n); err == nil && n < len(c.Settings.Sources) {
				key = c.Settings.Sources[n].APIKey
			}
		}
	}
	if key == "" {
		writeErr(w, 400, errors.New("no API key to verify"))
		return
	}
	info, err := s.Engine.Client.Introspect(r.Context(), key)
	if err != nil {
		writeErr(w, 502, err)
		return
	}
	writeJSON(w, map[string]any{
		"info":           info,
		"canRead":        info.Has("asset", "read"),
		"canWrite":       info.Has("asset", "write"),
		"canDownload":    info.Has("legacy-asset", "manage"),
		"groupIds":       scopeGroups(info),
		"authorizedUser": info.AuthorizedUserID,
	})
}

func scopeGroups(k *roblox.KeyInfo) []string {
	var out []string
	for _, sc := range k.Scopes {
		out = append(out, sc.GroupIDs...)
	}
	return out
}

// ---------------------------------------------------------------- projects

func (s *Server) loadFile(path string, data []byte) error {
	if s.busy() {
		return errors.New("a migration is in progress")
	}
	c := s.Cfg.Get()
	var p *project.Project
	var err error
	if data != nil {
		p, err = project.Parse(path, data, c.Scan)
	} else {
		p, err = project.Open(path, c.Scan)
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.source, s.proj = "file", p
	s.job = s.newJobLocked(filepath.Base(path), p.Refs)
	s.message = ""
	s.mu.Unlock()
	return nil
}

func (s *Server) busy() bool {
	s.mu.Lock()
	j := s.job
	s.mu.Unlock()
	return j != nil && j.Busy()
}

func (s *Server) newJobLocked(name string, refs []project.Ref) *migrate.Job {
	in := make([]migrate.Input, len(refs))
	for i, r := range refs {
		in[i] = migrate.Input{ID: r.ID, Path: r.Path, Expect: r.Expect}
	}
	j := migrate.NewJob(name, in)
	j.OnMapping = func(old, new int64) {
		s.mu.Lock()
		if s.source == "studio" {
			s.plugin.pending = append(s.plugin.pending, pair{old, new})
		}
		s.mu.Unlock()
	}
	return j
}

func (s *Server) openProject(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := s.loadFile(strings.Trim(in.Path, `" `), nil); err != nil {
		writeErr(w, 400, err)
		return
	}
	s.status(w, r)
}

func (s *Server) openDialog(w http.ResponseWriter, r *http.Request) {
	path, err := s.Platform.OpenFileDialog()
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if path == "" {
		writeJSON(w, map[string]any{"cancelled": true})
		return
	}
	if err := s.loadFile(path, nil); err != nil {
		writeErr(w, 400, err)
		return
	}
	s.status(w, r)
}

// uploadProject receives a dropped file (bytes) from the UI.
func (s *Server) uploadProject(w http.ResponseWriter, r *http.Request) {
	name := filepath.Base(r.Header.Get("X-File-Name"))
	if name == "" || name == "." {
		name = "place.rbxl"
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<30))
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	dir := filepath.Join(s.Cfg.Dir, "uploads")
	_ = os.MkdirAll(dir, 0o700)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		writeErr(w, 500, err)
		return
	}
	if err := s.loadFile(path, data); err != nil {
		writeErr(w, 400, err)
		return
	}
	s.mu.Lock()
	s.message = "uploaded"
	s.mu.Unlock()
	s.status(w, r)
}

func (s *Server) rescan(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	src, p := s.source, s.proj
	s.mu.Unlock()
	switch src {
	case "file":
		if err := s.loadFile(p.Path, nil); err != nil {
			writeErr(w, 400, err)
			return
		}
	case "studio":
		s.queueStudioScan()
	}
	s.status(w, r)
}

func (s *Server) currentJob() (*migrate.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job == nil {
		return nil, errors.New("open a project or scan Studio first")
	}
	return s.job, nil
}

func (s *Server) resolve(w http.ResponseWriter, r *http.Request) {
	j, err := s.currentJob()
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if j.Busy() {
		writeErr(w, 409, errors.New("a task is already running"))
		return
	}
	settings := s.Cfg.Get().Settings
	go s.Engine.Resolve(j, settings)
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) migrateHandler(w http.ResponseWriter, r *http.Request) {
	j, err := s.currentJob()
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if j.Busy() {
		writeErr(w, 409, errors.New("a task is already running"))
		return
	}
	settings := s.Cfg.Get().Settings
	if settings.Destination.APIKey == "" {
		writeErr(w, 400, errors.New("missing destination API key (Credentials)"))
		return
	}
	go func() {
		snap := j.Snapshot()
		if snap.Phase == "idle" || snap.Phase == "cancelled" {
			if err := s.Engine.Resolve(j, settings); err != nil {
				return
			}
		}
		s.Engine.Migrate(j, settings)
		s.writeRunOutput(j)
	}()
	writeJSON(w, map[string]bool{"ok": true})
}

// writeRunOutput mirrors the original's Output_<type>_<time>.json export.
func (s *Server) writeRunOutput(j *migrate.Job) {
	m := j.Mapping()
	if len(m) == 0 {
		return
	}
	dir := filepath.Join(s.Cfg.Dir, "runs")
	_ = os.MkdirAll(dir, 0o755)
	pairs := make([]pair, 0, len(m))
	for o, n := range m {
		pairs = append(pairs, pair{o, n})
	}
	b, _ := json.MarshalIndent(pairs, "", "  ")
	name := fmt.Sprintf("Output_%s.json", time.Now().Format("2006-01-02_15-04-05"))
	_ = os.WriteFile(filepath.Join(dir, name), b, 0o644)
	j.Note("info", "Log saved: "+filepath.Join(dir, name))
}

func (s *Server) pause(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Paused bool `json:"paused"`
	}
	_ = readJSON(r, &in)
	if j, err := s.currentJob(); err == nil {
		j.SetPaused(in.Paused)
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	if j, err := s.currentJob(); err == nil {
		j.Cancel()
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// export applies the mapping to the opened file and writes it.
func (s *Server) export(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Path      string `json:"path"`
		Dialog    bool   `json:"dialog"`
		Overwrite bool   `json:"overwrite"`
	}
	_ = readJSON(r, &in)
	s.mu.Lock()
	p, j, src := s.proj, s.job, s.source
	s.mu.Unlock()
	if src != "file" || p == nil || j == nil {
		writeErr(w, 400, errors.New("no file is open"))
		return
	}
	out := in.Path
	if in.Dialog {
		var err error
		out, err = s.Platform.SaveFileDialog(project.DefaultOutputPath(p.Path))
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		if out == "" {
			writeJSON(w, map[string]any{"cancelled": true})
			return
		}
	}
	if out == "" {
		out = project.DefaultOutputPath(p.Path)
	}
	// Re-parse from disk so repeated exports never double-apply.
	fresh, err := project.Open(p.Path, s.Cfg.Get().Scan)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	n := fresh.Apply(j.Mapping())
	if err := fresh.Save(out, in.Overwrite); err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"path": out, "replaced": n})
}

func (s *Server) exportDownload(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	p, j := s.proj, s.job
	s.mu.Unlock()
	if p == nil || j == nil {
		writeErr(w, 400, errors.New("no file is open"))
		return
	}
	fresh, err := project.Open(p.Path, s.Cfg.Get().Scan)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	fresh.Apply(j.Mapping())
	name := filepath.Base(project.DefaultOutputPath(p.Path))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	w.Write(fresh.Encode())
}

func (s *Server) runJSON(w http.ResponseWriter, r *http.Request) {
	j, err := s.currentJob()
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	pairs := []pair{}
	for o, n := range j.Mapping() {
		pairs = append(pairs, pair{o, n})
	}
	w.Header().Set("Content-Disposition", `attachment; filename="mapping.json"`)
	writeJSON(w, pairs)
}

// ---------------------------------------------------------------- history

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.Engine.History.All())
}

func (s *Server) historyCSV(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="migraciones.csv"`)
	_ = s.Engine.History.WriteCSV(w)
}

func (s *Server) historyClear(w http.ResponseWriter, r *http.Request) {
	if err := s.Engine.History.Clear(); err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// ---------------------------------------------------------------- studio

func (s *Server) queueStudioScan() {
	s.mu.Lock()
	s.plugin.pendingScan = true
	s.mu.Unlock()
}

func (s *Server) studioScan(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	ok := s.pluginConnected()
	s.mu.Unlock()
	if !ok {
		writeErr(w, 409, errors.New("the Studio plugin is not connected"))
		return
	}
	if s.busy() {
		writeErr(w, 409, errors.New("a migration is in progress"))
		return
	}
	s.queueStudioScan()
	writeJSON(w, map[string]bool{"ok": true})
}

// studioApply re-sends every known pair (e.g. after reconnecting the plugin).
func (s *Server) studioApply(w http.ResponseWriter, r *http.Request) {
	j, err := s.currentJob()
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	s.mu.Lock()
	for o, n := range j.Mapping() {
		s.plugin.pending = append(s.plugin.pending, pair{o, n})
	}
	count := len(s.plugin.pending)
	s.mu.Unlock()
	writeJSON(w, map[string]int{"queued": count})
}

func (s *Server) renderPlugin() []byte {
	src := strings.ReplaceAll(pluginSource, "{{PORT}}", fmt.Sprint(s.port()))
	src = strings.ReplaceAll(src, "{{VERSION}}", Version)
	src = strings.ReplaceAll(src, "]]>", "]] >") // never present, but keep CDATA safe
	return []byte(`<roblox xmlns:xmime="http://www.w3.org/2005/05/xmlmime" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:noNamespaceSchemaLocation="http://www.roblox.com/roblox.xsd" version="4">
	<Item class="Script" referent="RBX0">
		<Properties>
			<string name="Name">ArchReuploader</string>
			<bool name="Disabled">false</bool>
			<token name="RunContext">0</token>
			<ProtectedString name="Source"><![CDATA[` + src + `]]></ProtectedString>
		</Properties>
	</Item>
</roblox>
`)
}

func (s *Server) installPlugin(w http.ResponseWriter, r *http.Request) {
	dir := s.Platform.PluginsDir()
	if dir == "" {
		writeErr(w, 400, errors.New("could not find the Roblox Studio plugins folder"))
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeErr(w, 500, err)
		return
	}
	path := filepath.Join(dir, "ArchReuploader.rbxmx")
	if err := os.WriteFile(path, s.renderPlugin(), 0o644); err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, map[string]string{"path": path})
}

func (s *Server) downloadPlugin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Content-Disposition", `attachment; filename="ArchReuploader.rbxmx"`)
	w.Write(s.renderPlugin())
}

func (s *Server) pluginHello(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Version     string `json:"version"`
		PlaceID     int64  `json:"placeId"`
		PlaceName   string `json:"placeName"`
		CreatorID   int64  `json:"creatorId"`
		CreatorType string `json:"creatorType"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	s.mu.Lock()
	s.plugin.Connected, s.plugin.LastSeen = true, time.Now()
	s.plugin.Version, s.plugin.PlaceID, s.plugin.PlaceName = in.Version, in.PlaceID, in.PlaceName
	s.plugin.CreatorID, s.plugin.CreatorType = in.CreatorID, in.CreatorType
	s.mu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "appVersion": Version})
}

func (s *Server) pluginPoll(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.plugin.Connected, s.plugin.LastSeen = true, time.Now()
	cmd := "none"
	if s.plugin.pendingScan {
		cmd, s.plugin.pendingScan = "scan", false
	}
	pending := s.plugin.pending
	if len(pending) > 500 {
		pending = pending[:500]
	}
	s.plugin.pending = s.plugin.pending[len(pending):]
	opts := s.Cfg.Get().Scan
	s.mu.Unlock()
	if pending == nil {
		pending = []pair{}
	}
	writeJSON(w, map[string]any{"command": cmd, "options": opts, "mappings": pending})
}

func (s *Server) pluginScan(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Refs      []pluginRef `json:"refs"`
		Reset     bool        `json:"reset"`
		Final     bool        `json:"final"`
		PlaceName string      `json:"placeName"`
		PlaceID   int64       `json:"placeId"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	if s.busy() {
		writeErr(w, 409, errors.New("busy"))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.plugin.LastSeen = time.Now()
	if in.Reset || s.studio == nil {
		s.studio = &studioProject{PlaceName: in.PlaceName, PlaceID: in.PlaceID}
	}
	for _, pr := range in.Refs {
		if pr.ID > 0 {
			s.studio.partial = append(s.studio.partial, project.Ref{ID: int64(pr.ID), Holder: pr.Holder,
				Class: pr.Class, Prop: pr.Prop, Path: pr.Path, Expect: pr.Expect})
		}
	}
	if in.Final {
		s.studio.Refs, s.studio.partial = s.studio.partial, nil
		s.source = "studio"
		s.proj = nil
		s.plugin.pending = nil
		s.plugin.Replaced, s.plugin.Failed, s.plugin.Errors = 0, 0, nil
		s.job = s.newJobLocked(in.PlaceName, s.studio.Refs)
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) pluginApplied(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Replaced int      `json:"replaced"`
		Failed   int      `json:"failed"`
		Errors   []string `json:"errors"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	s.mu.Lock()
	s.plugin.Replaced += in.Replaced
	s.plugin.Failed += in.Failed
	s.plugin.Errors = append(s.plugin.Errors, in.Errors...)
	if len(s.plugin.Errors) > 50 {
		s.plugin.Errors = s.plugin.Errors[len(s.plugin.Errors)-50:]
	}
	s.mu.Unlock()
	writeJSON(w, map[string]bool{"ok": true})
}

// flexInt accepts 123, 1.23e+14 or "123" (Luau's JSONEncode may emit
// large integers in exponent form, so the plugin sends ids as strings).
type flexInt int64

func (f *flexInt) UnmarshalJSON(b []byte) error {
	t := strings.Trim(string(b), `"`)
	if n, err := strconv.ParseInt(t, 10, 64); err == nil {
		*f = flexInt(n)
		return nil
	}
	v, err := strconv.ParseFloat(t, 64)
	if err != nil {
		return err
	}
	*f = flexInt(int64(v))
	return nil
}

type pluginRef struct {
	ID     flexInt `json:"id"`
	Holder string  `json:"holder"`
	Class  string  `json:"class"`
	Prop   string  `json:"prop"`
	Path   string  `json:"path"`
	Expect string  `json:"expect"`
}
