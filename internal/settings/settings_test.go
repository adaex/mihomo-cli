package settings

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/adaex/mihomo-cli/internal/paths"
)

func TestLoadSaveAndResolveSub(t *testing.T) {
	root := t.TempDir()
	layout := paths.Layout{
		RootDir:       root,
		SubsDir:       filepath.Join(root, "subscriptions"),
		LogsDir:       filepath.Join(root, "logs"),
		DataDir:       filepath.Join(root, "data"),
		RuntimeDir:    filepath.Join(root, "runtime"),
		SettingsFile:  filepath.Join(root, "settings.json"),
		SubsCacheFile: filepath.Join(root, "subscriptions", "cache.json"),
	}

	s := &Settings{
		Subscriptions: []Subscription{
			{Name: "mini0", URL: "https://a.example.com/mini.yaml"},
			{Name: "mini1", URL: "https://b.example.com/mini.yaml"},
			{Name: "edu1", URL: "https://a.example.com/edu.yaml"},
		},
		ActiveSubscription: "mini0",
	}
	if err := Save(layout, s); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(layout.SettingsFile)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("expected 0600 settings.json, got %v %v", st.Mode().Perm(), err)
	}

	loaded, err := Load(layout)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ActiveSub() == nil || loaded.ActiveSub().Name != "mini0" || !loaded.IsOverwriteEnabled() {
		t.Fatalf("unexpected loaded settings: %+v", loaded)
	}

	got, err := ResolveSub(loaded.Subscriptions, "edu")
	if err != nil || got.Name != "edu1" {
		t.Fatalf("expected prefix resolve edu1, got %+v %v", got, err)
	}
	if _, err := ResolveSub(loaded.Subscriptions, "mini"); err == nil {
		t.Fatal("expected ambiguous error for mini")
	}
}

func TestPortsAndStale(t *testing.T) {
	p1, p2 := 7890, 7890
	s := &Settings{Ports: &PortsConfig{Mixed: &p1, Controller: &p2}}
	if _, _, err := s.GetPorts(); err == nil {
		t.Fatal("expected equal port error")
	}

	m, c, err := (&Settings{}).GetPorts()
	if err != nil || m != 7890 || c != 9090 {
		t.Fatalf("unexpected default ports: %d %d %v", m, c, err)
	}

	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	oldEntry := CacheEntry{UpdatedAt: now.Add(-13 * time.Hour).Format(time.RFC3339)}
	freshEntry := CacheEntry{UpdatedAt: now.Add(-2 * time.Hour).Format(time.RFC3339)}
	futureEntry := CacheEntry{UpdatedAt: now.Add(2 * time.Hour).Format(time.RFC3339)}
	if !NeedsAutoUpdate(oldEntry, now) || !NeedsAutoUpdate(CacheEntry{}, now) || !NeedsAutoUpdate(futureEntry, now) {
		t.Fatal("expected stale/empty/future entry to trigger auto-update")
	}
	if NeedsAutoUpdate(freshEntry, now) {
		t.Fatal("expected fresh entry not to trigger auto-update")
	}
}

func TestLoadHandlesReadErrorAndUnsafeSubName(t *testing.T) {
	root := t.TempDir()
	// 目录冒充 settings.json 触发非 ENOENT 读错误，Load 仍应返回非空 Settings 避免调用方空指针 panic
	dirAsFile := filepath.Join(root, "settings-dir")
	if err := os.MkdirAll(dirAsFile, 0700); err != nil {
		t.Fatal(err)
	}
	st, err := Load(paths.Layout{SettingsFile: dirAsFile})
	if err == nil || st == nil {
		t.Fatalf("expected non-nil fallback Settings with error, got st=%v err=%v", st, err)
	}

	// 非法订阅名（路径穿越）必须被拒绝
	badFile := filepath.Join(root, "bad-settings.json")
	if err := os.WriteFile(badFile, []byte(`{"subscriptions":[{"name":"../evil","url":"https://a.example.com/sub"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(paths.Layout{SettingsFile: badFile}); err == nil {
		t.Fatal("expected unsafe subscription name error")
	}
}
