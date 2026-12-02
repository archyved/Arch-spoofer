//go:build windows

package config

import (
	"encoding/base64"
	"strings"
	"syscall"
	"unsafe"
)

var (
	crypt32              = syscall.NewLazyDLL("crypt32.dll")
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	procCryptProtectData = crypt32.NewProc("CryptProtectData")
	procCryptUnprotect   = crypt32.NewProc("CryptUnprotectData")
	procLocalFree        = kernel32.NewProc("LocalFree")
)

type dataBlob struct {
	cbData uint32
	pbData *byte
}

func newBlob(b []byte) *dataBlob {
	if len(b) == 0 {
		return &dataBlob{}
	}
	return &dataBlob{cbData: uint32(len(b)), pbData: &b[0]}
}

func (b *dataBlob) bytes() []byte {
	out := make([]byte, b.cbData)
	copy(out, unsafe.Slice(b.pbData, b.cbData))
	return out
}

const cryptprotectUIForbidden = 0x1

// protect encrypts with DPAPI so only the current Windows user can read it.
func protect(s string) string {
	if s == "" {
		return ""
	}
	in := []byte(s)
	var out dataBlob
	r, _, _ := procCryptProtectData.Call(uintptr(unsafe.Pointer(newBlob(in))), 0, 0, 0, 0,
		cryptprotectUIForbidden, uintptr(unsafe.Pointer(&out)))
	if r == 0 {
		return "plain:" + s
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	return "dpapi:" + base64.StdEncoding.EncodeToString(out.bytes())
}

func unprotect(s string) string {
	switch {
	case strings.HasPrefix(s, "plain:"):
		return strings.TrimPrefix(s, "plain:")
	case strings.HasPrefix(s, "dpapi:"):
		raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(s, "dpapi:"))
		if err != nil || len(raw) == 0 {
			return ""
		}
		var out dataBlob
		r, _, _ := procCryptUnprotect.Call(uintptr(unsafe.Pointer(newBlob(raw))), 0, 0, 0, 0,
			cryptprotectUIForbidden, uintptr(unsafe.Pointer(&out)))
		if r == 0 {
			return ""
		}
		defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
		return string(out.bytes())
	}
	return s
}
