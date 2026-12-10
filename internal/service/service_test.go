package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/adaex/mihomo-cli/internal/paths"
)

func TestRenderPlistAndSymlink(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "mihomo")
	_ = os.WriteFile(fakeBin, []byte("#!/bin/sh\necho Mihomo Meta v1.19.34\n"), 0755)

	layout := paths.Layout{
		RootDir:      dir,
		SubsDir:      filepath.Join(dir, "subscriptions"),
		LogsDir:      filepath.Join(dir, "logs"),
		DataDir:      filepath.Join(dir, "data"),
		RuntimeDir:   filepath.Join(dir, "runtime"),
		ConfigFile:   filepath.Join(dir, "runtime", "config.yaml"),
		ServiceBin:   filepath.Join(dir, "runtime", "mihomo-cli-service"),
		LogFile:      filepath.Join(dir, "logs", "mihomo-cli-service.log"),
		ServiceLabel: paths.DefaultServiceLabel,
		MihomoBin:    fakeBin,
	}

	if err := EnsureServiceSymlink(layout); err != nil {
		t.Fatal(err)
	}
	target, err := os.Readlink(layout.ServiceBin)
	if err != nil || target != fakeBin {
		t.Fatalf("unexpected symlink: %q %v", target, err)
	}

	plist := RenderPlist(layout)
	if !strings.Contains(plist, "<string>local.mihomo-cli-service</string>") ||
		!strings.Contains(plist, layout.ServiceBin) ||
		!strings.Contains(plist, layout.LogFile) {
		t.Fatalf("unexpected plist:\n%s", plist)
	}
}

func TestHotReload(t *testing.T) {
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/configs" || r.URL.RawQuery != "force=true" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotPath = body["path"]
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())

	if err := HotReload(context.Background(), port, "sec123", "/tmp/config.yaml"); err != nil {
		t.Fatalf("HotReload failed: %v", err)
	}
	if gotAuth != "Bearer sec123" || gotPath != "/tmp/config.yaml" {
		t.Fatalf("unexpected hot reload request: auth=%q path=%q", gotAuth, gotPath)
	}
}
