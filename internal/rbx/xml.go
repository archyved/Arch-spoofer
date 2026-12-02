package rbx

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

// XMLProp is one property value located inside the original XML bytes.
// Edits are spliced back into the original text so the rest of the file
// (formatting, unknown properties) stays untouched.
type XMLProp struct {
	Item  *XMLItem
	Tag   string // element type: string, ProtectedString, Content, ContentId, double, int64...
	Name  string // name="" attribute
	Value string // decoded text (for Content: the <url> text)

	start, end int  // raw byte span of the value
	cdata      bool // value was written as CDATA
	newValue   *string
}

type XMLItem struct {
	Class    string
	Referent string
	Name     string
	Parent   *XMLItem
	Props    []*XMLProp
}

func (it *XMLItem) Path() string {
	parts := []string{}
	for x := it; x != nil; x = x.Parent {
		n := x.Name
		if n == "" {
			n = x.Class
		}
		parts = append(parts, n)
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, ".")
}

type XMLFile struct {
	src   []byte
	Items []*XMLItem
}

func IsXML(b []byte) bool {
	t := bytes.TrimLeft(b, "\xef\xbb\xbf \t\r\n")
	return bytes.HasPrefix(t, []byte("<roblox"))
}

// ParseXML parses .rbxlx/.rbxmx. Only property elements with simple text
// content (and Content/<url>) are tracked.
func ParseXML(src []byte) (*XMLFile, error) {
	f := &XMLFile{src: src}
	dec := xml.NewDecoder(bytes.NewReader(src))
	dec.Strict = false

	var stack []*XMLItem
	inProps := false
	var cur *XMLProp   // property element currently open
	var urlOpen bool   // inside <url> of a Content prop
	depthInProp := 0   // nested element depth inside a property
	var textStart = -1 // first chardata offset
	var text strings.Builder

	for {
		pos := int(dec.InputOffset())
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("xml: %w", err)
		}
		end := int(dec.InputOffset())

		switch t := tok.(type) {
		case xml.StartElement:
			switch {
			case cur != nil:
				depthInProp++
				if t.Name.Local == "url" && depthInProp == 1 {
					urlOpen = true
					textStart = end
					text.Reset()
				}
			case t.Name.Local == "Item":
				it := &XMLItem{}
				for _, a := range t.Attr {
					switch a.Name.Local {
					case "class":
						it.Class = a.Value
					case "referent":
						it.Referent = a.Value
					}
				}
				if len(stack) > 0 {
					it.Parent = stack[len(stack)-1]
				}
				stack = append(stack, it)
				f.Items = append(f.Items, it)
			case t.Name.Local == "Properties" && len(stack) > 0:
				inProps = true
			case inProps:
				name := ""
				for _, a := range t.Attr {
					if a.Name.Local == "name" {
						name = a.Value
					}
				}
				// Self-closing elements (<x/>) produce Start+End with no gap.
				selfClosing := bytes.HasSuffix(bytes.TrimRight(src[pos:end], " \t\r\n"), []byte("/>"))
				cur = &XMLProp{Item: stack[len(stack)-1], Tag: t.Name.Local, Name: name, start: -1}
				if selfClosing {
					cur.start, cur.end = -1, -1
				}
				depthInProp = 0
				textStart = end
				text.Reset()
			}
		case xml.CharData:
			if cur != nil && (depthInProp == 0 || urlOpen) {
				if textStart < 0 {
					textStart = pos
				}
				if bytes.HasPrefix(bytes.TrimLeft(src[pos:end], " \t\r\n"), []byte("<![CDATA[")) {
					cur.cdata = true
				}
				text.Write(t)
			}
		case xml.EndElement:
			switch {
			case cur != nil && depthInProp > 0:
				if urlOpen && t.Name.Local == "url" {
					urlOpen = false
					cur.Value = text.String()
					cur.start, cur.end = textStart, pos
				}
				depthInProp--
			case cur != nil:
				if cur.start == -1 && cur.end != -1 && (cur.Tag != "Content" && cur.Tag != "ContentId" || !hasChildElement(src[textStart:pos])) {
					cur.Value = text.String()
					cur.start, cur.end = textStart, pos
				}
				if cur.start >= 0 {
					cur.Item.Props = append(cur.Item.Props, cur)
					if cur.Name == "Name" && cur.Tag == "string" {
						cur.Item.Name = cur.Value
					}
				}
				cur = nil
			case t.Name.Local == "Properties":
				inProps = false
			case t.Name.Local == "Item" && len(stack) > 0:
				stack = stack[:len(stack)-1]
			}
		}
	}
	if len(f.Items) == 0 && !IsXML(src) {
		return nil, errors.New("not a Roblox XML file")
	}
	return f, nil
}

func hasChildElement(b []byte) bool {
	s := bytes.TrimSpace(b)
	return bytes.HasPrefix(s, []byte("<")) && !bytes.HasPrefix(s, []byte("<![CDATA["))
}

// Set schedules a new value for the property.
func (p *XMLProp) Set(v string) { p.newValue = &v }

func encodeXMLText(v string, cdata bool) string {
	if cdata {
		return "<![CDATA[" + strings.ReplaceAll(v, "]]>", "]]]]><![CDATA[>") + "]]>"
	}
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(v))
	// EscapeText escapes \n as &#xA; which Roblox accepts, but keep newlines
	// literal for readability, like Studio does.
	return strings.ReplaceAll(b.String(), "&#xA;", "\n")
}

// Encode returns the file bytes with pending edits applied.
func (f *XMLFile) Encode() []byte {
	var edits []*XMLProp
	for _, it := range f.Items {
		for _, p := range it.Props {
			if p.newValue != nil && *p.newValue != p.Value {
				edits = append(edits, p)
			}
		}
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	var out bytes.Buffer
	last := 0
	for _, p := range edits {
		out.Write(f.src[last:p.start])
		out.WriteString(encodeXMLText(*p.newValue, p.cdata))
		last = p.end
	}
	out.Write(f.src[last:])
	return out.Bytes()
}

// FormatNumber formats a numeric property the way Roblox XML does.
func FormatNumber(tag string, v int64) string {
	if tag == "double" || tag == "float" {
		return strconv.FormatFloat(float64(v), 'g', -1, 64)
	}
	return strconv.FormatInt(v, 10)
}
