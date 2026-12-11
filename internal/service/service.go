package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/adaex/mihomo-cli/internal/paths"
)

var (
	bootoutWaitTimeout = 4 * time.Second
	startReadyTimeout  = 10 * time.Second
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

func launchctlBin(layout paths.Layout) string {
	if layout.LaunchctlBin != "" {
		return layout.LaunchctlBin
	}
	return "/bin/launchctl"
}

// KernelVersion 查询 Homebrew 安装的 mihomo 内核版本首行。
func KernelVersion(ctx context.Context, mihomoBin string) string {
	if !paths.IsExecutableFile(mihomoBin) {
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

// inspectLoaded 查询 launchd 服务加载状态，并把上下文取消、超时或命令启动异常与「未加载」明确区分开。
func inspectLoaded(ctx context.Context, layout paths.Layout) (loaded bool, pid int, err error) {
	if ctx.Err() != nil {
		return false, 0, ctx.Err()
	}
	c, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, cmdErr := exec.CommandContext(c, launchctlBin(layout), "print", target(layout)).CombinedOutput()
	if cmdErr != nil {
		if ctx.Err() != nil {
			return false, 0, ctx.Err()
		}
		if c.Err() != nil {
			return false, 0, fmt.Errorf("查询服务 %s 状态超时：%w", layout.ServiceLabel, c.Err())
		}
		var ee *exec.ExitError
		if errors.As(cmdErr, &ee) {
			return false, 0, nil
		}
		return false, 0, fmt.Errorf("调用 launchctl 失败：%w", cmdErr)
	}
	for _, line := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "pid = ") {
			if n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(t, "pid = "))); err == nil {
				pid = n
			}
			break
		}
	}
	return true, pid, nil
}

// IsLoaded 查询 launchd 中该 LaunchAgent 是否处于加载状态。
func IsLoaded(ctx context.Context, layout paths.Layout) (bool, int) {
	loaded, pid, err := inspectLoaded(ctx, layout)
	if err != nil {
		return false, 0
	}
	return loaded, pid
}

// GetRuntimeState 并发探测 LaunchAgent 与本地混合/控制器端口（不拉起 mihomo -v）。
func GetRuntimeState(ctx context.Context, layout paths.Layout, mixedPort, ctrlPort int) State {
	var (
		loaded  bool
		pid     int
		mixedOK bool
		ctrlOK  bool
		wg      sync.WaitGroup
	)
	wg.Add(3)
	go func() { defer wg.Done(); loaded, pid = IsLoaded(ctx, layout) }()
	go func() { defer wg.Done(); mixedOK = IsPortListening("127.0.0.1", mixedPort) }()
	go func() { defer wg.Done(); ctrlOK = IsPortListening("127.0.0.1", ctrlPort) }()
	wg.Wait()
	return State{
		Loaded:     loaded,
		Running:    loaded && pid > 0,
		PID:        pid,
		MixedReady: mixedOK,
		CtrlReady:  ctrlOK,
	}
}

// GetState 并发探测 LaunchAgent、端口监听与内核版本。
func GetState(ctx context.Context, layout paths.Layout, mixedPort, ctrlPort int) State {
	var (
		st  State
		ver string
		wg  sync.WaitGroup
	)
	wg.Add(2)
	go func() { defer wg.Done(); st = GetRuntimeState(ctx, layout, mixedPort, ctrlPort) }()
	go func() { defer wg.Done(); ver = KernelVersion(ctx, layout.MihomoBin) }()
	wg.Wait()
	st.KernelVersion = ver
	return st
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

// EnsureServiceSymlink 创建 runtime/mihomo-cli-service -> mihomo 符号链接；返回是否更新了链接目标。
func EnsureServiceSymlink(layout paths.Layout) (bool, error) {
	if !paths.IsExecutableFile(layout.MihomoBin) {
		return false, fmt.Errorf("未找到可用 mihomo 内核（%s），请运行：brew install mihomo", layout.MihomoBin)
	}
	if err := layout.EnsureDirs(); err != nil {
		return false, err
	}
	if cur, err := os.Readlink(layout.ServiceBin); err == nil && cur == layout.MihomoBin {
		return false, nil
	}
	tmp := fmt.Sprintf("%s.tmp.%d", layout.ServiceBin, os.Getpid())
	_ = os.Remove(tmp)
	if err := os.Symlink(layout.MihomoBin, tmp); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, layout.ServiceBin); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, nil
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
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		if detail := strings.TrimSpace(string(msg)); detail != "" {
			return fmt.Errorf("控制器返回 HTTP %d：%s", resp.StatusCode, detail)
		}
		return fmt.Errorf("控制器返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

func pollUntil(ctx context.Context, timeout, interval time.Duration, check func() bool) (ok bool, ctxErr error) {
	deadline := time.Now().Add(timeout)
	var ticker *time.Ticker
	for {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if check() {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		if ticker == nil {
			ticker = time.NewTicker(interval)
			defer ticker.Stop()
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-ticker.C:
		}
	}
}

// Bootout 卸载 LaunchAgent 并轮询等待退出（超时、上下文取消或 launchctl 异常均返回错误，绝不误判已卸载）。
func Bootout(ctx context.Context, layout paths.Layout) error {
	loaded, _, err := inspectLoaded(ctx, layout)
	if err != nil {
		return err
	}
	if !loaded {
		return nil
	}
	return bootoutLoaded(ctx, layout)
}

func bootoutLoaded(ctx context.Context, layout paths.Layout) error {
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	out, bootErr := exec.CommandContext(c, launchctlBin(layout), "bootout", target(layout)).CombinedOutput()
	cancel()
	if ctx.Err() != nil {
		return ctx.Err()
	}

	done, ctxErr := pollUntil(ctx, bootoutWaitTimeout, 100*time.Millisecond, func() bool {
		loaded, _, err := inspectLoaded(ctx, layout)
		return err == nil && !loaded
	})
	if done {
		return nil
	}
	if ctxErr != nil {
		return ctxErr
	}
	if detail := strings.TrimSpace(string(out)); detail != "" {
		return fmt.Errorf("卸载服务 %s 超时（%s）", layout.ServiceLabel, detail)
	}
	if bootErr != nil {
		return fmt.Errorf("卸载服务 %s 超时：%v", layout.ServiceLabel, bootErr)
	}
	return fmt.Errorf("卸载服务 %s 超时，旧实例仍在加载中", layout.ServiceLabel)
}

// StartOrReload 启动或热重载 mihomo 服务；热重载失败自动回退 bootout + bootstrap（绝不使用 kickstart -k）。
// 返回 reloaded=true 表示走了无中断热重载，false 表示执行了全新冷启动/重启。
func StartOrReload(ctx context.Context, layout paths.Layout, mixedPort, ctrlPort int, secret string) (reloaded bool, err error) {
	symlinkChanged, err := EnsureServiceSymlink(layout)
	if err != nil {
		return false, err
	}

	desiredPlist := RenderPlist(layout)
	plistSame := false
	if cur, err := os.ReadFile(layout.PlistFile); err == nil && string(cur) == desiredPlist {
		plistSame = true
	}

	loaded, pid, err := inspectLoaded(ctx, layout)
	if err != nil {
		return false, err
	}
	if !symlinkChanged && loaded && pid > 0 && plistSame && IsPortListening("127.0.0.1", ctrlPort) {
		if err := HotReload(ctx, ctrlPort, secret, layout.ConfigFile); err == nil {
			return true, nil
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
	}

	// 冷启动或热重载失败回退：bootout → 日志轮转 → 写 plist → bootstrap
	if loaded {
		if err := bootoutLoaded(ctx, layout); err != nil {
			return false, err
		}
	}
	paths.RotateLogIfNeeded(layout.LogFile, paths.MaxLogBytes)
	if err := os.MkdirAll(filepath.Dir(layout.PlistFile), 0755); err != nil {
		return false, err
	}
	if err := paths.AtomicWriteFile(layout.PlistFile, []byte(desiredPlist), 0644); err != nil {
		return false, fmt.Errorf("写入 plist 失败：%w", err)
	}

	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(c, launchctlBin(layout), "bootstrap", domain(), layout.PlistFile).CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("launchctl bootstrap 失败：%v (%s)", err, strings.TrimSpace(string(out)))
	}

	// 先探测廉价的本地端口，双端口在听后再查 launchctl 确认服务 PID 存活（避免热轮询频繁 fork launchctl）
	done, ctxErr := pollUntil(ctx, startReadyTimeout, 100*time.Millisecond, func() bool {
		if !IsPortListening("127.0.0.1", mixedPort) || !IsPortListening("127.0.0.1", ctrlPort) {
			return false
		}
		srvLoaded, srvPID := IsLoaded(ctx, layout)
		return srvLoaded && srvPID > 0
	})
	if done {
		return false, nil
	}
	if ctxErr != nil {
		return false, ctxErr
	}
	srvLoaded, srvPID := IsLoaded(ctx, layout)
	if !srvLoaded || srvPID <= 0 {
		return false, fmt.Errorf("服务已加载但进程未进入运行态（可能端口冲突或启动退出），请运行 mh logs 查看日志")
	}
	return false, fmt.Errorf("服务已启动（PID %d）但端口 %d/%d 超时未就绪，请运行 mh logs 查看日志", srvPID, mixedPort, ctrlPort)
}

// Stop 彻底卸载 LaunchAgent 并删除 plist（开机不再自启，无需维护 launchctl disable 表）。
func Stop(ctx context.Context, layout paths.Layout) error {
	if err := Bootout(ctx, layout); err != nil {
		return err
	}
	if err := os.Remove(layout.PlistFile); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
