package service

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/adaex/mihomo-cli/internal/paths"
)

func TestRenderPlistAndSymlink(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "mihomo")
	_ = os.WriteFile(fakeBin, []byte("#!/bin/sh\necho Mihomo Meta v1.19.34\n"), 0755)

	layout := paths.Layout{
		RootDir:      dir,
		SubsDir:      filepath.Join(dir, "subscriptions"),
		LogsDir:      filepath.Join(dir, "logs"),
		DataDir:      filepath.Join(dir, "data"),
		RuntimeDir:   filepath.Join(dir, "runtime"),
		ConfigFile:   filepath.Join(dir, "runtime", "config.yaml"),
		ServiceBin:   filepath.Join(dir, "runtime", "mihomo-cli-service"),
		LogFile:      filepath.Join(dir, "logs", "mihomo-cli-service.log"),
		ServiceLabel: paths.DefaultServiceLabel,
		MihomoBin:    fakeBin,
	}

	changed, err := EnsureServiceSymlink(layout)
	if err != nil || !changed {
		t.Fatalf("expected symlink created (changed=true), got changed=%v err=%v", changed, err)
	}
	changed, err = EnsureServiceSymlink(layout)
	if err != nil || changed {
		t.Fatalf("expected idempotent symlink (changed=false), got changed=%v err=%v", changed, err)
	}
	target, err := os.Readlink(layout.ServiceBin)
	if err != nil || target != fakeBin {
		t.Fatalf("unexpected symlink: %q %v", target, err)
	}

	plist := RenderPlist(layout)
	if !strings.Contains(plist, "<string>local.mihomo-cli-service</string>") ||
		!strings.Contains(plist, layout.ServiceBin) ||
		!strings.Contains(plist, layout.LogFile) {
		t.Fatalf("unexpected plist:\n%s", plist)
	}
}

func TestHotReload(t *testing.T) {
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/configs" || r.URL.RawQuery != "force=true" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotPath = body["path"]
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())

	if err := HotReload(context.Background(), port, "sec123", "/tmp/config.yaml"); err != nil {
		t.Fatalf("HotReload failed: %v", err)
	}
	if gotAuth != "Bearer sec123" || gotPath != "/tmp/config.yaml" {
		t.Fatalf("unexpected hot reload request: auth=%q path=%q", gotAuth, gotPath)
	}
}

func TestGetStateAndStartOrReloadIsolatedWithFakeLaunchctl(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "mihomo")
	_ = os.WriteFile(fakeBin, []byte("#!/bin/sh\necho Mihomo Meta v1.19.34\n"), 0755)
	fakeBin2 := filepath.Join(dir, "mihomo-v2")
	_ = os.WriteFile(fakeBin2, []byte("#!/bin/sh\necho Mihomo Meta v1.19.35\n"), 0755)

	// 启动两个本地监听端口模拟“外部进程占着端口”
	lnMixed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lnMixed.Close()
	mixedPort := lnMixed.Addr().(*net.TCPAddr).Port

	reloadCalls := 0
	ctrlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reloadCalls++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ctrlSrv.Close()
	cu, _ := url.Parse(ctrlSrv.URL)
	ctrlPort, _ := strconv.Atoi(cu.Port())

	// fake launchctl：状态文件控制是否已加载与 PID，记录所有调用
	stateFile := filepath.Join(dir, "launchctl.state")
	logFile := filepath.Join(dir, "launchctl.calls")
	fakeLaunchctl := filepath.Join(dir, "fake-launchctl")
	script := `#!/bin/sh
echo "$@" >> "` + logFile + `"
cmd="$1"
case "$cmd" in
  print)
    if [ -f "` + stateFile + `" ]; then
      cat "` + stateFile + `"
      exit 0
    fi
    exit 113
    ;;
  bootout)
    rm -f "` + stateFile + `"
    exit 0
    ;;
  bootstrap)
    if [ -f "` + filepath.Join(dir, "bootstrap.no-pid") + `" ]; then
      echo "state = spawn scheduled" > "` + stateFile + `"
    else
      echo "pid = 42424" > "` + stateFile + `"
    fi
    exit 0
    ;;
esac
exit 1
`
	_ = os.WriteFile(fakeLaunchctl, []byte(script), 0755)

	layout := paths.Layout{
		RootDir:        dir,
		SubsDir:        filepath.Join(dir, "subscriptions"),
		LogsDir:        filepath.Join(dir, "logs"),
		DataDir:        filepath.Join(dir, "data"),
		RuntimeDir:     filepath.Join(dir, "runtime"),
		ConfigFile:     filepath.Join(dir, "runtime", "config.yaml"),
		ServiceBin:     filepath.Join(dir, "runtime", "mihomo-cli-service"),
		LogFile:        filepath.Join(dir, "logs", "mihomo-cli-service.log"),
		ServiceLabel:   "local.mihomo-cli-unit-test",
		LaunchAgentDir: filepath.Join(dir, "LaunchAgents"),
		PlistFile:      filepath.Join(dir, "LaunchAgents", "local.mihomo-cli-unit-test.plist"),
		MihomoBin:      fakeBin,
		LaunchctlBin:   fakeLaunchctl,
	}

	// 1. 外部进程占着端口但 launchd 未加载服务时，GetState.Running 必须为 false
	st := GetState(context.Background(), layout, mixedPort, ctrlPort)
	if st.Running || !st.MixedReady || !st.CtrlReady {
		t.Fatalf("expected Running=false with ports occupied by foreign process, got %+v", st)
	}

	// 2. 冷启动时如果进程未进入运行态（无 PID），即使端口被别的进程占着也必须报错（不能误报成功）
	origStartTimeout := startReadyTimeout
	startReadyTimeout = 300 * time.Millisecond
	t.Cleanup(func() { startReadyTimeout = origStartTimeout })
	_ = os.WriteFile(filepath.Join(dir, "bootstrap.no-pid"), []byte("1"), 0644)
	if _, err := StartOrReload(context.Background(), layout, mixedPort, ctrlPort, ""); err == nil {
		t.Fatal("expected StartOrReload failure when launchd reports no running PID")
	}
	_ = os.Remove(filepath.Join(dir, "bootstrap.no-pid"))

	// 3. 正常冷启动 -> 随后同 plist + 同 symlink 应走热重载
	reloaded, err := StartOrReload(context.Background(), layout, mixedPort, ctrlPort, "")
	if err != nil || reloaded {
		t.Fatalf("expected cold start success (reloaded=false), got reloaded=%v err=%v", reloaded, err)
	}
	reloaded, err = StartOrReload(context.Background(), layout, mixedPort, ctrlPort, "")
	if err != nil || !reloaded || reloadCalls != 1 {
		t.Fatalf("expected hot reload on second call, got reloaded=%v err=%v calls=%d", reloaded, err, reloadCalls)
	}

	// 4. 切换 MihomoBin 导致 symlink 变更时，必须走 bootout+bootstrap 冷重启而非热重载
	layout.MihomoBin = fakeBin2
	reloaded, err = StartOrReload(context.Background(), layout, mixedPort, ctrlPort, "")
	if err != nil || reloaded {
		t.Fatalf("expected cold restart after symlink target change, got reloaded=%v err=%v", reloaded, err)
	}
	if reloadCalls != 1 {
		t.Fatalf("expected no hot reload when symlink changed, got calls=%d", reloadCalls)
	}

	// 5. Stop 遇到已取消的上下文必须返回错误且不得删除 plist（防误判未加载）
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if err := Stop(canceledCtx, layout); err == nil {
		t.Fatal("expected Stop to fail on canceled context")
	}
	if _, err := os.Stat(layout.PlistFile); err != nil {
		t.Fatalf("plist must remain intact when Stop is canceled, err=%v", err)
	}

	// 6. Stop 正常卸载并删除 plist
	if err := Stop(context.Background(), layout); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if _, err := os.Stat(layout.PlistFile); !os.IsNotExist(err) {
		t.Fatalf("expected plist removed after Stop, err=%v", err)
	}
}
