package lsp

import (
	pinyin "github.com/mozillazg/go-pinyin"
	"strings"
	"unicode"
)

// MatchPinyin accepts a prefix composed of full syllables, initials, Chinese,
// or a mixture. Dynamic programming keeps polyphonic names polynomial in size.
func MatchPinyin(name, query string) bool {
	query = strings.ToLower(query)
	if query == "" || strings.HasPrefix(strings.ToLower(name), query) {
		return true
	}
	args := pinyin.NewArgs()
	args.Style = pinyin.Normal
	args.Heteronym = true
	reachable := map[int]bool{0: true}
	for _, r := range name {
		choices := []string{strings.ToLower(string(r))}
		if unicode.Is(unicode.Han, r) {
			choices = append(choices, pinyin.SinglePinyin(r, args)...)
		}
		next := map[int]bool{}
		for off := range reachable {
			for _, syllable := range choices {
				for _, piece := range []string{syllable, string([]rune(syllable)[0])} {
					remain := query[off:]
					if strings.HasPrefix(piece, remain) {
						return true
					}
					if strings.HasPrefix(remain, piece) {
						next[off+len(piece)] = true
					}
				}
			}
		}
		reachable = next
		if len(reachable) == 0 {
			return false
		}
	}
	return reachable[len(query)]
}
func hasChinese(name string) bool {
	for _, r := range name {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}
