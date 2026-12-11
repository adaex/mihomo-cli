package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/adaex/mihomo-cli/internal/paths"
)

func setupIsolatedCLI(t *testing.T) (string, func(args ...string) (int, string, string)) {
	t.Helper()
	dir := t.TempDir()
	laDir := filepath.Join(dir, "LaunchAgents")
	_ = os.MkdirAll(laDir, 0755)
	fakeBin := filepath.Join(dir, "fake-mihomo")
	_ = os.WriteFile(fakeBin, []byte("#!/bin/sh\nif [ \"$1\" = \"-v\" ]; then echo \"Mihomo Meta v1.19.34\"; exit 0; fi\nexit 0\n"), 0755)
	fakeLaunchctl := filepath.Join(dir, "fake-launchctl")
	_ = os.WriteFile(fakeLaunchctl, []byte("#!/bin/sh\nexit 113\n"), 0755)

	t.Setenv("MIHOMO_CLI_DIR", dir)
	t.Setenv("MIHOMO_CLI_LAUNCH_AGENTS_DIR", laDir)
	t.Setenv("MIHOMO_CLI_SERVICE_LABEL", "local.mihomo-cli-test-isolated")
	t.Setenv("MIHOMO_BIN", fakeBin)
	t.Setenv("MIHOMO_CLI_LAUNCHCTL_BIN", fakeLaunchctl)

	run := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := &App{Version: "v26.12.122", Out: &out, ErrOut: &errOut}
		rc := app.Run(args)
		return rc, out.String(), errOut.String()
	}
	return dir, run
}

func TestIsolatedEndToEndSubOverwriteConfigStatusDoctor(t *testing.T) {
	dir, run := setupIsolatedCLI(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Subscription-Userinfo", "upload=100; download=200; total=1000000; expire=1900000000")
		_, _ = w.Write([]byte(`
proxies:
  - name: TW-X1-1
    type: ss
    server: 1.2.3.4
    port: 443
proxy-groups:
  - name: Default Proxy
    type: select
    proxies: [TW-X1-1]
rules:
  - MATCH,Default Proxy
`))
	}))
	defer srv.Close()

	// 1. version / ui / sub add
	rc, out, errOut := run("version")
	if rc != 0 || !strings.Contains(out, "v26.12.122") {
		t.Fatalf("version failed: rc=%d out=%q err=%q", rc, out, errOut)
	}

	rc, out, errOut = run("sub", "add", srv.URL, "mini0")
	if rc != 0 || !strings.Contains(out, "已添加订阅：mini0") {
		t.Fatalf("sub add failed: rc=%d out=%q err=%q", rc, out, errOut)
	}

	rc, out, _ = run("sub", "list")
	if rc != 0 || !strings.Contains(out, "* mini0") {
		t.Fatalf("sub list failed: rc=%d out=%q", rc, out)
	}

	// 2. 添加 YAML 覆写（存在 bun 时一并测 JS 覆写）
	hasBun := paths.FindBunBin() != ""
	_ = os.WriteFile(filepath.Join(dir, "overwrite.seal.yaml"), []byte("+rules:\n  - IP-CIDR,172.31.250.0/24,DIRECT,no-resolve\n"), 0644)
	if hasBun {
		_ = os.WriteFile(filepath.Join(dir, "overwrite.edu.mjs"), []byte("export default function () { return false; }\n"), 0644)
	}

	rc, out, errOut = run("config")
	if rc != 0 || !strings.Contains(out, "配置校验通过") || !strings.Contains(out, "overwrite.seal.yaml") || (hasBun && !strings.Contains(out, "不适用覆写：overwrite.edu.mjs")) {
		t.Fatalf("config failed: rc=%d out=%q err=%q", rc, out, errOut)
	}

	rc, rawYAML, _ := run("config", "--raw")
	if rc != 0 || !strings.Contains(rawYAML, "geo-auto-update: false") || !strings.Contains(rawYAML, "172.31.250.0/24") {
		t.Fatalf("config --raw unexpected: rc=%d out=%q", rc, rawYAML)
	}

	// 3. status --json 精确区分 applied 与 ineligible
	rc, out, _ = run("status", "--json")
	if rc != 0 {
		t.Fatalf("status --json failed: rc=%d", rc)
	}
	var statusObj map[string]any
	if err := json.Unmarshal([]byte(out), &statusObj); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out)
	}
	owObj := statusObj["overwrite"].(map[string]any)
	wantIneligible := 0
	if hasBun {
		wantIneligible = 1
	}
	if len(owObj["applied"].([]any)) != 1 || len(owObj["ineligible"].([]any)) != wantIneligible {
		t.Fatalf("unexpected overwrite status: %+v", owObj)
	}

	// 4. ow off / on + doctor + ui
	if rc, _, _ = run("ow", "off"); rc != 0 {
		t.Fatal("ow off failed")
	}
	if rc, _, _ = run("ow", "on"); rc != 0 {
		t.Fatal("ow on failed")
	}
	rc, out, _ = run("doctor")
	if rc != 0 || !strings.Contains(out, "0 项失败") {
		t.Fatalf("doctor failed: rc=%d out=%q", rc, out)
	}
	rc, out, _ = run("ui", "zash")
	if rc != 0 || !strings.Contains(out, "board.zash.run.place") {
		t.Fatalf("ui failed: rc=%d out=%q", rc, out)
	}

	// 5. sub rm
	rc, out, errOut = run("sub", "rm", "mini0")
	if rc != 0 || !strings.Contains(out, "已删除订阅：mini0") {
		t.Fatalf("sub rm failed: rc=%d out=%q err=%q", rc, out, errOut)
	}
}

func TestCLIEdgeCasesLogsFlagsSubRmAndStatusJSONArrays(t *testing.T) {
	dir, run := setupIsolatedCLI(t)

	// 1. 无订阅时 status --json 的覆写数组必须序列化为 [] 而非 null
	rc, out, errOut := run("status", "--json")
	if rc != 0 {
		t.Fatalf("status --json failed: rc=%d err=%q", rc, errOut)
	}
	var statusObj map[string]any
	if err := json.Unmarshal([]byte(out), &statusObj); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out)
	}
	owObj := statusObj["overwrite"].(map[string]any)
	for _, field := range []string{"applied", "ineligible", "disabled", "errors"} {
		if _, ok := owObj[field].([]any); !ok {
			t.Fatalf("expected overwrite.%s to be JSON array [], got %T (%v)", field, owObj[field], owObj[field])
		}
	}

	// 2. 参数校验：sub update --all 与名称互斥；doctor 拒绝多余参数；help 返回 0
	if rc, _, _ = run("sub", "update", "--all", "mini0"); rc != 2 {
		t.Fatalf("expected rc=2 for sub update --all with pattern, got %d", rc)
	}
	if rc, _, _ = run("sub", "update", "--unknown"); rc != 2 {
		t.Fatalf("expected rc=2 for unknown flag in sub update, got %d", rc)
	}
	if rc, _, _ = run("doctor", "unexpected"); rc != 2 {
		t.Fatalf("expected rc=2 for doctor extra arg, got %d", rc)
	}
	if rc, _, _ = run("sub", "rm", "-h"); rc != 0 {
		t.Fatalf("expected rc=0 for sub rm -h, got %d", rc)
	}

	// 3. logs -n 环形缓冲保持尾部行顺序
	logDir := filepath.Join(dir, "logs")
	_ = os.MkdirAll(logDir, 0700)
	_ = os.WriteFile(filepath.Join(logDir, "mihomo-cli-service.log"), []byte("line1\nline2\nline3\nline4\nline5\n"), 0600)
	rc, out, errOut = run("logs", "-n", "2")
	if rc != 0 || out != "line4\nline5\n" {
		t.Fatalf("unexpected logs -n 2 output: rc=%d out=%q err=%q", rc, out, errOut)
	}

	// 4. active_subscription 悬空回落首条时，删除首条必须更新 active_subscription 为下一条
	_ = os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{
  "subscriptions": [
    {"name": "subA", "url": "https://a.example.com/sub.yaml"},
    {"name": "subB", "url": "https://b.example.com/sub.yaml"}
  ],
  "active_subscription": "ghost"
}`), 0600)
	rc, out, errOut = run("sub", "rm", "subA")
	if rc != 0 || !strings.Contains(out, "当前订阅已切换为：subB") {
		t.Fatalf("expected active switched to subB, got rc=%d out=%q err=%q", rc, out, errOut)
	}

	// 5. doctor 检查：JS 覆写缺 bun 失败 + 日志超 10 MiB 告警
	_ = os.WriteFile(filepath.Join(dir, "overwrite.sample.js"), []byte("export default () => false;\n"), 0644)
	t.Setenv("MIHOMO_CLI_BUN_BIN", filepath.Join(dir, "missing-bun"))
	bigLog := filepath.Join(logDir, "mihomo-cli-service.log")
	f, err := os.OpenFile(bigLog, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(11 * 1024 * 1024); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	rc, out, _ = run("doctor")
	if rc != 1 || !strings.Contains(out, "brew install bun") || !strings.Contains(out, "日志文件较大") {
		t.Fatalf("expected missing bun fail and large log warning, got rc=%d out=%q", rc, out)
	}

	// 5b. 关闭覆写（ow off）后，缺 bun 仅告警不判失败
	_ = os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"overwrite_enabled": false}`), 0600)
	rc, out, _ = run("doctor")
	if rc != 0 || !strings.Contains(out, "当前覆写已关闭") {
		t.Fatalf("expected doctor pass with warning when overwrite disabled, got rc=%d out=%q", rc, out)
	}

	// 6. settings.json 损坏时 doctor 仍输出完整汇总且返回 1
	_ = os.WriteFile(filepath.Join(dir, "settings.json"), []byte("{not-json"), 0600)
	rc, out, _ = run("doctor")
	if rc != 1 || !strings.Contains(out, "汇总：") {
		t.Fatalf("expected doctor to finish with summary on broken settings, got rc=%d out=%q", rc, out)
	}
}
