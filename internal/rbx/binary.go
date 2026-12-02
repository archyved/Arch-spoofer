// Package rbx reads and patches Roblox place/model files (.rbxl/.rbxm binary
// and .rbxlx/.rbxmx XML) without needing Roblox Studio.
//
// Binary layout reference: https://dom.rojo.space/binary.html
package rbx

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"

	"github.com/klauspost/compress/zstd"
)

var (
	binaryMagic = []byte("<roblox!\x89\xff\x0d\x0a\x1a\x0a")
	zstdMagic   = []byte{0x28, 0xb5, 0x2f, 0xfd}

	ErrNotBinary = errors.New("not a Roblox binary file")
)

// Property type ids used by this package.
const (
	TypeString  byte = 0x01 // string, ProtectedString, ContentId, BinaryString
	TypeFloat64 byte = 0x05
	TypeInt64   byte = 0x1B
)

var zstdDecoder, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))

// Chunk is one top-level chunk of a binary file. Untouched chunks are written
// back byte-for-byte; modified chunks are re-serialized uncompressed (the
// format allows compressedLength = 0).
type Chunk struct {
	Name     string
	raw      []byte // on-disk payload (possibly compressed)
	compLen  uint32
	rawLen   uint32
	reserved uint32

	data  []byte // decompressed payload
	dirty bool
}

// Data returns the decompressed payload.
func (c *Chunk) Data() ([]byte, error) {
	if c.data != nil {
		return c.data, nil
	}
	switch {
	case c.compLen == 0:
		c.data = c.raw
	case bytes.HasPrefix(c.raw, zstdMagic):
		d, err := zstdDecoder.DecodeAll(c.raw, make([]byte, 0, c.rawLen))
		if err != nil {
			return nil, fmt.Errorf("chunk %s: zstd: %w", c.Name, err)
		}
		c.data = d
	default:
		d, err := lz4Decode(c.raw, int(c.rawLen))
		if err != nil {
			return nil, fmt.Errorf("chunk %s: %w", c.Name, err)
		}
		c.data = d
	}
	return c.data, nil
}

// Class is an INST chunk.
type Class struct {
	ID        uint32
	Name      string
	Referents []int32
}

// Prop is a decoded PROP chunk for one of the supported types.
type Prop struct {
	Class  *Class
	Name   string
	Type   byte
	Str    []string  // TypeString
	F64    []float64 // TypeFloat64
	I64    []int64   // TypeInt64
	chunk  *Chunk
	header []byte // classID + name + type, kept verbatim
}

// BinaryFile is a parsed .rbxl/.rbxm file.
type BinaryFile struct {
	header  []byte
	Chunks  []*Chunk
	Classes map[uint32]*Class
	Props   []*Prop
	Parent  map[int32]int32 // child referent -> parent referent (-1 = root)
	// Instance referent -> (class, index within class)
	instClass map[int32]*Class
	instIndex map[int32]int
	// Number of PROP chunks of unsupported types (not an error, just skipped).
	SkippedProps int
}

func IsBinary(b []byte) bool { return bytes.HasPrefix(b, binaryMagic) }

// ParseBinary parses a Roblox binary file.
func ParseBinary(b []byte) (*BinaryFile, error) {
	if !IsBinary(b) || len(b) < 32 {
		return nil, ErrNotBinary
	}
	f := &BinaryFile{
		header:    append([]byte(nil), b[:32]...),
		Classes:   map[uint32]*Class{},
		Parent:    map[int32]int32{},
		instClass: map[int32]*Class{},
		instIndex: map[int32]int{},
	}
	p := 32
	for {
		if p+16 > len(b) {
			return nil, errors.New("truncated chunk header")
		}
		c := &Chunk{
			Name:     string(bytes.TrimRight(b[p:p+4], "\x00")),
			compLen:  binary.LittleEndian.Uint32(b[p+4:]),
			rawLen:   binary.LittleEndian.Uint32(b[p+8:]),
			reserved: binary.LittleEndian.Uint32(b[p+12:]),
		}
		p += 16
		n := int(c.compLen)
		if n == 0 {
			n = int(c.rawLen)
		}
		if p+n > len(b) {
			return nil, fmt.Errorf("chunk %s truncated", c.Name)
		}
		c.raw = b[p : p+n]
		p += n
		f.Chunks = append(f.Chunks, c)
		if c.Name == "END" {
			break
		}
	}

	// Pass 1: classes. Pass 2: props + parents (need instance counts).
	for _, c := range f.Chunks {
		if c.Name != "INST" {
			continue
		}
		d, err := c.Data()
		if err != nil {
			return nil, err
		}
		cls, err := parseInst(d)
		if err != nil {
			return nil, fmt.Errorf("INST: %w", err)
		}
		f.Classes[cls.ID] = cls
		for i, ref := range cls.Referents {
			f.instClass[ref] = cls
			f.instIndex[ref] = i
		}
	}
	for _, c := range f.Chunks {
		switch c.Name {
		case "PROP":
			d, err := c.Data()
			if err != nil {
				return nil, err
			}
			prop, err := f.parseProp(c, d)
			if err != nil {
				return nil, err
			}
			if prop == nil {
				f.SkippedProps++
				continue
			}
			f.Props = append(f.Props, prop)
		case "PRNT":
			d, err := c.Data()
			if err != nil {
				return nil, err
			}
			if err := f.parsePrnt(d); err != nil {
				return nil, fmt.Errorf("PRNT: %w", err)
			}
		}
	}
	return f, nil
}

type reader struct {
	b []byte
	p int
}

func (r *reader) need(n int) error {
	if r.p+n > len(r.b) {
		return errors.New("unexpected end of chunk")
	}
	return nil
}
func (r *reader) u8() (byte, error) {
	if err := r.need(1); err != nil {
		return 0, err
	}
	v := r.b[r.p]
	r.p++
	return v, nil
}
func (r *reader) u32() (uint32, error) {
	if err := r.need(4); err != nil {
		return 0, err
	}
	v := binary.LittleEndian.Uint32(r.b[r.p:])
	r.p += 4
	return v, nil
}
func (r *reader) str() (string, error) {
	n, err := r.u32()
	if err != nil {
		return "", err
	}
	if err := r.need(int(n)); err != nil {
		return "", err
	}
	s := string(r.b[r.p : r.p+int(n)])
	r.p += int(n)
	return s, nil
}

// readInterleaved32 reads n big-endian, byte-interleaved, zigzag int32s.
func (r *reader) interleaved32(n int) ([]int32, error) {
	if err := r.need(4 * n); err != nil {
		return nil, err
	}
	out := make([]int32, n)
	for i := 0; i < n; i++ {
		u := uint32(r.b[r.p+i])<<24 | uint32(r.b[r.p+n+i])<<16 | uint32(r.b[r.p+2*n+i])<<8 | uint32(r.b[r.p+3*n+i])
		out[i] = int32(u>>1) ^ -int32(u&1)
	}
	r.p += 4 * n
	return out, nil
}

func (r *reader) interleaved64(n int) ([]int64, error) {
	if err := r.need(8 * n); err != nil {
		return nil, err
	}
	out := make([]int64, n)
	for i := 0; i < n; i++ {
		var u uint64
		for k := 0; k < 8; k++ {
			u = u<<8 | uint64(r.b[r.p+k*n+i])
		}
		out[i] = int64(u>>1) ^ -int64(u&1)
	}
	r.p += 8 * n
	return out, nil
}

func (r *reader) referents(n int) ([]int32, error) {
	v, err := r.interleaved32(n)
	if err != nil {
		return nil, err
	}
	for i := 1; i < n; i++ {
		v[i] += v[i-1]
	}
	return v, nil
}

func parseInst(d []byte) (*Class, error) {
	r := &reader{b: d}
	id, err := r.u32()
	if err != nil {
		return nil, err
	}
	name, err := r.str()
	if err != nil {
		return nil, err
	}
	if _, err := r.u8(); err != nil { // object format (service flag)
		return nil, err
	}
	count, err := r.u32()
	if err != nil {
		return nil, err
	}
	refs, err := r.referents(int(count))
	if err != nil {
		return nil, err
	}
	return &Class{ID: id, Name: name, Referents: refs}, nil
}

func (f *BinaryFile) parseProp(c *Chunk, d []byte) (*Prop, error) {
	r := &reader{b: d}
	classID, err := r.u32()
	if err != nil {
		return nil, err
	}
	name, err := r.str()
	if err != nil {
		return nil, err
	}
	typ, err := r.u8()
	if err != nil {
		return nil, err
	}
	cls := f.Classes[classID]
	if cls == nil {
		return nil, fmt.Errorf("PROP %s references unknown class %d", name, classID)
	}
	p := &Prop{Class: cls, Name: name, Type: typ, chunk: c, header: d[:r.p]}
	n := len(cls.Referents)
	switch typ {
	case TypeString:
		p.Str = make([]string, n)
		for i := range p.Str {
			if p.Str[i], err = r.str(); err != nil {
				return nil, fmt.Errorf("PROP %s.%s: %w", cls.Name, name, err)
			}
		}
	case TypeFloat64:
		if err := r.need(8 * n); err != nil {
			return nil, err
		}
		p.F64 = make([]float64, n)
		for i := range p.F64 {
			p.F64[i] = math.Float64frombits(binary.LittleEndian.Uint64(r.b[r.p:]))
			r.p += 8
		}
	case TypeInt64:
		if p.I64, err = r.interleaved64(n); err != nil {
			return nil, err
		}
	default:
		return nil, nil
	}
	return p, nil
}

func (f *BinaryFile) parsePrnt(d []byte) error {
	r := &reader{b: d}
	if _, err := r.u8(); err != nil {
		return err
	}
	count, err := r.u32()
	if err != nil {
		return err
	}
	children, err := r.referents(int(count))
	if err != nil {
		return err
	}
	parents, err := r.referents(int(count))
	if err != nil {
		return err
	}
	for i, ch := range children {
		f.Parent[ch] = parents[i]
	}
	return nil
}

// FindProp returns the prop chunk for class/prop, or nil.
func (f *BinaryFile) FindProp(cls *Class, name string) *Prop {
	for _, p := range f.Props {
		if p.Class == cls && p.Name == name {
			return p
		}
	}
	return nil
}

// InstanceName returns the Name property of the instance with the given referent.
func (f *BinaryFile) InstanceName(ref int32) string {
	cls := f.instClass[ref]
	if cls == nil {
		return "?"
	}
	if p := f.FindProp(cls, "Name"); p != nil && p.Type == TypeString {
		return p.Str[f.instIndex[ref]]
	}
	return cls.Name
}

// Path returns a dotted path like Workspace.NPC.Humanoid.Animator.
func (f *BinaryFile) Path(ref int32) string {
	parts := []string{}
	seen := map[int32]bool{}
	for ref >= 0 && !seen[ref] {
		seen[ref] = true
		parts = append(parts, f.InstanceName(ref))
		parent, ok := f.Parent[ref]
		if !ok {
			break
		}
		ref = parent
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	s := ""
	for i, part := range parts {
		if i > 0 {
			s += "."
		}
		s += part
	}
	return s
}

// MarkDirty flags the prop so Encode re-serializes its chunk.
func (p *Prop) MarkDirty() { p.chunk.dirty = true }

func (p *Prop) encode() []byte {
	var buf bytes.Buffer
	buf.Write(p.header)
	var tmp [8]byte
	switch p.Type {
	case TypeString:
		for _, s := range p.Str {
			binary.LittleEndian.PutUint32(tmp[:4], uint32(len(s)))
			buf.Write(tmp[:4])
			buf.WriteString(s)
		}
	case TypeFloat64:
		for _, v := range p.F64 {
			binary.LittleEndian.PutUint64(tmp[:], math.Float64bits(v))
			buf.Write(tmp[:])
		}
	case TypeInt64:
		n := len(p.I64)
		out := make([]byte, 8*n)
		for i, v := range p.I64 {
			u := uint64(v<<1) ^ uint64(v>>63)
			for k := 0; k < 8; k++ {
				out[k*n+i] = byte(u >> (56 - 8*k))
			}
		}
		buf.Write(out)
	}
	return buf.Bytes()
}

// Encode serializes the file. Only chunks containing modified props change.
func (f *BinaryFile) Encode() []byte {
	propByChunk := map[*Chunk]*Prop{}
	for _, p := range f.Props {
		propByChunk[p.chunk] = p
	}
	var out bytes.Buffer
	out.Write(f.header)
	var hdr [16]byte
	for _, c := range f.Chunks {
		name := []byte(c.Name)
		for len(name) < 4 {
			name = append(name, 0)
		}
		copy(hdr[:4], name)
		if c.dirty && propByChunk[c] != nil {
			data := propByChunk[c].encode()
			binary.LittleEndian.PutUint32(hdr[4:], 0)
			binary.LittleEndian.PutUint32(hdr[8:], uint32(len(data)))
			binary.LittleEndian.PutUint32(hdr[12:], 0)
			out.Write(hdr[:])
			out.Write(data)
			continue
		}
		binary.LittleEndian.PutUint32(hdr[4:], c.compLen)
		binary.LittleEndian.PutUint32(hdr[8:], c.rawLen)
		binary.LittleEndian.PutUint32(hdr[12:], c.reserved)
		out.Write(hdr[:])
		out.Write(c.raw)
	}
	return out.Bytes()
}

// SaveFile writes atomically-ish: temp file then rename.
func SaveFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ClassNames lists class names present (debug helper / content sniffing).
func (f *BinaryFile) ClassNames() []string {
	out := []string{}
	for _, c := range f.Classes {
		out = append(out, c.Name)
	}
	return out
}
