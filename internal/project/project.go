// Package project scans a place file for asset references and rewrites them.
package project

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/arm/assetmigrator/internal/ids"
	"github.com/arm/assetmigrator/internal/rbx"
)

// Scan options. Same instance coverage as Asset-Reuploader's filter tab.
type Options struct {
	Animations   bool `json:"animations"`   // Animation.AnimationId
	Sounds       bool `json:"sounds"`       // Sound.SoundId
	Scripts      bool `json:"scripts"`      // Script/LocalScript/ModuleScript.Source
	StringValues bool `json:"stringValues"` // StringValue.Value
	NumberValues bool `json:"numberValues"` // NumberValue/IntValue.Value
	Aggressive   bool `json:"aggressive"`   // every 7-15 digit run in text (original behaviour)
}

func DefaultOptions() Options {
	return Options{Animations: true, Scripts: true, StringValues: true, Aggressive: true}
}

// Ref is one occurrence of an id in the project.
type Ref struct {
	ID     int64  `json:"id"`
	Holder string `json:"holder"` // Animation, Sound, Script, StringValue, NumberValue
	Class  string `json:"class"`
	Prop   string `json:"prop"`
	Path   string `json:"path"`
	// Expected asset type when the property itself implies it ("Animation" for
	// AnimationId). Empty for ids found in text: the type is resolved online.
	Expect string `json:"expect,omitempty"`
}

type holder struct {
	kind   string
	ids    []int64
	get    func() string
	set    func(string)
	setNum func(int64) // numeric holders
}

type Project struct {
	Path    string `json:"path"`
	Format  string `json:"format"` // rbxl | rbxlx
	Refs    []Ref  `json:"refs"`
	Warning string `json:"warning,omitempty"`

	bin     *rbx.BinaryFile
	xml     *rbx.XMLFile
	holders []*holder
}

var scriptClasses = map[string]bool{"Script": true, "LocalScript": true, "ModuleScript": true}

func classify(class, prop string, o Options) (holderKind, expect string, ok bool) {
	switch {
	case class == "Animation" && prop == "AnimationId" && o.Animations:
		return "Animation", "Animation", true
	case class == "Sound" && prop == "SoundId" && o.Sounds:
		return "Sound", "Audio", true
	case scriptClasses[class] && prop == "Source" && o.Scripts:
		return "Script", "", true
	case class == "StringValue" && prop == "Value" && o.StringValues:
		return "StringValue", "", true
	case (class == "NumberValue" || class == "IntValue") && prop == "Value" && o.NumberValues:
		return "NumberValue", "", true
	}
	return "", "", false
}

func extract(kind, value string, o Options) []int64 {
	switch kind {
	case "Animation", "Sound":
		if id, ok := ids.Best(value); ok {
			return []int64{id}
		}
		return nil
	default:
		return ids.FromText(value, o.Aggressive)
	}
}

// Open reads and scans a place/model file.
func Open(path string, o Options) (*Project, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(path, b, o)
}

func Parse(path string, b []byte, o Options) (*Project, error) {
	p := &Project{Path: path}
	switch {
	case rbx.IsBinary(b):
		f, err := rbx.ParseBinary(b)
		if err != nil {
			return nil, fmt.Errorf("binary file: %w", err)
		}
		p.Format, p.bin = "rbxl", f
		p.scanBinary(o)
	case rbx.IsXML(b):
		f, err := rbx.ParseXML(b)
		if err != nil {
			return nil, err
		}
		p.Format, p.xml = "rbxlx", f
		p.scanXML(o)
	default:
		return nil, errors.New("unknown file format (expected .rbxl/.rbxm or .rbxlx/.rbxmx)")
	}
	sort.SliceStable(p.Refs, func(i, j int) bool { return p.Refs[i].Path < p.Refs[j].Path })
	return p, nil
}

func (p *Project) add(h *holder, class, prop, path, expect string) {
	if len(h.ids) == 0 {
		return
	}
	p.holders = append(p.holders, h)
	for _, id := range h.ids {
		p.Refs = append(p.Refs, Ref{ID: id, Holder: h.kind, Class: class, Prop: prop, Path: path, Expect: expect})
	}
}

func (p *Project) scanBinary(o Options) {
	f := p.bin
	for _, prop := range f.Props {
		kind, expect, ok := classify(prop.Class.Name, prop.Name, o)
		if !ok {
			continue
		}
		for i := range prop.Class.Referents {
			i, prop := i, prop
			ref := prop.Class.Referents[i]
			h := &holder{kind: kind}
			switch prop.Type {
			case rbx.TypeString:
				h.get = func() string { return prop.Str[i] }
				h.set = func(v string) { prop.Str[i] = v; prop.MarkDirty() }
				h.ids = extract(kind, prop.Str[i], o)
			case rbx.TypeFloat64:
				v := prop.F64[i]
				if v == math.Trunc(v) && ids.Valid(int64(v)) {
					h.ids = []int64{int64(v)}
				}
				h.setNum = func(n int64) { prop.F64[i] = float64(n); prop.MarkDirty() }
			case rbx.TypeInt64:
				if ids.Valid(prop.I64[i]) {
					h.ids = []int64{prop.I64[i]}
				}
				h.setNum = func(n int64) { prop.I64[i] = n; prop.MarkDirty() }
			default:
				continue
			}
			p.add(h, prop.Class.Name, prop.Name, f.Path(ref), expect)
		}
	}
}

func (p *Project) scanXML(o Options) {
	for _, it := range p.xml.Items {
		for _, prop := range it.Props {
			kind, expect, ok := classify(it.Class, prop.Name, o)
			if !ok {
				continue
			}
			prop := prop
			h := &holder{kind: kind}
			if kind == "NumberValue" {
				v, err := strconv.ParseFloat(strings.TrimSpace(prop.Value), 64)
				if err != nil || v != math.Trunc(v) || !ids.Valid(int64(v)) {
					continue
				}
				h.ids = []int64{int64(v)}
				tag := prop.Tag
				h.setNum = func(n int64) { prop.Set(rbx.FormatNumber(tag, n)) }
			} else {
				cur := prop.Value
				h.ids = extract(kind, prop.Value, o)
				h.get = func() string { return cur }
				h.set = func(v string) { cur = v; prop.Set(v) }
			}
			p.add(h, it.Class, prop.Name, it.Path(), expect)
		}
	}
}

// UniqueIDs returns distinct ids with their reference counts.
func (p *Project) UniqueIDs() map[int64]int {
	m := map[int64]int{}
	for _, r := range p.Refs {
		m[r.ID]++
	}
	return m
}

// Apply replaces ids according to mapping. Returns number of replaced occurrences.
func (p *Project) Apply(mapping map[int64]int64) int {
	total := 0
	for _, h := range p.holders {
		if h.setNum != nil {
			if nw, ok := mapping[h.ids[0]]; ok {
				h.setNum(nw)
				total++
			}
			continue
		}
		v, n := ids.ReplaceAll(h.get(), mapping, h.ids)
		if n > 0 {
			h.set(v)
			total += n
		}
	}
	return total
}

// Encode returns the patched file bytes.
func (p *Project) Encode() []byte {
	if p.bin != nil {
		return p.bin.Encode()
	}
	return p.xml.Encode()
}

// DefaultOutputPath: "Place.rbxl" -> "Place (migrated).rbxl".
func DefaultOutputPath(in string) string {
	ext := filepath.Ext(in)
	return strings.TrimSuffix(in, ext) + " (migrated)" + ext
}

// Save writes the patched project. Refuses to overwrite the source file
// unless overwrite is set; a .bak copy is kept in that case.
func (p *Project) Save(out string, overwrite bool) error {
	if out == "" {
		out = DefaultOutputPath(p.Path)
	}
	if filepath.Clean(out) == filepath.Clean(p.Path) {
		if !overwrite {
			return errors.New("refusing to overwrite the original file")
		}
		orig, err := os.ReadFile(p.Path)
		if err == nil {
			_ = os.WriteFile(p.Path+".bak", orig, 0o644)
		}
	}
	return rbx.SaveFile(out, p.Encode())
}
