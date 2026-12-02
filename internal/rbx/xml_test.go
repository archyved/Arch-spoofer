package rbx

import (
	"bytes"
	"os"
	"testing"
)

func TestXMLRoundTrip(t *testing.T) {
	files := append(testFiles(t, "*.rbxmx"), testFiles(t, "*.rbxlx")...)
	total := 0
	for _, path := range files {
		b, _ := os.ReadFile(path)
		f, err := ParseXML(b)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		if !bytes.Equal(f.Encode(), b) {
			t.Errorf("%s: untouched encode differs", path)
		}
		n := 0
		for _, it := range f.Items {
			for _, p := range it.Props {
				if p.Tag == "string" || p.Tag == "ProtectedString" || p.Tag == "Content" {
					p.Set(p.Value + "]]> <&> 123")
					n++
				}
			}
		}
		g, err := ParseXML(f.Encode())
		if err != nil {
			t.Errorf("%s reparse: %v", path, err)
			continue
		}
		m := 0
		for i, it := range g.Items {
			for j, p := range it.Props {
				if p.Tag == "string" || p.Tag == "ProtectedString" || p.Tag == "Content" {
					want := f.Items[i].Props[j].Value + "]]> <&> 123"
					if p.Value != want {
						t.Errorf("%s: %s.%s = %q want %q", path, it.Class, p.Name, p.Value, want)
					}
					m++
				}
			}
		}
		if m != n {
			t.Errorf("%s: %d vs %d props", path, m, n)
		}
		total += n
	}
	t.Logf("checked %d props in %d files", total, len(files))
}
