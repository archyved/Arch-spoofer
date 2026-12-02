package project

import (
	"os"
	"strings"
	"testing"

	"github.com/arm/assetmigrator/internal/rbx"
)

const root = "/tmp/rbx-test-files/models/"

func TestBinaryScanApply(t *testing.T) {
	b, err := os.ReadFile(root + "default-inserted-modulescript/binary.rbxm")
	if err != nil {
		t.Skip(err)
	}
	f, _ := rbx.ParseBinary(b)
	for _, p := range f.Props {
		if p.Name == "Source" {
			p.Str[0] = `local a = "rbxassetid://12345678" local b = 912345678 -- 12345678`
			p.MarkDirty()
		}
	}
	pr, err := Parse("x.rbxm", f.Encode(), DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(pr.Refs) != 2 {
		t.Fatalf("refs: %+v", pr.Refs)
	}
	t.Logf("refs %+v", pr.Refs)
	if n := pr.Apply(map[int64]int64{12345678: 99999999999}); n != 2 {
		t.Fatalf("replaced %d", n)
	}
	pr2, err := Parse("x.rbxm", pr.Encode(), DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pr2.bin.Props {
		if p.Name == "Source" && !strings.Contains(p.Str[0], `"rbxassetid://99999999999" local b = 912345678 -- 99999999999`) {
			t.Fatalf("got %q", p.Str[0])
		}
	}
}

func TestIntValues(t *testing.T) {
	b, err := os.ReadFile(root + "three-intvalues/binary.rbxm")
	if err != nil {
		t.Skip(err)
	}
	f, _ := rbx.ParseBinary(b)
	for _, p := range f.Props {
		if p.Name == "Value" {
			p.I64[0] = 1234567890
			p.MarkDirty()
		}
	}
	o := DefaultOptions()
	o.NumberValues = true
	pr, _ := Parse("x.rbxm", f.Encode(), o)
	if len(pr.Refs) != 1 || pr.Apply(map[int64]int64{1234567890: 98765432101}) != 1 {
		t.Fatalf("refs %+v", pr.Refs)
	}
	pr2, _ := Parse("x.rbxm", pr.Encode(), o)
	if pr2.Refs[0].ID != 98765432101 {
		t.Fatal(pr2.Refs)
	}
}

const sampleXML = `<roblox version="4">
	<Item class="Workspace" referent="RBX1">
		<Properties><string name="Name">Workspace</string></Properties>
		<Item class="Animation" referent="RBX2">
			<Properties>
				<Content name="AnimationId"><url>rbxassetid://507766388</url></Content>
				<string name="Name">Run</string>
			</Properties>
		</Item>
		<Item class="Animation" referent="RBX3">
			<Properties>
				<ContentId name="AnimationId">http://www.roblox.com/asset/?id=507766388</ContentId>
				<string name="Name">Run2</string>
			</Properties>
		</Item>
		<Item class="Script" referent="RBX4">
			<Properties>
				<string name="Name">Anims</string>
				<ProtectedString name="Source"><![CDATA[local ids = {Run = 507766388, Walk = "rbxassetid://913402848"} -- a < b]]></ProtectedString>
			</Properties>
		</Item>
	</Item>
</roblox>`

func TestXMLScanApply(t *testing.T) {
	pr, err := Parse("x.rbxlx", []byte(sampleXML), DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(pr.Refs) != 4 || pr.Refs[0].Path != "Workspace.Anims" {
		t.Fatalf("%+v", pr.Refs)
	}
	n := pr.Apply(map[int64]int64{507766388: 111111111111, 913402848: 222222222222})
	if n != 4 {
		t.Fatalf("n=%d", n)
	}
	out := string(pr.Encode())
	for _, want := range []string{"<url>rbxassetid://111111111111</url>", "?id=111111111111</ContentId>", "Run = 111111111111, Walk = \"rbxassetid://222222222222\"} -- a < b]]>"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
}
