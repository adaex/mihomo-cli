# 覆写配置

覆写文件存放在 `~/.mihomo-cli/` 下，按 **全部 Python 脚本 → 全部 YAML 文件** 顺序执行（每段内主文件优先，扩展文件按文件名码点序）：

- `overwrite.py` / `overwrite.*.py`：Python3 覆写脚本
- `overwrite.yaml` / `overwrite.*.yaml` / `overwrite.*.yml`：声明式 YAML 覆写

## YAML 顶层操作符

操作符仅在覆写文件顶层生效（嵌套映射按字面键合并，保留 `+.example.com` 等原生通配键）：

| 语法 | 作用 |
| --- | --- |
| `key!` | 强制替换整个值，不做深度合并 |
| `+key` | 数组前置插入 |
| `key+` | 数组追加 |

### 作用域（`match`）与单文件开关（`enabled`）

```yaml
enabled: true
match:
  name: mini*            # 精确、前缀 foo* 或后缀 *bar（大小写不敏感）
  url-domain: example.com
+rules:
  - IP-CIDR,172.31.250.0/24,DIRECT,no-resolve
```

- `enabled` 仅接受真布尔 `true`/`false`，写错或 `match` 写错时 fail-closed 直接报错

## Python3 覆写脚本协议

`mihomo-cli` 以 `/usr/bin/python3 -I <script.py>` 执行脚本（10 秒超时）：

- **stdin（JSON）**：`{"config": {...}, "subscription": {"name": "...", "url": "...", "host": "..."}}`
- **stdout（JSON）**：
  - 不适用当前订阅：`{"applied": false}`
  - 适用当前订阅：`{"applied": true, "config": {...}, "warnings": ["可选提示"]}`

```python
import json
import sys

payload = json.load(sys.stdin)
sub = payload["subscription"]
cfg = payload["config"]

if not sub["name"].startswith("edu"):
    json.dump({"applied": False}, sys.stdout)
    sys.exit(0)

# 就地修改 cfg ...
json.dump({"applied": True, "config": cfg, "warnings": []}, sys.stdout, ensure_ascii=False)
```
