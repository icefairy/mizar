package main

import (
	"testing"

	"mizar/internal/config"
)

func TestSplitConfigArg(t *testing.T) {
	cases := []struct {
		in      string
		key     string
		val     string
		hasVal  bool
	}{
		{"max_steps 30", "max_steps", "30", true},
		{"user_agent My App/1.0", "user_agent", "My App/1.0", true},
		{"max_steps", "max_steps", "", false},
		{"  ", "", "", false},
	}
	for _, c := range cases {
		k, v, h := splitConfigArg(c.in)
		if k != c.key || v != c.val || h != c.hasVal {
			t.Fatalf("splitConfigArg(%q)=(%q,%q,%v) want (%q,%q,%v)", c.in, k, v, h, c.key, c.val, c.hasVal)
		}
	}
}

func TestParseBoolLoose(t *testing.T) {
	on := []string{"on", "true", "1", "yes", "y", "enable", "ENABLED"}
	off := []string{"off", "false", "0", "no", "n", "disable"}
	for _, s := range on {
		if v, ok := parseBoolLoose(s); !ok || !v {
			t.Fatalf("parseBoolLoose(%q)=(%v,%v) want true", s, v, ok)
		}
	}
	for _, s := range off {
		if v, ok := parseBoolLoose(s); !ok || v {
			t.Fatalf("parseBoolLoose(%q)=(%v,%v) want false", s, v, ok)
		}
	}
	if _, ok := parseBoolLoose("maybe"); ok {
		t.Fatal("非法值应返回 ok=false")
	}
}

func TestIsUnsetToken(t *testing.T) {
	for _, s := range []string{"default", "unset", "reset", "nil", "-", "AUTO"} {
		if !isUnsetToken(s) {
			t.Fatalf("%q 应识别为清除语义", s)
		}
	}
	for _, s := range []string{"on", "off", "true", "foo"} {
		if isUnsetToken(s) {
			t.Fatalf("%q 不应识别为清除语义", s)
		}
	}
}

func TestSetOptBool(t *testing.T) {
	var p *bool
	if err := setOptBool("on", &p); err != nil || p == nil || !*p {
		t.Fatalf("set on 失败: %v %v", err, p)
	}
	if err := setOptBool("off", &p); err != nil || p == nil || *p {
		t.Fatalf("set off 失败: %v", err)
	}
	if err := setOptBool("default", &p); err != nil || p != nil {
		t.Fatalf("set default 应清空为 nil: %v %v", err, p)
	}
	if err := setOptBool("-", &p); err != nil || p != nil {
		t.Fatalf("set - 应清空为 nil")
	}
	if err := setOptBool("xyz", &p); err == nil {
		t.Fatal("非法值应报错")
	}
}

func TestFindFieldByAlias(t *testing.T) {
	fields := []cfgField{{key: "skill_evolution", alias: []string{"evolve", "回顾"}}}
	if f := findField(fields, "evolve"); f == nil || f.key != "skill_evolution" {
		t.Fatal("别名 evolve 应命中 skill_evolution")
	}
	if f := findField(fields, "回顾"); f == nil {
		t.Fatal("别名 回顾 应命中")
	}
	if f := findField(fields, "SKILL_EVOLUTION"); f == nil {
		t.Fatal("大小写不敏感应命中")
	}
	if f := findField(fields, "nope"); f != nil {
		t.Fatal("未知键不应命中")
	}
}

func TestRenderConfigListReturns(t *testing.T) {
	fields := []cfgField{
		{key: "max_steps", typ: "int", desc: "步数", get: func(c *config.Config) string { return "60" }},
	}
	out := renderConfigList(fields, &config.Config{})
	if out == "" || !containsStr(out, "max_steps") {
		t.Fatalf("列表应包含字段名: %q", out)
	}
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
