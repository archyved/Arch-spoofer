// Package ids extracts and replaces Roblox asset ids in property values.
// Rules mirror Asset-Reuploader's AssetIdFilter (plugin/src/App/AssetIdFilter).
package ids

import (
	"regexp"
	"strconv"
)

// Valid reports whether n looks like an asset id: 7..15 digits
// (7 is the minimum accepted by Roblox asset info endpoints).
func Valid(n int64) bool {
	if n <= 0 {
		return false
	}
	d := len(strconv.FormatInt(n, 10))
	return d >= 7 && d <= 15
}

var digitRun = regexp.MustCompile(`\d+`)

// Best picks the most plausible id in a content URL such as
// "rbxassetid://123" or "https://www.roblox.com/asset/?version=1&id=123".
// Like the original, prefers the longest valid digit run.
func Best(s string) (int64, bool) {
	var best int64
	bestLen := 0
	for _, m := range digitRun.FindAllString(s, -1) {
		n, err := strconv.ParseInt(m, 10, 64)
		if err != nil || !Valid(n) {
			continue
		}
		if len(m) > bestLen || (len(m) == bestLen && n > best) {
			best, bestLen = n, len(m)
		}
	}
	return best, bestLen > 0
}

// strictPatterns only matches ids that appear in an asset-reference context.
var strictPatterns = regexp.MustCompile(`(?i)(?:rbxassetid://|rbxthumb://[^"']*?id=|[?&]id=|/asset/|/library/|/store/asset/|/catalog/|assetId\s*[=:]\s*|AnimationId\s*=\s*["']?(?:rbxassetid://)?)(\d+)`)

// FromText extracts candidate ids from script source / string values.
// aggressive=true matches the original tool: every 7-15 digit run.
func FromText(s string, aggressive bool) []int64 {
	seen := map[int64]bool{}
	var out []int64
	add := func(m string) {
		n, err := strconv.ParseInt(m, 10, 64)
		if err == nil && Valid(n) && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	if aggressive {
		for _, m := range digitRun.FindAllString(s, -1) {
			add(m)
		}
		return out
	}
	for _, m := range strictPatterns.FindAllStringSubmatch(s, -1) {
		add(m[1])
	}
	return out
}

// ReplaceToken replaces whole-number occurrences of old with new
// (equivalent to Lua's %f[%d]old%f[%D]), so 1234567 never matches inside 91234567.
func ReplaceToken(s string, old, new int64) (string, int) {
	o := strconv.FormatInt(old, 10)
	n := strconv.FormatInt(new, 10)
	if len(s) < len(o) {
		return s, 0
	}
	out := make([]byte, 0, len(s))
	count := 0
	i := 0
	for i < len(s) {
		if i+len(o) <= len(s) && s[i:i+len(o)] == o &&
			(i == 0 || !isDigit(s[i-1])) &&
			(i+len(o) == len(s) || !isDigit(s[i+len(o)])) {
			out = append(out, n...)
			i += len(o)
			count++
			continue
		}
		out = append(out, s[i])
		i++
	}
	if count == 0 {
		return s, 0
	}
	return string(out), count
}

// ReplaceAll applies a whole mapping to s.
func ReplaceAll(s string, mapping map[int64]int64, only []int64) (string, int) {
	total := 0
	for _, old := range only {
		if nw, ok := mapping[old]; ok {
			var c int
			s, c = ReplaceToken(s, old, nw)
			total += c
		}
	}
	return s, total
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }
