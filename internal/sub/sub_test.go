package sub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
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
