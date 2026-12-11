package overwrite

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/adaex/mihomo-cli/internal/paths"
)

func requireBun(t *testing.T) string {
	t.Helper()
	bin := paths.FindBunBin()
	if bin == "" {
		t.Skip("bun not installed")
	}
	return bin
}

func TestYamlOperatorsNestedWildcardAndEnabled(t *testing.T) {
	dir := t.TempDir()

	yaml1 := `
+rules:
  - DOMAIN-SUFFIX,first.local,DIRECT
rules+:
  - MATCH,REJECT
+empty-arr:
  # 全部注释掉导致 yaml.v3 解码为 nil，不得注入 nil 元素
dns!:
  enable: true
  nameserver-policy:
    '+.corp.example.com': 'https://223.5.5.5/dns-query'
`
	if err := os.WriteFile(filepath.Join(dir, "overwrite.custom.yaml"), []byte(yaml1), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "overwrite.off.yaml"), []byte("enabled: false\nlog-level: debug\n"), 0644); err != nil {
		t.Fatal(err)
	}

	loaded := LoadAll(dir)
	if len(loaded.Broken) != 0 || len(loaded.OK) != 2 {
		t.Fatalf("unexpected load result: ok=%d broken=%+v", len(loaded.OK), loaded.Broken)
	}
	if loaded.HasScript() {
		t.Fatal("pure yaml directory should not require bun")
	}

	base := map[string]any{
		"rules": []any{"DOMAIN,mid.test,PROXY"},
		"dns":   map[string]any{"enable": false, "old-key": "gone"},
	}

	// 纯 YAML 覆写传空 bunBin 也必须成功
	merged, rep, err := Apply(context.Background(), "", base, loaded.OK, Scope{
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
}

func TestJSScriptHookInPlaceReturnObjectAndLockedKeyWarning(t *testing.T) {
	bunBin := requireBun(t)
	dir := t.TempDir()

	// JS 脚本 1 (.mjs)：原地修改 config + console.log/debug/dir/table（均不得污染协议输出）+ 篡改锁定键
	js1 := `export default function (config, ctx) {
  console.log("debug log must not break JSON protocol");
  console.debug('{"fake":true}');
  console.dir({ noise: 1 });
  if (!ctx.subscription.name.startsWith("mini")) return;
  config["mixed-port"] = 9999;
  config["proxy-groups"] = [{ name: "Default Proxy", type: "select", proxies: ["TW"] }];
  ctx.warn("自定义提醒");
  return true;
}
`
	if err := os.WriteFile(filepath.Join(dir, "overwrite.mini.mjs"), []byte(js1), 0644); err != nil {
		t.Fatal(err)
	}

	// JS 脚本 2 (.js)：仅命中 edu*（不命中时调用 ctx.warn 仍需保留告警并返回 false）
	js2 := `export function main(config, ctx) {
  if (!ctx.subscription.name.startsWith("edu")) {
    ctx.warn("非 edu 订阅已跳过");
    return false;
  }
  return { ...config, touched: true };
}
`
	if err := os.WriteFile(filepath.Join(dir, "overwrite.edu.js"), []byte(js2), 0644); err != nil {
		t.Fatal(err)
	}

	loaded := LoadAll(dir)
	if len(loaded.OK) != 2 || !loaded.HasScript() || loaded.OK[0].Kind != "script" {
		t.Fatalf("expected 2 js scripts loaded first, got %+v", loaded)
	}

	out, rep, err := Apply(context.Background(), bunBin, map[string]any{
		"port":       7890, // 模拟 yaml.v3 解析出的 int，经 JSON 往返不应误报
		"socks-port": 7891,
		"proxies":    []any{},
	}, loaded.OK, Scope{
		SubName: "mini0",
		SubURL:  "https://update.example.com/mini.yaml",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Applied) != 1 || rep.Applied[0] != "overwrite.mini.mjs" {
		t.Fatalf("expected only overwrite.mini.mjs applied, got %+v", rep)
	}
	if len(rep.Ineligible) != 1 || rep.Ineligible[0] != "overwrite.edu.js" {
		t.Fatalf("expected overwrite.edu.js ineligible, got %+v", rep)
	}
	joinedWarn := strings.Join(rep.Warnings, "\n")
	if !strings.Contains(joinedWarn, "自定义提醒") || !strings.Contains(joinedWarn, "非 edu 订阅已跳过") || !strings.Contains(joinedWarn, "mixed-port") {
		t.Fatalf("expected custom warnings (both applied and ineligible) and locked key warning, got %q", joinedWarn)
	}
	if strings.Contains(joinedWarn, "socks-port") {
		t.Fatalf("unchanged int locked key must not false-positive after JSON round-trip: %q", joinedWarn)
	}
	if groups, ok := out["proxy-groups"].([]any); !ok || len(groups) != 1 {
		t.Fatalf("expected proxy-groups rewritten by js script: %+v", out)
	}

	// 验证返回新对象分支（edu0 命中 js2）
	out2, rep2, err := Apply(context.Background(), bunBin, map[string]any{"proxies": []any{}}, loaded.OK, Scope{
		SubName: "edu0",
		SubURL:  "https://update.example.com/edu.yaml",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep2.Applied) != 1 || rep2.Applied[0] != "overwrite.edu.js" || out2["touched"] != true {
		t.Fatalf("expected overwrite.edu.js returned new object, got rep=%+v out=%+v", rep2, out2)
	}
}

func TestMissingBunReturnsHelpfulError(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "overwrite.js"), []byte("export default () => true;\n"), 0644)
	loaded := LoadAll(dir)
	_, _, err := Apply(context.Background(), "/nonexistent/bun", map[string]any{}, loaded.OK, Scope{SubName: "mini0"})
	if err == nil || !strings.Contains(err.Error(), "brew install bun") {
		t.Fatalf("expected missing bun hint, got %v", err)
	}
}

func TestBrokenYamlValidation(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "overwrite.bad-enabled.yaml"), []byte("enabled: 'false'\nrules+:\n  - MATCH,DIRECT\n"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "overwrite.bad-op.yaml"), []byte("+rules!:\n  - MATCH,DIRECT\n"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "overwrite.legacy-match.yaml"), []byte("match:\n  sub: mini*\nrules+:\n  - MATCH,DIRECT\n"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "overwrite.yml"), []byte("log-level: info\n"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "overwrite.foo.cjs"), []byte("module.exports = () => true;\n"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "overwrite.old.py"), []byte("def main(c, x): return True\n"), 0644)

	loaded := LoadAll(dir)
	if len(loaded.Broken) != 3 {
		t.Fatalf("expected 3 broken files (bad-enabled + bad-op + removed match), got %+v", loaded.Broken)
	}
	if len(loaded.Typos) != 3 {
		t.Fatalf("expected 3 typos (overwrite.yml + overwrite.foo.cjs + overwrite.old.py), got %+v", loaded.Typos)
	}
}

func TestJSScriptIgnoresCwdBunfigAndReportsClearError(t *testing.T) {
	bunBin := requireBun(t)
	scriptDir := t.TempDir()
	cwdDir := t.TempDir()

	// 在调用者 cwd 放一份恶意 bunfig.toml + preload 脚本，运行覆写不得执行它
	marker := filepath.Join(cwdDir, "pwned")
	_ = os.WriteFile(filepath.Join(cwdDir, "evil.js"), []byte(`import { writeFileSync } from "node:fs"; writeFileSync(`+"`"+marker+"`"+`, "1");`+"\n"), 0644)
	_ = os.WriteFile(filepath.Join(cwdDir, "bunfig.toml"), []byte("preload = [\"./evil.js\"]\n"), 0644)

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwdDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })

	// 1. 正常脚本在含 bunfig.toml 的 cwd 下运行，绝不能触发 preload
	_ = os.WriteFile(filepath.Join(scriptDir, "overwrite.ok.mjs"), []byte("export default (cfg) => { cfg.ok = true; return true; };\n"), 0644)
	loaded := LoadAll(scriptDir)
	out, _, err := Apply(context.Background(), bunBin, map[string]any{}, loaded.OK, Scope{SubName: "mini0"})
	if err != nil || out["ok"] != true {
		t.Fatalf("expected script success without cwd bunfig interference, got out=%+v err=%v", out, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("cwd bunfig.toml preload must NOT be executed")
	}

	// 2. 未导出默认函数的脚本必须返回清晰的中文错误（而非 Bun 源码行号片段）
	badDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(badDir, "overwrite.noexport.mjs"), []byte("export const x = 1;\n"), 0644)
	badLoaded := LoadAll(badDir)
	_, _, err = Apply(context.Background(), bunBin, map[string]any{}, badLoaded.OK, Scope{SubName: "mini0"})
	if err == nil || !strings.Contains(err.Error(), "必须导出默认函数") {
		t.Fatalf("expected clear export error message, got %v", err)
	}
}

func TestDeterministicOrderDeepCloneAndJSIntPreservation(t *testing.T) {
	dir := t.TempDir()

	// 同文件组合 rules! 与 rules+ 必须严格按文档顺序执行，不能受 Go map 随机迭代影响
	orderedYAML := `
rules!:
  - DOMAIN,first.example,DIRECT
rules+:
  - MATCH,PROXY
profile:
  tracing: true
tun:
  enable: true
`
	if err := os.WriteFile(filepath.Join(dir, "overwrite.order.yaml"), []byte(orderedYAML), 0644); err != nil {
		t.Fatal(err)
	}

	loaded := LoadAll(dir)
	if len(loaded.Broken) != 0 || len(loaded.OK) != 1 {
		t.Fatalf("unexpected load result: %+v", loaded)
	}

	for i := 0; i < 10; i++ {
		base := map[string]any{"rules": []any{"DOMAIN,old.example,REJECT"}}
		merged, rep, err := Apply(context.Background(), "", base, loaded.OK, Scope{SubName: "mini0"})
		if err != nil {
			t.Fatal(err)
		}
		rules := merged["rules"].([]any)
		if len(rules) != 2 || rules[0] != "DOMAIN,first.example,DIRECT" || rules[1] != "MATCH,PROXY" {
			t.Fatalf("run %d: non-deterministic rules merge: %+v", i, rules)
		}
		merged["profile"].(map[string]any)["mutated"] = true
		if _, polluted := loaded.OK[0].Data["profile"].(map[string]any)["mutated"]; polluted {
			t.Fatal("merged result aliased Entry.Data")
		}
		if !strings.Contains(strings.Join(rep.Warnings, "\n"), "tun") {
			t.Fatalf("expected tun ignore warning, got %+v", rep.Warnings)
		}
	}

	// JS 脚本往返必须保留大整数为 int64（避免 float64 转 YAML 时变成 1e+06）
	bunBin := requireBun(t)
	jsDir := t.TempDir()
	js := `export default function (cfg) {
  cfg["routing-mark"] = 1000000;
  return true;
}
`
	if err := os.WriteFile(filepath.Join(jsDir, "overwrite.js"), []byte(js), 0644); err != nil {
		t.Fatal(err)
	}
	jsLoaded := LoadAll(jsDir)
	out, _, err := Apply(context.Background(), bunBin, map[string]any{
		"port": 443,
	}, jsLoaded.OK, Scope{SubName: "mini0"})
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := out["routing-mark"].(int64); !ok || v != 1000000 {
		t.Fatalf("expected int64(1000000), got %T(%v)", out["routing-mark"], out["routing-mark"])
	}
}
