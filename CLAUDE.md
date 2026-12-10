# CLAUDE.md

本仓是面向 macOS 的极简 `mihomo` 命令行托管工具（Go 单二进制，命令 `mihomo-cli` / `mh`，通过 Homebrew Tap 分发并复用官方 `mihomo` 内核）

## 常驻安全边界

- 开发与测试**严禁**操作真实的 `~/.mihomo-cli`、真实 `~/Library/LaunchAgents/local.mihomo-cli-service.plist` 或真实 `launchctl` 服务；隔离测试通过 `MIHOMO_CLI_DIR`、`MIHOMO_CLI_LAUNCH_AGENTS_DIR`、`MIHOMO_CLI_SERVICE_LABEL`、`MIHOMO_BIN` 全量重定向至临时目录
- 绝不向本仓引入 TUN 模式、`sudo` 提权或 `launchctl disable` 表操作
- 必须保留 28 个入站与控制面系统锁定键剥除与 `mihomo -t` 校验；LaunchAgent 升级/回退统一使用 `bootout` + `bootstrap`（禁止 `kickstart -k`）

## 开发与发布

- 跑全套隔离测试：`go test -v -race ./...`
- 本仓为 GitHub 代码仓：改动须先切分支（worktree）提 PR 合入，合入后回主分支 pull 核实再清理 worktree
- 发布版本：在 `main` 打 tag（`git tag -a v26.12.x -m "v26.12.x" && git push origin v26.12.x`），待 GitHub Actions 上传 Release 后执行 `./scripts/update-tap.sh v26.12.x` 更新 Homebrew Tap
