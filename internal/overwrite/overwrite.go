package overwrite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/adaex/mihomo-cli/internal/paths"
)

const scriptTimeout = 10 * time.Second

// bunRunnerScript 通过 Bun 动态加载用户 JS/MJS 覆写脚本并经独立 0600 临时文件回传 JSON 协议，
// 彻底隔离脚本内任意 console.log/debug/dir/table 或 stdout 输出，并统一捕获导入与运行异常。
const bunRunnerScript = `import { pathToFileURL } from "node:url";

const outPath = process.argv[2];
try {
  const input = JSON.parse(await Bun.stdin.text());
  const mod = await import(pathToFileURL(process.argv[1]).href);
  const fn = typeof mod.default === "function" ? mod.default : mod.main;
  if (typeof fn !== "function") {
    throw new Error("JS 覆写脚本必须导出默认函数（export default function）或 main 函数");
  }
  const warnings = [];
  const res = await fn(input.config, {
    subscription: input.subscription,
    warn: (m) => warnings.push(String(m)),
  });
  let out;
  if (res === undefined || res === null || res === false) {
    out = { applied: false, warnings };
  } else if (res === true) {
    out = { applied: true, config: input.config, warnings };
  } else if (typeof res === "object" && !Array.isArray(res)) {
    out = { applied: true, config: res, warnings };
  } else {
    throw new Error("JS 覆写函数返回值必须是 true、配置对象或 false/null/undefined");
  }
  await Bun.write(outPath, JSON.stringify(out));
} catch (err) {
  const msg = err && typeof err.message === "string" && err.message ? err.message : String(err);
  try {
    await Bun.write(outPath, JSON.stringify({ error: msg }));
  } catch {}
  process.stderr.write(msg + "\n");
  process.exit(1);
}
`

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
	// ProtectedConfigKeys 包含全部 28 个入站/控制面锁定键及 tun，统一由覆写校验与配置构建剥除。
	ProtectedConfigKeys = append(append([]string(nil), LockedConfigKeys...), "tun")
	lockedKeySet        = toSet(LockedConfigKeys)
	reYamlExt           = regexp.MustCompile(`^overwrite\..+\.ya?ml$`)
	reJSExt             = regexp.MustCompile(`^overwrite\..+\.m?js$`)
	reBadOpChars        = regexp.MustCompile(`[~<>!+]`)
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

// Entry 表示一个已加载且静态校验通过的覆写文件（JS 脚本或 YAML）。
type Entry struct {
	Name     string
	Path     string
	Kind     string // "script" | "yaml"
	Enabled  bool
	Data     map[string]any // YAML 解析后的内容（已剥离 enabled）
	KeyOrder []string       // YAML 顶层键的文档声明顺序（保证合并确定性）
}

// BrokenEntry 表示解析或静态校验失败的覆写文件。
type BrokenEntry struct {
	Name    string
	Message string
}

// LoadResult 汇总目录中全部覆写文件的加载结果（诊断面不中断，合并面遇 Broken 硬失败）。
type LoadResult struct {
	OK     []Entry
	Broken []BrokenEntry
	Typos  []string
}

// ApplyReport 记录本次覆写应用的详细明细（供 status / config / start 使用）。
type ApplyReport struct {
	Applied    []string // 实际命中的文件（启用的 YAML，或返回 true/配置对象的 JS 脚本）
	Ineligible []string // 未命中的 JS 脚本（返回 undefined/null/false）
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
	for _, ext := range []string{".yaml", ".yml", ".mjs", ".js"} {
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

func isJSFile(name string) bool {
	return name == "overwrite.js" || name == "overwrite.mjs" || reJSExt.MatchString(name)
}

func isTypoFile(name string) bool {
	if isYamlFile(name) || isJSFile(name) {
		return false
	}
	low := strings.ToLower(name)
	return low == "overwrite.yml" || low == "overwrite.cjs" || low == "overwrite.py" ||
		(strings.HasPrefix(low, "overwrite.") && (strings.HasSuffix(low, ".cjs") || strings.HasSuffix(low, ".py"))) ||
		isYamlFile(low) || isJSFile(low)
}

func sortKey(name string) string {
	seg := "1"
	if isJSFile(name) {
		seg = "0"
	}
	pri := "1"
	if name == "overwrite.js" || name == "overwrite.mjs" || name == "overwrite.yaml" {
		pri = "0"
	}
	return seg + pri + name
}

// HasScript 返回已加载覆写中是否包含 JS 脚本。
func (r LoadResult) HasScript() bool {
	for _, e := range r.OK {
		if e.Kind == "script" {
			return true
		}
	}
	return false
}

// LoadAll 扫描数据目录下的全部覆写文件（JS 脚本在前、YAML 在后，各段主文件优先+码点序）。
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
		case isJSFile(name) || isYamlFile(name):
			matched = append(matched, name)
		case isTypoFile(name):
			res.Typos = append(res.Typos, name)
		}
	}
	sort.Slice(matched, func(i, j int) bool {
		return sortKey(matched[i]) < sortKey(matched[j])
	})
	sort.Strings(res.Typos)

	for _, name := range matched {
		full := filepath.Join(rootDir, name)
		if isJSFile(name) {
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

	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return Entry{}, false, fmt.Errorf("覆写文件 %q YAML 解析失败：%v", name, err)
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return Entry{}, true, nil
	}
	var parsed any
	if err := doc.Decode(&parsed); err != nil {
		return Entry{}, false, fmt.Errorf("覆写文件 %q YAML 解析失败：%v", name, err)
	}
	if parsed == nil {
		return Entry{}, true, nil
	}
	norm := NormalizeInPlace(parsed)
	m, ok := norm.(map[string]any)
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

	keyOrder := extractTopKeyOrder(&doc, m)

	// 按声明顺序检查元数据近失写法、已移除的 match 键及操作符静态规则
	for _, rawKey := range keyOrder {
		normKey := parseOverrideKey(strings.ToLower(strings.TrimSpace(rawKey))).Key
		if normKey == "match" {
			return Entry{}, false, fmt.Errorf("覆写文件 %q 使用了已移除的顶层 match 键，请改用 JS 覆写脚本（overwrite*.mjs / overwrite*.js）按订阅筛选", name)
		}
		if normKey != rawKey && normKey == "enabled" {
			return Entry{}, false, fmt.Errorf("覆写文件 %q 中的 %q 疑似元数据键 enabled（须精确小写且不带操作符）", name, rawKey)
		}
		pk := parseOverrideKey(rawKey)
		if err := validateParsedKey(rawKey, pk); err != nil {
			return Entry{}, false, fmt.Errorf("覆写文件 %q：%w", name, err)
		}
	}

	return Entry{
		Name:     name,
		Path:     fullPath,
		Kind:     "yaml",
		Enabled:  enabled,
		Data:     m,
		KeyOrder: keyOrder,
	}, false, nil
}

func extractTopKeyOrder(doc *yaml.Node, m map[string]any) []string {
	var rawKeys []string
	if doc != nil && doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		root := doc.Content[0]
		if root.Kind == yaml.MappingNode {
			rawKeys = make([]string, 0, len(root.Content)/2)
			for i := 0; i+1 < len(root.Content); i += 2 {
				rawKeys = append(rawKeys, root.Content[i].Value)
			}
		}
	}
	return resolveMergeKeys(m, rawKeys)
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

// HostFromURL 提取订阅 URL 的小写 hostname。
func HostFromURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

type jsScriptInput struct {
	Config       map[string]any `json:"config"`
	Subscription struct {
		Name string `json:"name"`
		URL  string `json:"url"`
		Host string `json:"host"`
	} `json:"subscription"`
}

type jsScriptOutput struct {
	Applied  bool           `json:"applied"`
	Config   map[string]any `json:"config"`
	Warnings []string       `json:"warnings"`
	Error    string         `json:"error"`
}

func minimalScriptEnv() []string {
	var env []string
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "BUN_INSTALL"} {
		if v, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+v)
		}
	}
	return env
}

func marshalScriptPayload(cfg map[string]any, scope Scope) ([]byte, error) {
	var in jsScriptInput
	in.Config = cfg
	in.Subscription.Name = scope.SubName
	in.Subscription.URL = scope.SubURL
	in.Subscription.Host = HostFromURL(scope.SubURL)
	return json.Marshal(in)
}

func runJSScript(ctx context.Context, bunBin, scriptPath string, payload []byte) (*jsScriptOutput, error) {
	if bunBin == "" || !paths.IsExecutableFile(bunBin) {
		return nil, errors.New("未找到 bun 运行时，无法执行 JS 覆写脚本（请先运行：brew install bun）")
	}

	outFile, err := os.CreateTemp("", "mihomo-cli-ow-*.json")
	if err != nil {
		return nil, fmt.Errorf("创建脚本协议临时文件失败：%w", err)
	}
	outPath := outFile.Name()
	_ = outFile.Chmod(0600)
	_ = outFile.Close()
	defer os.Remove(outPath)

	c, cancel := context.WithTimeout(ctx, scriptTimeout)
	defer cancel()

	// --no-env-file --config=/dev/null 与固定 cmd.Dir 彻底隔离调用者当前目录的 .env / bunfig.toml
	cmd := exec.CommandContext(c, bunBin, "--no-env-file", "--config=/dev/null", "-e", bunRunnerScript, scriptPath, outPath)
	cmd.Dir = filepath.Dir(scriptPath)
	cmd.Env = minimalScriptEnv()
	cmd.Stdin = bytes.NewReader(payload)
	var stderr bytes.Buffer
	cmd.Stdout = &stderr
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	if runErr != nil && errors.Is(c.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("脚本执行超时（超过 %v）", scriptTimeout)
	}

	rawOut, readErr := os.ReadFile(outPath)
	if runErr != nil {
		if readErr == nil && len(bytes.TrimSpace(rawOut)) > 0 {
			var errObj jsScriptOutput
			if json.Unmarshal(rawOut, &errObj) == nil && strings.TrimSpace(errObj.Error) != "" {
				return nil, fmt.Errorf("脚本执行失败：%s", firstLine(errObj.Error))
			}
		}
		return nil, fmt.Errorf("脚本执行失败：%s", extractErrorSummary(stderr.String(), runErr))
	}
	if readErr != nil || len(bytes.TrimSpace(rawOut)) == 0 {
		return nil, errors.New("脚本未输出协议结果")
	}

	var out jsScriptOutput
	dec := json.NewDecoder(bytes.NewReader(rawOut))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("脚本输出不是合法 JSON：%v", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("脚本输出包含多余尾随内容")
	}
	if strings.TrimSpace(out.Error) != "" {
		return nil, fmt.Errorf("脚本执行失败：%s", firstLine(out.Error))
	}
	if out.Applied && out.Config == nil {
		return nil, errors.New("脚本返回 applied=true 但缺少 config 对象")
	}
	if out.Config != nil {
		if norm, ok := NormalizeInPlace(out.Config).(map[string]any); ok {
			out.Config = norm
		}
	}
	return &out, nil
}

// Apply 按序应用覆写列表（JS 脚本在前、YAML 在后），返回新配置与详细报告。
func Apply(ctx context.Context, bunBin string, base map[string]any, entries []Entry, scope Scope) (map[string]any, ApplyReport, error) {
	result := deepCloneMap(base)
	var (
		report        ApplyReport
		cachedSnap    map[string][]byte
		cachedPayload []byte
	)

	for _, entry := range entries {
		if entry.Kind == "yaml" {
			if !entry.Enabled {
				report.Disabled = append(report.Disabled, entry.Name)
				continue
			}
			locked, hasTun := referencedProtectedKeys(entry.Data)
			appendProtectedWarnings(&report.Warnings, "覆写文件", entry.Name, locked, hasTun)
			if err := mergeLevelInPlace(result, entry.Data, entry.KeyOrder, true); err != nil {
				return nil, report, fmt.Errorf("覆写文件 %q 合并失败：%w", entry.Name, err)
			}
			report.Applied = append(report.Applied, entry.Name)
			cachedSnap, cachedPayload = nil, nil
			continue
		}

		// JS 外部脚本钩子（Bun 运行时）；前序脚本未命中时复用快照与序列化载荷
		if cachedSnap == nil {
			cachedSnap = snapshotProtected(result)
		}
		if cachedPayload == nil {
			var err error
			if cachedPayload, err = marshalScriptPayload(result, scope); err != nil {
				return nil, report, fmt.Errorf("覆写脚本 %q：%w", entry.Name, err)
			}
		}
		out, err := runJSScript(ctx, bunBin, entry.Path, cachedPayload)
		if err != nil {
			return nil, report, fmt.Errorf("覆写脚本 %q：%w", entry.Name, err)
		}
		for _, w := range out.Warnings {
			report.Warnings = append(report.Warnings, fmt.Sprintf("%s（脚本 %s）", w, entry.Name))
		}
		if !out.Applied {
			report.Ineligible = append(report.Ineligible, entry.Name)
			continue
		}
		result = out.Config
		report.Applied = append(report.Applied, entry.Name)
		locked, tunChanged := diffProtected(cachedSnap, result)
		appendProtectedWarnings(&report.Warnings, "覆写脚本", entry.Name, locked, tunChanged)
		cachedSnap, cachedPayload = nil, nil
	}

	return result, report, nil
}

// mergeLevelInPlace 就地合并覆写映射到已独占的 target 中，仅对来自 override 的值深拷贝防止污染 Entry.Data。
func mergeLevelInPlace(target, override map[string]any, keyOrder []string, parseOps bool) error {
	orderedKeys := resolveMergeKeys(override, keyOrder)
	for _, rawKey := range orderedKeys {
		val := override[rawKey]
		key := rawKey
		var pk parsedKey
		if parseOps {
			pk = parseOverrideKey(rawKey)
			if err := validateParsedKey(rawKey, pk); err != nil {
				return err
			}
			key = pk.Key
		}

		existing, exists := target[key]
		if pk.ArrayPrepend || pk.ArrayAppend {
			if val == nil {
				continue
			}
			var existSlice []any
			if exists && existing != nil {
				s, ok := existing.([]any)
				if !ok {
					return fmt.Errorf("覆写键 %q 使用了数组拼接，但 %q 当前不是数组", rawKey, key)
				}
				existSlice = s
			}
			var addSlice []any
			if s, ok := val.([]any); ok {
				addSlice = deepCloneSlice(s)
			} else {
				addSlice = []any{DeepClone(val)}
			}
			combined := make([]any, 0, len(addSlice)+len(existSlice))
			if pk.ArrayPrepend {
				combined = append(combined, addSlice...)
				combined = append(combined, existSlice...)
			} else {
				combined = append(combined, existSlice...)
				combined = append(combined, addSlice...)
			}
			target[key] = combined
			continue
		}

		if pk.ForceOverwrite {
			target[key] = DeepClone(val)
			continue
		}

		if valMap, ok1 := val.(map[string]any); ok1 {
			if existMap, ok2 := existing.(map[string]any); ok2 {
				if err := mergeLevelInPlace(existMap, valMap, nil, false); err != nil {
					return err
				}
				continue
			}
		}

		target[key] = DeepClone(val)
	}
	return nil
}

func resolveMergeKeys(m map[string]any, preferred []string) []string {
	out := make([]string, 0, len(m))
	seen := make(map[string]struct{}, len(m))
	for _, k := range preferred {
		if _, ok := m[k]; !ok {
			continue
		}
		if _, dup := seen[k]; !dup {
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	if len(out) < len(m) {
		rest := make([]string, 0, len(m)-len(out))
		for k := range m {
			if _, dup := seen[k]; !dup {
				rest = append(rest, k)
			}
		}
		sort.Strings(rest)
		out = append(out, rest...)
	}
	return out
}

func marshalKey(m map[string]any, key string) ([]byte, bool) {
	v, ok := m[key]
	if !ok {
		return nil, false
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	return raw, true
}

func referencedProtectedKeys(m map[string]any) (locked []string, hasTun bool) {
	seen := make(map[string]struct{})
	for rawKey := range m {
		k := parseOverrideKey(rawKey).Key
		if k == "tun" {
			hasTun = true
			continue
		}
		if _, ok := lockedKeySet[k]; ok {
			if _, dup := seen[k]; !dup {
				seen[k] = struct{}{}
				locked = append(locked, k)
			}
		}
	}
	sort.Strings(locked)
	return locked, hasTun
}

func snapshotProtected(m map[string]any) map[string][]byte {
	snap := make(map[string][]byte)
	for _, k := range ProtectedConfigKeys {
		if raw, ok := marshalKey(m, k); ok {
			snap[k] = raw
		}
	}
	return snap
}

func diffProtected(before map[string][]byte, after map[string]any) (locked []string, tunChanged bool) {
	for _, k := range ProtectedConfigKeys {
		aRaw, has := marshalKey(after, k)
		if !has {
			continue
		}
		bRaw, had := before[k]
		if !had || !bytes.Equal(bRaw, aRaw) {
			if k == "tun" {
				tunChanged = true
			} else {
				locked = append(locked, k)
			}
		}
	}
	return locked, tunChanged
}

func appendProtectedWarnings(warnings *[]string, kindLabel, name string, locked []string, hasTun bool) {
	if len(locked) > 0 {
		*warnings = append(*warnings, fmt.Sprintf("%s %s 中的系统锁定键已忽略：%s", kindLabel, name, strings.Join(locked, ", ")))
	}
	if hasTun {
		*warnings = append(*warnings, fmt.Sprintf("%s %s 中的 tun 配置已忽略（mihomo-cli 仅支持 Mixed 模式）", kindLabel, name))
	}
}

// NormalizeInPlace 递归就地将独占解码树中的 map[any]any 规整为 map[string]any，并将 json.Number 优先还原为精确 int64。
func NormalizeInPlace(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			x[k] = NormalizeInPlace(val)
		}
		return x
	case map[any]any:
		dst := make(map[string]any, len(x))
		for k, val := range x {
			dst[fmt.Sprint(k)] = NormalizeInPlace(val)
		}
		return dst
	case []any:
		for i, item := range x {
			x[i] = NormalizeInPlace(item)
		}
		return x
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	default:
		return v
	}
}

// DeepClone 递归深拷贝由 map/slice 构成的配置树，避免合并或修改默认值时共享底层引用。
func DeepClone(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return deepCloneMap(x)
	case []any:
		return deepCloneSlice(x)
	default:
		return v
	}
}

func deepCloneMap(src map[string]any) map[string]any {
	if src == nil {
		return make(map[string]any)
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = DeepClone(v)
	}
	return dst
}

func deepCloneSlice(src []any) []any {
	dst := make([]any, len(src))
	for i, item := range src {
		dst[i] = DeepClone(item)
	}
	return dst
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return strings.TrimSpace(s[:idx])
	}
	return s
}

func extractErrorSummary(stderr string, fallback error) string {
	for _, line := range strings.Split(stderr, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "error:") || strings.HasPrefix(t, "SyntaxError:") || strings.HasPrefix(t, "ReferenceError:") || strings.HasPrefix(t, "TypeError:") {
			return t
		}
	}
	if msg := firstLine(stderr); msg != "" {
		return msg
	}
	return fallback.Error()
}
