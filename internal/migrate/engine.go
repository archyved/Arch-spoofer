// Package migrate resolves, downloads and re-publishes assets.
//
// Compared with Asset-Reuploader 1.7.x:
//   - Same pipeline: collect ids -> asset info -> filter -> download -> upload
//     -> stream old/new id pairs to the replacer, with rate limiting, retries,
//     429 back-off, pause and per-run JSON output.
//   - Different authorization model: the original downloads any creator's
//     animation by sending Roblox-Place-Id headers of that creator's games
//     ("spoofing", see its CHANGELOG 1.4.1) with a .ROBLOSECURITY cookie. That
//     bypasses Roblox's asset permissions and is not reproduced here. This
//     engine only downloads with an Open Cloud key belonging to the asset's
//     owner (a configured "source" account/group). Roblox itself enforces
//     access on that request.
package migrate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/arm/assetmigrator/internal/roblox"
)

type Credential struct {
	Label   string         `json:"label"`
	Creator roblox.Creator `json:"creator"`
	APIKey  string         `json:"apiKey,omitempty"`
}

type Settings struct {
	Destination    Credential   `json:"destination"`
	Sources        []Credential `json:"sources"`
	Kinds          []string     `json:"kinds"`          // enabled asset types
	UsePublicInfo  bool         `json:"usePublicInfo"`  // economy API fallback for metadata
	AccessFallback bool         `json:"accessFallback"` // unknown owner: authorized if a source key can download it
	ReuseHistory   bool         `json:"reuseHistory"`
	Concurrency    int          `json:"concurrency"`
	PerMinute      int          `json:"perMinute"`
}

func DefaultSettings() Settings {
	return Settings{Kinds: []string{"Animation"}, UsePublicInfo: true, AccessFallback: true,
		ReuseHistory: true, Concurrency: 4, PerMinute: 60}
}

// Item statuses.
const (
	StPending      = "pending"
	StIgnored      = "ignored"      // not an enabled asset type / not an asset
	StOwned        = "owned"        // already owned by destination: nothing to do
	StRoblox       = "roblox"       // Roblox-owned, usable everywhere
	StUnauthorized = "unauthorized" // owner is not one of your source credentials
	StUnknown      = "unknown"      // metadata unavailable
	StReady        = "ready"        // authorized, waiting to migrate
	StWorking      = "working"
	StDone         = "done"
	StReused       = "reused" // already migrated before (history)
	StFailed       = "failed"
)

type Item struct {
	ID      int64          `json:"id"`
	Refs    int            `json:"refs"`
	Expect  string         `json:"expect,omitempty"`
	Paths   []string       `json:"paths"`
	Name    string         `json:"name"`
	Type    string         `json:"type"`
	Creator roblox.Creator `json:"creator"`
	Status  string         `json:"status"`
	Step    string         `json:"step,omitempty"`
	NewID   int64          `json:"newId,omitempty"`
	Error   string         `json:"error,omitempty"`
	Via     string         `json:"via,omitempty"` // source credential label

	source  *Credential
	content []byte
}

type LogLine struct {
	Time  time.Time `json:"time"`
	Level string    `json:"level"` // info, ok, warn, error
	Text  string    `json:"text"`
}

// Job holds the state of one project's migration.
type Job struct {
	mu      sync.Mutex
	Items   []*Item
	byID    map[int64]*Item
	Phase   string // idle, resolving, resolved, migrating, finished, cancelled
	Done    int
	Total   int
	Log     []LogLine
	Project string

	cancel context.CancelFunc
	paused atomic.Bool
	// OnMapping is called (outside the lock) for every old->new pair.
	OnMapping func(old, new int64)
}

type Snapshot struct {
	Phase  string         `json:"phase"`
	Done   int            `json:"done"`
	Total  int            `json:"total"`
	Paused bool           `json:"paused"`
	Items  []Item         `json:"items"`
	Log    []LogLine      `json:"log"`
	Counts map[string]int `json:"counts"`
}

// NewJob creates a job from scanned references (id -> paths, expected type).
type Input struct {
	ID     int64
	Path   string
	Expect string
}

func NewJob(project string, refs []Input) *Job {
	j := &Job{byID: map[int64]*Item{}, Phase: "idle", Project: project}
	for _, r := range refs {
		it := j.byID[r.ID]
		if it == nil {
			it = &Item{ID: r.ID, Status: StPending}
			j.byID[r.ID] = it
			j.Items = append(j.Items, it)
		}
		it.Refs++
		if r.Expect != "" {
			it.Expect = r.Expect
		}
		if len(it.Paths) < 5 && r.Path != "" {
			it.Paths = append(it.Paths, r.Path)
		}
	}
	// Property-typed ids first (they are certainly assets), then by id.
	sort.SliceStable(j.Items, func(a, b int) bool {
		if (j.Items[a].Expect != "") != (j.Items[b].Expect != "") {
			return j.Items[a].Expect != ""
		}
		return j.Items[a].ID < j.Items[b].ID
	})
	return j
}

func (j *Job) logf(level, format string, args ...any) {
	j.mu.Lock()
	j.Log = append(j.Log, LogLine{Time: time.Now(), Level: level, Text: fmt.Sprintf(format, args...)})
	if len(j.Log) > 2000 {
		j.Log = j.Log[len(j.Log)-2000:]
	}
	j.mu.Unlock()
}

// Note appends a log line (safe for external callers).
func (j *Job) Note(level, text string) { j.logf(level, "%s", text) }

func (j *Job) update(it *Item, f func(*Item)) {
	j.mu.Lock()
	f(it)
	j.mu.Unlock()
}

func (j *Job) Snapshot() Snapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	s := Snapshot{Phase: j.Phase, Done: j.Done, Total: j.Total, Paused: j.paused.Load(),
		Log: append([]LogLine(nil), j.Log...), Counts: map[string]int{}}
	for _, it := range j.Items {
		// Hide text-derived numbers that turned out not to be assets.
		if it.Status == StIgnored && it.Expect == "" && it.Type == "" {
			s.Counts["noise"]++
			continue
		}
		s.Items = append(s.Items, *it)
		s.Counts[it.Status]++
	}
	return s
}

// Mapping returns all old->new pairs known so far (done + reused).
func (j *Job) Mapping() map[int64]int64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	m := map[int64]int64{}
	for _, it := range j.Items {
		if it.NewID != 0 && (it.Status == StDone || it.Status == StReused) {
			m[it.ID] = it.NewID
		}
	}
	return m
}

func (j *Job) SetPaused(p bool) { j.paused.Store(p) }
func (j *Job) Cancel() {
	j.mu.Lock()
	c := j.cancel
	j.mu.Unlock()
	if c != nil {
		c()
	}
}
func (j *Job) Busy() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.Phase == "resolving" || j.Phase == "migrating"
}

func (j *Job) waitIfPaused(ctx context.Context) error {
	for j.paused.Load() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return ctx.Err()
}

// Engine is shared across jobs (caches metadata, holds history).
type Engine struct {
	Client  *roblox.Client
	History *History

	infoMu    sync.Mutex
	infoCache map[int64]*roblox.AssetInfo

	quiesceMu    sync.Mutex
	quiesceUntil time.Time
}

func NewEngine(c *roblox.Client, h *History) *Engine {
	return &Engine{Client: c, History: h, infoCache: map[int64]*roblox.AssetInfo{}}
}

// backoff after any 429 pauses all workers briefly (same idea as the original).
func (e *Engine) quiesce(d time.Duration) {
	e.quiesceMu.Lock()
	if t := time.Now().Add(d); t.After(e.quiesceUntil) {
		e.quiesceUntil = t
	}
	e.quiesceMu.Unlock()
}

func (e *Engine) waitQuiesce(ctx context.Context) error {
	e.quiesceMu.Lock()
	u := e.quiesceUntil
	e.quiesceMu.Unlock()
	if d := time.Until(u); d > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
	return nil
}

// retry runs f up to tries times, honouring Retry-After and network errors.
func (e *Engine) retry(ctx context.Context, tries int, f func() error) error {
	var err error
	for attempt := 1; attempt <= tries; attempt++ {
		if err = e.waitQuiesce(ctx); err != nil {
			return err
		}
		err = f()
		if err == nil {
			return nil
		}
		var rl *roblox.RateLimitError
		var api *roblox.APIError
		var netErr net.Error
		wait := time.Duration(attempt) * 900 * time.Millisecond
		switch {
		case errors.As(err, &rl):
			wait = rl.RetryAfter + 1500*time.Millisecond
			e.quiesce(wait / 2)
		case errors.As(err, &api) && api.Status >= 500:
		case errors.As(err, &netErr):
		default:
			return err // not retryable
		}
		if attempt == tries {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	return err
}

func enabled(s *Settings, typ string) bool {
	for _, k := range s.Kinds {
		if k == typ {
			return true
		}
	}
	return false
}

// keysFor returns credentials to try for metadata/downloads.
func (s *Settings) keys() []*Credential {
	var out []*Credential
	if s.Destination.APIKey != "" {
		out = append(out, &s.Destination)
	}
	for i := range s.Sources {
		if s.Sources[i].APIKey != "" {
			out = append(out, &s.Sources[i])
		}
	}
	return out
}

func (e *Engine) info(ctx context.Context, s *Settings, id int64) (*roblox.AssetInfo, error) {
	e.infoMu.Lock()
	if v, ok := e.infoCache[id]; ok {
		e.infoMu.Unlock()
		return v, nil
	}
	e.infoMu.Unlock()

	var info *roblox.AssetInfo
	var lastErr error
	for _, cred := range s.keys() {
		err := e.retry(ctx, 4, func() error {
			var err error
			info, err = e.Client.GetAsset(ctx, cred.APIKey, id)
			return err
		})
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		lastErr = err
	}
	if info == nil && s.UsePublicInfo {
		err := e.retry(ctx, 4, func() error {
			var err error
			info, err = e.Client.GetAssetPublic(ctx, id)
			return err
		})
		if err != nil {
			lastErr = err
		}
	}
	if info == nil {
		if lastErr == nil {
			lastErr = errors.New("no credentials configured")
		}
		return nil, lastErr
	}
	e.infoMu.Lock()
	e.infoCache[id] = info
	e.infoMu.Unlock()
	return info, nil
}

func (e *Engine) start(j *Job, phase string) (context.Context, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.Phase == "resolving" || j.Phase == "migrating" {
		return nil, errors.New("job is busy")
	}
	ctx, cancel := context.WithCancel(context.Background())
	j.cancel = cancel
	j.Phase = phase
	j.Done = 0
	j.paused.Store(false)
	return ctx, nil
}

func (e *Engine) finish(j *Job, ctx context.Context, phase string) {
	j.mu.Lock()
	if ctx.Err() != nil {
		j.Phase = "cancelled"
	} else {
		j.Phase = phase
	}
	j.mu.Unlock()
}

// Resolve classifies every id: owner, type and whether it may be migrated.
func (e *Engine) Resolve(j *Job, s Settings) error {
	ctx, err := e.start(j, "resolving")
	if err != nil {
		return err
	}
	defer e.finish(j, ctx, "resolved")

	if s.Destination.Creator.ID == 0 {
		j.logf("error", "Configure the destination account/group before resolving.")
		return errors.New("destination not configured")
	}
	items := j.Items
	j.mu.Lock()
	j.Total = len(items)
	j.mu.Unlock()
	j.logf("info", "Resolving %d ids...", len(items))

	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, it := range items {
		if ctx.Err() != nil {
			break
		}
		if it.Status == StDone || it.Status == StReused {
			j.mu.Lock()
			j.Done++
			j.mu.Unlock()
			continue
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(it *Item) {
			defer func() { <-sem; wg.Done() }()
			if j.waitIfPaused(ctx) != nil {
				return
			}
			e.resolveOne(ctx, j, &s, it)
			j.mu.Lock()
			j.Done++
			j.mu.Unlock()
		}(it)
	}
	wg.Wait()

	snap := j.Snapshot()
	j.logf("info", "Resolved: %d ready, %d already in destination, %d reused, %d unauthorized, %d unknown.",
		snap.Counts[StReady], snap.Counts[StOwned], snap.Counts[StReused], snap.Counts[StUnauthorized], snap.Counts[StUnknown])
	return nil
}

func (e *Engine) resolveOne(ctx context.Context, j *Job, s *Settings, it *Item) {
	dest := s.Destination.Creator.Key()
	set := func(f func(*Item)) { j.update(it, f) }

	if s.ReuseHistory && e.History != nil {
		if r, ok := e.History.Lookup(dest, it.ID); ok {
			set(func(it *Item) {
				it.Status, it.NewID, it.Type, it.Name, it.Error = StReused, r.NewID, r.Type, r.Name, ""
			})
			if j.OnMapping != nil {
				j.OnMapping(it.ID, r.NewID)
			}
			return
		}
	}

	info, err := e.info(ctx, s, it.ID)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		// Owner unknown. Try the official download with each source key:
		// Roblox only answers if that key's owner may access the asset.
		if s.AccessFallback && it.Expect != "" && enabled(s, it.Expect) {
			for i := range s.Sources {
				src := &s.Sources[i]
				data, derr := e.Client.Download(ctx, src.APIKey, it.ID)
				if derr != nil {
					continue
				}
				if _, _, ok := Kinds[it.Expect].Sniff(data); ok {
					set(func(it *Item) {
						it.Status, it.Type, it.source, it.content, it.Via = StReady, it.Expect, src, data, src.Label
						it.Creator, it.Error = src.Creator, ""
						it.Name = fmt.Sprintf("%s %d", it.Expect, it.ID)
					})
					return
				}
			}
		}
		set(func(it *Item) {
			if it.Expect == "" {
				it.Status = StIgnored
			} else {
				it.Status, it.Error = StUnknown, err.Error()
			}
		})
		return
	}

	set(func(it *Item) {
		it.Type, it.Name, it.Creator, it.Error = info.Type, info.Name, info.Creator, ""
		switch {
		case !enabled(s, info.Type):
			it.Status = StIgnored
		case info.Creator.Key() == dest:
			it.Status = StOwned
		case info.Creator.Type == "User" && info.Creator.ID == 1:
			it.Status = StRoblox
		default:
			it.Status = StUnauthorized
			for i := range s.Sources {
				if s.Sources[i].Creator.Key() == info.Creator.Key() && s.Sources[i].APIKey != "" {
					it.Status, it.source, it.Via = StReady, &s.Sources[i], s.Sources[i].Label
					break
				}
			}
			if it.Status == StUnauthorized {
				it.Error = fmt.Sprintf("owner %s is not among your authorized sources", info.Creator.Key())
			}
		}
	})
}

// Migrate downloads and re-publishes every "ready" item.
func (e *Engine) Migrate(j *Job, s Settings) error {
	ctx, err := e.start(j, "migrating")
	if err != nil {
		return err
	}
	defer e.finish(j, ctx, "finished")

	var queue []*Item
	j.mu.Lock()
	for _, it := range j.Items {
		if it.Status == StReady || (it.Status == StFailed && it.source != nil) {
			queue = append(queue, it)
		}
	}
	j.Total = len(queue)
	j.mu.Unlock()
	if len(queue) == 0 {
		j.logf("warn", "No authorized assets to migrate.")
		return nil
	}
	conc := max(1, min(s.Concurrency, 16))
	perMin := max(1, s.PerMinute)
	j.logf("info", "Migrating %d assets to %s (%d in parallel, %d/min)...", len(queue), s.Destination.Creator.Key(), conc, perMin)

	interval := time.Minute / time.Duration(perMin)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	first := true
	for _, it := range queue {
		if j.waitIfPaused(ctx) != nil {
			break
		}
		if !first {
			select {
			case <-ctx.Done():
			case <-ticker.C:
			}
		}
		first = false
		if ctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(it *Item) {
			defer func() { <-sem; wg.Done() }()
			e.migrateOne(ctx, j, &s, it)
			j.mu.Lock()
			j.Done++
			j.mu.Unlock()
		}(it)
	}
	wg.Wait()
	snap := j.Snapshot()
	j.logf("info", "Finished: %d migrated, %d failed.", snap.Counts[StDone], snap.Counts[StFailed])
	return nil
}

func (e *Engine) migrateOne(ctx context.Context, j *Job, s *Settings, it *Item) {
	fail := func(step string, err error) {
		if ctx.Err() != nil {
			j.update(it, func(it *Item) { it.Status, it.Step = StReady, "" })
			return
		}
		j.update(it, func(it *Item) { it.Status, it.Step, it.Error = StFailed, "", step+": "+err.Error() })
		j.logf("error", "%d (%s): %s: %v", it.ID, it.Name, step, err)
	}
	kind, ok := Kinds[it.Type]
	if !ok {
		fail("type", fmt.Errorf("unsupported type %q", it.Type))
		return
	}
	j.update(it, func(it *Item) { it.Status, it.Step, it.Error = StWorking, "downloading", "" })

	data := it.content
	if data == nil {
		err := e.retry(ctx, 5, func() error {
			var err error
			data, err = e.Client.Download(ctx, it.source.APIKey, it.ID)
			return err
		})
		if err != nil {
			fail("download", err)
			return
		}
	}
	contentType, fileName, ok := kind.Sniff(data)
	if !ok {
		fail("validation", fmt.Errorf("downloaded content is not a valid %s", it.Type))
		return
	}
	if j.waitIfPaused(ctx) != nil {
		fail("pause", ctx.Err())
		return
	}

	j.update(it, func(it *Item) { it.Step = "publishing" })
	name := sanitizeName(it.Name, it.ID)
	desc := fmt.Sprintf("Migrated from %d", it.ID)
	var newID int64
	names := []string{name, fmt.Sprintf("%s %d", it.Type, it.ID), "[Censored]"}
	var err error
	for _, n := range names {
		err = e.retry(ctx, 5, func() error {
			var err error
			newID, err = e.Client.Create(ctx, s.Destination.APIKey, roblox.CreateRequest{
				AssetType: kind.UploadType, DisplayName: n, Description: desc,
				Creator: s.Destination.Creator, ContentType: contentType, FileName: fileName, Content: data,
			})
			return err
		})
		if !errors.Is(err, roblox.ErrModerated) {
			break
		}
		j.logf("warn", "%d: name rejected by moderation, retrying with another name", it.ID)
		desc = ""
	}
	if err != nil {
		fail("publish", err)
		return
	}

	j.update(it, func(it *Item) { it.Status, it.Step, it.NewID, it.content = StDone, "", newID, nil })
	j.logf("ok", "%d → %d  %s", it.ID, newID, it.Name)
	if e.History != nil {
		_ = e.History.Add(Record{OldID: it.ID, NewID: newID, Type: it.Type, Name: it.Name,
			Source: it.Creator.Key(), Destination: s.Destination.Creator.Key(), Project: j.Project, Time: time.Now()})
	}
	if j.OnMapping != nil {
		j.OnMapping(it.ID, newID)
	}
}

func sanitizeName(n string, id int64) string {
	n = strings.TrimSpace(n)
	if n == "" {
		n = fmt.Sprintf("Animation %d", id)
	}
	r := []rune(n)
	if len(r) > 50 {
		r = r[:50]
	}
	return string(r)
}
