package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/adaex/mihomo-cli/internal/config"
	"github.com/adaex/mihomo-cli/internal/overwrite"
	"github.com/adaex/mihomo-cli/internal/paths"
	"github.com/adaex/mihomo-cli/internal/service"
	"github.com/adaex/mihomo-cli/internal/settings"
	"github.com/adaex/mihomo-cli/internal/sub"
)

const (
	lockTimeout       = 15 * time.Second
	autoUpdateTimeout = 10 * time.Second
)

var uiURLs = map[string]string{
	"zash": "https://board.zash.run.place",
	"dash": "https://metacubex.github.io/metacubexd",
	"yacd": "https://yacd.metacubex.one",
}

// App 封装 CLI 入口上下文（便于测试重定向输出与注入信号上下文）。
type App struct {
	Version string
	Ctx     context.Context
	Out     io.Writer
	ErrOut  io.Writer
}

func (a *App) ctx() context.Context {
	if a.Ctx != nil {
		return a.Ctx
	}
	return context.Background()
}

func (a *App) out() io.Writer {
	if a.Out != nil {
		return a.Out
	}
	return os.Stdout
}

func (a *App) errOut() io.Writer {
	if a.ErrOut != nil {
		return a.ErrOut
	}
	return os.Stderr
}

func isHelpArg(args []string) bool {
	return len(args) == 1 && (args[0] == "-h" || args[0] == "--help")
}

// checkNoArgs 统一处理无参子命令的 -h/--help 与多余参数校验。
func (a *App) checkNoArgs(args []string, usage string) (handled bool, rc int) {
	if len(args) == 0 {
		return false, 0
	}
	if isHelpArg(args) {
		fmt.Fprintln(a.out(), usage)
		return true, 0
	}
	fmt.Fprintf(a.errOut(), "错误：多余参数 %v\n", args)
	return true, 2
}

// Run 解析并执行命令行参数，返回进程退出码。
func (a *App) Run(args []string) int {
	if len(args) == 0 {
		a.printHelp()
		return 0
	}

	switch args[0] {
	case "-h", "--help", "help":
		a.printHelp()
		return 0
	case "-v", "--version", "version":
		fmt.Fprintf(a.out(), "mihomo-cli %s\n", a.Version)
		return 0
	}

	layout, err := paths.Resolve()
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}

	ctx := a.ctx()
	switch args[0] {
	case "start":
		return a.cmdStart(ctx, layout, args[1:])
	case "stop":
		return a.cmdStop(ctx, layout, args[1:])
	case "status":
		return a.cmdStatus(ctx, layout, args[1:])
	case "sub":
		return a.cmdSub(ctx, layout, args[1:])
	case "use":
		return a.cmdSubUse(ctx, layout, args[1:])
	case "config":
		return a.cmdConfig(ctx, layout, args[1:])
	case "ow", "overwrite":
		return a.cmdOverwrite(ctx, layout, args[1:])
	case "logs", "log":
		return a.cmdLogs(ctx, layout, args[1:])
	case "ui":
		return a.cmdUI(layout, args[1:])
	case "doctor":
		return a.cmdDoctor(ctx, layout, args[1:])
	default:
		fmt.Fprintf(a.errOut(), "错误：未知子命令 %q（运行 mh --help 查看用法）\n", args[0])
		return 2
	}
}

func (a *App) printHelp() {
	fmt.Fprintf(a.out(), `mihomo-cli (mh) %s — 极简 macOS mihomo 代理托管工具

用法：
  mh start [-s|--skip-update]   生成校验配置并启动/热重载代理服务（设为开机自启）
  mh stop                       停止代理服务并移除 LaunchAgent（取消开机自启）
  mh status [--json]            查看运行状态、内核、当前订阅与覆写生效明细
  mh sub [list|add|rm|update|use]  管理订阅（默认 list）
  mh use <名称>                 切换当前订阅（服务运行时自动热重载）
  mh config [--raw]             构建并校验最终配置（--raw 输出脱敏 YAML）
  mh ow [list|on|off]           管理覆写文件（overwrite*.js / overwrite*.mjs / overwrite*.yaml）
  mh logs [-n <行数>] [-f]      查看或实时跟踪服务日志
  mh ui [zash|dash|yacd]        显示 Web 面板链接与控制器信息
  mh doctor                     全面自检内核、配置、端口、覆写与服务状态
  mh version                    打印版本号
`, a.Version)
}

func (a *App) cmdStart(ctx context.Context, layout paths.Layout, args []string) int {
	skipUpdate := false
	for _, arg := range args {
		switch arg {
		case "-s", "--skip-update":
			skipUpdate = true
		case "-h", "--help":
			fmt.Fprintln(a.out(), "用法：mh start [-s|--skip-update]")
			return 0
		default:
			fmt.Fprintf(a.errOut(), "错误：未知参数 %q\n", arg)
			return 2
		}
	}

	lock, err := paths.AcquireLock(layout.LockFile, lockTimeout)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	defer lock.Release()

	st, err := settings.Load(layout)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	active := st.ActiveSub()
	if active == nil {
		fmt.Fprintln(a.errOut(), "错误：还没有订阅，请先运行 mh sub add <url> [名称]")
		return 1
	}
	mixedPort, _, err := st.GetPorts()
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}

	// 订阅过期或尚未缓存时尝试自动更新（超时自动回退本地缓存）
	cache := settings.LoadCache(layout)
	_, rawErr := os.Stat(layout.SubRawPath(active.Name))
	needDownload := rawErr != nil || (!skipUpdate && settings.NeedsAutoUpdate(cache[active.Name], time.Now()))
	if needDownload {
		if dl, err := sub.Download(ctx, active.URL, mixedPort, autoUpdateTimeout); err == nil {
			if err := sub.SaveDownloaded(layout, active.Name, dl); err != nil {
				if rawErr != nil {
					fmt.Fprintf(a.errOut(), "错误：保存订阅缓存失败：%v\n", err)
					return 1
				}
				fmt.Fprintf(a.errOut(), "警告：保存订阅缓存失败：%v\n", err)
			}
		} else if rawErr != nil {
			fmt.Fprintf(a.errOut(), "错误：首次下载订阅 %q 失败：%v\n", active.Name, err)
			return 1
		} else {
			fmt.Fprintf(a.errOut(), "提示：订阅 %q 自动更新失败（%v），继续使用本地缓存\n", active.Name, err)
		}
	}

	return a.applyConfigAndReload(ctx, layout, st, active, false)
}

func (a *App) applyConfigAndReload(ctx context.Context, layout paths.Layout, st *settings.Settings, active *settings.Subscription, onlyIfRunning bool) int {
	mixedPort, ctrlPort, err := st.GetPorts()
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	if onlyIfRunning {
		if loaded, pid := service.IsLoaded(ctx, layout); !loaded || pid <= 0 {
			return 0
		}
	}

	raw, err := sub.ReadRaw(layout, active.Name)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}

	built, err := config.Build(ctx, layout, st, raw, overwrite.Scope{SubName: active.Name, SubURL: active.URL})
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	for _, w := range built.Report.Warnings {
		fmt.Fprintf(a.errOut(), "警告：%s\n", w)
	}

	if err := layout.EnsureDirs(); err != nil {
		fmt.Fprintf(a.errOut(), "错误：初始化数据目录失败：%v\n", err)
		return 1
	}
	if err := config.ValidateWithKernel(ctx, layout, built.YAML); err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	if err := paths.AtomicWriteFile(layout.ConfigFile, []byte(built.YAML), 0600); err != nil {
		fmt.Fprintf(a.errOut(), "错误：写入运行配置失败：%v\n", err)
		return 1
	}

	reloaded, err := service.StartOrReload(ctx, layout, mixedPort, ctrlPort, st.ControllerSecret)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	verb := "已启动"
	if reloaded {
		verb = "已热重载"
	}
	fmt.Fprintf(a.out(), "✓ mihomo %s（订阅：%s，%d 组 / %d 节点，代理：http://127.0.0.1:%d）\n",
		verb, active.Name, built.ProxyGroups, built.Proxies, mixedPort)
	return 0
}

func (a *App) cmdStop(ctx context.Context, layout paths.Layout, args []string) int {
	if handled, rc := a.checkNoArgs(args, "用法：mh stop"); handled {
		return rc
	}

	lock, err := paths.AcquireLock(layout.LockFile, lockTimeout)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	defer lock.Release()

	if err := service.Stop(ctx, layout); err != nil {
		fmt.Fprintf(a.errOut(), "错误：停止服务失败：%v\n", err)
		return 1
	}
	fmt.Fprintf(a.out(), "✓ 已停止 %s 并移除开机自启\n", layout.ServiceLabel)
	return 0
}

func (a *App) cmdStatus(ctx context.Context, layout paths.Layout, args []string) int {
	asJSON := false
	for _, arg := range args {
		switch arg {
		case "--json":
			asJSON = true
		case "-h", "--help":
			fmt.Fprintln(a.out(), "用法：mh status [--json]")
			return 0
		default:
			fmt.Fprintf(a.errOut(), "错误：未知参数 %q\n", arg)
			return 2
		}
	}

	st, stErr := settings.Load(layout)
	mixedPort, ctrlPort := settings.DefaultMixedPort, settings.DefaultControllerPort
	if stErr == nil {
		if mp, cp, err := st.GetPorts(); err == nil {
			mixedPort, ctrlPort = mp, cp
		}
	}
	active := st.ActiveSub()
	cache := settings.LoadCache(layout)

	var (
		state                                     service.State
		owApplied, owIneligible, owDisabled, owErrors []string
		owPending                                 int
		wg                                        sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		state = service.GetState(ctx, layout, mixedPort, ctrlPort)
	}()
	go func() {
		defer wg.Done()
		// 评估覆写状态（包括 JS 脚本实际 applied 精确命中态，与 Build 共享预处理流程）
		owApplied, owIneligible, owDisabled, owErrors, owPending = evaluateStatusOverwrites(ctx, layout, st, active)
	}()
	wg.Wait()

	if asJSON {
		outObj := map[string]any{
			"running":        state.Running,
			"loaded":         state.Loaded,
			"pid":            state.PID,
			"service_label":  layout.ServiceLabel,
			"kernel_bin":     layout.MihomoBin,
			"kernel_version": state.KernelVersion,
			"ports":          map[string]int{"mixed": mixedPort, "controller": ctrlPort},
			"active_sub":     "",
			"overwrite": map[string]any{
				"enabled":    st.IsOverwriteEnabled(),
				"applied":    owApplied,
				"ineligible": owIneligible,
				"disabled":   owDisabled,
				"errors":     owErrors,
			},
			"log_file": layout.LogFile,
		}
		if stErr != nil {
			outObj["settings_error"] = stErr.Error()
		}
		if active != nil {
			outObj["active_sub"] = active.Name
		}
		data, _ := json.MarshalIndent(outObj, "", "  ")
		fmt.Fprintln(a.out(), string(data))
		return 0
	}

	if stErr != nil {
		fmt.Fprintf(a.errOut(), "警告：settings.json 异常：%v\n", stErr)
	}
	statusText := "已停止"
	if state.Running {
		statusText = fmt.Sprintf("运行中（PID %d，%s）", state.PID, layout.ServiceLabel)
	} else if state.MixedReady || state.CtrlReady {
		statusText = "已停止（检测到端口被其他进程占用）"
	}
	fmt.Fprintf(a.out(), "服务：%s\n", statusText)
	if state.KernelVersion != "" {
		fmt.Fprintf(a.out(), "内核：%s（%s）\n", state.KernelVersion, layout.MihomoBin)
	} else {
		fmt.Fprintf(a.out(), "内核：未找到（%s）\n", layout.MihomoBin)
	}
	fmt.Fprintf(a.out(), "端口：代理 127.0.0.1:%d（%s），控制器 127.0.0.1:%d（%s）\n",
		mixedPort, readyLabel(state.MixedReady), ctrlPort, readyLabel(state.CtrlReady))

	if active != nil {
		line := active.Name
		if ce, ok := cache[active.Name]; ok {
			if traffic := sub.FormatTraffic(ce); traffic != "" {
				line += "（" + traffic + "）"
			}
		}
		fmt.Fprintf(a.out(), "订阅：%s\n", line)
	} else {
		fmt.Fprintln(a.out(), "订阅：无")
	}

	if !st.IsOverwriteEnabled() {
		fmt.Fprintln(a.out(), "覆写：已关闭")
	} else {
		var parts []string
		if len(owApplied) > 0 {
			short := make([]string, len(owApplied))
			for i, n := range owApplied {
				short[i] = overwrite.ShortName(n)
			}
			parts = append(parts, strings.Join(short, ", "))
		}
		if owPending > 0 {
			parts = append(parts, fmt.Sprintf("%d 个待评估（缺少有效订阅缓存）", owPending))
		}
		if len(owIneligible) > 0 {
			parts = append(parts, fmt.Sprintf("%d 个不适用", len(owIneligible)))
		}
		if len(owDisabled) > 0 {
			parts = append(parts, fmt.Sprintf("%d 个已禁用", len(owDisabled)))
		}
		if len(owErrors) > 0 {
			parts = append(parts, fmt.Sprintf("%d 个错误", len(owErrors)))
		}
		if len(parts) == 0 {
			fmt.Fprintln(a.out(), "覆写：已启用（无覆写文件）")
		} else {
			fmt.Fprintf(a.out(), "覆写：已启用（%s）\n", strings.Join(parts, "，"))
		}
	}
	fmt.Fprintf(a.out(), "日志：%s\n", layout.LogFile)
	return 0
}

func readyLabel(ok bool) string {
	if ok {
		return "在听"
	}
	return "未听"
}

func evaluateStatusOverwrites(ctx context.Context, layout paths.Layout, st *settings.Settings, active *settings.Subscription) (applied, ineligible, disabled, errs []string, pending int) {
	applied = []string{}
	ineligible = []string{}
	disabled = []string{}
	errs = []string{}

	loaded := overwrite.LoadAll(layout.RootDir)
	for _, b := range loaded.Broken {
		errs = append(errs, b.Name+": "+b.Message)
	}
	if !st.IsOverwriteEnabled() {
		return applied, ineligible, disabled, errs, 0
	}
	if active != nil {
		if raw, err := sub.ReadRaw(layout, active.Name); err == nil {
			rep, err := config.EvaluateOverwrites(ctx, layout, raw, loaded, overwrite.Scope{SubName: active.Name, SubURL: active.URL})
			if err != nil {
				errs = append(errs, err.Error())
				return applied, ineligible, disabled, errs, 0
			}
			applied = append(applied, rep.Applied...)
			ineligible = append(ineligible, rep.Ineligible...)
			disabled = append(disabled, rep.Disabled...)
			return applied, ineligible, disabled, errs, 0
		}
	}
	for _, e := range loaded.OK {
		if !e.Enabled {
			disabled = append(disabled, e.Name)
		} else {
			pending++
		}
	}
	return applied, ineligible, disabled, errs, pending
}

func (a *App) cmdSub(ctx context.Context, layout paths.Layout, args []string) int {
	if len(args) == 0 {
		return a.cmdSubList(layout, nil)
	}
	switch args[0] {
	case "list", "ls":
		return a.cmdSubList(layout, args[1:])
	case "-h", "--help":
		fmt.Fprint(a.out(), `用法：
  mh sub [list]              列出所有订阅
  mh sub add <url> [名称]    添加并下载订阅
  mh sub rm <名称>           删除订阅及本地缓存
  mh sub update [名称|--all] 更新订阅（默认当前订阅）
  mh sub use <名称>          切换当前订阅（等同 mh use <名称>）
`)
		return 0
	case "add":
		return a.cmdSubAdd(ctx, layout, args[1:])
	case "rm", "remove", "del":
		return a.cmdSubRm(ctx, layout, args[1:])
	case "update", "up":
		return a.cmdSubUpdate(ctx, layout, args[1:])
	case "use":
		return a.cmdSubUse(ctx, layout, args[1:])
	default:
		fmt.Fprintf(a.errOut(), "错误：未知 sub 子命令 %q\n", args[0])
		return 2
	}
}

func (a *App) cmdSubList(layout paths.Layout, args []string) int {
	if handled, rc := a.checkNoArgs(args, "用法：mh sub [list]"); handled {
		return rc
	}
	st, err := settings.Load(layout)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	if len(st.Subscriptions) == 0 {
		fmt.Fprintln(a.out(), "暂无订阅，运行 mh sub add <url> [名称] 添加")
		return 0
	}
	active := st.ActiveSub()
	cache := settings.LoadCache(layout)
	for _, s := range st.Subscriptions {
		mark := " "
		if active != nil && active.Name == s.Name {
			mark = "*"
		}
		meta := sub.MaskURL(s.URL)
		if ce, ok := cache[s.Name]; ok {
			if t := sub.FormatTraffic(ce); t != "" {
				meta = t
			}
		}
		fmt.Fprintf(a.out(), "%s %-14s %s\n", mark, s.Name, meta)
	}
	return 0
}

func (a *App) cmdSubAdd(ctx context.Context, layout paths.Layout, args []string) int {
	if isHelpArg(args) {
		fmt.Fprintln(a.out(), "用法：mh sub add <url> [名称]")
		return 0
	}
	if len(args) < 1 || len(args) > 2 {
		fmt.Fprintln(a.errOut(), "用法：mh sub add <url> [名称]")
		return 2
	}
	cleanURL, err := sub.ValidateURL(args[0])
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 2
	}
	name := sub.DeriveName(cleanURL)
	if len(args) == 2 {
		name = strings.TrimSpace(args[1])
	}
	if !settings.IsSafeSubName(name) {
		fmt.Fprintf(a.errOut(), "错误：订阅名 %q 非法（仅允许字母/数字/点/下划线/短横线，最长 64 字符）\n", name)
		return 2
	}

	lock, err := paths.AcquireLock(layout.LockFile, lockTimeout)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	defer lock.Release()

	st, err := settings.Load(layout)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	for _, exist := range st.Subscriptions {
		if strings.EqualFold(exist.Name, name) {
			fmt.Fprintf(a.errOut(), "错误：订阅 %q 已存在\n", exist.Name)
			return 1
		}
	}

	mixedPort, _, _ := st.GetPorts()
	dl, err := sub.Download(ctx, cleanURL, mixedPort, 0)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：下载订阅失败：%v\n", err)
		return 1
	}
	if err := sub.SaveDownloaded(layout, name, dl); err != nil {
		fmt.Fprintf(a.errOut(), "错误：保存订阅缓存失败：%v\n", err)
		return 1
	}

	st.Subscriptions = append(st.Subscriptions, settings.Subscription{Name: name, URL: cleanURL})
	if st.ActiveSubscription == "" {
		st.ActiveSubscription = name
	}
	if err := settings.Save(layout, st); err != nil {
		// settings.json 写盘失败时清理刚写入的孤立订阅缓存
		_, _ = sub.RemoveCache(layout, name)
		fmt.Fprintf(a.errOut(), "错误：写入 settings.json 失败：%v\n", err)
		return 1
	}
	fmt.Fprintf(a.out(), "✓ 已添加订阅：%s（%s）\n", name, sub.MaskURL(cleanURL))
	return 0
}

func (a *App) cmdSubRm(ctx context.Context, layout paths.Layout, args []string) int {
	if isHelpArg(args) {
		fmt.Fprintln(a.out(), "用法：mh sub rm <名称>")
		return 0
	}
	if len(args) != 1 {
		fmt.Fprintln(a.errOut(), "用法：mh sub rm <名称>")
		return 2
	}
	lock, err := paths.AcquireLock(layout.LockFile, lockTimeout)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	defer lock.Release()

	st, err := settings.Load(layout)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	target, err := settings.ResolveSub(st.Subscriptions, args[0])
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}

	prevActive := st.ActiveSub()
	removedActive := prevActive != nil && prevActive.Name == target.Name

	var next []settings.Subscription
	for _, s := range st.Subscriptions {
		if s.Name != target.Name {
			next = append(next, s)
		}
	}
	st.Subscriptions = next
	if removedActive {
		if len(next) > 0 {
			st.ActiveSubscription = next[0].Name
		} else {
			st.ActiveSubscription = ""
		}
	}
	if err := settings.Save(layout, st); err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	rawErr, cacheErr := sub.RemoveCache(layout, target.Name)
	if rawErr != nil {
		fmt.Fprintf(a.errOut(), "警告：删除订阅缓存文件失败：%v\n", rawErr)
	}
	if cacheErr != nil {
		fmt.Fprintf(a.errOut(), "警告：更新订阅缓存索引失败：%v\n", cacheErr)
	}

	fmt.Fprintf(a.out(), "✓ 已删除订阅：%s\n", target.Name)
	if removedActive && len(next) > 0 {
		fmt.Fprintf(a.out(), "当前订阅已切换为：%s\n", next[0].Name)
		return a.applyConfigAndReload(ctx, layout, st, &next[0], true)
	}
	return 0
}

func (a *App) cmdSubUse(ctx context.Context, layout paths.Layout, args []string) int {
	if isHelpArg(args) {
		fmt.Fprintln(a.out(), "用法：mh use <名称>")
		return 0
	}
	if len(args) != 1 {
		fmt.Fprintln(a.errOut(), "用法：mh use <名称>")
		return 2
	}
	lock, err := paths.AcquireLock(layout.LockFile, lockTimeout)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	defer lock.Release()

	st, err := settings.Load(layout)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	target, err := settings.ResolveSub(st.Subscriptions, args[0])
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	st.ActiveSubscription = target.Name
	if err := settings.Save(layout, st); err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	fmt.Fprintf(a.out(), "✓ 当前订阅已切换为：%s\n", target.Name)
	return a.applyConfigAndReload(ctx, layout, st, target, true)
}

func (a *App) cmdSubUpdate(ctx context.Context, layout paths.Layout, args []string) int {
	all := false
	pattern := ""
	for _, arg := range args {
		switch arg {
		case "--all", "-a":
			all = true
		case "-h", "--help":
			fmt.Fprintln(a.out(), "用法：mh sub update [名称|--all]")
			return 0
		default:
			if strings.HasPrefix(arg, "-") {
				fmt.Fprintf(a.errOut(), "错误：未知参数 %q\n", arg)
				return 2
			}
			if pattern != "" {
				fmt.Fprintln(a.errOut(), "用法：mh sub update [名称|--all]")
				return 2
			}
			pattern = arg
		}
	}
	if all && pattern != "" {
		fmt.Fprintln(a.errOut(), "错误：--all 不能与订阅名称同时指定")
		return 2
	}

	lock, err := paths.AcquireLock(layout.LockFile, lockTimeout)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	defer lock.Release()

	st, err := settings.Load(layout)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	if len(st.Subscriptions) == 0 {
		fmt.Fprintln(a.errOut(), "错误：暂无订阅")
		return 1
	}

	var targets []settings.Subscription
	switch {
	case all:
		targets = st.Subscriptions
	case pattern != "":
		t, err := settings.ResolveSub(st.Subscriptions, pattern)
		if err != nil {
			fmt.Fprintf(a.errOut(), "错误：%v\n", err)
			return 1
		}
		targets = []settings.Subscription{*t}
	default:
		targets = []settings.Subscription{*st.ActiveSub()}
	}

	mixedPort, _, _ := st.GetPorts()
	active := st.ActiveSub()
	failed := 0
	updatedActive := false

	for _, t := range targets {
		dl, err := sub.Download(ctx, t.URL, mixedPort, 0)
		if err != nil {
			fmt.Fprintf(a.errOut(), "✗ 更新 %s 失败：%v\n", t.Name, err)
			failed++
			continue
		}
		if err := sub.SaveDownloaded(layout, t.Name, dl); err != nil {
			fmt.Fprintf(a.errOut(), "✗ 保存 %s 缓存失败：%v\n", t.Name, err)
			failed++
			continue
		}
		via := ""
		if dl.ViaProxy {
			via = "（经本机代理）"
		}
		fmt.Fprintf(a.out(), "✓ 已更新 %s%s\n", t.Name, via)
		if active != nil && active.Name == t.Name {
			updatedActive = true
		}
	}

	if updatedActive && active != nil {
		if rc := a.applyConfigAndReload(ctx, layout, st, active, true); rc != 0 {
			return rc
		}
	}
	if failed > 0 {
		return 1
	}
	return 0
}

func (a *App) cmdConfig(ctx context.Context, layout paths.Layout, args []string) int {
	rawOut := false
	for _, arg := range args {
		switch arg {
		case "--raw":
			rawOut = true
		case "-h", "--help":
			fmt.Fprintln(a.out(), "用法：mh config [--raw]")
			return 0
		default:
			fmt.Fprintf(a.errOut(), "错误：未知参数 %q\n", arg)
			return 2
		}
	}

	st, err := settings.Load(layout)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	active := st.ActiveSub()
	if active == nil {
		fmt.Fprintln(a.errOut(), "错误：暂无订阅")
		return 1
	}
	raw, err := sub.ReadRaw(layout, active.Name)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	built, err := config.Build(ctx, layout, st, raw, overwrite.Scope{SubName: active.Name, SubURL: active.URL})
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	for _, w := range built.Report.Warnings {
		fmt.Fprintf(a.errOut(), "警告：%s\n", w)
	}
	if err := config.ValidateWithKernel(ctx, layout, built.YAML); err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}

	if rawOut {
		dumped, err := config.DumpYAML(config.RedactConfig(built.Config))
		if err != nil {
			fmt.Fprintf(a.errOut(), "错误：脱敏序列化配置失败：%v\n", err)
			return 1
		}
		fmt.Fprint(a.out(), dumped)
		return 0
	}

	fmt.Fprintf(a.out(), "✓ 配置校验通过（订阅：%s）\n", active.Name)
	fmt.Fprintf(a.out(), "  节点：%d，代理组：%d，规则：%d\n", built.Proxies, built.ProxyGroups, built.Rules)
	if len(built.Report.Applied) > 0 {
		fmt.Fprintf(a.out(), "  生效覆写：%s\n", strings.Join(built.Report.Applied, ", "))
	}
	if len(built.Report.Ineligible) > 0 {
		fmt.Fprintf(a.out(), "  不适用覆写：%s\n", strings.Join(built.Report.Ineligible, ", "))
	}
	if len(built.Report.Disabled) > 0 {
		fmt.Fprintf(a.out(), "  已禁用覆写：%s\n", strings.Join(built.Report.Disabled, ", "))
	}
	return 0
}

func (a *App) cmdOverwrite(ctx context.Context, layout paths.Layout, args []string) int {
	if len(args) == 0 || args[0] == "list" || args[0] == "ls" {
		if len(args) > 1 {
			if handled, rc := a.checkNoArgs(args[1:], "用法：mh ow [list|on|off]"); handled {
				return rc
			}
		}
		st, stErr := settings.Load(layout)
		if stErr != nil {
			fmt.Fprintf(a.errOut(), "警告：settings.json 异常：%v\n", stErr)
		}
		loaded := overwrite.LoadAll(layout.RootDir)
		state := "已启用"
		if !st.IsOverwriteEnabled() {
			state = "已关闭"
		}
		fmt.Fprintf(a.out(), "覆写状态：%s（目录：%s）\n", state, layout.RootDir)
		if len(loaded.OK) == 0 && len(loaded.Broken) == 0 {
			fmt.Fprintln(a.out(), "  （暂无覆写文件，支持 overwrite*.js / overwrite*.mjs 与 overwrite*.yaml）")
		}
		for _, e := range loaded.OK {
			var tags []string
			tags = append(tags, e.Kind)
			if !e.Enabled {
				tags = append(tags, "已禁用")
			}
			fmt.Fprintf(a.out(), "  ✓ %-24s [%s]\n", e.Name, strings.Join(tags, ", "))
		}
		for _, b := range loaded.Broken {
			fmt.Fprintf(a.out(), "  ✗ %-24s %s\n", b.Name, b.Message)
		}
		for _, t := range loaded.Typos {
			fmt.Fprintf(a.out(), "  ! %-24s 不会被加载（文件名拼写或扩展名近失）\n", t)
		}
		return 0
	}

	switch args[0] {
	case "on", "off":
		if handled, rc := a.checkNoArgs(args[1:], "用法：mh ow [list|on|off]"); handled {
			return rc
		}
		lock, err := paths.AcquireLock(layout.LockFile, lockTimeout)
		if err != nil {
			fmt.Fprintf(a.errOut(), "错误：%v\n", err)
			return 1
		}
		defer lock.Release()

		st, err := settings.Load(layout)
		if err != nil {
			fmt.Fprintf(a.errOut(), "错误：%v\n", err)
			return 1
		}
		want := args[0] == "on"
		st.OverwriteEnabled = &want
		if err := settings.Save(layout, st); err != nil {
			fmt.Fprintf(a.errOut(), "错误：%v\n", err)
			return 1
		}
		if want {
			fmt.Fprintln(a.out(), "✓ 已启用覆写")
		} else {
			fmt.Fprintln(a.out(), "✓ 已关闭覆写")
		}
		if active := st.ActiveSub(); active != nil {
			return a.applyConfigAndReload(ctx, layout, st, active, true)
		}
		return 0
	case "-h", "--help":
		fmt.Fprintln(a.out(), "用法：mh ow [list|on|off]")
		return 0
	default:
		fmt.Fprintf(a.errOut(), "错误：未知 ow 子命令 %q\n", args[0])
		return 2
	}
}

func (a *App) cmdLogs(ctx context.Context, layout paths.Layout, args []string) int {
	lines := 50
	follow := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-f", "--follow":
			follow = true
		case "-n", "--lines":
			if i+1 >= len(args) {
				fmt.Fprintln(a.errOut(), "用法：mh logs [-n <行数>] [-f]")
				return 2
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n <= 0 {
				fmt.Fprintf(a.errOut(), "错误：非法行数 %q\n", args[i])
				return 2
			}
			lines = n
		case "-h", "--help":
			fmt.Fprintln(a.out(), "用法：mh logs [-n <行数>] [-f]")
			return 0
		default:
			fmt.Fprintf(a.errOut(), "错误：未知参数 %q\n", args[i])
			return 2
		}
	}

	if _, err := os.Stat(layout.LogFile); err != nil {
		fmt.Fprintf(a.errOut(), "暂无日志文件：%s\n", layout.LogFile)
		return 1
	}

	if follow {
		cmd := exec.CommandContext(ctx, "/usr/bin/tail", "-n", strconv.Itoa(lines), "-F", layout.LogFile)
		cmd.Stdout = a.out()
		cmd.Stderr = a.errOut()
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return 0
			}
			return 1
		}
		return 0
	}

	f, err := os.Open(layout.LogFile)
	if err != nil {
		fmt.Fprintf(a.errOut(), "错误：%v\n", err)
		return 1
	}
	defer f.Close()

	ring := make([]string, lines)
	idx := 0
	total := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		ring[idx] = sc.Text()
		idx = (idx + 1) % lines
		total++
	}
	if err := sc.Err(); err != nil {
		fmt.Fprintf(a.errOut(), "错误：读取日志失败：%v\n", err)
		return 1
	}
	start := 0
	count := total
	if total > lines {
		start = idx
		count = lines
	}
	for i := 0; i < count; i++ {
		fmt.Fprintln(a.out(), ring[(start+i)%lines])
	}
	return 0
}

func (a *App) cmdUI(layout paths.Layout, args []string) int {
	if isHelpArg(args) {
		fmt.Fprintln(a.out(), "用法：mh ui [zash|dash|yacd]")
		return 0
	}
	name := "zash"
	if len(args) == 1 {
		name = strings.ToLower(args[0])
	} else if len(args) > 1 {
		fmt.Fprintln(a.errOut(), "用法：mh ui [zash|dash|yacd]")
		return 2
	}
	u, ok := uiURLs[name]
	if !ok {
		fmt.Fprintf(a.errOut(), "错误：未知面板 %q（支持 zash / dash / yacd）\n", name)
		return 2
	}

	st, stErr := settings.Load(layout)
	if stErr != nil {
		fmt.Fprintf(a.errOut(), "警告：settings.json 异常：%v\n", stErr)
	}
	_, ctrlPort, err := st.GetPorts()
	if err != nil {
		ctrlPort = settings.DefaultControllerPort
	}
	fmt.Fprintf(a.out(), "面板（%s）：%s\n", name, u)
	fmt.Fprintf(a.out(), "控制器：http://127.0.0.1:%d\n", ctrlPort)
	if st.ControllerSecret != "" {
		fmt.Fprintf(a.out(), "密钥：已配置（见 %s）\n", layout.SettingsFile)
	}
	return 0
}

func (a *App) cmdDoctor(ctx context.Context, layout paths.Layout, args []string) int {
	if handled, rc := a.checkNoArgs(args, "用法：mh doctor"); handled {
		return rc
	}

	okCount, failCount := 0, 0
	pass := func(msg string) {
		okCount++
		fmt.Fprintf(a.out(), "  ✓ %s\n", msg)
	}
	fail := func(msg string) {
		failCount++
		fmt.Fprintf(a.out(), "  ✗ %s\n", msg)
	}
	warn := func(msg string) {
		fmt.Fprintf(a.out(), "  ! %s\n", msg)
	}

	// 先加载本地配置、端口与覆写清单，再并发执行三类外部子进程探测，主协程仍按固定顺序汇报。
	mixedPort, ctrlPort := settings.DefaultMixedPort, settings.DefaultControllerPort
	st, stErr := settings.Load(layout)
	var portsErr error
	if stErr == nil {
		if mp, cp, err := st.GetPorts(); err != nil {
			portsErr = err
		} else {
			mixedPort, ctrlPort = mp, cp
		}
	}
	loaded := overwrite.LoadAll(layout.RootDir)
	bunBin := ""
	if loaded.HasScript() {
		bunBin = layout.ResolveBunBin()
		if bunBin != "" {
			layout.BunBin = bunBin
		}
	}
	var active *settings.Subscription
	if stErr == nil {
		active = st.ActiveSub()
	}

	var (
		kernelVer   string
		state       service.State
		built       *config.BuildResult
		rawErr      error
		buildErr    error
		validateErr error
		wg          sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		kernelVer = service.KernelVersion(ctx, layout.MihomoBin)
	}()
	go func() {
		defer wg.Done()
		state = service.GetRuntimeState(ctx, layout, mixedPort, ctrlPort)
	}()
	if active != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var raw []byte
			raw, rawErr = sub.ReadRaw(layout, active.Name)
			if rawErr != nil {
				return
			}
			built, buildErr = config.BuildWithLoaded(ctx, layout, st, raw, overwrite.Scope{SubName: active.Name, SubURL: active.URL}, &loaded)
			if buildErr != nil {
				return
			}
			validateErr = config.ValidateWithKernel(ctx, layout, built.YAML)
		}()
	}
	wg.Wait()

	// 1. 内核检查
	if kernelVer != "" {
		pass(fmt.Sprintf("内核就绪：%s（%s）", kernelVer, layout.MihomoBin))
	} else {
		fail(fmt.Sprintf("未找到可用 mihomo 内核（%s），请运行 brew install mihomo", layout.MihomoBin))
	}

	// 2. settings & 端口
	if stErr != nil {
		fail(fmt.Sprintf("settings.json 异常：%v", stErr))
	} else {
		pass("settings.json 合法")
		if portsErr != nil {
			fail(fmt.Sprintf("端口配置非法：%v", portsErr))
		} else {
			pass(fmt.Sprintf("端口配置合法（mixed=%d, controller=%d）", mixedPort, ctrlPort))
		}
	}

	// 3. 覆写与配置真校验
	owEnabled := st.IsOverwriteEnabled()
	for _, b := range loaded.Broken {
		if owEnabled {
			fail(fmt.Sprintf("覆写文件损坏：%s（%s）", b.Name, b.Message))
		} else {
			warn(fmt.Sprintf("覆写文件损坏（当前覆写已关闭）：%s（%s）", b.Name, b.Message))
		}
	}
	for _, t := range loaded.Typos {
		warn(fmt.Sprintf("覆写文件名近失不会被加载：%s（合法：overwrite.yaml / overwrite.*.yaml / overwrite*.js / overwrite*.mjs）", t))
	}
	if loaded.HasScript() {
		if bunBin != "" && paths.IsExecutableFile(bunBin) {
			pass(fmt.Sprintf("JS 覆写运行时就绪：%s", bunBin))
		} else if owEnabled {
			fail("存在 JS 覆写脚本但未找到 bun 运行时，请运行 brew install bun")
		} else {
			warn("存在 JS 覆写脚本且未找到 bun 运行时（当前覆写已关闭；启用前请运行 brew install bun）")
		}
	}
	if stErr == nil {
		switch {
		case active == nil:
			warn("尚未配置任何订阅")
		case rawErr != nil:
			fail(fmt.Sprintf("订阅 %s 缓存缺失：%v", active.Name, rawErr))
		case buildErr != nil:
			fail(fmt.Sprintf("配置合成失败：%v", buildErr))
		case validateErr != nil:
			fail(fmt.Sprintf("mihomo -t 校验失败：%v", validateErr))
		default:
			pass(fmt.Sprintf("配置合成与内核校验通过（%s：%d 组 / %d 节点 / %d 规则）", active.Name, built.ProxyGroups, built.Proxies, built.Rules))
		}
	}

	// 4. 服务状态、端口监听与旧版 LaunchAgent 残留提示（内核版本已在步骤 1 检查，此处不重复拉起 mihomo -v）
	if state.Running {
		if state.MixedReady && state.CtrlReady {
			pass(fmt.Sprintf("服务运行中（%s，PID %d，端口 %d/%d 在听）", layout.ServiceLabel, state.PID, mixedPort, ctrlPort))
		} else {
			fail(fmt.Sprintf("服务进程存在（%s，PID %d）但端口未完全就绪（mixed=%s, controller=%s）",
				layout.ServiceLabel, state.PID, readyLabel(state.MixedReady), readyLabel(state.CtrlReady)))
		}
	} else {
		warn("服务当前未运行（按需执行 mh start）")
		if state.MixedReady || state.CtrlReady {
			warn(fmt.Sprintf("服务未运行但目标端口已有进程监听（mixed=%s, controller=%s），启动前请排查端口占用",
				readyLabel(state.MixedReady), readyLabel(state.CtrlReady)))
		}
	}
	if st, err := os.Stat(layout.LogFile); err == nil && st.Size() > 10*1024*1024 {
		warn(fmt.Sprintf("日志文件较大（%.1f MiB：%s），可运行 mh stop && mh start 触发轮转",
			float64(st.Size())/(1024*1024), layout.LogFile))
	}
	legacyPlist := filepath.Join(layout.LaunchAgentDir, "com.mihomo-cli.daemon.plist")
	if _, err := os.Stat(legacyPlist); err == nil {
		warn(fmt.Sprintf("检测到旧版 LaunchAgent 残留：%s（请 bootout 后删除）", legacyPlist))
	}

	fmt.Fprintf(a.out(), "\n汇总：%d 项通过，%d 项失败\n", okCount, failCount)
	if failCount > 0 {
		return 1
	}
	return 0
}
