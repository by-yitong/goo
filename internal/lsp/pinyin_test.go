package lsp

import "testing"

func TestPinyin(t *testing.T) {
	for _, q := range []string{"huizhixiantiao", "hzxt", "huizhixt", "绘制", "HZX", "绘zxt"} {
		if !MatchPinyin("绘制线条", q) {
			t.Errorf("missing %s", q)
		}
	}
	for _, q := range []string{"xxx", "hzxta"} {
		if MatchPinyin("绘制线条", q) {
			t.Errorf("unexpected %s", q)
		}
	}
	if !MatchPinyin("重庆", "chongqing") || !MatchPinyin("重庆", "zhongqing") {
		t.Error("polyphonic")
	}
}
