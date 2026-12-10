package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/adaex/mihomo-cli/internal/paths"
)

// State 描述当前 LaunchAgent 与 mihomo 端口的真实运行态。
type State struct {
	Loaded        bool
	Running       bool
	PID           int
	MixedReady    bool
	CtrlReady     bool
	KernelVersion string
}

func domain() string {
	return fmt.Sprintf("gui/%d", os.Getuid())
}

func target(layout paths.Layout) string {
	return domain() + "/" + layout.ServiceLabel
}

// KernelVersion 查询 Homebrew 安装的 mihomo 内核版本首行。
func KernelVersion(ctx context.Context, mihomoBin string) string {
	if _, err := os.Stat(mihomoBin); err != nil {
		return ""
	}
	c, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(c, mihomoBin, "-v").CombinedOutput()
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(strings.Split(string(out), "\n")[0])
	return line
}

// IsLoaded 查询 launchd 中该 LaunchAgent 是否处于加载状态。
func IsLoaded(ctx context.Context, layout paths.Layout) (bool, int) {
	c, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(c, "/bin/launchctl", "print", target(layout)).CombinedOutput()
	if err != nil {
		return false, 0
	}
	pid := 0
	for _, line := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "pid = ") {
			if n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(t, "pid = "))); err == nil {
				pid = n
			}
			break
		}
	}
	return true, pid
}

// GetState 探测 LaunchAgent 与本地混合/控制器端口的真实状态。
func GetState(ctx context.Context, layout paths.Layout, mixedPort, ctrlPort int) State {
	loaded, pid := IsLoaded(ctx, layout)
	mixedOK := IsPortListening("127.0.0.1", mixedPort)
	ctrlOK := IsPortListening("127.0.0.1", ctrlPort)
	return State{
		Loaded:        loaded,
		Running:       (loaded && pid > 0) || (mixedOK && ctrlOK),
		PID:           pid,
		MixedReady:    mixedOK,
		CtrlReady:     ctrlOK,
		KernelVersion: KernelVersion(ctx, layout.MihomoBin),
	}
}

// IsPortListening 探测指定 TCP 地址是否可连通。
func IsPortListening(host string, port int) bool {
	if port <= 0 {
		return false
	}
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), 500*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// EnsureServiceSymlink 创建 runtime/mihomo-cli-service -> /opt/homebrew/bin/mihomo 符号链接。
func EnsureServiceSymlink(layout paths.Layout) error {
	if _, err := os.Stat(layout.MihomoBin); err != nil {
		return fmt.Errorf("未找到 mihomo 内核（%s），请运行：brew install mihomo", layout.MihomoBin)
	}
	if err := layout.EnsureDirs(); err != nil {
		return err
	}
	if cur, err := os.Readlink(layout.ServiceBin); err == nil && cur == layout.MihomoBin {
		return nil
	}
	tmp := fmt.Sprintf("%s.tmp.%d", layout.ServiceBin, os.Getpid())
	_ = os.Remove(tmp)
	if err := os.Symlink(layout.MihomoBin, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, layout.ServiceBin); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// RenderPlist 生成 LaunchAgent plist XML。
func RenderPlist(layout paths.Layout) string {
	esc := func(s string) string {
		return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>%s</string>
    <key>ProgramArguments</key>
    <array>
        <string>%s</string>
        <string>-d</string>
        <string>%s</string>
        <string>-f</string>
        <string>%s</string>
    </array>
    <key>LimitLoadToSessionType</key>
    <string>Aqua</string>
    <key>ProcessType</key>
    <string>Standard</string>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>ThrottleInterval</key>
    <integer>5</integer>
    <key>StandardOutPath</key>
    <string>%s</string>
    <key>StandardErrorPath</key>
    <string>%s</string>
</dict>
</plist>
`, esc(layout.ServiceLabel), esc(layout.ServiceBin), esc(layout.DataDir), esc(layout.ConfigFile), esc(layout.LogFile), esc(layout.LogFile))
}

// HotReload 通过 mihomo 控制器 API 热重载配置（不中断现有连接）。
func HotReload(ctx context.Context, ctrlPort int, secret, configPath string) error {
	body, err := json.Marshal(map[string]string{"path": configPath})
	if err != nil {
		return err
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/configs?force=true", ctrlPort)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}

	tr := &http.Transport{Proxy: nil} // 显式不走代理
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("控制器返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

// Bootout 卸载 LaunchAgent 并轮询等待退出（最多 4 秒）。
func Bootout(ctx context.Context, layout paths.Layout) {
	loaded, _ := IsLoaded(ctx, layout)
	if !loaded {
		return
	}
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	_ = exec.CommandContext(c, "/bin/launchctl", "bootout", target(layout)).Run()
	cancel()

	for i := 0; i < 40; i++ {
		if ok, _ := IsLoaded(ctx, layout); !ok {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// StartOrReload 启动或热重载 mihomo 服务；热重载失败自动回退 bootout + bootstrap（绝不使用 kickstart -k）。
// 返回 reloaded=true 表示走了无中断热重载，false 表示执行了全新冷启动/重启。
func StartOrReload(ctx context.Context, layout paths.Layout, mixedPort, ctrlPort int, secret string) (reloaded bool, err error) {
	if err := EnsureServiceSymlink(layout); err != nil {
		return false, err
	}

	desiredPlist := RenderPlist(layout)
	plistSame := false
	if cur, err := os.ReadFile(layout.PlistFile); err == nil && string(cur) == desiredPlist {
		plistSame = true
	}

	loaded, pid := IsLoaded(ctx, layout)
	if loaded && pid > 0 && plistSame && IsPortListening("127.0.0.1", ctrlPort) {
		if err := HotReload(ctx, ctrlPort, secret, layout.ConfigFile); err == nil {
			return true, nil
		}
	}

	// 冷启动或热重载失败回退：bootout → 日志轮转 → 写 plist → bootstrap
	Bootout(ctx, layout)
	paths.RotateLogIfNeeded(layout.LogFile, paths.MaxLogBytes)
	if err := os.MkdirAll(filepath.Dir(layout.PlistFile), 0755); err != nil {
		return false, err
	}
	if err := paths.AtomicWriteFile(layout.PlistFile, []byte(desiredPlist), 0644); err != nil {
		return false, fmt.Errorf("写入 plist 失败：%w", err)
	}

	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(c, "/bin/launchctl", "bootstrap", domain(), layout.PlistFile).CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("launchctl bootstrap 失败：%v (%s)", err, strings.TrimSpace(string(out)))
	}

	// 等待混合端口与控制器端口就绪（最多 5 秒）
	for i := 0; i < 50; i++ {
		if IsPortListening("127.0.0.1", mixedPort) && IsPortListening("127.0.0.1", ctrlPort) {
			return false, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false, fmt.Errorf("服务已加载但端口 %d/%d 5 秒内未就绪，请运行 mh logs 查看日志", mixedPort, ctrlPort)
}

// Stop 彻底卸载 LaunchAgent 并删除 plist（开机不再自启，无需维护 launchctl disable 表）。
func Stop(ctx context.Context, layout paths.Layout) error {
	Bootout(ctx, layout)
	if err := os.Remove(layout.PlistFile); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
