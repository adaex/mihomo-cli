package sub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/adaex/mihomo-cli/internal/paths"
)

func TestDownloadIgnoresEnvProxyAndParsesHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Subscription-Userinfo", "upload=1048576; download=2097152; total=10737418240; expire=1900000000")
		w.Header().Set("Profile-Update-Interval", "24")
		w.Header().Set("Content-Disposition", `attachment; filename="mini0.yaml"`)
		_, _ = w.Write([]byte("proxies:\n  - name: N1\n    type: ss\n    server: 1.1.1.1\n    port: 443\nrules:\n  - MATCH,DIRECT\n"))
	}))
	defer srv.Close()

	// 即使环境里设了坏代理，Download 也必须通过 Proxy: nil 隔离不受影响
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "socks5://127.0.0.1:1")

	res, err := Download(context.Background(), srv.URL, 0, 5*time.Second)
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if res.Entry.UpdateInterval == nil || *res.Entry.UpdateInterval != 24 {
		t.Fatalf("expected update_interval=24, got %+v", res.Entry)
	}
	if res.Entry.Total == nil || *res.Entry.Total != 10737418240 || res.Entry.Username != "mini0.yaml" {
		t.Fatalf("unexpected parsed headers: %+v", res.Entry)
	}
	if MaskURL("https://update.example.com/secret/token/mini.yaml") != "https://update.example.com/***" {
		t.Fatal("unexpected MaskURL output")
	}
}

func TestDownloadRejectsErrorJSONMasksTokenAndDeduplicatesStatus(t *testing.T) {
	// 1. HTTP 200 但返回 JSON 错误页时不能被当成合法订阅覆盖缓存
	jsonErrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"error": "token expired"}`))
	}))
	defer jsonErrSrv.Close()

	_, err := Download(context.Background(), jsonErrSrv.URL, 0, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "token expired") {
		t.Fatalf("expected JSON error payload rejected with server message, got %v", err)
	}

	// 2. HTTP 404 不应重复打印两次状态码
	notFoundSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer notFoundSrv.Close()

	_, err = Download(context.Background(), notFoundSrv.URL, 0, 5*time.Second)
	if err == nil || strings.Contains(err.Error(), "404 404") || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("unexpected HTTP 404 error formatting: %v", err)
	}

	// 3. 网络错误不能泄露 URL 中的 token
	_, err = Download(context.Background(), "http://127.0.0.1:1/sub?token=SUPER_SECRET_TOKEN", 0, time.Second)
	if err == nil || strings.Contains(err.Error(), "SUPER_SECRET_TOKEN") {
		t.Fatalf("expected network error to mask secret token, got %v", err)
	}

	// 4. SaveDownloaded 在 cache.json 写入失败时回滚已有原始文件
	root := t.TempDir()
	subsDir := filepath.Join(root, "subscriptions")
	_ = os.MkdirAll(subsDir, 0700)
	// 用目录占位 cache.json 触发 SaveCache 失败
	_ = os.MkdirAll(filepath.Join(subsDir, "cache.json"), 0700)
	layout := paths.Layout{
		RootDir:       root,
		SubsDir:       subsDir,
		LogsDir:       filepath.Join(root, "logs"),
		DataDir:       filepath.Join(root, "data"),
		RuntimeDir:    filepath.Join(root, "runtime"),
		SubsCacheFile: filepath.Join(subsDir, "cache.json"),
	}
	orig := []byte("proxies:\n  - name: OLD\n")
	_ = os.WriteFile(layout.SubRawPath("mini0"), orig, 0600)
	err = SaveDownloaded(layout, "mini0", &DownloadResult{Raw: []byte("proxies:\n  - name: NEW\n")})
	if err == nil {
		t.Fatal("expected SaveDownloaded error when cache.json is a directory")
	}
	after, _ := os.ReadFile(layout.SubRawPath("mini0"))
	if string(after) != string(orig) {
		t.Fatalf("expected rollback to original raw YAML, got %q", string(after))
	}
}
