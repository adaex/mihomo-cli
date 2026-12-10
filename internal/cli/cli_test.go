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
)

func setupIsolatedCLI(t *testing.T) (string, func(args ...string) (int, string, string)) {
	t.Helper()
	dir := t.TempDir()
	laDir := filepath.Join(dir, "LaunchAgents")
	_ = os.MkdirAll(laDir, 0755)
	fakeBin := filepath.Join(dir, "fake-mihomo")
	_ = os.WriteFile(fakeBin, []byte("#!/bin/sh\nif [ \"$1\" = \"-v\" ]; then echo \"Mihomo Meta v1.19.34\"; exit 0; fi\nexit 0\n"), 0755)

	t.Setenv("MIHOMO_CLI_DIR", dir)
	t.Setenv("MIHOMO_CLI_LAUNCH_AGENTS_DIR", laDir)
	t.Setenv("MIHOMO_CLI_SERVICE_LABEL", "local.mihomo-cli-test-isolated")
	t.Setenv("MIHOMO_BIN", fakeBin)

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

	// 2. 添加 YAML + Python 覆写
	_ = os.WriteFile(filepath.Join(dir, "overwrite.seal.yaml"), []byte("+rules:\n  - IP-CIDR,172.31.250.0/24,DIRECT,no-resolve\n"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "overwrite.edu.py"), []byte("import json, sys\njson.load(sys.stdin)\njson.dump({'applied': False}, sys.stdout)\n"), 0644)

	rc, out, errOut = run("config")
	if rc != 0 || !strings.Contains(out, "配置校验通过") || !strings.Contains(out, "overwrite.seal.yaml") || !strings.Contains(out, "不适用覆写：overwrite.edu.py") {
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
	if len(owObj["applied"].([]any)) != 1 || len(owObj["ineligible"].([]any)) != 1 {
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
