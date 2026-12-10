package paths

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const (
	DefaultServiceLabel = "local.mihomo-cli-service"
	ServiceBinaryName   = "mihomo-cli-service"
	MaxLogBytes         = 2 * 1024 * 1024 // 2 MiB
)

var reServiceLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// Layout 集中管理全部运行态路径（通过 MIHOMO_CLI_DIR / MIHOMO_CLI_SERVICE_LABEL 支持测试完全隔离）。
type Layout struct {
	RootDir        string
	SubsDir        string
	LogsDir        string
	DataDir        string
	RuntimeDir     string
	SettingsFile   string
	SubsCacheFile  string
	ConfigFile     string
	ServiceBin     string
	LogFile        string
	LockFile       string
	ServiceLabel   string
	LaunchAgentDir string
	PlistFile      string
	MihomoBin      string
}

// Resolve 根据当前环境构建隔离安全的路径布局。
func Resolve() (Layout, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Layout{}, err
	}
	root := strings.TrimSpace(os.Getenv("MIHOMO_CLI_DIR"))
	if root == "" {
		root = filepath.Join(home, ".mihomo-cli")
	}

	label := DefaultServiceLabel
	if raw := strings.TrimSpace(os.Getenv("MIHOMO_CLI_SERVICE_LABEL")); raw != "" {
		if !IsValidServiceLabel(raw) {
			return Layout{}, fmt.Errorf("MIHOMO_CLI_SERVICE_LABEL 无效：%q（仅允许字母/数字/点/下划线/短横线且不能含 ..）", raw)
		}
		label = raw
	}

	laDir := strings.TrimSpace(os.Getenv("MIHOMO_CLI_LAUNCH_AGENTS_DIR"))
	if laDir == "" {
		laDir = filepath.Join(home, "Library", "LaunchAgents")
	}

	mihomoBin := strings.TrimSpace(os.Getenv("MIHOMO_BIN"))
	if mihomoBin == "" {
		mihomoBin = FindMihomoBin()
	}

	subsDir := filepath.Join(root, "subscriptions")
	logsDir := filepath.Join(root, "logs")
	dataDir := filepath.Join(root, "data")
	runtimeDir := filepath.Join(root, "runtime")

	return Layout{
		RootDir:        root,
		SubsDir:        subsDir,
		LogsDir:        logsDir,
		DataDir:        dataDir,
		RuntimeDir:     runtimeDir,
		SettingsFile:   filepath.Join(root, "settings.json"),
		SubsCacheFile:  filepath.Join(subsDir, "cache.json"),
		ConfigFile:     filepath.Join(runtimeDir, "config.yaml"),
		ServiceBin:     filepath.Join(runtimeDir, ServiceBinaryName),
		LogFile:        filepath.Join(logsDir, ServiceBinaryName+".log"),
		LockFile:       filepath.Join(root, "mihomo-cli.lock"),
		ServiceLabel:   label,
		LaunchAgentDir: laDir,
		PlistFile:      filepath.Join(laDir, label+".plist"),
		MihomoBin:      mihomoBin,
	}, nil
}

// IsValidServiceLabel 校验 launchd label 安全性，防止路径穿越。
func IsValidServiceLabel(label string) bool {
	return reServiceLabel.MatchString(label) && !strings.Contains(label, "..")
}

// FindMihomoBin 按 Homebrew 官方安装路径与 PATH 查找 mihomo 内核。
func FindMihomoBin() string {
	for _, cand := range []string{"/opt/homebrew/bin/mihomo", "/usr/local/bin/mihomo"} {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return cand
		}
	}
	if p, err := exec.LookPath("mihomo"); err == nil {
		return p
	}
	return "/opt/homebrew/bin/mihomo"
}

// EnsureDirs 确保必需目录存在（权限 0700 保护敏感凭据）。
func (l Layout) EnsureDirs() error {
	for _, dir := range []string{l.RootDir, l.SubsDir, l.LogsDir, l.DataDir, l.RuntimeDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}
	return nil
}

// SubRawPath 返回指定订阅的原始 YAML 缓存路径。
func (l Layout) SubRawPath(name string) string {
	return filepath.Join(l.SubsDir, name+".yaml")
}

// AtomicWriteFile 同目录临时文件 + Chmod + Sync + Rename 原子落盘。
func AtomicWriteFile(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp.*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// FileLock 基于内核 flock(2) 的单把跨进程写命令互斥锁（进程异常退出即由内核释放）。
type FileLock struct {
	f *os.File
}

// AcquireLock 获取排他文件锁（超时等待）。
func AcquireLock(lockPath string, timeout time.Duration) (*FileLock, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return &FileLock{f: f}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = f.Close()
			return nil, err
		}
		if timeout <= 0 || time.Now().After(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("已有另一条 mihomo-cli 写命令正在执行（%s），请稍后重试", lockPath)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (l *FileLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	l.f = nil
}

// RotateLogIfNeeded 若日志文件超出阈值则单代轮转为 .1。
func RotateLogIfNeeded(logPath string, maxBytes int64) {
	if maxBytes <= 0 {
		maxBytes = MaxLogBytes
	}
	st, err := os.Stat(logPath)
	if err != nil || st.Size() < maxBytes {
		return
	}
	_ = os.Rename(logPath, logPath+".1")
}
