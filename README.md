# mihomo-cli

面向 macOS 的极简 `mihomo` 命令行托管工具（命令：`mihomo-cli`，短别名：`mh`）

## 核心特性

- **Go 单二进制 + Homebrew 原生分发**：零 Node.js 运行时依赖，直接复用 Homebrew 官方托管的 `mihomo` 内核（`depends_on "mihomo"`）
- **极简 LaunchAgent 生命周期**：`mh start` 写 plist 并 `bootstrap`（运行中优先控制器 API 热重载，失败回退 `bootout` + `bootstrap`）；`mh stop` 卸载并删除 plist，不碰 `launchctl disable` 表、无需 `sudo`
- **安全与稳定**：
  - 自动剥除 28 个入站/控制面锁定键（含 `mixed-port`、`external-controller`、`secret`、`allow-lan`、`tls` 等），仅允许由 `settings.json` 决定端口与密钥
  - 每次落盘前均由真实 `mihomo -t` 校验
  - 默认 `geo-auto-update: false`，消除启动期 GitHub GEO 超时报错噪音
  - 订阅下载默认直连（显式隔离 shell 代理环境防自死循环），失败时若本机混合端口在听自动经代理重试一次
  - 单把内核 `flock` 互斥锁保护所有写操作
- **声明式 YAML + JS 覆写**：YAML 支持 `key!`（强制覆盖）、`+key`（数组前插）、`key+`（数组追加）与 `enabled: false`；按订阅筛选与动态改造由 `overwrite*.js` / `overwrite*.mjs` 承载（仅存在 JS 脚本时按需调用 `bun`，纯 YAML 覆写零额外依赖）

## 安装

```bash
brew tap adaex/tap
brew install mihomo-cli
```

安装后同时提供全称 `mihomo-cli` 与短别名 `mh`，并自动安装依赖 `mihomo`

## 命令参考

```bash
mh start [-s|--skip-update]      # 生成校验配置并启动/热重载（服务名 local.mihomo-cli-service）
mh stop                          # 停止服务并移除 LaunchAgent
mh status [--json]               # 查看运行态、内核、订阅与覆写精确生效明细
mh sub [list|add|rm|update|use]  # 管理订阅
mh use <名称>                    # 切换当前订阅（服务运行时自动热重载）
mh config [--raw]                # 合成并校验最终配置（--raw 脱敏输出 YAML）
mh ow [list|on|off]              # 管理覆写文件
mh logs [-n <行数>] [-f]         # 查看或实时跟踪服务日志
mh ui [zash|dash|yacd]           # 显示 Web 面板链接与控制器信息
mh doctor                        # 全面体检内核、配置、端口、覆写与服务状态
```

## 目录布局（`~/.mihomo-cli`）

- `settings.json`（`0600`）：订阅列表、当前订阅、覆写总开关、可选端口与密钥覆盖
- `subscriptions/<名称>.yaml` & `cache.json`：订阅原始缓存与流量/到期元数据
- `overwrite*.js` / `overwrite*.mjs` / `overwrite*.yaml`：用户覆写文件（详见 [docs/overwrite.md](docs/overwrite.md)）
- `runtime/config.yaml` & `runtime/mihomo-cli-service -> /opt/homebrew/bin/mihomo`
- `logs/mihomo-cli-service.log`：服务日志（超 2 MiB 启动/重启时自动单代轮转）
- `data/`：`mihomo -d` 工作目录
