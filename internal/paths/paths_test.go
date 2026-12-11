package paths

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestResolveNormalizesRelativePathsAndLabel(t *testing.T) {
	dir := t.TempDir()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })

	t.Setenv("MIHOMO_CLI_DIR", "./data-root")
	t.Setenv("MIHOMO_CLI_LAUNCH_AGENTS_DIR", "./agents")
	t.Setenv("MIHOMO_CLI_SERVICE_LABEL", "local.test-label")
	t.Setenv("MIHOMO_BIN", "./bin/mihomo")
	t.Setenv("MIHOMO_CLI_LAUNCHCTL_BIN", "./bin/fake-launchctl")

	layout, err := Resolve()
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	for name, p := range map[string]string{
		"RootDir":        layout.RootDir,
		"LaunchAgentDir": layout.LaunchAgentDir,
		"MihomoBin":      layout.MihomoBin,
		"LaunchctlBin":   layout.LaunchctlBin,
	} {
		if !filepath.IsAbs(p) {
			t.Fatalf("%s should be absolute, got %q", name, p)
		}
	}
	if layout.ServiceLabel != "local.test-label" {
		t.Fatalf("unexpected service label: %q", layout.ServiceLabel)
	}

	t.Setenv("MIHOMO_CLI_SERVICE_LABEL", "../evil")
	if _, err := Resolve(); err == nil {
		t.Fatal("expected invalid service label error")
	}

	// 裸命令名查找失败（含 PATH 含 "." 触发 Go exec.ErrDot）绝不能回落为 cwd/<name>
	t.Setenv("MIHOMO_CLI_SERVICE_LABEL", "local.test-label")
	_ = os.WriteFile(filepath.Join(dir, "mihomo"), []byte("#!/bin/sh\n"), 0755)
	t.Setenv("PATH", ".:/usr/bin:/bin")
	t.Setenv("MIHOMO_BIN", "mihomo")
	layoutDot, err := Resolve()
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	if layoutDot.MihomoBin != "" {
		t.Fatalf("bare MIHOMO_BIN must not resolve to cwd binary, got %q", layoutDot.MihomoBin)
	}
}

func TestAtomicWriteFileLockAndRotate(t *testing.T) {
	dir := t.TempDir()

	target := filepath.Join(dir, "sub", "file.txt")
	if err := AtomicWriteFile(target, []byte("hello"), 0600); err != nil {
		t.Fatalf("AtomicWriteFile failed: %v", err)
	}
	st, err := os.Stat(target)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("expected 0600 file, got %v %v", st.Mode().Perm(), err)
	}

	lockPath := filepath.Join(dir, "test.lock")
	l1, err := AcquireLock(lockPath, time.Second)
	if err != nil {
		t.Fatalf("first AcquireLock failed: %v", err)
	}
	if _, err := AcquireLock(lockPath, 100*time.Millisecond); err == nil {
		t.Fatal("expected contention timeout error")
	}
	l1.Release()
	l2, err := AcquireLock(lockPath, time.Second)
	if err != nil {
		t.Fatalf("AcquireLock after release failed: %v", err)
	}
	l2.Release()

	logFile := filepath.Join(dir, "service.log")
	if err := os.WriteFile(logFile, []byte("0123456789"), 0600); err != nil {
		t.Fatal(err)
	}
	RotateLogIfNeeded(logFile, 5)
	if _, err := os.Stat(logFile + ".1"); err != nil {
		t.Fatalf("expected rotated .1 file: %v", err)
	}
	if _, err := os.Stat(logFile); !os.IsNotExist(err) {
		t.Fatalf("expected original log moved away, got err=%v", err)
	}
}

func TestIsExecutableFile(t *testing.T) {
	dir := t.TempDir()
	if IsExecutableFile(dir) {
		t.Fatal("directory must not be considered executable file")
	}
	nonExec := filepath.Join(dir, "plain")
	_ = os.WriteFile(nonExec, []byte("x"), 0644)
	if IsExecutableFile(nonExec) {
		t.Fatal("0644 file must not be considered executable")
	}
	execFile := filepath.Join(dir, "run")
	_ = os.WriteFile(execFile, []byte("#!/bin/sh\n"), 0755)
	if !IsExecutableFile(execFile) {
		t.Fatal("0755 file should be considered executable")
	}
}
