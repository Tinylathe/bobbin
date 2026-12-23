package main

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

var reserved = map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true, "CONIN$": true, "CONOUT$": true}

func init() {
	for _, d := range []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³"} {
		reserved["COM"+d], reserved["LPT"+d] = true, true
	}
}

// safeName turns a video title into a file name that works on Windows, macOS and Linux.
func safeName(title, suffix, ext string) string {
	var b strings.Builder
	for _, r := range strings.ToValidUTF8(title, "") {
		switch {
		case strings.ContainsRune(`/\:*?"<>|`, r):
			b.WriteRune(' ')
		case unicode.IsSpace(r):
			b.WriteRune(' ')
		case unicode.IsControl(r):
		// Format characters can reverse how a name reads. The two joiners are needed by emoji and some scripts.
		case unicode.Is(unicode.Cf, r) && r != '\u200c' && r != '\u200d':
		default:
			b.WriteRune(r)
		}
	}
	name := strings.Trim(strings.Join(strings.Fields(b.String()), " "), " .")
	// 180 bytes leaves room for the suffix within the usual 255 byte limit.
	for len(name) > 180 {
		_, n := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-n]
	}
	name = strings.TrimRight(name, " .")
	if name == "" {
		name = "video"
	}
	stem, _, _ := strings.Cut(name, ".")
	if reserved[strings.ToUpper(strings.TrimRight(stem, " "))] {
		name = "_" + name
	}
	if suffix != "" {
		name += " (" + suffix + ")"
	}
	return name + "." + ext
}

// contentDisposition gives old clients an ASCII name and everyone else the real one.
func contentDisposition(name string) string {
	var ascii, encoded strings.Builder
	for _, r := range name {
		if r >= 0x20 && r < 0x7f && r != '"' && r != '\\' && r != '%' {
			ascii.WriteRune(r)
		} else {
			ascii.WriteByte('_')
		}
	}
	for _, c := range []byte(name) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("!#$&+-.^_`|~", c) >= 0 {
			encoded.WriteByte(c)
		} else {
			fmt.Fprintf(&encoded, "%%%02X", c)
		}
	}
	return `attachment; filename="` + ascii.String() + `"; filename*=UTF-8''` + encoded.String()
}
