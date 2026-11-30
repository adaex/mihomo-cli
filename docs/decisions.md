# 架构决策与实测边界

统一记录两类现行内容：**跨模块架构决策**（按 D 编号索引，记录背景、决策、拒绝的替代方案与后果）与**外部平台实测结论、已知边界及未采纳方案**。版本演进留在 `CHANGELOG.md` 与 git，不在此重述。

## 架构决策

### D1 服务是用户级 LaunchAgent，不提供 root 安装

服务使用用户域（`gui/<uid>`）LaunchAgent，正常 `install`/`start`/`stop`/`uninstall` 全程免密；清理 root 属主的 TUN 残留是独立的按需 `sudo` 路径。拒绝 root LaunchDaemon（`system` 域）：每次启停都要输密码，且 Apple DTS 明确本地网络隐私豁免取决于「以 root 运行」而非「身为 daemon」；`127.0.0.1` 回环地址本就不触发本地网络限制。

后果：CLI 全程以普通用户运行，`index.ts` 的 root 守卫直接拒绝外层 `sudo`（不做读 `SUDO_UID` 静默回落用户域）。

### D2 写命令采用全局命令级互斥锁 + PID 存活回收，不维护细粒度锁外交错状态机

单人桌面 CLI 的核心并发风险是「多终端同时执行写操作导致中间态交错」。过去采用 4 把同步细粒度锁 + 锁外异步阶段 + `service-stop-epoch` 单调计数状态机 + 锁内 `3×3s` 预算，虽允许部分交错后中止，但引入大量跨模块状态与难以彻底闭合的锁外残余窗口。

现决策：
1. **命令级异步可重入锁**（`PATHS.commandLock`，`withCommandLock`）：所有修改运行态或受管数据的写命令在分发出口全程持锁，只读命令（`status`/`config`/`logs`/`doctor`/`ow` 列表/`sub` 列表/`dir`/`ui`/`help`/`version`）不加锁、随时零阻塞并发执行。
2. **原子建锁与 `ESRCH` 秒级回收**：锁文件通过同目录临时文件 + `fs.linkSync` 原子写入 `${pid}\n${token}`，消除半写空锁窗口；另一写命令遇锁时检查持锁 PID 存活态——进程已退出或被 `SIGKILL`（`ESRCH`）则立即自动回收，进程仍存活则短等 1s 后报 `操作冲突` 并给出持锁 PID，慢下载或慢 `sudo` 期间绝不按时间盲目强夺活进程的锁。
3. **底层数据文件同步锁**（`settingsLock`、`subscriptionCacheLock`）：保留供 `settings.json` 与 `cache.json` 的毫秒级同步读-改-写使用，保障模块独立调用时的原子性。所有锁均位于数据根目录（`USER_DATA_DIR`），不被子目录 `rmrf` 波及。

### D5 入站端口与整个控制面是系统锁定项，订阅与覆写不可设置

远端订阅是不可信输入。锁定清单（`constants.ts` 的 `LOCKED_CONFIG_KEYS`）按「能否开监听或改变监听暴露面」划分，覆盖上游 `config.Inbound` 字段与 `updateListeners()` 消费集：端口段、`external-controller` 全家桶、独立入站服务端（`tuic-server`/`ss-config`/`vmess-config`，不经 `genAddr`、不受 `allow-lan` 约束）、通用入站（`listeners`/`tunnels`）以及局域网与鉴权段（`allow-lan`/`bind-address`/`authentication`/`skip-auth-prefixes`/`lan-*-ips`）。实际剥除执行集为 `EFFECTIVELY_LOCKED_KEYS`（快照表 + `tls`）。

后果：`mixed-port`、`external-controller` 与恒为 `false` 的 `allow-lan` 由 `buildConfig` 的 `systemConfig` 最后注入，不放入可被覆盖的 `BASE_CONFIG`；剥除对订阅与覆写一视同仁，告警仅针对生效的覆写文件/脚本；完整性由 `config-inbound-snapshot.spec.ts` 快照兜底，内核大版本升级时对照上游 `Meta` 分支源码人工刷新。

### D6 配置解析只走 YAML 解析器，并统一剥除 `__proto__`

YAML 1.2 是 JSON 的超集，标准 JSON 直接由 `yaml.load` 解析（统一带 `maxAliases = 200`）；拒绝 `JSON.parse` 回退以免静默吞掉重复键坏数据。解析后统一经 `assertConfigGraphSafe` 检查循环引用与 200 层最大嵌套深度，并在订阅解析出口递归剥除任何 own `__proto__` 键（覆写侧在加载期和合并期显式报错拒绝 `__proto__`）。

### D7 覆写加载双路径：合并路径硬失败，诊断路径旁路

合并路径（`loadOverwriteFile`，供 `start`/`config`/`doctor`）遇任何加载错误即抛 `CliError` 硬失败，防止坏覆写静默不生效；诊断路径（`listOverwriteFile`，供 `ow`/`status`）将损坏文件放入 `broken` 原样展示。两条路径共用底层 `readOverwriteFiles()`，文件级操作符与元数据校验在加载阶段一次完成。

### D8 内核更新与订阅下载的代理及来源边界

- **内核更新**：GitHub API 版本查询绝不经过第三方镜像；内核产物（无官方 checksums）在套镜像前经 `assertTrustedAssetUrl` 钉死 GitHub 官方 HTTPS 主机，下载后做大小对账与执行自检。镜像选择不持久化，仅在显式 `--mirror` 时单次生效。
- **全仓 HTTP 传输统一走 `curl-spawn.ts`**：连通性探测、内核版本查询、内核产物下载与订阅下载共用 `curl` 子进程出口（env 层统一置空 `no_proxy`/`NO_PROXY` 防绕过显式 `-x`）。
- **订阅下载支持运行态本机代理优先 + 自动回退直连**：当本机代理正在运行且 Mixed 端口可达时，订阅下载优先经本机 Mixed 端口拉取（解决国内网络订阅域名被阻断的更新痛点）；若经代理失败（如当前节点全部失效需拉新节点续命，或机场拦截海外机房代理 IP）且未触发外层超时中止，自动回退直连（保留用户非自指外部 env 代理）重试一次。

### D9 入口只清指向本机 Mixed 端口的自指 env 代理

入口调用 `clearSelfProxyEnv` 仅清除指向本机回环 + Mixed 端口的自指代理环境变量，保留企业代理或其他本地代理工具设置。per-spawn 例外仅有两处（均不重启内核）：内核下载的 `gh` 回退按通道显式注入代理，以及 `update`/`doctor` 的 `npm` 在自指端口仍监听时恢复原值。

### D10 settings 每次读盘，无进程级缓存

`readSettings()` 每次直接读盘；同一操作内需要一致视图时由调用方在入口取快照显式传递。

### D12–D14 覆写 DSL 裁边、执行顺序与展示口径

- **声明式只留三种顶层操作符**：`key!`（整段替换）、`+key`（数组前插）、`key+`（数组追加）；其余操作符字符与 `match`/`enabled` 近失写法在加载期显式报错（fail-closed，防止写错的限定条件使文件意外全局生效）。`match.name` 仅支持精确匹配、尾部 `*`（前缀）与头部 `*`（后缀）。
- **复杂变换走同步 JS 脚本**：全信任模型、必须同步；执行顺序恒为 **全部 JS 脚本 → 全部 YAML → 剥锁定键 → 注入系统配置**（`overwriteSortKey` 唯一排序）。
- **不判定脚本命中**：脚本返回值忽略；`status` 只列出被选中的启用文件，不调用变换函数（但加载 JS 模块时顶层代码仍会执行；`doctor` 校验配置时会调用变换函数）。

### D15 代理接入按应用配置，CLI 不管理 macOS 全局系统代理

Mixed 模式只提供回环 HTTP + SOCKS5 端口，不读取、设置或清除 macOS 系统代理（不调用 `networksetup`/`scutil`）；需要系统级透明接管时由用户显式使用 `tun`。无参裸运行 `mihomo-cli` / `mh` 等效 `help`，零磁盘写入、零脚本加载、零网络探测。

### D17 内置订阅优化限于纯本地无外部依赖项

在用户覆写之前，仅对订阅执行两项纯本地轻量默认优化：① 给未显式设置 `tolerance` 的 `url-test` 分组补默认 `50`；② 当国内 DNS 列表全部属于阿里/腾讯已知重复 DoH/DoT 地址时，按原列表实际出现的服务商收敛去重。不在默认配置或构建管线中硬编码第三方 `jsdelivr` 镜像或黑盒注入外部 `.mrs` 规则集；需要独立 MRS 规则集的用户按 `docs/overwrite.md` 模板显式配置。

---

## 平台与上游实测边界

### launchd、进程与网络探测（macOS 实测）

- **`launchctl` 退出码**：`print` 返回 `113` = 未装载，`112`/`125` = 查询失败（探测失败 ≠ 未装载）；`bootout` 对未装载目标返回 `3` 或 `113`。
- **`pgrep`/`pkill` 退出码**：`0` 命中、`1` 无匹配；`2`（正则错误）与 `3`（fatal）按探测失败抛错。
- **信号死亡与退出码互斥**：进程被信号杀死时 `launchctl print` 只写 `last terminating signal`，`last exit code` 消失，`describeExitCause` 必须同时覆盖。
- **冷启动与存活观察窗**：`bootstrap` 返回 0 不代表内核健康（冷启动在 `WILL_SPAWN` 可达 40s+，而端口冲突/配置运行期失败常在 spawn 后 180ms～540ms 退出）。`waitServiceHealthy` 最长等待 90s，且从**首次观察到同一 PID 进入 `running`** 起算满 `1200ms` 才判健康；等待耗尽但无异常死因时报「启动待确认」，不卸载重排。
- **`disabled` 表持久化**：`enable`/`disable` 都会在 `/var/db/com.apple.xpc.launchd/disabled.<uid>.plist` 留下持久记录且无清除动词，因此真实 `launchctl` 写操作不进自动化测试（统一用 `PATH` 桩驱动）。
- **非 root `lsof` 的可见性边界**：macOS 普通用户执行 `lsof -nP -iTCP:<port> -sTCP:LISTEN -t` 看不到 root 属主进程（如 TUN 内核或系统守护进程）的监听 socket（退出码 1、输出为空）。Mixed 服务属当前用户可经 `lsof` 核对监听 PID；TUN 运行态与未运行占用检测回退 `127.0.0.1` TCP 连接探活。
- **`sudo` 交互窗口**：`spawnSync('sudo', …, { stdio: 'inherit', timeout: 60s })` 等待密码期间阻塞主线程，Ctrl+C 最长受限于 60s 超时上界；临时提权脚本采用 `<file>.<pid>.<seq>.tmp` 命名，强杀残留纳入 `cleanupStaleTmpFiles` 1 小时按龄清扫。

### 上游 mihomo 事实

- 上游 `MetaCubeX/mihomo` 默认分支 `main` 已变更为同名 Python 项目，内核源码与发布分支为 **`Meta`**，核对上游源码必须带 `?ref=Meta`。
- 面板自升级（`POST /upgrade`）会永久保留 `kernel/meta-backup` 旧内核副本，仅在升级中断时残留 `kernel/meta-update`：`doctor` 只对 `meta-update` 报警告，对 `meta-backup` 仅作信息展示。
- 内核原生 `-t` 对未知顶层键宽容放行，因此覆写元数据键（`match`/`enabled`）剥离与近失拼写拦截完全由 CLI 负责。

### 只能手工验证的范围

- 真实 `sudo` / TUN 路由接管与恢复，以及真实 `launchctl enable/disable`（会永久写入系统 disabled 表）：自动化测试通过 `PATH` 桩与临时 `HOME`/`MIHOMO_CLI_DIR`/一次性 label 覆盖逻辑路径。
- 入站锁定清单在真实内核侧的额外监听拦截效果（开发机不强求安装真内核，由上游源码快照 diff + `buildConfig` 剥除测试保障）。

### 已评估未采纳

- **全局 `--verbose`** / **替换手写 `argv` 为 `util.parseArgs`**：现有 `doctor`/`logs`/`status --json` 已覆盖排障，手写解析已收口于 `flags.ts` 的 `consumesNextToken`/`collectFlagValues`，替换无法对齐可选值选项与中文报错。
- **npm `preuninstall` 钩子**：现代 npm 不执行 uninstall 生命周期钩子，卸载顺序通过 README 说明。
- **锁定 `authentication` 的回环权衡**：`allow-lan` 已强制 `false`，Mixed 仅监听回环，同机进程访问面与控制器默认空密钥同级；控制器已提供 `settings.json` 的 `controller_secret`，Mixed 侧暂不额外造配置口。
