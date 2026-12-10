package config

import (
	"bytes"
	"context"
	"fmt"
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

// ParseYAML 解析订阅或配置文件内容为顶层映射。
func ParseYAML(raw []byte, label string) (map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("%s为空", label)
	}
	var parsed any
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("%s YAML 解析失败：%v", label, err)
	}
	m, ok := parsed.(map[string]any)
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

// Build 将原始订阅 YAML、覆写文件（Python + YAML）、默认基线与系统锁定端口/控制面合成为最终配置。
func Build(ctx context.Context, layout paths.Layout, st *settings.Settings, subRaw []byte, scope overwrite.Scope) (*BuildResult, error) {
	cfg, err := ParseYAML(subRaw, "订阅内容")
	if err != nil {
		return nil, err
	}

	applySubscriptionDefaults(cfg)

	var report overwrite.ApplyReport
	if st.IsOverwriteEnabled() {
		loaded := overwrite.LoadAll(layout.RootDir)
		if len(loaded.Broken) > 0 {
			return nil, fmt.Errorf("覆写配置错误：%s", loaded.Broken[0].Message)
		}
		for _, typo := range loaded.Typos {
			report.Warnings = append(report.Warnings, fmt.Sprintf("警告：%q 不会被当作覆写文件加载（合法：overwrite.yaml / overwrite.*.yaml / overwrite*.py）", typo))
		}
		merged, rep, err := overwrite.Apply(ctx, cfg, loaded.OK, scope)
		if err != nil {
			return nil, err
		}
		cfg = merged
		report.Applied = rep.Applied
		report.Ineligible = rep.Ineligible
		report.Disabled = rep.Disabled
		report.Warnings = append(report.Warnings, rep.Warnings...)
	}

	// 强制剥除全部入站与控制面锁定键（防止订阅或覆写劫持端口/控制器/CORS/认证）
	for _, k := range overwrite.LockedConfigKeys {
		delete(cfg, k)
	}

	// 填充系统基线默认值（仅当用户未设置对应键时生效；geo-auto-update 默认 false 彻底根除 GitHub 超时红错）
	setDefault(cfg, "unified-delay", true)
	setDefault(cfg, "tcp-concurrent", true)
	setDefault(cfg, "geo-auto-update", false)
	setDefault(cfg, "geo-update-interval", 24)
	setDefault(cfg, "geodata-mode", true)
	setDefault(cfg, "log-level", "warning")
	if _, ok := cfg["profile"]; !ok {
		cfg["profile"] = map[string]any{"store-selected": true}
	} else if pm, ok := cfg["profile"].(map[string]any); ok {
		setDefault(pm, "store-selected", true)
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

// ValidateWithKernel 调用 `mihomo -t -d <data> -f <tmp>` 执行真实内核语法与语义校验。
func ValidateWithKernel(ctx context.Context, layout paths.Layout, yamlContent string) error {
	if _, err := os.Stat(layout.MihomoBin); err != nil {
		return fmt.Errorf("未找到 mihomo 内核（%s），请运行：brew install mihomo", layout.MihomoBin)
	}
	if err := layout.EnsureDirs(); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(layout.RuntimeDir, ".check-*.yaml")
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
	cmd := exec.CommandContext(c, layout.MihomoBin, "-t", "-d", layout.DataDir, "-f", tmpPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mihomo 配置校验未通过：\n%s", strings.TrimSpace(string(out)))
	}
	return nil
}

// RedactYAML 脱敏打印最终 YAML 中的 secret 字段。
func RedactYAML(raw string) string {
	lines := strings.Split(raw, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "secret:") {
			lines[i] = "secret: \"***\""
		}
	}
	return strings.Join(lines, "\n")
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
