package overwrite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const scriptTimeout = 10 * time.Second

// LockedConfigKeys 是受系统锁定的入站与控制面顶层键（连同 tls 段禁止由订阅或覆写修改）。
var LockedConfigKeys = []string{
	"mixed-port",
	"port",
	"socks-port",
	"redir-port",
	"tproxy-port",
	"external-controller",
	"external-controller-tls",
	"external-controller-unix",
	"external-controller-pipe",
	"external-controller-cors",
	"external-controller-routing-mark",
	"external-doh-server",
	"external-ui",
	"external-ui-name",
	"external-ui-url",
	"secret",
	"tuic-server",
	"ss-config",
	"vmess-config",
	"listeners",
	"tunnels",
	"allow-lan",
	"bind-address",
	"authentication",
	"skip-auth-prefixes",
	"lan-allowed-ips",
	"lan-disallowed-ips",
	"tls",
}

var (
	lockedKeySet   = toSet(LockedConfigKeys)
	reYamlExt      = regexp.MustCompile(`^overwrite\..+\.ya?ml$`)
	rePyExt        = regexp.MustCompile(`^overwrite\..+\.py$`)
	reLegacyJS     = regexp.MustCompile(`^overwrite(?:\..+)?\.(?:m|c)?js$`)
	reBadOpChars   = regexp.MustCompile(`[~<>!+]`)
	reBadDomainChr = regexp.MustCompile(`[*?:/\s]`)
)

func toSet(items []string) map[string]struct{} {
	m := make(map[string]struct{}, len(items))
	for _, s := range items {
		m[s] = struct{}{}
	}
	return m
}

// Scope 描述当前构建配置所面向的订阅上下文。
type Scope struct {
	SubName string
	SubURL  string
}

// MatchRule 表示 YAML 覆写顶层的 match 作用域限定。
type MatchRule struct {
	Names      []string
	URLDomains []string
}

// Entry 表示一个已加载且静态校验通过的覆写文件（Python 脚本或 YAML）。
type Entry struct {
	Name    string
	Path    string
	Kind    string // "script" | "yaml"
	Enabled bool
	Match   *MatchRule
	Data    map[string]any // YAML 解析后的内容（已剥离 match / enabled）
}

// BrokenEntry 表示解析或静态校验失败的覆写文件。
type BrokenEntry struct {
	Name    string
	Message string
}

// LoadResult 汇总目录中全部覆写文件的加载结果（诊断面不中断，合并面遇 Broken 硬失败）。
type LoadResult struct {
	OK          []Entry
	Broken      []BrokenEntry
	Typos       []string
	LegacyJS    []string
}

// ApplyReport 记录本次覆写应用的详细明细（供 status / config / start 使用）。
type ApplyReport struct {
	Applied    []string // 实际命中的文件（YAML 命中 match 且启用；Python 脚本返回 applied=true）
	Ineligible []string // 未命中的文件（YAML match 未命中，或 Python 脚本返回 applied=false）
	Disabled   []string // YAML 中 enabled: false 的文件
	Warnings   []string // 脚本警告与系统锁定键剥除提示
}

type parsedKey struct {
	Key            string
	ForceOverwrite bool
	ArrayPrepend   bool
	ArrayAppend    bool
}

func parseOverrideKey(raw string) parsedKey {
	k := raw
	var p parsedKey
	if strings.HasSuffix(k, "!") {
		p.ForceOverwrite = true
		k = strings.TrimSuffix(k, "!")
	}
	if strings.HasPrefix(k, "+") {
		p.ArrayPrepend = true
		k = strings.TrimPrefix(k, "+")
	}
	if strings.HasSuffix(k, "+") {
		p.ArrayAppend = true
		k = strings.TrimSuffix(k, "+")
	}
	p.Key = k
	return p
}

func validateParsedKey(raw string, p parsedKey) error {
	if p.Key == "" {
		return fmt.Errorf("覆写键名不能为空：%q", raw)
	}
	if reBadOpChars.MatchString(p.Key) {
		return fmt.Errorf("覆写键 %q 包含不支持的操作符或操作符位置矛盾（仅支持 key! / +key / key+）", raw)
	}
	ops := 0
	if p.ForceOverwrite {
		ops++
	}
	if p.ArrayPrepend {
		ops++
	}
	if p.ArrayAppend {
		ops++
	}
	if ops > 1 {
		return fmt.Errorf("覆写键 %q 包含互斥的操作符（单键只允许使用 ! / +前缀 / +后缀 之一）", raw)
	}
	return nil
}

// ShortName 剥离 overwrite. 前缀与扩展名（主文件显示「主文件」）。
func ShortName(filename string) string {
	s := filename
	for _, ext := range []string{".yaml", ".yml", ".py"} {
		if strings.HasSuffix(s, ext) {
			s = strings.TrimSuffix(s, ext)
			break
		}
	}
	s = strings.TrimPrefix(s, "overwrite.")
	if s == "overwrite" || s == "" {
		return "主文件"
	}
	return s
}

func isYamlFile(name string) bool {
	return name == "overwrite.yaml" || reYamlExt.MatchString(name)
}

func isPyFile(name string) bool {
	return name == "overwrite.py" || rePyExt.MatchString(name)
}

func isTypoFile(name string) bool {
	if isYamlFile(name) || isPyFile(name) {
		return false
	}
	low := strings.ToLower(name)
	return low == "overwrite.yml" || isYamlFile(low) || isPyFile(low)
}

func sortKey(name string) string {
	seg := "1"
	if isPyFile(name) {
		seg = "0"
	}
	pri := "1"
	if name == "overwrite.py" || name == "overwrite.yaml" {
		pri = "0"
	}
	return seg + pri + name
}

// LoadAll 扫描数据目录下的全部覆写文件（Python 脚本在前、YAML 在后，各段主文件优先+码点序）。
func LoadAll(rootDir string) LoadResult {
	var res LoadResult
	dirEntries, err := os.ReadDir(rootDir)
	if err != nil {
		return res
	}

	var matched []string
	for _, de := range dirEntries {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		switch {
		case isPyFile(name) || isYamlFile(name):
			matched = append(matched, name)
		case reLegacyJS.MatchString(name):
			res.LegacyJS = append(res.LegacyJS, name)
		case isTypoFile(name):
			res.Typos = append(res.Typos, name)
		}
	}
	sort.Slice(matched, func(i, j int) bool {
		return sortKey(matched[i]) < sortKey(matched[j])
	})
	sort.Strings(res.LegacyJS)
	sort.Strings(res.Typos)

	for _, name := range matched {
		full := filepath.Join(rootDir, name)
		if isPyFile(name) {
			res.OK = append(res.OK, Entry{
				Name:    name,
				Path:    full,
				Kind:    "script",
				Enabled: true,
			})
			continue
		}
		entry, skip, err := loadYamlEntry(full, name)
		if err != nil {
			res.Broken = append(res.Broken, BrokenEntry{Name: name, Message: err.Error()})
			continue
		}
		if !skip {
			res.OK = append(res.OK, entry)
		}
	}
	return res
}

func loadYamlEntry(fullPath, name string) (Entry, bool, error) {
	raw, err := os.ReadFile(fullPath)
	if err != nil {
		return Entry{}, false, fmt.Errorf("读取 %q 失败：%w", name, err)
	}
	if isBlankYaml(string(raw)) {
		return Entry{}, true, nil
	}

	var parsed any
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		return Entry{}, false, fmt.Errorf("覆写文件 %q YAML 解析失败：%v", name, err)
	}
	if parsed == nil {
		return Entry{}, true, nil
	}
	m, ok := parsed.(map[string]any)
	if !ok {
		return Entry{}, false, fmt.Errorf("覆写文件 %q 顶层必须是映射（键值对）", name)
	}

	enabled := true
	if rawEn, has := m["enabled"]; has {
		b, ok := rawEn.(bool)
		if !ok {
			return Entry{}, false, fmt.Errorf("覆写文件 %q 的 enabled 必须是布尔值 true/false（当前为 %T）", name, rawEn)
		}
		enabled = b
		delete(m, "enabled")
	}

	var matchRule *MatchRule
	if rawMatch, has := m["match"]; has {
		mr, err := normalizeMatch(rawMatch, name)
		if err != nil {
			return Entry{}, false, err
		}
		matchRule = mr
		delete(m, "match")
	}

	// 检查元数据近失写法及操作符静态规则
	for rawKey := range m {
		norm := parseOverrideKey(strings.ToLower(strings.TrimSpace(rawKey))).Key
		if norm != rawKey && (norm == "match" || norm == "enabled") {
			return Entry{}, false, fmt.Errorf("覆写文件 %q 中的 %q 疑似元数据键 %s（须精确小写且不带操作符）", name, rawKey, norm)
		}
		pk := parseOverrideKey(rawKey)
		if err := validateParsedKey(rawKey, pk); err != nil {
			return Entry{}, false, fmt.Errorf("覆写文件 %q：%w", name, err)
		}
	}

	return Entry{
		Name:    name,
		Path:    fullPath,
		Kind:    "yaml",
		Enabled: enabled,
		Match:   matchRule,
		Data:    m,
	}, false, nil
}

func isBlankYaml(content string) bool {
	for _, line := range strings.Split(content, "\n") {
		t := strings.TrimSpace(line)
		if t != "" && !strings.HasPrefix(t, "#") {
			return false
		}
	}
	return true
}

func normalizeMatch(raw any, fileName string) (*MatchRule, error) {
	if raw == nil {
		return nil, fmt.Errorf("覆写文件 %q 的 match 为空（检查缩进）", fileName)
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("覆写文件 %q 的 match 必须是对象（name / url-domain）", fileName)
	}
	rule := &MatchRule{}
	for k, v := range m {
		vals, err := toStringSlice(v)
		if err != nil || len(vals) == 0 {
			return nil, fmt.Errorf("覆写文件 %q 的 match.%s 无有效字符串值", fileName, k)
		}
		switch k {
		case "name":
			for _, pat := range vals {
				if !isValidNamePattern(pat) {
					return nil, fmt.Errorf("覆写文件 %q 的 match.name 通配 %q 不受支持（仅支持前缀 foo* 或后缀 *bar）", fileName, pat)
				}
			}
			rule.Names = vals
		case "url-domain":
			for _, dom := range vals {
				if reBadDomainChr.MatchString(dom) {
					return nil, fmt.Errorf("覆写文件 %q 的 match.url-domain 只要裸域名（当前 %q）", fileName, dom)
				}
			}
			rule.URLDomains = vals
		default:
			return nil, fmt.Errorf("覆写文件 %q 的 match 含未知键 %q（仅支持 name / url-domain）", fileName, k)
		}
	}
	if len(rule.Names) == 0 && len(rule.URLDomains) == 0 {
		return nil, fmt.Errorf("覆写文件 %q 的 match 没有任何有效条件", fileName)
	}
	return rule, nil
}

func toStringSlice(v any) ([]string, error) {
	switch x := v.(type) {
	case string:
		t := strings.TrimSpace(x)
		if t == "" {
			return nil, nil
		}
		return []string{t}, nil
	case []any:
		var out []string
		for _, item := range x {
			s, ok := item.(string)
			if !ok {
				continue
			}
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out, nil
	default:
		return nil, errors.New("not string or slice")
	}
}

func isValidNamePattern(v string) bool {
	if v == "*" || strings.Contains(v, "?") {
		return false
	}
	idx := strings.IndexByte(v, '*')
	if idx == -1 {
		return true
	}
	if strings.IndexByte(v[idx+1:], '*') != -1 {
		return false
	}
	return idx == 0 || idx == len(v)-1
}

// HostFromURL 提取订阅 URL 的小写 hostname。
func HostFromURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// MatchesScope 判断 MatchRule 是否命中给定订阅上下文（fail-closed）。
func MatchesScope(rule *MatchRule, scope Scope) bool {
	if rule == nil {
		return true
	}
	if len(rule.Names) > 0 {
		if scope.SubName == "" {
			return false
		}
		hit := false
		ln := strings.ToLower(scope.SubName)
		for _, pat := range rule.Names {
			lp := strings.ToLower(pat)
			switch {
			case strings.HasPrefix(lp, "*"):
				hit = strings.HasSuffix(ln, lp[1:])
			case strings.HasSuffix(lp, "*"):
				hit = strings.HasPrefix(ln, lp[:len(lp)-1])
			default:
				hit = ln == lp
			}
			if hit {
				break
			}
		}
		if !hit {
			return false
		}
	}
	if len(rule.URLDomains) > 0 {
		host := HostFromURL(scope.SubURL)
		if host == "" {
			return false
		}
		hit := false
		for _, d := range rule.URLDomains {
			ld := strings.ToLower(d)
			if host == ld || strings.HasSuffix(host, "."+ld) {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	return true
}

// SummarizeMatch 生成单行可读作用域描述。
func SummarizeMatch(rule *MatchRule) string {
	if rule == nil {
		return ""
	}
	var parts []string
	if len(rule.Names) > 0 {
		parts = append(parts, "name="+strings.Join(rule.Names, "/"))
	}
	if len(rule.URLDomains) > 0 {
		parts = append(parts, "url-domain="+strings.Join(rule.URLDomains, "/"))
	}
	return strings.Join(parts, ", ")
}

type pyScriptInput struct {
	Config       map[string]any `json:"config"`
	Subscription struct {
		Name string `json:"name"`
		URL  string `json:"url"`
		Host string `json:"host"`
	} `json:"subscription"`
}

type pyScriptOutput struct {
	Applied  bool           `json:"applied"`
	Config   map[string]any `json:"config"`
	Warnings []string       `json:"warnings"`
}

func runPythonScript(ctx context.Context, scriptPath string, cfg map[string]any, scope Scope) (*pyScriptOutput, error) {
	var in pyScriptInput
	in.Config = cfg
	in.Subscription.Name = scope.SubName
	in.Subscription.URL = scope.SubURL
	in.Subscription.Host = HostFromURL(scope.SubURL)

	payload, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}

	c, cancel := context.WithTimeout(ctx, scriptTimeout)
	defer cancel()

	pythonBin := "/usr/bin/python3"
	if _, err := os.Stat(pythonBin); err != nil {
		if p, err := exec.LookPath("python3"); err == nil {
			pythonBin = p
		}
	}

	cmd := exec.CommandContext(c, pythonBin, "-I", scriptPath)
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("脚本执行失败：%s", firstLine(msg))
	}

	var out pyScriptOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return nil, fmt.Errorf("脚本输出不是合法 JSON：%v", err)
	}
	if out.Applied && out.Config == nil {
		return nil, errors.New("脚本返回 applied=true 但缺少 config 对象")
	}
	return &out, nil
}

// Apply 按序应用覆写列表（Python 脚本在前、YAML 在后），返回新配置与详细报告。
func Apply(ctx context.Context, base map[string]any, entries []Entry, scope Scope) (map[string]any, ApplyReport, error) {
	result := cloneMap(base)
	var report ApplyReport

	for _, entry := range entries {
		if entry.Kind == "yaml" {
			if !entry.Enabled {
				report.Disabled = append(report.Disabled, entry.Name)
				continue
			}
			if !MatchesScope(entry.Match, scope) {
				report.Ineligible = append(report.Ineligible, entry.Name)
				continue
			}
			// 记录 YAML 引用的系统锁定键（后续由 config 统一剥除）
			if locked := referencedLockedKeys(entry.Data); len(locked) > 0 {
				report.Warnings = append(report.Warnings, fmt.Sprintf("覆写文件 %s 中的系统锁定键已忽略：%s", entry.Name, strings.Join(locked, ", ")))
			}
			merged, err := mergeLevel(result, entry.Data, true)
			if err != nil {
				return nil, report, fmt.Errorf("覆写文件 %q 合并失败：%w", entry.Name, err)
			}
			result = merged
			report.Applied = append(report.Applied, entry.Name)
			continue
		}

		// Python 外部脚本钩子
		beforeSnap := snapshotLocked(result)
		out, err := runPythonScript(ctx, entry.Path, result, scope)
		if err != nil {
			return nil, report, fmt.Errorf("覆写脚本 %q：%w", entry.Name, err)
		}
		if !out.Applied {
			report.Ineligible = append(report.Ineligible, entry.Name)
			continue
		}
		result = out.Config
		report.Applied = append(report.Applied, entry.Name)
		for _, w := range out.Warnings {
			report.Warnings = append(report.Warnings, fmt.Sprintf("%s（脚本 %s）", w, entry.Name))
		}
		if changed := diffLocked(beforeSnap, result); len(changed) > 0 {
			report.Warnings = append(report.Warnings, fmt.Sprintf("覆写脚本 %s 中的系统锁定键已忽略：%s", entry.Name, strings.Join(changed, ", ")))
		}
	}

	return result, report, nil
}

func mergeLevel(target, override map[string]any, parseOps bool) (map[string]any, error) {
	res := cloneMap(target)
	for rawKey, val := range override {
		key := rawKey
		var pk parsedKey
		if parseOps {
			pk = parseOverrideKey(rawKey)
			if err := validateParsedKey(rawKey, pk); err != nil {
				return nil, err
			}
			key = pk.Key
		}

		existing, exists := res[key]
		if pk.ArrayPrepend || pk.ArrayAppend {
			var existSlice []any
			if exists && existing != nil {
				s, ok := existing.([]any)
				if !ok {
					return nil, fmt.Errorf("覆写键 %q 使用了数组拼接，但 %q 当前不是数组", rawKey, key)
				}
				existSlice = s
			}
			var addSlice []any
			if s, ok := val.([]any); ok {
				addSlice = s
			} else {
				addSlice = []any{val}
			}
			if pk.ArrayPrepend {
				combined := make([]any, 0, len(addSlice)+len(existSlice))
				combined = append(combined, addSlice...)
				combined = append(combined, existSlice...)
				res[key] = combined
			} else {
				combined := make([]any, 0, len(existSlice)+len(addSlice))
				combined = append(combined, existSlice...)
				combined = append(combined, addSlice...)
				res[key] = combined
			}
			continue
		}

		if pk.ForceOverwrite {
			res[key] = val
			continue
		}

		if valMap, ok1 := val.(map[string]any); ok1 {
			if existMap, ok2 := existing.(map[string]any); ok2 {
				merged, err := mergeLevel(existMap, valMap, false)
				if err != nil {
					return nil, err
				}
				res[key] = merged
				continue
			}
		}

		res[key] = val
	}
	return res, nil
}

func referencedLockedKeys(m map[string]any) []string {
	seen := make(map[string]struct{})
	var out []string
	for rawKey := range m {
		k := parseOverrideKey(rawKey).Key
		if _, ok := lockedKeySet[k]; ok {
			if _, dup := seen[k]; !dup {
				seen[k] = struct{}{}
				out = append(out, k)
			}
		}
	}
	sort.Strings(out)
	return out
}

func snapshotLocked(m map[string]any) map[string]any {
	snap := make(map[string]any)
	for _, k := range LockedConfigKeys {
		if v, ok := m[k]; ok {
			snap[k] = deepClone(v)
		}
	}
	return snap
}

func diffLocked(before, after map[string]any) []string {
	var changed []string
	for _, k := range LockedConfigKeys {
		bVal, had := before[k]
		aVal, has := after[k]
		if !has {
			continue
		}
		if !had || !reflect.DeepEqual(bVal, aVal) {
			changed = append(changed, k)
		}
	}
	return changed
}

func cloneMap(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func deepClone(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, val := range x {
			m[k] = deepClone(val)
		}
		return m
	case []any:
		s := make([]any, len(x))
		for i, item := range x {
			s[i] = deepClone(item)
		}
		return s
	default:
		return v
	}
}

func firstLine(s string) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return strings.TrimSpace(s[:idx])
	}
	return strings.TrimSpace(s)
}
