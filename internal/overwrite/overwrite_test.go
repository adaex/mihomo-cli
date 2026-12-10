package overwrite

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestYamlOperatorsNestedWildcardAndMetadata(t *testing.T) {
	dir := t.TempDir()

	// 合法 YAML：+rules、proxies+、dns! 与嵌套通配键
	yaml1 := `
match:
  name: mini*
  url-domain: example.com
+rules:
  - DOMAIN-SUFFIX,first.local,DIRECT
rules+:
  - MATCH,REJECT
dns!:
  enable: true
  nameserver-policy:
    '+.corp.example.com': 'https://223.5.5.5/dns-query'
`
	if err := os.WriteFile(filepath.Join(dir, "overwrite.custom.yaml"), []byte(yaml1), 0644); err != nil {
		t.Fatal(err)
	}
	// 禁用文件
	if err := os.WriteFile(filepath.Join(dir, "overwrite.off.yaml"), []byte("enabled: false\nlog-level: debug\n"), 0644); err != nil {
		t.Fatal(err)
	}

	loaded := LoadAll(dir)
	if len(loaded.Broken) != 0 || len(loaded.OK) != 2 {
		t.Fatalf("unexpected load result: ok=%d broken=%+v", len(loaded.OK), loaded.Broken)
	}

	base := map[string]any{
		"rules": []any{"DOMAIN,mid.test,PROXY"},
		"dns":   map[string]any{"enable": false, "old-key": "gone"},
	}

	// 命中作用域
	merged, rep, err := Apply(context.Background(), base, loaded.OK, Scope{
		SubName: "mini0",
		SubURL:  "https://sub.example.com/profile.yaml",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Applied) != 1 || rep.Applied[0] != "overwrite.custom.yaml" {
		t.Fatalf("unexpected applied: %+v", rep)
	}
	if len(rep.Disabled) != 1 || rep.Disabled[0] != "overwrite.off.yaml" {
		t.Fatalf("unexpected disabled: %+v", rep)
	}
	rules := merged["rules"].([]any)
	if len(rules) != 3 || rules[0] != "DOMAIN-SUFFIX,first.local,DIRECT" || rules[2] != "MATCH,REJECT" {
		t.Fatalf("unexpected merged rules: %+v", rules)
	}
	dns := merged["dns"].(map[string]any)
	if _, hasOld := dns["old-key"]; hasOld {
		t.Fatal("dns! must replace entire dns map")
	}
	policy := dns["nameserver-policy"].(map[string]any)
	if _, hasWild := policy["+.corp.example.com"]; !hasWild {
		t.Fatalf("nested literal wildcard key must be preserved: %+v", policy)
	}

	// 不命中作用域
	_, rep2, err := Apply(context.Background(), base, loaded.OK, Scope{
		SubName: "edu1",
		SubURL:  "https://sub.example.com/profile.yaml",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep2.Applied) != 0 || len(rep2.Ineligible) != 1 {
		t.Fatalf("expected ineligible for edu1: %+v", rep2)
	}
}

func TestPythonScriptHookAndLockedKeyWarning(t *testing.T) {
	dir := t.TempDir()

	// Python 脚本 1：命中 mini*，添加代理并尝试篡改锁定键 mixed-port
	py1 := `import json, sys
p = json.load(sys.stdin)
if not p["subscription"]["name"].startswith("mini"):
    json.dump({"applied": False}, sys.stdout)
else:
    cfg = p["config"]
    cfg["mixed-port"] = 9999
    cfg["proxy-groups"] = [{"name": "Default Proxy", "type": "select", "proxies": ["TW"]}]
    json.dump({"applied": True, "config": cfg, "warnings": ["自定义提醒"]}, sys.stdout, ensure_ascii=False)
`
	if err := os.WriteFile(filepath.Join(dir, "overwrite.mini.py"), []byte(py1), 0644); err != nil {
		t.Fatal(err)
	}

	// Python 脚本 2：仅命中 edu*
	py2 := `import json, sys
p = json.load(sys.stdin)
if not p["subscription"]["name"].startswith("edu"):
    json.dump({"applied": False}, sys.stdout)
else:
    json.dump({"applied": True, "config": p["config"]}, sys.stdout)
`
	if err := os.WriteFile(filepath.Join(dir, "overwrite.edu.py"), []byte(py2), 0644); err != nil {
		t.Fatal(err)
	}

	loaded := LoadAll(dir)
	if len(loaded.OK) != 2 || loaded.OK[0].Kind != "script" {
		t.Fatalf("expected 2 python scripts loaded first, got %+v", loaded)
	}

	out, rep, err := Apply(context.Background(), map[string]any{
		"port":       7890, // 模拟 yaml.v3 解析出的 int，经 JSON 往返后会变 float64，不应误报
		"socks-port": 7891,
		"proxies":    []any{},
	}, loaded.OK, Scope{
		SubName: "mini0",
		SubURL:  "https://update.example.com/mini.yaml",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Applied) != 1 || rep.Applied[0] != "overwrite.mini.py" {
		t.Fatalf("expected only overwrite.mini.py applied, got %+v", rep)
	}
	if len(rep.Ineligible) != 1 || rep.Ineligible[0] != "overwrite.edu.py" {
		t.Fatalf("expected overwrite.edu.py ineligible, got %+v", rep)
	}
	joinedWarn := strings.Join(rep.Warnings, "\n")
	if !strings.Contains(joinedWarn, "自定义提醒") || !strings.Contains(joinedWarn, "mixed-port") {
		t.Fatalf("expected custom warning and locked key warning, got %q", joinedWarn)
	}
	if strings.Contains(joinedWarn, "socks-port") {
		t.Fatalf("unchanged int locked key must not false-positive after JSON round-trip: %q", joinedWarn)
	}
	if groups, ok := out["proxy-groups"].([]any); !ok || len(groups) != 1 {
		t.Fatalf("expected proxy-groups rewritten by python script: %+v", out)
	}
}

func TestBrokenYamlValidation(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "overwrite.bad-enabled.yaml"), []byte("enabled: 'false'\nrules+:\n  - MATCH,DIRECT\n"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "overwrite.bad-op.yaml"), []byte("+rules!:\n  - MATCH,DIRECT\n"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "overwrite.yml"), []byte("log-level: info\n"), 0644)

	loaded := LoadAll(dir)
	if len(loaded.Broken) != 2 {
		t.Fatalf("expected 2 broken files, got %+v", loaded.Broken)
	}
	if len(loaded.Typos) != 1 || loaded.Typos[0] != "overwrite.yml" {
		t.Fatalf("expected overwrite.yml typo detected, got %+v", loaded.Typos)
	}
}
