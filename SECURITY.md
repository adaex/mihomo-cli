# 安全策略

## 支持范围

本项目通过 `adaex/homebrew-tap` 发布最新稳定版（`brew upgrade mihomo-cli`），仅维护当前最新版本

## 报告漏洞

请勿公开提交 issue，请通过 GitHub 私密渠道反馈：

- [Security Advisory](https://github.com/adaex/mihomo-cli/security/advisories/new)

提交前请检查附带的 `mh doctor`、`mh config --raw` 或日志输出，自动脱敏仅降低泄露概率，分享前请人工复核

## 信任边界

- **零提权与仅 Mixed 模式**：本工具仅通过用户级 LaunchAgent（`gui/<uid>/local.mihomo-cli-service`）托管非提权 Mixed 代理，绝不使用 `sudo`、不启用 TUN 模式、不修改 macOS 系统代理设置，也不写入 `launchctl disable` 表
- **内核来源**：不再内建下载器，直接复用 Homebrew 官方公式 `mihomo`（`depends_on "mihomo"`），升级与完整性校验完全由 Homebrew 管理
- **系统锁定键与配置校验**：强制剥除 28 个入站/控制面锁定键及 `tun` 段，仅由 `~/.mihomo-cli/settings.json` 决定监听端口与控制器密钥；每次落盘前均由真实 `mihomo -t` 校验
- **外部控制器与本地文件权限**：控制器固定监听 `127.0.0.1`，默认无鉴权；如需防本机其他进程访问，可在 `settings.json` 配置 `controller_secret`。订阅 URL 与缓存明文保存在 `~/.mihomo-cli`（目录 `0700`，敏感文件 `0600`）
- **JS 覆写脚本**：`overwrite*.js` / `overwrite*.mjs` 由本机 `bun` 以当前用户权限执行（10 秒超时），属于完全受信任的本地代码，请勿放入来源不明的脚本；`mh status` / `mh config` / `mh doctor` 均会执行脚本以评估实际生效状态
- **在线 Web UI**：`mh ui` 仅打印第三方在线面板地址与本地控制器信息，不托管前端代码，使用时请确认信任对应面板域名
