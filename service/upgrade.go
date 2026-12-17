package service

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"
)

const (
	releaseDownloadURL = "https://github.com/beacon8/s-ui-custom/releases/download/"
	// The unit install.sh writes. Upgrading in place only makes sense for the
	// installation that unit runs; anything else was set up by hand.
	systemdUnit = "s-ui.service"
	// Well above the size of a release archive, so a broken or hostile answer
	// cannot fill the disk.
	maxArchiveSize = 512 << 20
)

// Only a plain dotted tag reaches a URL or the restart script.
var releaseTagPattern = regexp.MustCompile(`^v?[0-9]+(\.[0-9]+)*$`)

var upgrading atomic.Bool

// updateMethod tells a container, the systemd service install.sh sets up, and
// everything else apart.
func updateMethod() string {
	if runtime.GOOS != "linux" {
		return UpdateManual
	}
	// Only the image runtimes: an LXC or nspawn guest sets $container too, and
	// install.sh inside one runs under systemd like anywhere else.
	switch os.Getenv("container") {
	case "docker", "podman":
		return UpdateDocker
	}
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(marker); err == nil {
			return UpdateDocker
		}
	}
	if runsAsSystemdUnit() {
		if _, err := exec.LookPath("systemd-run"); err == nil {
			return UpdateSystemd
		}
	}
	return UpdateManual
}

// runsAsSystemdUnit reports whether this process lives in s-ui.service's
// cgroup, which is the one the restart below acts on.
func runsAsSystemdUnit() bool {
	f, err := os.Open("/proc/self/cgroup")
	if err != nil {
		return false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if strings.HasSuffix(scanner.Text(), "/"+systemdUnit) {
			return true
		}
	}
	return false
}

// releaseArch names the archive built for this binary, as release.yml does.
func releaseArch() (string, error) {
	switch runtime.GOARCH {
	case "amd64", "arm64", "386", "s390x":
		return runtime.GOARCH, nil
	case "arm":
		goarm := "7"
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, s := range info.Settings {
				// Go 1.22 may append ",softfloat" or ",hardfloat".
				if s.Key == "GOARM" && s.Value != "" {
					goarm = s.Value[:1]
				}
			}
		}
		return "armv" + goarm, nil
	}
	return "", common.NewErrorf("no release is built for %s", runtime.GOARCH)
}

// Upgrade installs the latest release over this one and has systemd restart
// the panel on it. The files are fetched, checked and swapped in while the
// panel keeps running, so a failure on the way leaves it as it was; only the
// stop, migration and start run outside it, in a transient unit that outlives
// the service it restarts.
func (s *UpdateService) Upgrade() error {
	info := s.CheckUpdate()
	if info.Method != UpdateSystemd {
		return common.NewError("this installation cannot be updated from the panel")
	}
	if !info.HasUpdate {
		return common.NewError("already on the latest version")
	}
	if !releaseTagPattern.MatchString(info.tag) {
		return common.NewError("unexpected release tag: ", info.tag)
	}
	if !upgrading.CompareAndSwap(false, true) {
		return common.NewError("an update is already running")
	}
	err := s.upgradeTo(info.tag)
	if err != nil {
		upgrading.Store(false)
	}
	return err
}

func (s *UpdateService) upgradeTo(tag string) error {
	arch, err := releaseArch()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	// It is quoted into the restart script.
	if strings.ContainsAny(exe, "'\n") {
		return common.NewError("unsupported install path: ", exe)
	}

	// Next to the binary, so the final rename stays on one filesystem.
	stage, err := os.MkdirTemp(filepath.Dir(exe), ".update-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)

	archiveName := "s-ui-linux-" + arch + ".tar.gz"
	base := releaseDownloadURL + tag + "/"
	sums, err := downloadText(base + "SHA256SUMS")
	if err != nil {
		return common.NewError("unable to fetch checksums: ", err)
	}
	expected := checksumFor(sums, archiveName)
	if expected == "" {
		return common.NewError("no checksum published for ", archiveName)
	}
	archive := filepath.Join(stage, archiveName)
	actual, err := downloadFile(base+archiveName, archive)
	if err != nil {
		return common.NewError("unable to download ", archiveName, ": ", err)
	}
	if actual != expected {
		return common.NewError("checksum mismatch for ", archiveName)
	}
	logger.Info("downloaded and verified ", archiveName, " ", tag)

	if err := extractRelease(archive, stage); err != nil {
		return common.NewError("unable to extract ", archiveName, ": ", err)
	}
	newBin := filepath.Join(stage, "sui")
	if err := checkBinary(newBin, strings.TrimPrefix(tag, "v")); err != nil {
		return err
	}

	// The running process keeps its own inode; the rename only changes what
	// the next start executes.
	if err := os.Rename(newBin, exe); err != nil {
		return err
	}
	// The same files install.sh refreshes. Neither is needed to come back up,
	// so a failure is reported and the update goes on.
	if err := replaceFile(filepath.Join(stage, "s-ui.sh"), "/usr/bin/s-ui", 0755); err != nil {
		logger.Warning("update: unable to replace /usr/bin/s-ui:", err)
	}
	if err := replaceFile(filepath.Join(stage, systemdUnit), "/etc/systemd/system/"+systemdUnit, 0644); err != nil {
		logger.Warning("update: unable to replace the systemd unit:", err)
	}

	return scheduleRestart(exe)
}

func downloadText(url string) (string, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", common.NewErrorf("unexpected status code %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return string(body), err
}

// downloadFile saves url to dst and returns its SHA-256.
func downloadFile(url, dst string) (string, error) {
	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", common.NewErrorf("unexpected status code %d", resp.StatusCode)
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxArchiveSize+1))
	if err != nil {
		return "", err
	}
	if n > maxArchiveSize {
		return "", common.NewError("archive is too large")
	}
	return hex.EncodeToString(h.Sum(nil)), f.Close()
}

// checksumFor finds name in a sha256sum listing, with or without the * a
// binary entry carries.
func checksumFor(sums, name string) string {
	for _, line := range strings.Split(sums, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name {
			return strings.ToLower(fields[0])
		}
	}
	return ""
}

// extractRelease takes the three files a release ships from its s-ui/
// directory and ignores everything else, so no entry name can reach a path
// outside dst.
func extractRelease(archive, dst string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()

	wanted := map[string]os.FileMode{"sui": 0755, "s-ui.sh": 0755, systemdUnit: 0644}
	found := make(map[string]bool)
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		dir, name := path.Split(strings.TrimPrefix(path.Clean(hdr.Name), "./"))
		mode, ok := wanted[name]
		if dir != "s-ui/" || !ok {
			continue
		}
		out, err := os.OpenFile(filepath.Join(dst, name), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, io.LimitReader(tr, maxArchiveSize))
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		found[name] = true
	}
	if !found["sui"] {
		return common.NewError("no s-ui/sui in the archive")
	}
	return nil
}

// checkBinary runs the new binary once, so one that cannot start on this host
// never replaces the one that can.
func checkBinary(bin, version string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "-v").CombinedOutput()
	if err != nil {
		return common.NewError("the new binary does not run on this server: ", err)
	}
	if !strings.Contains(string(out), version) {
		return common.NewError("the new binary reports an unexpected version")
	}
	return nil
}

// replaceFile swaps src in for dst through a rename beside dst, so a reader
// never sees half a file.
func replaceFile(src, dst string, mode os.FileMode) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	tmp := dst + ".new"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// scheduleRestart stops the service, migrates the database with the new
// binary and starts it again, from a transient unit: a child of this process
// would be killed with the rest of the service's cgroup on the stop. The pause
// lets the answer to this request reach the panel first.
//
// The database password never goes on a command line: the connection
// environment is written to a root-only file that the transient unit reads and
// deletes before doing anything else. A failed migration leaves the service
// stopped instead of starting the new binary on an unmigrated database.
func scheduleRestart(exe string) error {
	envPath, err := writeUpgradeEnvFile()
	if err != nil {
		return err
	}
	cleanup := func() {
		if envPath != "" {
			os.Remove(envPath)
		}
	}
	args := scheduleRestartArgs("s-ui-update-"+time.Now().Format("20060102150405"), exe, envPath)
	out, err := exec.Command("systemd-run", args...).CombinedOutput()
	if err != nil {
		cleanup()
		return common.NewError("unable to schedule the restart: ", err, " ", strings.TrimSpace(string(out)))
	}
	logger.Info("update installed, restarting the panel")
	return nil
}

// scheduleRestartArgs builds the systemd-run invocation for the transient
// update unit. Nothing secret goes into argv: when envPath is set, the
// transient unit reads that 0600 file instead.
func scheduleRestartArgs(unit, exe, envPath string) []string {
	script := "sleep 2; systemctl daemon-reload; " +
		"if ! systemctl stop s-ui; then echo 's-ui update: stopping the s-ui service failed, migration not run' >&2; exit 1; fi; " +
		"if '" + exe + "' migrate; then systemctl start s-ui; " +
		"else echo 's-ui update: migration failed, service left stopped' >&2; exit 1; fi"
	if envPath != "" {
		// Delete the secret-bearing file as soon as the unit has read it.
		script = "rm -f '" + envPath + "'; " + script
	}
	args := []string{
		"--no-block", "--collect",
		"--unit", unit,
		"--description", "s-ui panel update",
	}
	if envPath != "" {
		args = append(args, "--property=EnvironmentFile="+envPath)
	}
	return append(args, "/bin/sh", "-c", script)
}

const upgradeEnvDirDefault = "/run/s-ui"

// upgradeEnvDir is visible to the systemd manager: the service runs with
// PrivateTmp=true, so an environment file under /tmp would not be readable by
// the transient update unit. A variable so tests can use a temporary directory.
var upgradeEnvDir = upgradeEnvDirDefault

// writeUpgradeEnvFile copies the database connection environment into a 0600
// file for the transient update unit. It returns "" when nothing needs
// carrying: a plain SQLite install has no environment to pass on.
func writeUpgradeEnvFile() (string, error) {
	var lines []string
	for _, name := range []string{"SUI_DB_FOLDER", "SUI_DB_TYPE", "SUI_DB_DSN", "SUI_DB_ENV_FILE"} {
		if value, ok := os.LookupEnv(name); ok && value != "" {
			lines = append(lines, name+"="+value)
		}
	}
	if len(lines) == 0 {
		return "", nil
	}
	if err := os.MkdirAll(upgradeEnvDir, 0o700); err != nil {
		return "", common.NewError("unable to prepare the update environment directory: ", err)
	}
	if err := os.Chmod(upgradeEnvDir, 0o700); err != nil {
		return "", common.NewError("unable to secure the update environment directory: ", err)
	}
	// A transient unit that failed before its shell started can leave an old
	// file behind; remove stale ones so secrets do not accumulate in /run.
	if entries, err := os.ReadDir(upgradeEnvDir); err == nil {
		for _, entry := range entries {
			if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
				os.Remove(filepath.Join(upgradeEnvDir, entry.Name()))
			}
		}
	}
	f, err := os.CreateTemp(upgradeEnvDir, "update-*.env")
	if err != nil {
		return "", common.NewError("unable to prepare the update environment: ", err)
	}
	name := f.Name()
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(name)
		return "", common.NewError("unable to secure the update environment: ", err)
	}
	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		f.Close()
		os.Remove(name)
		return "", common.NewError("unable to write the update environment: ", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(name)
		return "", common.NewError("unable to write the update environment: ", err)
	}
	return name, nil
}
