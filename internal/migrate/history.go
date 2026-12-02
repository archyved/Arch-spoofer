package migrate

import (
	"encoding/csv"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Record is one completed migration. Persisted so the same asset is never
// uploaded twice to the same destination (cross-run duplicate detection).
type Record struct {
	OldID       int64     `json:"oldId"`
	NewID       int64     `json:"newId"`
	Type        string    `json:"type"`
	Name        string    `json:"name"`
	Source      string    `json:"source"`      // creator key of the original, e.g. User:123
	Destination string    `json:"destination"` // e.g. Group:456
	Project     string    `json:"project"`
	Time        time.Time `json:"time"`
}

type History struct {
	mu      sync.Mutex
	path    string
	records []Record
	index   map[string]int // dest|old -> idx
}

func key(dest string, old int64) string { return dest + "|" + strconv.FormatInt(old, 10) }

func OpenHistory(path string) (*History, error) {
	h := &History{path: path, index: map[string]int{}}
	b, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(b, &h.records); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	for i, r := range h.records {
		h.index[key(r.Destination, r.OldID)] = i
	}
	return h, nil
}

func (h *History) Lookup(dest string, old int64) (Record, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	i, ok := h.index[key(dest, old)]
	if !ok {
		return Record{}, false
	}
	return h.records[i], true
}

func (h *History) Add(r Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	k := key(r.Destination, r.OldID)
	if i, ok := h.index[k]; ok {
		h.records[i] = r
	} else {
		h.index[k] = len(h.records)
		h.records = append(h.records, r)
	}
	return h.saveLocked()
}

func (h *History) saveLocked() error {
	if h.path == "" {
		return nil
	}
	_ = os.MkdirAll(filepath.Dir(h.path), 0o755)
	b, _ := json.MarshalIndent(h.records, "", "  ")
	tmp := h.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, h.path)
}

// All returns records newest first.
func (h *History) All() []Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := append([]Record(nil), h.records...)
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out
}

func (h *History) Clear() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = nil
	h.index = map[string]int{}
	return h.saveLocked()
}

func (h *History) WriteCSV(w io.Writer) error {
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"time", "type", "name", "old_id", "new_id", "source", "destination", "project"})
	for _, r := range h.All() {
		_ = cw.Write([]string{r.Time.Format(time.RFC3339), r.Type, r.Name,
			strconv.FormatInt(r.OldID, 10), strconv.FormatInt(r.NewID, 10), r.Source, r.Destination, r.Project})
	}
	cw.Flush()
	return cw.Error()
}
