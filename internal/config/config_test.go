package config

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/adaex/mihomo-cli/internal/overwrite"
	"github.com/adaex/mihomo-cli/internal/paths"
	"github.com/adaex/mihomo-cli/internal/settings"
)

func TestBuildDefaultsLockedStripAndDnsCompact(t *testing.T) {
	root := t.TempDir()
	layout := paths.Layout{
		RootDir:    root,
		SubsDir:    filepath.Join(root, "subscriptions"),
		LogsDir:    filepath.Join(root, "logs"),
		DataDir:    filepath.Join(root, "data"),
		RuntimeDir: filepath.Join(root, "runtime"),
	}

	subYAML := []byte(`
mixed-port: 12345
allow-lan: true
external-controller: 0.0.0.0:9999
secret: evil-secret
tls:
  certificate: bad
dns:
  enable: true
  direct-nameserver:
    - https://223.5.5.5/dns-query
    - https://dns.alidns.com/dns-query
    - https://1.12.12.12/dns-query
    - https://doh.pub/dns-query
proxies:
  - name: TW-1
    type: ss
    server: 1.2.3.4
    port: 443
proxy-groups:
  - name: Auto
    type: url-test
    url: https://www.gstatic.com/generate_204
    interval: 300
    proxies: [TW-1]
rules:
  - MATCH,Auto
`)

	st := &settings.Settings{ControllerSecret: "my-secret"}
	res, err := Build(context.Background(), layout, st, subYAML, overwrite.Scope{SubName: "mini0"})
	if err != nil {
		t.Fatal(err)
	}

	if res.Config["geo-auto-update"] != false {
		t.Fatalf("expected geo-auto-update=false by default, got %v", res.Config["geo-auto-update"])
	}
	if res.Config["mixed-port"] != 7890 || res.Config["allow-lan"] != false || res.Config["external-controller"] != "127.0.0.1:9090" {
		t.Fatalf("locked inbound/controller settings not enforced: %+v", res.Config)
	}
	if _, hasTLS := res.Config["tls"]; hasTLS {
		t.Fatal("tls locked section must be stripped")
	}
	if res.Config["secret"] != "my-secret" {
		t.Fatalf("expected settings controller_secret preserved, got %v", res.Config["secret"])
	}

	// 验证国内 DNS 去重与 url-test 默认 tolerance 50
	dns := res.Config["dns"].(map[string]any)
	ns := dns["direct-nameserver"].([]any)
	if len(ns) != 2 {
		t.Fatalf("expected 2 compacted domestic DNS servers, got %+v", ns)
	}
	grp := res.Config["proxy-groups"].([]any)[0].(map[string]any)
	if grp["tolerance"] != 50 {
		t.Fatalf("expected default tolerance 50, got %v", grp["tolerance"])
	}

	redacted := RedactYAML(res.YAML)
	if strings.Contains(redacted, "my-secret") || !strings.Contains(redacted, `secret: "***"`) {
		t.Fatalf("expected secret redacted:\n%s", redacted)
	}
}

func TestValidateWithFakeKernel(t *testing.T) {
	root := t.TempDir()
	fakeBin := filepath.Join(root, "fake-mihomo")
	_ = os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0755)
	layout := paths.Layout{
		RootDir:    root,
		SubsDir:    filepath.Join(root, "subscriptions"),
		LogsDir:    filepath.Join(root, "logs"),
		DataDir:    filepath.Join(root, "data"),
		RuntimeDir: filepath.Join(root, "runtime"),
		MihomoBin:  fakeBin,
	}
	if err := ValidateWithKernel(context.Background(), layout, "mixed-port: 7890\n"); err != nil {
		t.Fatalf("expected fake kernel validation pass: %v", err)
	}
}
