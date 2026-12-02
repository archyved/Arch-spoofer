package migrate

import (
	"bytes"

	"github.com/arm/assetmigrator/internal/rbx"
)

// Kind describes one migratable asset type. New types are added here.
type Kind struct {
	Name       string // Open Cloud asset type name ("Animation", "Audio")
	UploadType string
	// Sniff validates downloaded content and returns its upload content type.
	Sniff func(b []byte) (contentType, fileName string, ok bool)
}

var Kinds = map[string]Kind{
	"Animation": {Name: "Animation", UploadType: "Animation", Sniff: sniffAnimation},
	"Audio":     {Name: "Audio", UploadType: "Audio", Sniff: sniffAudio},
}

var animationClasses = map[string]bool{"KeyframeSequence": true, "CurveAnimation": true}

func sniffAnimation(b []byte) (string, string, bool) {
	switch {
	case rbx.IsBinary(b):
		f, err := rbx.ParseBinary(b)
		if err != nil {
			return "", "", false
		}
		for _, n := range f.ClassNames() {
			if animationClasses[n] {
				return "model/x-rbxm", "animation.rbxm", true
			}
		}
	case rbx.IsXML(b):
		if bytes.Contains(b, []byte(`class="KeyframeSequence"`)) || bytes.Contains(b, []byte(`class="CurveAnimation"`)) {
			// Docs list model/x-rbxm as the content type for both .rbxm and .rbxmx.
			return "model/x-rbxm", "animation.rbxmx", true
		}
	}
	return "", "", false
}

func sniffAudio(b []byte) (string, string, bool) {
	switch {
	case bytes.HasPrefix(b, []byte("OggS")):
		return "audio/ogg", "audio.ogg", true
	case bytes.HasPrefix(b, []byte("ID3")) || (len(b) > 1 && b[0] == 0xFF && b[1]&0xE0 == 0xE0):
		return "audio/mpeg", "audio.mp3", true
	case bytes.HasPrefix(b, []byte("fLaC")):
		return "audio/flac", "audio.flac", true
	case len(b) > 12 && bytes.HasPrefix(b, []byte("RIFF")) && string(b[8:12]) == "WAVE":
		return "audio/wav", "audio.wav", true
	}
	return "", "", false
}
