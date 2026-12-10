package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/adaex/mihomo-cli/internal/paths"
)

const (
	DefaultMixedPort           = 7890
	DefaultControllerPort      = 9090
	DefaultUpdateIntervalHours = 12
)

var reSafeSubName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

type Subscription struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type PortsConfig struct {
	Mixed      *int `json:"mixed,omitempty"`
	Controller *int `json:"controller,omitempty"`
}

// Settings 与现有 ~/.mihomo-cli/settings.json schema 100% 兼容。
type Settings struct {
	Subscriptions      []Subscription `json:"subscriptions,omitempty"`
	ActiveSubscription string         `json:"active_subscription,omitempty"`
	OverwriteEnabled   *bool          `json:"overwrite_enabled,omitempty"`
	Ports              *PortsConfig   `json:"ports,omitempty"`
	ControllerSecret   string         `json:"controller_secret,omitempty"`
}

// CacheEntry 与现有 ~/.mihomo-cli/subscriptions/cache.json schema 100% 兼容。
type CacheEntry struct {
	UpdatedAt      string   `json:"updated_at,omitempty"`
	Upload         *float64 `json:"upload,omitempty"`
	Download       *float64 `json:"download,omitempty"`
	Total          *float64 `json:"total,omitempty"`
	Expire         *float64 `json:"expire,omitempty"`
	UpdateInterval *int     `json:"update_interval,omitempty"`
	WebPageURL     string   `json:"web_page_url,omitempty"`
	Username       string   `json:"username,omitempty"`
}

type SubCache map[string]CacheEntry

// IsSafeSubName 校验订阅名称（防止路径穿越与特殊字符）。
func IsSafeSubName(name string) bool {
	return reSafeSubName.MatchString(name) && !strings.Contains(name, "..")
}

// IsOverwriteEnabled 返回全局覆写开关（缺省为 true）。
func (s *Settings) IsOverwriteEnabled() bool {
	if s.OverwriteEnabled == nil {
		return true
	}
	return *s.OverwriteEnabled
}

// GetPorts 解析并校验混合端口与控制器端口。
func (s *Settings) GetPorts() (mixed int, controller int, err error) {
	mixed = DefaultMixedPort
	controller = DefaultControllerPort
	if s.Ports == nil {
		return mixed, controller, nil
	}
	if s.Ports.Mixed != nil {
		if *s.Ports.Mixed < 1 || *s.Ports.Mixed > 65535 {
			return 0, 0, fmt.Errorf("settings.json 的 ports.mixed 需为 1-65535 的整数，当前是 %d", *s.Ports.Mixed)
		}
		mixed = *s.Ports.Mixed
	}
	if s.Ports.Controller != nil {
		if *s.Ports.Controller < 1 || *s.Ports.Controller > 65535 {
			return 0, 0, fmt.Errorf("settings.json 的 ports.controller 需为 1-65535 的整数，当前是 %d", *s.Ports.Controller)
		}
		controller = *s.Ports.Controller
	}
	if mixed == controller {
		return 0, 0, fmt.Errorf("ports.mixed 与 ports.controller 不能相同（当前均为 %d）", mixed)
	}
	return mixed, controller, nil
}

// ActiveSub 返回当前激活订阅（缺省回落首条）。
func (s *Settings) ActiveSub() *Subscription {
	if len(s.Subscriptions) == 0 {
		return nil
	}
	if s.ActiveSubscription != "" {
		for i := range s.Subscriptions {
			if s.Subscriptions[i].Name == s.ActiveSubscription {
				return &s.Subscriptions[i]
			}
		}
	}
	return &s.Subscriptions[0]
}

// ResolveSub 按 精确 → 前缀 → 包含（忽略大小写）匹配唯一订阅。
func ResolveSub(subs []Subscription, pattern string) (*Subscription, error) {
	lp := strings.ToLower(strings.TrimSpace(pattern))
	if lp == "" {
		return nil, errors.New("订阅名不能为空")
	}
	var exact, prefix, contains []Subscription
	for _, s := range subs {
		ln := strings.ToLower(s.Name)
		switch {
		case ln == lp:
			exact = append(exact, s)
		case strings.HasPrefix(ln, lp):
			prefix = append(prefix, s)
		case strings.Contains(ln, lp):
			contains = append(contains, s)
		}
	}
	var matched []Subscription
	switch {
	case len(exact) > 0:
		matched = exact
	case len(prefix) > 0:
		matched = prefix
	default:
		matched = contains
	}
	if len(matched) == 0 {
		return nil, fmt.Errorf("未找到匹配 %q 的订阅", pattern)
	}
	if len(matched) == 1 {
		res := matched[0]
		return &res, nil
	}
	names := make([]string, len(matched))
	for i, m := range matched {
		names[i] = m.Name
	}
	return nil, fmt.Errorf("匹配到多个订阅（%s），请更精确指定", strings.Join(names, ", "))
}

// Load 读取 settings.json（不存在返空结构体，损坏自动保留首份 .bak 备份）。
func Load(layout paths.Layout) (*Settings, error) {
	raw, err := os.ReadFile(layout.SettingsFile)
	if err != nil {
		if os.IsNotExist(err) {
			return &Settings{}, nil
		}
		return nil, err
	}
	// 严格要求顶层 JSON 对象
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		backupCorrupt(layout.SettingsFile)
		return &Settings{}, fmt.Errorf("settings.json 损坏（已备份 .bak），请检查文件内容")
	}
	var s Settings
	if err := json.Unmarshal(raw, &s); err != nil {
		backupCorrupt(layout.SettingsFile)
		return &Settings{}, fmt.Errorf("settings.json 字段格式错误：%w", err)
	}
	return &s, nil
}

// Save 原子写回 settings.json（0600 权限）。
func Save(layout paths.Layout, s *Settings) error {
	if err := layout.EnsureDirs(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return paths.AtomicWriteFile(layout.SettingsFile, data, 0600)
}

// LoadCache 读取 subscriptions/cache.json（不存在返空表）。
func LoadCache(layout paths.Layout) SubCache {
	raw, err := os.ReadFile(layout.SubsCacheFile)
	if err != nil {
		return make(SubCache)
	}
	var c SubCache
	if err := json.Unmarshal(raw, &c); err != nil || c == nil {
		backupCorrupt(layout.SubsCacheFile)
		return make(SubCache)
	}
	return c
}

// SaveCache 原子写回 subscriptions/cache.json（0600 权限）。
func SaveCache(layout paths.Layout, c SubCache) error {
	if err := layout.EnsureDirs(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return paths.AtomicWriteFile(layout.SubsCacheFile, data, 0600)
}

// IsStale 判断订阅缓存是否已超过更新间隔（默认 12 小时）。
func IsStale(entry CacheEntry, now time.Time) bool {
	if entry.UpdatedAt == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, entry.UpdatedAt)
	if err != nil {
		t, err = time.Parse(time.RFC3339Nano, entry.UpdatedAt)
		if err != nil {
			return false
		}
	}
	if t.After(now) {
		return false
	}
	hours := DefaultUpdateIntervalHours
	if entry.UpdateInterval != nil && *entry.UpdateInterval > 0 {
		hours = *entry.UpdateInterval
	}
	return now.Sub(t) > time.Duration(hours)*time.Hour
}

func backupCorrupt(file string) {
	bak := file + ".bak"
	if _, err := os.Stat(bak); err == nil {
		return // 保留第一份原始备份
	}
	if data, err := os.ReadFile(file); err == nil {
		_ = os.WriteFile(bak, data, 0600)
	}
}
