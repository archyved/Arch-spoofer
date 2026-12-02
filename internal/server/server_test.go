package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arm/assetmigrator/internal/config"
	"github.com/arm/assetmigrator/internal/migrate"
	"github.com/arm/assetmigrator/internal/roblox"
)

type fakePlatform struct{ dir string }

func (f fakePlatform) OpenFileDialog() (string, error)         { return "", nil }
func (f fakePlatform) SaveFileDialog(d string) (string, error) { return d, nil }
func (f fakePlatform) PluginsDir() string                      { return f.dir }

const place = `<roblox version="4">
	<Item class="Workspace" referent="RBX1">
		<Properties><string name="Name">Workspace</string></Properties>
		<Item class="Animation" referent="RBX2">
			<Properties><Content name="AnimationId"><url>rbxassetid://1111111</url></Content><string name="Name">Run</string></Properties>
		</Item>
		<Item class="Animation" referent="RBX3">
			<Properties><Content name="AnimationId"><url>rbxassetid://2222222</url></Content><string name="Name">Other</string></Properties>
		</Item>
		<Item class="Script" referent="RBX4">
			<Properties><string name="Name">S</string><ProtectedString name="Source"><![CDATA[local run = "rbxassetid://1111111" -- 7777777]]></ProtectedString></Properties>
		</Item>
	</Item>
</roblox>`

func fakeRoblox(uploads *int32) *httptest.Server {
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("GET /assets/v1/assets/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "1111111" && r.Header.Get("x-api-key") == "SRC" {
			io.WriteString(w, `{"assetId":"1111111","assetType":"Animation","displayName":"Run","creationContext":{"creator":{"groupId":"300"}}}`)
			return
		}
		http.Error(w, `{"message":"no"}`, 403)
	})
	mux.HandleFunc("GET /v2/assets/{id}/details", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "2222222" {
			io.WriteString(w, `{"AssetTypeId":24,"Name":"x","Creator":{"CreatorType":"User","CreatorTargetId":42}}`)
			return
		}
		http.Error(w, "{}", 404)
	})
	mux.HandleFunc("GET /asset-delivery-api/v1/assetId/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != "1111111" || r.Header.Get("x-api-key") != "SRC" {
			http.Error(w, `{"errors":[{"message":"denied"}]}`, 403)
			return
		}
		fmt.Fprintf(w, `{"location":"%s/cdn"}`, srv.URL)
	})
	mux.HandleFunc("GET /cdn", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<roblox><Item class="KeyframeSequence"></Item></roblox>`)
	})
	mux.HandleFunc("POST /assets/v1/assets", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(uploads, 1)
		io.WriteString(w, `{"path":"operations/a","done":true,"response":{"assetId":"98765432100"}}`)
	})
	mux.HandleFunc("POST /api-keys/v1/introspect", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"name":"k","authorizedUserId":5,"scopes":[{"name":"asset","operations":["read","write"]}],"enabled":true}`)
	})
	srv = httptest.NewServer(mux)
	return srv
}

type client struct {
	t     *testing.T
	base  string
	token string
}

func (c client) do(method, path string, body any, hdr map[string]string) map[string]any {
	var rd io.Reader
	if b, ok := body.([]byte); ok {
		rd = bytes.NewReader(b)
	} else if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, rd)
	if strings.HasPrefix(path, "/api/") {
		req.Header.Set("X-ARM-Token", c.token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	raw, _ := io.ReadAll(resp.Body)
	json.Unmarshal(raw, &out)
	if resp.StatusCode >= 300 {
		c.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, raw)
	}
	return out
}

func waitPhase(c client, want string) map[string]any {
	for i := 0; i < 200; i++ {
		st := c.do("GET", "/api/status", nil, nil)
		if job, ok := st["job"].(map[string]any); ok && job["phase"] == want {
			return job
		}
		time.Sleep(20 * time.Millisecond)
	}
	c.t.Fatalf("phase %s not reached", want)
	return nil
}

func TestFullFlow(t *testing.T) {
	var uploads int32
	rb := fakeRoblox(&uploads)
	defer rb.Close()
	dir := t.TempDir()

	store, _ := config.Open(dir)
	cfg := store.Get()
	cfg.Settings.Destination = migrate.Credential{Label: "dest", Creator: roblox.Creator{Type: "User", ID: 5}, APIKey: "DEST"}
	cfg.Settings.Sources = []migrate.Credential{{Label: "studio-group", Creator: roblox.Creator{Type: "Group", ID: 300}, APIKey: "SRC"}}
	cfg.Settings.PerMinute = 6000
	store.Set(cfg)

	rc := roblox.New()
	rc.APIs, rc.Economy, rc.PollInterval = rb.URL, rb.URL, time.Millisecond
	hist, _ := migrate.OpenHistory(filepath.Join(dir, "h.json"))
	s := New(store, migrate.NewEngine(rc, hist), fakePlatform{dir: filepath.Join(dir, "plugins")})
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	base := strings.Replace(h.URL, "127.0.0.1", "localhost", 1)
	c := client{t, base, s.Token}

	// security: no token / foreign origin / bad host
	req, _ := http.NewRequest("GET", base+"/api/status", nil)
	if r, _ := http.DefaultClient.Do(req); r.StatusCode != 403 {
		t.Fatal("api without token allowed")
	}
	req, _ = http.NewRequest("POST", base+"/plugin/hello", strings.NewReader("{}"))
	req.Header.Set("Origin", "https://evil.example")
	if r, _ := http.DefaultClient.Do(req); r.StatusCode != 403 {
		t.Fatal("cross-origin plugin call allowed")
	}
	req, _ = http.NewRequest("GET", base+"/", nil)
	req.Host = "evil.example"
	if r, _ := http.DefaultClient.Do(req); r.StatusCode != 403 {
		t.Fatal("dns rebinding host allowed")
	}

	// index has token, config masks keys
	req, _ = http.NewRequest("GET", base+"/", nil)
	r, _ := http.DefaultClient.Do(req)
	page, _ := io.ReadAll(r.Body)
	if !strings.Contains(string(page), s.Token) {
		t.Fatal("token not injected")
	}
	conf := c.do("GET", "/api/config", nil, nil)
	if strings.Contains(fmt.Sprint(conf), "DEST") {
		t.Fatal("api key leaked to UI")
	}
	// saving masked config keeps keys
	cfgOut := conf["config"]
	c.do("POST", "/api/config", cfgOut, nil)
	if store.Get().Settings.Destination.APIKey != "DEST" {
		t.Fatal("masked save overwrote key")
	}
	if v := c.do("POST", "/api/introspect", map[string]string{"slot": "dest"}, nil); v["canWrite"] != true {
		t.Fatalf("introspect %v", v)
	}

	// ---- file mode
	path := filepath.Join(dir, "Place.rbxlx")
	os.WriteFile(path, []byte(place), 0o644)
	st := c.do("POST", "/api/project/open", map[string]string{"path": path}, nil)
	if st["project"].(map[string]any)["refs"].(float64) != 4 {
		t.Fatalf("refs %v", st["project"])
	}
	c.do("POST", "/api/migrate", map[string]any{}, nil)
	job := waitPhase(c, "finished")
	counts := job["counts"].(map[string]any)
	if counts["done"] != 1.0 || counts["unauthorized"] != 1.0 || counts["noise"] != 1.0 {
		t.Fatalf("counts %v log %v", counts, job["log"])
	}
	out := c.do("POST", "/api/export", map[string]any{}, nil)
	if out["replaced"] != 2.0 {
		t.Fatalf("export %v", out)
	}
	b, _ := os.ReadFile(out["path"].(string))
	if !strings.Contains(string(b), "rbxassetid://98765432100</url>") || !strings.Contains(string(b), `local run = "rbxassetid://98765432100" -- 7777777`) || !strings.Contains(string(b), "rbxassetid://2222222") {
		t.Fatalf("export content:\n%s", b)
	}
	orig, _ := os.ReadFile(path)
	if string(orig) != place {
		t.Fatal("original modified")
	}
	// exporting twice is idempotent
	if out2 := c.do("POST", "/api/export", map[string]any{}, nil); out2["replaced"] != 2.0 {
		t.Fatal("second export differs")
	}

	// ---- studio mode (plugin protocol)
	c.do("POST", "/plugin/hello", map[string]any{"version": "1", "placeId": 1, "placeName": "Obby", "creatorId": 5, "creatorType": "User"}, nil)
	c.do("POST", "/api/studio/scan", map[string]any{}, nil)
	poll := c.do("GET", "/plugin/poll", nil, nil)
	if poll["command"] != "scan" {
		t.Fatalf("poll %v", poll)
	}
	c.do("POST", "/plugin/scan", map[string]any{"reset": true, "final": false, "placeName": "Obby",
		"refs": []map[string]any{{"id": "1111111", "holder": "Animation", "class": "Animation", "prop": "AnimationId", "path": "Workspace.Run", "expect": "Animation"}}}, nil)
	c.do("POST", "/plugin/scan", map[string]any{"reset": false, "final": true, "placeName": "Obby",
		"refs": []map[string]any{{"id": 1.111111e6, "holder": "Script", "class": "Script", "prop": "Source", "path": "Workspace.S"}}}, nil)
	st = c.do("GET", "/api/status", nil, nil)
	if st["source"] != "studio" || st["project"].(map[string]any)["refs"].(float64) != 2 {
		t.Fatalf("studio status %v", st["project"])
	}
	c.do("POST", "/api/migrate", map[string]any{}, nil)
	waitPhase(c, "finished")
	poll = c.do("GET", "/plugin/poll", nil, nil)
	maps := poll["mappings"].([]any)
	if len(maps) != 1 || maps[0].(map[string]any)["newId"] != 98765432100.0 {
		t.Fatalf("mappings %v", poll)
	}
	if uploads != 1 {
		t.Fatalf("history reuse failed: %d uploads", uploads)
	}
	c.do("POST", "/plugin/applied", map[string]any{"replaced": 2, "failed": 0}, nil)

	// ---- plugin install
	p := c.do("POST", "/api/plugin/install", map[string]any{}, nil)
	pb, _ := os.ReadFile(p["path"].(string))
	if !strings.Contains(string(pb), "http://127.0.0.1:38074") || strings.Contains(string(pb), "{{PORT}}") {
		t.Fatal("plugin not rendered")
	}
}
