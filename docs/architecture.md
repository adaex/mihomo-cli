# 架构与契约

需要决策理由或平台实测边界时按 D 编号或小节标题搜索 [架构决策与实测边界](decisions.md)，无需通读全文

## 模块地图

| 模块 | 职责 |
| --- | --- |
| `index.ts` | 入口：无参默认路由至零副作用 `help`，非豁免命令执行 Node 版本、平台与 root 守卫，写命令包裹全局互斥锁 `withCommandLock`（D2），`main().catch` 统一渲染错误 |
| `commands/registry.ts` | 命令、别名、写操作标记（`mutates`）、帮助与 argv 改写的唯一登记表 |
| `commands/*.ts` | 命令处理器；`shared.ts` 提供子命令分发、确认与重启入口 |
| `types.ts` / `constants.ts` / `flags.ts` | 共享类型、构建期内联包信息、默认值与带值选项登记表 |
| `argv.ts` / `format.ts` / `suggest.ts` / `text.ts` | argv 解析、显示格式化、did-you-mean、字符串安全与终端控制序列消毒 |
| `kernel-args.ts` | `kernel` 的 `--mirror`/`--proxy` 选项解析与白名单 |
| `settings.ts` | 设置、订阅列表、订阅缓存与原始配置读写 |
| `subscription.ts` | 订阅下载（运行态本机 Mixed 代理优先、失败自动回退直连）、自动更新、配置准备与提交 |
| `config.ts` | YAML 解析、纯本地默认优化、覆写与系统配置合并、内核原生校验 |
| `config-graph.ts` | 配置对象图的循环引用与最大嵌套深度（200 层）检查 |
| `overwrite.ts` | 覆写加载（JS 脚本 + YAML）、作用域过滤与合并语法 |
| `runtime.ts` | Mixed 服务与 TUN 临时进程的运行时门面（含 TUN 启动脚本与 `startTun`） |
| `service.ts` / `launchctl.ts` | 用户级 LaunchAgent 的安装与启停、健康确认、热重载探测与 `launchctl` 状态解析 |
| `process-probe.ts` / `process-stop.ts` | 进程探测、清理与残留处置 |
| `kernel.ts` / `http.ts` | 内核更新与基于 `curl` 的限流防降级 HTTP 客户端 |
| `paths.ts` | 路径、目录、原子写、崩溃临时文件按龄清扫与跨进程锁（`withCommandLock` / `withFileLock`） |
| `log-files.ts` / `open.ts` | 内核日志轮转、尾部消毒读取与系统打开操作 |
| `redact.ts` | `config` 展示侧凭据脱敏：敏感键递归掩码、provider URL 复用 `maskUrl` |
| `proxy-env.ts` | env 自指代理判定、入口清理与原值登记（D9） |
| `proxy-probe.ts` / `spinner.ts` / `sudo.ts` | 端口监听与连通性探测、等待反馈、按需提权 |
| `curl-spawn.ts` | 全仓 `curl` 子进程代理策略唯一出口（D8/D9） |
| `errors.ts` / `colors.ts` / `lifecycle.ts` | 错误、颜色、子进程信号托管 |

## 产品边界

开发判据以此为准，用户承诺见 [README](../README.md)

- Mixed 只由用户级 LaunchAgent 托管；TUN 是按需 `sudo` 的临时进程。入口的权限检查范围见[安全说明](../SECURITY.md#提权与代理设置范围)
- 不自动设置系统代理、不提供 `proxy on/off`，也不读取系统代理；用户主路径是在具体浏览器或需要代理的应用中按需配置 Mixed 端口（D15）
- 无参裸运行 `mihomo-cli` / `mh` 等效 `help`，不建目录、不加载用户脚本、不发网络请求
- 单活跃订阅；多机场节点用 mihomo 原生 `proxy-providers`；SSH 出口由用户自行 `ssh -D`
- 注册表只登记当前支持的命令与单短别名；未知命令/子命令/选项统一报错，不维护旧版本迁移分支
- 破坏性操作需要确认：非 TTY 且无显式跳过选项时报错退出 1，交互拒绝才显示已取消；`sub remove` 精确同名视为明确意图直接删除，只有模糊命中需要确认
- `reset` 流程固定：解析与确认 → 停止或卸载服务 → 清理进程 → 删除目标 → 更新相关设置；确认前不做破坏性操作；删除失败必须报错，成功提示以实际删除为准
- 服务 label 固定 `com.mihomo-cli.daemon`，可用 `MIHOMO_CLI_DAEMON_LABEL` 隔离；label 是持久化注册键，随意改名会遗留无法管理的自启进程

## 关键不变量

### 错误与结果

- 预期错误抛 `CliError` 由 `main().catch` 统一渲染；再包装前透传已有 `CliError`；模块顶层不抛 `CliError`
- 报告成功要有独立结果依据（写入结果/健康/卸载/大小），不能用「命令没报错」代替
- 探测失败 ≠ 目标不存在：退出码码表的唯一出处是 `launchctl` 侧 `BOOTOUT_NOT_LOADED_CODES` / `isBootoutNotLoaded` 与 `pgrep`/`pkill` 侧的 `0`/`1` 收口，各码实测含义见 [架构决策与实测边界](decisions.md#launchd进程与网络探测macos-实测)

### 数据与并发

- 写命令在入口由 `withCommandLock`（`PATHS.commandLock`）全局串行化；锁文件经硬链接原子落位 `${pid}\n${token}`，持锁进程退出或被强杀（`ESRCH`）时自动秒级回收，活跃冲突报 `操作冲突`；只读命令不加锁（D2）
- `readSettings()` 每次读盘；一致视图由调用方在命令开头取快照显式传递（D10）
- 依赖现值的写入走 `updateSettings(mutator, postCommit?)`：持 `settingsLock`、同步 mutator、写盘成功后才做文件副作用
- 跨进程锁只在数据根目录、以 `Lock` 结尾命名（`paths.spec.ts` 按约定枚举断言）；会被 `rmrf` 的子目录不放任何有跨步骤生命周期的文件（锁、`service.plist.stage`）
- 原子写 = 临时文件 + `fchmod` + `fsync` + `rename` + `fsync` 父目录；崩溃遗留 `*.tmp`（含 `runSudoScript` 提权临时脚本）由守卫之后按 1h 龄清扫

### 配置与覆写

- 入站与控制面锁定的唯一真相是 `constants.ts` 的 `LOCKED_CONFIG_KEYS` 与实际执行集 `EFFECTIVELY_LOCKED_KEYS`（快照表 + `tls`）：告警扫描、剥除循环、脚本探针、快照 spec 全派生自它（D5）
- 合并闸门唯一出口 `selectActiveOverwriteFiles`；加载双路径（合并硬失败/诊断旁路）见 D7
- 覆写契约（用户语法详版见 [overwrite.md](overwrite.md)，论证见 D12–D14）：操作符（`key!` / `+key` / `key+`）只在顶层生效，复杂变换走同步 JS 脚本；执行序恒为 **JS 脚本 → YAML → 剥锁定键 → 注入系统配置**；不支持的操作符与 `match`/`enabled` 近失写法一律加载期报错
- 配置解析只走 YAML 并剥除 own `__proto__`（D6）；Mixed 清 `tun` 字段，TUN 强制 `dns.enable=true`；内置订阅优化仅限纯本地 `url-test` 默认 `tolerance` 与重复国内 DNS 收敛（D17）
- `prepareConfigForStart` 把已交给内核校验的 `candidateContent` 存进 `PreparedConfig`，`commitPreparedConfig` 原子写入同一份文本

### launchd、进程与网络

- `start` 遇到已装载、未 `running`、未 `disabled` 且无异常死因的任务时附着等待（最长 90s），进入 `running` 后仍热重载本次配置；存活观察窗（1.2s）从首次见到同一 PID `running` 起算
- kill 前逐 pid 复核命令行，复核不匹配按「无事可做」计成功
- 入口只清指向本机 Mixed 端口的自指 env 代理，其余保留（D9）
- 全仓 `curl` 子进程代理策略唯一出口是 `curl-spawn.ts` 的 `buildCurlSpawnEnv`（置空 `no_proxy`/`NO_PROXY` 保 `-x` 权威）；订阅下载在运行态本机 Mixed 端口可达时优先经本机代理拉取，失败自动回退直连（D8）
