package domain

import (
	"strings"
	"testing"
)

func TestReplaceConfigKey(t *testing.T) {
	const block = "rate_limits:\n  a: [{window: 1h, limit: 2}]\n"
	for name, c := range map[string]struct{ in, want string }{
		"空配置":   {"", block},
		"没有这个键": {"# 头\nx: 1  # 备注", "# 头\nx: 1  # 备注\n" + block},
		"在中间": {"x: 1 # 备注\nrate_limits:\n  old:\n    - window: 1d\n      limit: 1\n\n# y 的说明\ny: 2\n",
			"x: 1 # 备注\n" + block + "\n# y 的说明\ny: 2\n"},
		"在末尾":      {"x: 1\nrate_limits:\n  old: []\n\n# 尾注\n", "x: 1\n" + block + "\n# 尾注\n"},
		"行内写法":     {"rate_limits: {a: [{window: 1d, limit: 3}]}\ny: 2\n", block + "y: 2\n"},
		"跨行花括号":    {"rate_limits: {\n  a: []\n}\ny: 2\n", block + "y: 2\n"},
		"JSON字符串键": {"\"rate_limits\":\n  a: []\ny: |\n  rate_limits:\n  z\n", block + "y: |\n  rate_limits:\n  z\n"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ReplaceConfigKey(c.in, "rate_limits", block)
			if err != nil || got != c.want {
				t.Fatalf("err=%v\ngot:\n%s\nwant:\n%s", err, got, c.want)
			}
			if n := NormalizeConfigYAML(got); !strings.Contains(n, block) {
				t.Fatalf("补空格改动了写进去的段:\n%s", n)
			}
		})
	}
	if got, err := ReplaceConfigKey("x: 1\nrate_limits:\n  a: []\ny: 2\n", "rate_limits", ""); err != nil || got != "x: 1\ny: 2\n" {
		t.Fatalf("删除: %q %v", got, err)
	}
	if _, err := ReplaceConfigKey("{x: 1}", "rate_limits", block); err == nil {
		t.Fatal("顶层花括号写法应拒绝而不是写坏")
	}
}
