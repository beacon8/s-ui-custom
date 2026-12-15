package service

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsNewerVersion(t *testing.T) {
	cases := []struct {
		latest, current string
		want            bool
	}{
		{"1.6.7", "1.6.6", true},
		{"v1.7.0", "1.6.6", true},
		{"1.10.0", "1.9.9", true},
		{"1.6.6", "1.6.6", false},
		{"1.6.5", "1.6.6", false},
		{"1.6.6.1", "1.6.6", true},
		{"1.6", "1.6.0", false},
		{"1.7.0-beta", "1.6.6", false},
		{"", "1.6.6", false},
		{"1.6.7", "dev", false},
	}
	for _, tc := range cases {
		if got := isNewerVersion(tc.latest, tc.current); got != tc.want {
			t.Errorf("isNewerVersion(%q, %q) = %v, want %v", tc.latest, tc.current, got, tc.want)
		}
	}
}

func TestChecksumFor(t *testing.T) {
	sums := "aaa  s-ui-linux-amd64.tar.gz\nBBB *s-ui-linux-arm64.tar.gz\nccc  s-ui-windows-amd64.zip\n"
	if got := checksumFor(sums, "s-ui-linux-amd64.tar.gz"); got != "aaa" {
		t.Errorf("plain entry = %q", got)
	}
	if got := checksumFor(sums, "s-ui-linux-arm64.tar.gz"); got != "bbb" {
		t.Errorf("binary entry = %q", got)
	}
	if got := checksumFor(sums, "s-ui-linux-386.tar.gz"); got != "" {
		t.Errorf("missing entry = %q", got)
	}
}

func TestExtractReleaseIgnoresOtherPaths(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "r.tar.gz")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, body := range map[string]string{
		"s-ui/sui":          "bin",
		"s-ui/s-ui.sh":      "sh",
		"../sui":            "evil",
		"s-ui/../../x":      "evil",
		"other/s-ui.sh":     "evil",
		"s-ui/s-ui.service": "unit",
	} {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	f.Close()

	out := filepath.Join(dir, "out")
	os.Mkdir(out, 0700)
	if err := extractRelease(archive, out); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(out)
	if len(entries) != 3 {
		t.Fatalf("extracted %d files, want 3", len(entries))
	}
	if b, _ := os.ReadFile(filepath.Join(out, "sui")); string(b) != "bin" {
		t.Errorf("sui = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "s-ui.sh")); string(b) != "sh" {
		t.Errorf("s-ui.sh = %q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "x")); err == nil {
		t.Error("an entry escaped the destination")
	}
}

func TestReleaseTagPattern(t *testing.T) {
	for tag, want := range map[string]bool{"v1.6.7": true, "1.7.0": true, "v1.7.0-beta": false, "v1;rm": false, "": false} {
		if got := releaseTagPattern.MatchString(tag); got != want {
			t.Errorf("tag %q: got %v, want %v", tag, got, want)
		}
	}
}

func TestUpgradeEnvFileAndArgsHideSecrets(t *testing.T) {
	secret := "postgres://sui:supersecret@127.0.0.1:5432/sui?sslmode=disable"
	t.Setenv("SUI_DB_TYPE", "postgres")
	t.Setenv("SUI_DB_DSN", secret)
	if upgradeEnvDirDefault != "/run/s-ui" {
		t.Fatalf("update env dir = %q, want manager-visible /run/s-ui", upgradeEnvDirDefault)
	}
	previousDir := upgradeEnvDir
	upgradeEnvDir = t.TempDir()
	defer func() { upgradeEnvDir = previousDir }()

	envPath, err := writeUpgradeEnvFile()
	if err != nil {
		t.Fatalf("writeUpgradeEnvFile: %v", err)
	}
	defer os.Remove(envPath)
	info, err := os.Stat(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("env file mode = %o, want 0600", info.Mode().Perm())
	}
	if filepath.Dir(envPath) != upgradeEnvDir {
		t.Fatalf("env file dir = %q, want %q", filepath.Dir(envPath), upgradeEnvDir)
	}
	dirInfo, err := os.Stat(upgradeEnvDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("env dir mode = %v, %v; want 0700", dirInfo, err)
	}
	data, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "SUI_DB_DSN="+secret) {
		t.Fatalf("env file missing DSN: %q", data)
	}

	args := scheduleRestartArgs("s-ui-update-test", "/usr/local/s-ui/sui", envPath)
	for _, arg := range args {
		if strings.Contains(arg, "supersecret") {
			t.Fatalf("secret leaked into systemd-run argv: %q", arg)
		}
	}
	script := args[len(args)-1]
	if !strings.Contains(script, "if '/usr/local/s-ui/sui' migrate; then systemctl start s-ui") {
		t.Fatalf("restart script does not gate start on migrate: %s", script)
	}
	if !strings.HasPrefix(script, "rm -f '"+envPath+"'; ") {
		t.Fatalf("restart script does not remove env file first: %s", script)
	}
}

func TestUpgradeRestartScriptGatesStopAndMigrate(t *testing.T) {
	binDir := t.TempDir()
	writeScript := func(name, body string) {
		t.Helper()
		path := filepath.Join(binDir, name)
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeScript("sleep", "#!/bin/sh\nexit 0\n")
	writeScript("systemctl", `#!/bin/sh
echo "systemctl $*" >> "$FAKE_LOG"
case "$1" in
stop) exit "${FAKE_STOP_RC:-0}" ;;
start) exit "${FAKE_START_RC:-0}" ;;
esac
exit 0
`)
	exe := filepath.Join(binDir, "sui")
	writeScript("sui", `#!/bin/sh
echo "exe $*" >> "$FAKE_LOG"
exit "${FAKE_MIGRATE_RC:-0}"
`)
	run := func(t *testing.T, stopRC, migrateRC string) (string, error) {
		t.Helper()
		logPath := filepath.Join(t.TempDir(), "calls.log")
		envPath := filepath.Join(t.TempDir(), "update.env")
		if err := os.WriteFile(envPath, []byte("SUI_DB_DSN=secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		args := scheduleRestartArgs("s-ui-update-test", exe, envPath)
		script := args[len(args)-1]
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.Env = append(os.Environ(),
			"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"FAKE_LOG="+logPath,
			"FAKE_STOP_RC="+stopRC,
			"FAKE_MIGRATE_RC="+migrateRC,
		)
		err := cmd.Run()
		if _, statErr := os.Stat(envPath); !os.IsNotExist(statErr) {
			t.Fatalf("update env file was not removed at script start: %v", statErr)
		}
		data, readErr := os.ReadFile(logPath)
		if readErr != nil && !os.IsNotExist(readErr) {
			t.Fatal(readErr)
		}
		return string(data), err
	}

	// stop failure: no migrate and no start.
	log, err := run(t, "1", "0")
	if err == nil {
		t.Fatal("script succeeded even though systemctl stop failed")
	}
	if strings.Contains(log, "exe migrate") || strings.Contains(log, "systemctl start") {
		t.Fatalf("migrate/start ran after failed stop: %s", log)
	}
	if !strings.Contains(log, "systemctl stop s-ui") {
		t.Fatalf("stop was not attempted: %s", log)
	}

	// migrate failure: stop happened, migrate ran, service stays stopped.
	log, err = run(t, "0", "1")
	if err == nil {
		t.Fatal("script succeeded even though migrate failed")
	}
	if !strings.Contains(log, "systemctl stop s-ui") || !strings.Contains(log, "exe migrate") {
		t.Fatalf("expected stop and migrate: %s", log)
	}
	if strings.Contains(log, "systemctl start") {
		t.Fatalf("service started after failed migration: %s", log)
	}

	// success: stop -> migrate -> start.
	log, err = run(t, "0", "0")
	if err != nil {
		t.Fatalf("success script failed: %v\n%s", err, log)
	}
	stopAt := strings.Index(log, "systemctl stop s-ui")
	migrateAt := strings.Index(log, "exe migrate")
	startAt := strings.Index(log, "systemctl start s-ui")
	if stopAt < 0 || migrateAt < 0 || startAt < 0 || !(stopAt < migrateAt && migrateAt < startAt) {
		t.Fatalf("wrong order: %s", log)
	}
}
