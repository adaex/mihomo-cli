package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/adaex/mihomo-cli/internal/overwrite"
	"github.com/adaex/mihomo-cli/internal/paths"
	"github.com/adaex/mihomo-cli/internal/settings"
)

const (
	defaultURLTestTolerance = 50
	alidnsPrimary           = "https://223.5.5.5/dns-query"
	dnspodPrimary           = "https://1.12.12.12/dns-query"
)

var (
	redundantAlidns = map[string]struct{}{
		alidnsPrimary:                           {},
		"https://dns.alidns.com/dns-query":      {},
		"tls://223.5.5.5#skip-cert-verify=true": {},
		"tls://dns.alidns.com#skip-cert-verify=true": {},
	}
	redundantDnspod = map[string]struct{}{
		dnspodPrimary:                        {},
		"https://doh.pub/dns-query":          {},
		"tls://dot.pub#skip-cert-verify=true": {},
	}
)

// BuildResult 封装配置构建产物与统计摘要。
type BuildResult struct {
	Config      map[string]any
	YAML        string
	Proxies     int
	ProxyGroups int
	Rules       int
	Report      overwrite.ApplyReport
}

// ParseYAML 解析订阅或配置文件内容为顶层映射（并将嵌套非字符串键映射规整为 map[string]any）。
func ParseYAML(raw []byte, label string) (map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("%s为空", label)
	}
	var parsed any
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("%s YAML 解析失败：%v", label, err)
	}
	m, ok := overwrite.NormalizeInPlace(parsed).(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s顶层必须是映射（键值对）", label)
	}
	return m, nil
}

// DumpYAML 以 2 空格缩进序列化配置对象。
func DumpYAML(obj any) (string, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(obj); err != nil {
		_ = enc.Close()
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// Build 将原始订阅 YAML、覆写文件（JS + YAML）、默认基线与系统锁定端口/控制面合成为最终配置。
func Build(ctx context.Context, layout paths.Layout, st *settings.Settings, subRaw []byte, scope overwrite.Scope) (*BuildResult, error) {
	return BuildWithLoaded(ctx, layout, st, subRaw, scope, nil)
}

// BuildWithLoaded 使用已加载的覆写清单构建最终配置，避免调用方（如 doctor）重复扫描目录与解析 YAML。
func BuildWithLoaded(ctx context.Context, layout paths.Layout, st *settings.Settings, subRaw []byte, scope overwrite.Scope, loaded *overwrite.LoadResult) (*BuildResult, error) {
	cfg, err := prepareSubConfig(subRaw, "订阅内容")
	if err != nil {
		return nil, err
	}

	var report overwrite.ApplyReport
	if st.IsOverwriteEnabled() {
		var l overwrite.LoadResult
		if loaded != nil {
			l = *loaded
		} else {
			l = overwrite.LoadAll(layout.RootDir)
		}
		if len(l.Broken) > 0 {
			msgs := make([]string, len(l.Broken))
			for i, b := range l.Broken {
				msgs[i] = b.Message
			}
			return nil, fmt.Errorf("覆写配置错误：%s", strings.Join(msgs, "；"))
		}
		for _, typo := range l.Typos {
			report.Warnings = append(report.Warnings, fmt.Sprintf("警告：%q 不会被当作覆写文件加载（合法：overwrite.yaml / overwrite.*.yaml / overwrite*.js / overwrite*.mjs）", typo))
		}
		merged, rep, err := applyLoadedOverwrites(ctx, layout, cfg, l, scope)
		if err != nil {
			return nil, err
		}
		cfg = merged
		report.Applied = rep.Applied
		report.Ineligible = rep.Ineligible
		report.Disabled = rep.Disabled
		report.Warnings = append(report.Warnings, rep.Warnings...)
	}

	// 强制剥除全部受保护顶层键（28 个入站/控制面锁定键及 tun，仅支持非提权 Mixed 模式）
	for _, k := range overwrite.ProtectedConfigKeys {
		delete(cfg, k)
	}

	// 填充系统基线默认值（仅当用户未设置对应键时生效；geo-auto-update 默认 false 彻底根除 GitHub 超时红错）
	setDefault(cfg, "unified-delay", true)
	setDefault(cfg, "tcp-concurrent", true)
	setDefault(cfg, "geo-auto-update", false)
	setDefault(cfg, "geo-update-interval", 24)
	setDefault(cfg, "geodata-mode", true)
	setDefault(cfg, "log-level", "warning")
	if pm, ok := cfg["profile"].(map[string]any); ok {
		setDefault(pm, "store-selected", true)
	} else if v, exists := cfg["profile"]; !exists || v == nil {
		cfg["profile"] = map[string]any{"store-selected": true}
	}

	// 注入唯一权威入站与控制面配置
	mixedPort, ctrlPort, err := st.GetPorts()
	if err != nil {
		return nil, err
	}
	cfg["mixed-port"] = mixedPort
	cfg["allow-lan"] = false
	cfg["bind-address"] = "127.0.0.1"
	cfg["external-controller"] = fmt.Sprintf("127.0.0.1:%d", ctrlPort)
	if st.ControllerSecret != "" {
		cfg["secret"] = st.ControllerSecret
	}

	if err := validateShape(cfg); err != nil {
		return nil, err
	}

	yamlOut, err := DumpYAML(cfg)
	if err != nil {
		return nil, err
	}

	return &BuildResult{
		Config:      cfg,
		YAML:        yamlOut,
		Proxies:     sliceLen(cfg["proxies"]),
		ProxyGroups: sliceLen(cfg["proxy-groups"]),
		Rules:       sliceLen(cfg["rules"]),
		Report:      report,
	}, nil
}

// ValidateWithKernel 调用 `mihomo -t -d <data> -f <tmp>` 执行真实内核语法与语义校验（只读安全，不建数据目录）。
func ValidateWithKernel(ctx context.Context, layout paths.Layout, yamlContent string) error {
	if !paths.IsExecutableFile(layout.MihomoBin) {
		return fmt.Errorf("未找到可用 mihomo 内核（%s），请运行：brew install mihomo", layout.MihomoBin)
	}
	dataDir := layout.DataDir
	if st, err := os.Stat(dataDir); err != nil || !st.IsDir() {
		tmpData, err := os.MkdirTemp("", "mihomo-cli-data-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpData)
		dataDir = tmpData
	}
	tmp, err := os.CreateTemp("", "mihomo-cli-check-*.yaml")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	_ = tmp.Chmod(0600)
	if _, err := tmp.WriteString(yamlContent); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	c, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(c, layout.MihomoBin, "-t", "-d", dataDir, "-f", tmpPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if errors.Is(c.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("mihomo 配置校验超时（超过 15s）")
		}
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		}
		return fmt.Errorf("mihomo 配置校验未通过：\n%s", detail)
	}
	return nil
}

var (
	redactSecretKeys = map[string]struct{}{
		"password":       {},
		"uuid":           {},
		"private-key":    {},
		"pre-shared-key": {},
		"psk":            {},
		"auth-str":       {},
		"auth":           {},
		"authorization":  {},
		"cookie":         {},
		"obfs-password":  {},
		"token":          {},
		"secret":         {},
	}
	redactURLProviderKeys = map[string]struct{}{
		"proxy-providers": {},
		"rule-providers":  {},
	}
)

// RedactConfig 返回深拷贝且脱敏后的配置映射（掩码各类节点/控制面凭据、数字口令、认证头及 provider URL token）。
func RedactConfig(cfg map[string]any) map[string]any {
	out, ok := redactWalk(cfg, false).(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return out
}

func redactSecretValue(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		if x == "" {
			return ""
		}
		return "***"
	case []any:
		dst := make([]any, len(x))
		for i, item := range x {
			dst[i] = redactSecretValue(item)
		}
		return dst
	case map[string]any:
		return redactWalk(x, false)
	default:
		return "***"
	}
}

func redactWalk(node any, withinProvider bool) any {
	switch x := node.(type) {
	case map[string]any:
		dst := make(map[string]any, len(x))
		for k, v := range x {
			lk := strings.ToLower(k)
			if _, isSec := redactSecretKeys[lk]; isSec {
				dst[k] = redactSecretValue(v)
				continue
			}
			if withinProvider && lk == "url" {
				if s, isStr := v.(string); isStr && s != "" {
					dst[k] = MaskURL(s)
					continue
				}
			}
			_, isProv := redactURLProviderKeys[lk]
			dst[k] = redactWalk(v, withinProvider || isProv)
		}
		return dst
	case []any:
		dst := make([]any, len(x))
		for i, item := range x {
			dst[i] = redactWalk(item, withinProvider)
		}
		return dst
	default:
		return node
	}
}

// prepareSubConfig 解析原始订阅 YAML 并应用与 Build 一致的本地默认规整。
func prepareSubConfig(subRaw []byte, label string) (map[string]any, error) {
	cfg, err := ParseYAML(subRaw, label)
	if err != nil {
		return nil, err
	}
	applySubscriptionDefaults(cfg)
	return cfg, nil
}

// applyLoadedOverwrites 按需解析 Bun 运行时并执行已加载的覆写清单。
func applyLoadedOverwrites(ctx context.Context, layout paths.Layout, cfg map[string]any, loaded overwrite.LoadResult, scope overwrite.Scope) (map[string]any, overwrite.ApplyReport, error) {
	bunBin := ""
	if loaded.HasScript() {
		bunBin = layout.ResolveBunBin()
	}
	return overwrite.Apply(ctx, bunBin, cfg, loaded.OK, scope)
}

// EvaluateOverwrites 在与 Build 完全一致的预处理输入下评估覆写命中态（供 status 只读展示）。
func EvaluateOverwrites(ctx context.Context, layout paths.Layout, subRaw []byte, loaded overwrite.LoadResult, scope overwrite.Scope) (overwrite.ApplyReport, error) {
	cfg, err := prepareSubConfig(subRaw, "订阅")
	if err != nil {
		return overwrite.ApplyReport{}, err
	}
	_, rep, err := applyLoadedOverwrites(ctx, layout, cfg, loaded, scope)
	return rep, err
}

// MaskURL 对 URL 中的路径与查询参数脱敏，防泄露 token。
func MaskURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "***"
	}
	return fmt.Sprintf("%s://%s/***", u.Scheme, u.Host)
}

func setDefault(m map[string]any, key string, val any) {
	if _, exists := m[key]; !exists {
		m[key] = val
	}
}

func sliceLen(v any) int {
	if s, ok := v.([]any); ok {
		return len(s)
	}
	return 0
}

// applySubscriptionDefaults 执行纯本地订阅优化：补齐 url-test 默认容差并收敛重复国内 DNS。
func applySubscriptionDefaults(cfg map[string]any) {
	if groups, ok := cfg["proxy-groups"].([]any); ok {
		for _, g := range groups {
			if gm, ok := g.(map[string]any); ok && gm["type"] == "url-test" {
				if _, has := gm["tolerance"]; !has {
					gm["tolerance"] = defaultURLTestTolerance
				}
			}
		}
	}
	dns, ok := cfg["dns"].(map[string]any)
	if !ok {
		return
	}
	for _, k := range []string{"proxy-server-nameserver", "direct-nameserver"} {
		if v, has := dns[k]; has {
			dns[k] = compactDomesticDNS(v)
		}
	}
	if policy, ok := dns["nameserver-policy"].(map[string]any); ok {
		for k, v := range policy {
			policy[k] = compactDomesticDNS(v)
		}
	}
}

func compactDomesticDNS(v any) any {
	items, ok := v.([]any)
	if !ok || len(items) == 0 {
		return v
	}
	hasAli, hasDnspod := false, false
	for _, item := range items {
		s, ok := item.(string)
		if !ok {
			return v
		}
		if _, ok := redundantAlidns[s]; ok {
			hasAli = true
		} else if _, ok := redundantDnspod[s]; ok {
			hasDnspod = true
		} else {
			return v
		}
	}
	var out []any
	if hasAli {
		out = append(out, alidnsPrimary)
	}
	if hasDnspod {
		out = append(out, dnspodPrimary)
	}
	if len(items) > len(out) {
		return out
	}
	return v
}

func validateShape(cfg map[string]any) error {
	if dns, has := cfg["dns"]; has && dns != nil {
		if _, ok := dns.(map[string]any); !ok {
			return fmt.Errorf("dns 配置必须是映射对象")
		}
	}
	for _, spec := range []struct {
		key       string
		needsName bool
	}{
		{"proxies", true},
		{"proxy-groups", true},
		{"rules", false},
	} {
		v, has := cfg[spec.key]
		if !has || v == nil {
			continue
		}
		arr, ok := v.([]any)
		if !ok {
			return fmt.Errorf("%s 必须是列表", spec.key)
		}
		for i, item := range arr {
			if item == nil {
				return fmt.Errorf("%s[%d] 为空", spec.key, i)
			}
			if spec.needsName {
				m, ok := item.(map[string]any)
				if !ok {
					return fmt.Errorf("%s[%d] 必须是映射对象", spec.key, i)
				}
				name, _ := m["name"].(string)
				if name == "" {
					return fmt.Errorf("%s[%d] 缺少有效的 name 字段", spec.key, i)
				}
			} else if _, ok := item.(string); !ok {
				return fmt.Errorf("%s[%d] 必须是规则字符串", spec.key, i)
			}
		}
	}
	return nil
}
