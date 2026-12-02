package migrate

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arm/assetmigrator/internal/roblox"
)

const animXML = `<roblox version="4"><Item class="KeyframeSequence" referent="RBX0"><Properties><string name="Name">Run</string></Properties></Item></roblox>`

// fakeRoblox emulates the Open Cloud endpoints the engine uses.
func fakeRoblox(t *testing.T, uploads *int32) *httptest.Server {
	owners := map[string]struct {
		key, creator string
		group        bool
		typ          string
	}{
		"1111111": {"SRC", "200", false, "ASSET_TYPE_ANIMATION"},
		"5555555": {"SRC", "200", false, "ASSET_TYPE_ANIMATION"},
		"3333333": {"DEST", "100", false, "ASSET_TYPE_ANIMATION"},
	}
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("GET /assets/v1/assets/{id}", func(w http.ResponseWriter, r *http.Request) {
		o, ok := owners[r.PathValue("id")]
		if !ok || o.key != r.Header.Get("x-api-key") {
			http.Error(w, `{"message":"Forbidden"}`, 403)
			return
		}
		fmt.Fprintf(w, `{"assetId":%q,"assetType":%q,"displayName":"Anim %s","creationContext":{"creator":{"userId":%q}}}`, r.PathValue("id"), o.typ, r.PathValue("id"), o.creator)
	})
	mux.HandleFunc("GET /v2/assets/{id}/details", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "2222222" {
			fmt.Fprint(w, `{"AssetId":2222222,"AssetTypeId":24,"Name":"Stolen","Creator":{"CreatorType":"User","CreatorTargetId":999}}`)
			return
		}
		http.Error(w, `{"errors":[{"message":"not found"}]}`, 404)
	})
	var rateLimited atomic.Bool
	mux.HandleFunc("GET /asset-delivery-api/v1/assetId/{id}", func(w http.ResponseWriter, r *http.Request) {
		o, ok := owners[r.PathValue("id")]
		if !ok || o.key != r.Header.Get("x-api-key") {
			http.Error(w, `{"errors":[{"code":403,"message":"User is not authorized to access Asset."}]}`, 403)
			return
		}
		if r.PathValue("id") == "5555555" && !rateLimited.Swap(true) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "slow down", 429)
			return
		}
		fmt.Fprintf(w, `{"location":"%s/cdn/%s"}`, srv.URL, r.PathValue("id"))
	})
	mux.HandleFunc("GET /cdn/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "" {
			t.Error("api key leaked to CDN")
		}
		io.WriteString(w, animXML)
	})
	mux.HandleFunc("POST /assets/v1/assets", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "DEST" {
			http.Error(w, `{"message":"bad key"}`, 401)
			return
		}
		var meta struct {
			AssetType       string `json:"assetType"`
			CreationContext struct {
				Creator map[string]string `json:"creator"`
			} `json:"creationContext"`
		}
		json.Unmarshal([]byte(r.FormValue("request")), &meta)
		f, h, err := r.FormFile("fileContent")
		if err != nil || meta.AssetType != "Animation" || meta.CreationContext.Creator["userId"] != "100" || h.Header.Get("Content-Type") != "model/x-rbxm" {
			t.Errorf("bad upload: %v %+v %v", err, meta, h)
		}
		b, _ := io.ReadAll(f)
		if !strings.Contains(string(b), "KeyframeSequence") {
			t.Error("content not forwarded")
		}
		n := atomic.AddInt32(uploads, 1)
		fmt.Fprintf(w, `{"path":"operations/op%d","done":false}`, n)
	})
	mux.HandleFunc("GET /assets/v1/operations/{op}", func(w http.ResponseWriter, r *http.Request) {
		n := strings.TrimPrefix(r.PathValue("op"), "op")
		fmt.Fprintf(w, `{"path":"operations/x","done":true,"response":{"assetId":"9000000%s"}}`, n)
	})
	srv = httptest.NewServer(mux)
	return srv
}

func TestEngineEndToEnd(t *testing.T) {
	var uploads int32
	srv := fakeRoblox(t, &uploads)
	defer srv.Close()

	c := roblox.New()
	c.APIs, c.Economy, c.PollInterval = srv.URL, srv.URL, 10*time.Millisecond
	hist, _ := OpenHistory(filepath.Join(t.TempDir(), "h.json"))
	e := NewEngine(c, hist)

	s := DefaultSettings()
	s.PerMinute = 6000
	s.Destination = Credential{Label: "main", Creator: roblox.Creator{Type: "User", ID: 100}, APIKey: "DEST"}
	s.Sources = []Credential{{Label: "alt", Creator: roblox.Creator{Type: "User", ID: 200}, APIKey: "SRC"}}

	in := []Input{
		{ID: 1111111, Path: "Workspace.A", Expect: "Animation"},
		{ID: 1111111, Path: "Workspace.B", Expect: "Animation"}, // duplicate reference
		{ID: 2222222, Path: "Workspace.C", Expect: "Animation"}, // someone else's
		{ID: 3333333, Path: "Workspace.D", Expect: "Animation"}, // already ours
		{ID: 4444444, Path: "Workspace.Script"},                 // number in a script
		{ID: 5555555, Path: "Workspace.E", Expect: "Animation"}, // hits a 429 once
	}
	j := NewJob("test.rbxl", in)
	var mapped atomic.Int32
	j.OnMapping = func(o, n int64) { mapped.Add(1) }
	if err := e.Resolve(j, s); err != nil {
		t.Fatal(err)
	}
	want := map[int64]string{1111111: StReady, 2222222: StUnauthorized, 3333333: StOwned, 4444444: StIgnored, 5555555: StReady}
	for _, it := range j.Items {
		if it.Status != want[it.ID] {
			t.Errorf("%d: %s (%s), want %s", it.ID, it.Status, it.Error, want[it.ID])
		}
	}
	if j.byID[1111111].Refs != 2 {
		t.Error("duplicates not merged")
	}
	if err := e.Migrate(j, s); err != nil {
		t.Fatal(err)
	}
	m := j.Mapping()
	if len(m) != 2 || uploads != 2 || mapped.Load() != 2 {
		t.Fatalf("mapping %v uploads %d (log %+v)", m, uploads, j.Log)
	}

	// Second run on a fresh job: history prevents re-upload.
	j2 := NewJob("again.rbxl", in)
	e.Resolve(j2, s)
	if j2.byID[1111111].Status != StReused || j2.byID[1111111].NewID != m[1111111] {
		t.Fatalf("history not reused: %+v", j2.byID[1111111])
	}
	e.Migrate(j2, s)
	if uploads != 2 {
		t.Fatal("re-uploaded duplicate")
	}
}
