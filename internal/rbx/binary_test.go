package rbx

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func testFiles(t *testing.T, pattern string) []string {
	root := os.Getenv("RBX_TEST_FILES")
	if root == "" {
		root = "/tmp/rbx-test-files"
	}
	var out []string
	filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			if ok, _ := filepath.Match(pattern, filepath.Base(p)); ok {
				out = append(out, p)
			}
		}
		return nil
	})
	if len(out) == 0 {
		t.Skip("no test files")
	}
	return out
}

func TestBinaryRoundTrip(t *testing.T) {
	for _, path := range append(testFiles(t, "*.rbxm"), testFiles(t, "*.rbxl")...) {
		b, _ := os.ReadFile(path)
		if !IsBinary(b) {
			continue
		}
		f, err := ParseBinary(b)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		if !reflect.DeepEqual(f.Encode(), b) {
			t.Errorf("%s: untouched encode differs", path)
		}
		for _, p := range f.Props {
			p.MarkDirty()
		}
		g, err := ParseBinary(f.Encode())
		if err != nil {
			t.Errorf("%s reparse: %v", path, err)
			continue
		}
		if len(g.Props) != len(f.Props) {
			t.Fatalf("%s: prop count", path)
		}
		for i := range f.Props {
			a, c := f.Props[i], g.Props[i]
			if !reflect.DeepEqual(a.Str, c.Str) || !reflect.DeepEqual(a.I64, c.I64) || len(a.F64) != len(c.F64) {
				t.Errorf("%s: %s.%s mismatch", path, a.Class.Name, a.Name)
			}
		}
	}
}

func TestTypesOfInterest(t *testing.T) {
	for _, path := range testFiles(t, "binary.rbxm") {
		b, _ := os.ReadFile(path)
		f, err := ParseBinary(b)
		if err != nil {
			continue
		}
		for _, p := range f.Props {
			switch p.Class.Name + "." + p.Name {
			case "IntValue.Value", "NumberValue.Value", "ModuleScript.Source", "StringValue.Value", "Animation.AnimationId", "Sound.SoundId":
				t.Logf("%s.%s type=0x%02x %s", p.Class.Name, p.Name, p.Type, filepath.Base(filepath.Dir(path)))
			}
		}
	}
}
