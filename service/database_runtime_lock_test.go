package service

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRuntimeOfflineLockHelperProcess(t *testing.T) {
	if os.Getenv("SUI_RUNTIME_LOCK_HELPER") != "1" {
		return
	}
	release, err := AcquireDatabaseRuntimeLock()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	fmt.Println("READY")
	_, _ = io.Copy(io.Discard, os.Stdin)
	release()
	fmt.Println("RELEASED")
}

func startRuntimeLockHolder(t *testing.T, dir string) (*exec.Cmd, io.WriteCloser, *bufio.Reader) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestRuntimeOfflineLockHelperProcess$")
	cmd.Env = append(os.Environ(), "SUI_RUNTIME_LOCK_HELPER=1", "SUI_DB_FOLDER="+dir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	})
	reader := bufio.NewReader(stdout)
	lineCh := make(chan string, 1)
	go func() {
		line, _ := reader.ReadString('\n')
		lineCh <- strings.TrimSpace(line)
	}()
	select {
	case line := <-lineCh:
		if line != "READY" {
			t.Fatalf("runtime lock helper line=%q stderr=%s", line, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for runtime lock helper; stderr=%s", stderr.String())
	}
	return cmd, stdin, reader
}

func TestRuntimeOfflineLockSameInstallExclusionAndDifferentDirs(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dirA)

	// Helper process holds the runtime lock for dirA.
	holder, holderStdin, _ := startRuntimeLockHolder(t, dirA)
	// Same process as parent: dirA conflicts on the same kernel lock file.
	if release, err := AcquireDatabaseRuntimeLock(); err == nil {
		release()
		t.Fatal("runtime lock acquired while another process held dirA lock")
	} else if !errors.Is(err, ErrDatabaseRuntimeActive) {
		t.Fatalf("dirA runtime busy error = %v", err)
	}
	if release, err := AcquireDatabaseOfflineRestoreLock(); err == nil {
		release()
		t.Fatal("offline restore lock acquired while panel runtime lock held in dirA")
	} else if !errors.Is(err, ErrDatabaseRuntimeActive) {
		t.Fatalf("dirA offline busy error = %v", err)
	}
	// Maintenance lock in same dir is independent and must remain available.
	if err := WithDatabaseOperation(func() error { return nil }); err != nil {
		t.Fatalf("maintenance lock blocked by runtime lock: %v", err)
	}
	// Different installation directory is independent.
	t.Setenv("SUI_DB_FOLDER", dirB)
	releaseB, err := AcquireDatabaseOfflineRestoreLock()
	if err != nil {
		t.Fatalf("different dir runtime/offline lock blocked: %v", err)
	}
	releaseB()
	t.Setenv("SUI_DB_FOLDER", dirA)
	if err := holderStdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := holder.Wait(); err != nil {
		t.Fatalf("runtime lock holder exit failed: %v", err)
	}
	releaseA, err := AcquireDatabaseRuntimeLock()
	if err != nil {
		t.Fatalf("runtime lock not released after holder exit: %v", err)
	}
	releaseA()
}

func TestRuntimeOfflineLockSameProcessAndEmptyDirectoryCreation(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "data-parent")
	if err := os.Mkdir(parent, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o750); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUI_DB_FOLDER", parent)
	release, err := AcquireDatabaseRuntimeLock()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	dirInfo, err := os.Lstat(databaseOperationLockDir())
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("lock dir mode=%v err=%v, want 0700", dirInfo, err)
	}
	lockInfo, err := os.Lstat(filepath.Join(databaseOperationLockDir(), databaseRuntimeOfflineLockFileName))
	if err != nil || lockInfo.Mode().Perm() != 0o600 || !lockInfo.Mode().IsRegular() {
		t.Fatalf("runtime lock file mode=%v err=%v, want regular 0600", lockInfo, err)
	}
	parentInfo, _ := os.Lstat(parent)
	if parentInfo.Mode().Perm() != 0o750 {
		t.Fatalf("parent data dir mode changed: %o", parentInfo.Mode().Perm())
	}
	if _, err := AcquireDatabaseOfflineRestoreLock(); !errors.Is(err, ErrDatabaseRuntimeActive) {
		t.Fatalf("same-process second runtime/offline lock err=%v, want busy", err)
	}
	release()
	release = nil
	release2, err := AcquireDatabaseOfflineRestoreLock()
	if err != nil {
		t.Fatalf("reacquire after release failed: %v", err)
	}
	release2()
}

func TestRuntimeOfflineLockRejectsUnsafePathsWithoutChmod(t *testing.T) {
	t.Run("parent-symlink", func(t *testing.T) {
		realDir := t.TempDir()
		if err := os.Chmod(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(t.TempDir(), "data-link")
		if err := os.Symlink(realDir, link); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		t.Setenv("SUI_DB_FOLDER", link)
		if release, err := AcquireDatabaseRuntimeLock(); err == nil {
			release()
			t.Fatal("symlinked data folder accepted")
		}
		info, err := os.Stat(realDir)
		if err != nil || info.Mode().Perm() != 0o755 {
			t.Fatalf("symlink target mode changed: %v err=%v", info, err)
		}
	})

	t.Run("lock-dir-0755", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		if err := os.Mkdir(databaseOperationLockDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(databaseOperationLockDir(), 0o755); err != nil {
			t.Fatal(err)
		}
		if release, err := AcquireDatabaseRuntimeLock(); err == nil {
			release()
			t.Fatal("0755 lock directory accepted")
		}
		info, _ := os.Lstat(databaseOperationLockDir())
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("lock dir mode changed to %o", info.Mode().Perm())
		}
	})

	t.Run("runtime-lock-file-symlink", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		if err := os.Mkdir(databaseOperationLockDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "outside.lock")
		if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(outside, 0o640); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(databaseOperationLockDir(), databaseRuntimeOfflineLockFileName)
		if err := os.Symlink(outside, path); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		if release, err := AcquireDatabaseRuntimeLock(); err == nil {
			release()
			t.Fatal("runtime lock symlink accepted")
		}
		data, err := os.ReadFile(outside)
		if err != nil || string(data) != "keep" {
			t.Fatalf("symlink target changed: %q err=%v", data, err)
		}
		info, _ := os.Lstat(outside)
		if info.Mode().Perm() != 0o640 {
			t.Fatalf("symlink target mode changed: %o", info.Mode().Perm())
		}
	})

	t.Run("runtime-lock-file-0644", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		if err := os.Mkdir(databaseOperationLockDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(databaseOperationLockDir(), databaseRuntimeOfflineLockFileName)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if release, err := AcquireDatabaseRuntimeLock(); err == nil {
			release()
			t.Fatal("0644 runtime lock file accepted")
		}
		info, _ := os.Lstat(path)
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("runtime lock file mode changed to %o", info.Mode().Perm())
		}
	})

	t.Run("runtime-lock-path-directory", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		if err := os.Mkdir(databaseOperationLockDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(databaseOperationLockDir(), databaseRuntimeOfflineLockFileName)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if release, err := AcquireDatabaseRuntimeLock(); err == nil {
			release()
			t.Fatal("directory at runtime lock file path accepted")
		}
		info, _ := os.Lstat(path)
		if !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("runtime lock path directory changed: %v", info)
		}
	})
}

func TestRuntimeOfflineLockKernelReleaseOnKill(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)
	holder, _, _ := startRuntimeLockHolder(t, dir)
	if err := holder.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = holder.Wait()
	release, err := AcquireDatabaseRuntimeLock()
	if err != nil {
		t.Fatalf("lock not released after kill: %v", err)
	}
	release()
}
