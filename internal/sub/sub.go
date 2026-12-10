package sub

import (
	"context"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/adaex/mihomo-cli/internal/config"
	"github.com/adaex/mihomo-cli/internal/paths"
	"github.com/adaex/mihomo-cli/internal/settings"
)

const (
	defaultDownloadTimeout = 30 * time.Second
	maxSubBytes            = 32 * 1024 * 1024 // 32 MiB 上限
	userAgent              = "clash.meta/mihomo-cli"
)

var reContentDisp = regexp.MustCompile(`(?i)filename\s*=\s*["']?([^"';\s]+)["']?`)

// DownloadResult 封装一次订阅下载的原始内容与响应头元数据。
type DownloadResult struct {
	Raw      []byte
	Entry    settings.CacheEntry
	ViaProxy bool
}

// ValidateURL 校验订阅 URL 是否为合法 http/https 地址。
func ValidateURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("订阅 URL 无效（需以 http:// 或 https:// 开头）")
	}
	return u.String(), nil
}

// DeriveName 从 URL 推导默认订阅名（当用户未传 name 参数时）。
func DeriveName(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "sub"
	}
	base := path.Base(u.Path)
	base = strings.TrimSuffix(base, ".yaml")
	base = strings.TrimSuffix(base, ".yml")
	if base != "" && base != "." && base != "/" && settings.IsSafeSubName(base) {
		return base
	}
	host := strings.Split(u.Hostname(), ".")[0]
	if host != "" && settings.IsSafeSubName(host) {
		return host
	}
	return "sub"
}

// Download 下载订阅内容：
// 显式使用 Proxy: nil 隔离 shell 代理环境避免自死循环；若直连失败且本机 mixed 端口在听，则自动通过本机代理重试一次。
func Download(ctx context.Context, rawURL string, localMixedPort int, timeout time.Duration) (*DownloadResult, error) {
	if timeout <= 0 {
		timeout = defaultDownloadTimeout
	}
	res, err := fetchOnce(ctx, rawURL, "", timeout)
	if err == nil {
		return res, nil
	}
	if localMixedPort > 0 && isPortListening("127.0.0.1", localMixedPort) {
		proxyAddr := fmt.Sprintf("http://127.0.0.1:%d", localMixedPort)
		if res2, err2 := fetchOnce(ctx, rawURL, proxyAddr, timeout); err2 == nil {
			res2.ViaProxy = true
			return res2, nil
		}
	}
	return nil, err
}

func fetchOnce(ctx context.Context, rawURL string, proxyURL string, timeout time.Duration) (*DownloadResult, error) {
	tr := &http.Transport{
		Proxy: nil, // 显式隔离 HTTP_PROXY / ALL_PROXY，避免自代理死循环
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 15 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	if proxyURL != "" {
		if pu, err := url.Parse(proxyURL); err == nil {
			tr.Proxy = http.ProxyURL(pu)
		}
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d %s", resp.StatusCode, resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSubBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxSubBytes {
		return nil, fmt.Errorf("订阅内容超过 %d MiB 限制", maxSubBytes/(1024*1024))
	}

	// 验证下载内容为合法 YAML 映射，避免用错误页面覆盖已有好缓存
	if _, err := config.ParseYAML(body, "下载的订阅"); err != nil {
		return nil, err
	}

	entry := ParseHeaders(resp.Header, time.Now())
	return &DownloadResult{
		Raw:   body,
		Entry: entry,
	}, nil
}

// ParseHeaders 解析机场常见订阅响应头（Subscription-Userinfo / Profile-Update-Interval 等）。
func ParseHeaders(h http.Header, now time.Time) settings.CacheEntry {
	entry := settings.CacheEntry{
		UpdatedAt: now.UTC().Format(time.RFC3339),
	}
	if ui := h.Get("Subscription-Userinfo"); ui != "" {
		for _, part := range strings.Split(ui, ";") {
			kv := strings.SplitN(part, "=", 2)
			if len(kv) != 2 {
				continue
			}
			k := strings.ToLower(strings.TrimSpace(kv[0]))
			v := strings.TrimSpace(kv[1])
			num, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(num) || math.IsInf(num, 0) || num < 0 {
				continue
			}
			n := num
			switch k {
			case "upload":
				entry.Upload = &n
			case "download":
				entry.Download = &n
			case "total":
				entry.Total = &n
			case "expire":
				entry.Expire = &n
			}
		}
	}
	if iv := strings.TrimSpace(h.Get("Profile-Update-Interval")); iv != "" {
		if n, err := strconv.Atoi(iv); err == nil && n > 0 {
			entry.UpdateInterval = &n
		}
	}
	if web := sanitizeText(h.Get("Profile-Web-Page-Url")); web != "" {
		entry.WebPageURL = web
	}
	if cd := h.Get("Content-Disposition"); cd != "" {
		if m := reContentDisp.FindStringSubmatch(cd); len(m) == 2 {
			parts := strings.Split(m[1], "/")
			if name := sanitizeText(parts[len(parts)-1]); name != "" {
				entry.Username = name
			}
		}
	}
	return entry
}

// SaveDownloaded 原子写入订阅原始 YAML 并更新 subscriptions/cache.json。
func SaveDownloaded(layout paths.Layout, name string, res *DownloadResult) error {
	if err := layout.EnsureDirs(); err != nil {
		return err
	}
	if err := paths.AtomicWriteFile(layout.SubRawPath(name), res.Raw, 0600); err != nil {
		return err
	}
	cache := settings.LoadCache(layout)
	cache[name] = res.Entry
	return settings.SaveCache(layout, cache)
}

// ReadRaw 读取指定订阅的本地缓存 YAML。
func ReadRaw(layout paths.Layout, name string) ([]byte, error) {
	raw, err := os.ReadFile(layout.SubRawPath(name))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("订阅 %q 尚未下载缓存，请先运行 mh sub update %s", name, name)
		}
		return nil, err
	}
	return raw, nil
}

// MaskURL 对订阅 URL 中的路径与查询参数脱敏，防泄露 token。
func MaskURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "***"
	}
	return fmt.Sprintf("%s://%s/***", u.Scheme, u.Host)
}

// FormatBytes 格式化字节数（GiB / MiB）。
func FormatBytes(b float64) string {
	const (
		kb = 1024
		mb = kb * 1024
		gb = mb * 1024
	)
	switch {
	case b >= gb:
		return fmt.Sprintf("%.1f GB", b/gb)
	case b >= mb:
		return fmt.Sprintf("%.1f MB", b/mb)
	default:
		return fmt.Sprintf("%.0f KB", b/kb)
	}
}

// FormatTraffic 返回用量与到期摘要（用于 sub list 与 status）。
func FormatTraffic(e settings.CacheEntry) string {
	var parts []string
	if e.Total != nil && *e.Total > 0 {
		used := 0.0
		if e.Upload != nil {
			used += *e.Upload
		}
		if e.Download != nil {
			used += *e.Download
		}
		pct := used / *e.Total * 100
		parts = append(parts, fmt.Sprintf("%s / %s (%.0f%%)", FormatBytes(used), FormatBytes(*e.Total), pct))
	}
	if e.Expire != nil && *e.Expire > 0 {
		exp := time.Unix(int64(*e.Expire), 0)
		label := "到期 " + exp.Format("2006-01-02")
		if time.Now().After(exp) {
			label += " [已过期]"
		}
		parts = append(parts, label)
	}
	return strings.Join(parts, "，")
}

func isPortListening(host string, port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), 500*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func sanitizeText(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	return b.String()
}
