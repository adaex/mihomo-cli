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
	if !IsStale(oldEntry, now) {
		t.Fatal("expected >12h entry stale")
	}
	freshEntry := CacheEntry{UpdatedAt: now.Add(-2 * time.Hour).Format(time.RFC3339)}
	if IsStale(freshEntry, now) {
		t.Fatal("expected 2h entry fresh")
	}
}
