package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func TestV6B2b2CLIHelperProcess(t *testing.T) {
	if os.Getenv("SUI_V6B2B2_HELPER") != "1" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv("SUI_V6B2B2_ARGS")), &args); err != nil {
		fmt.Fprintln(os.Stderr, "helper args error")
		os.Exit(2)
	}
	if os.Getenv("SUI_V6B2B2_BARRIER") == "after-intent" {
		afterOperationIntentCheckHook = func() {
			fmt.Println("LOCK_HELD")
			_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		}
	}
	if stubIP := os.Getenv("SUI_V6B2B2_STUB_PUBLIC_IP"); stubIP != "" {
		getPanelPublicIP = func() string { return stubIP }
	}
	flag.CommandLine = flag.NewFlagSet("s-ui", flag.ExitOnError)
	flag.CommandLine.Usage = func() { flag.Usage() }
	os.Args = append([]string{"s-ui"}, args...)
	ParseCmd()
	os.Exit(0)
}

func v6b2b2ChildEnv(extra ...string) []string {
	base := make([]string, 0, len(os.Environ())+len(extra))
	for _, item := range os.Environ() {
		if strings.HasPrefix(item, "SUI_V6B2B2_") {
			continue
		}
		base = append(base, item)
	}
	return append(base, extra...)
}

func v6b2b2RunCLI(t *testing.T, args []string, extraEnv ...string) (string, int) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestV6B2b2CLIHelperProcess$")
	child.Env = v6b2b2ChildEnv(append([]string{
		"SUI_V6B2B2_HELPER=1",
		"SUI_V6B2B2_ARGS=" + string(raw),
	}, extraEnv...)...)
	out, err := child.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("CLI helper %v timed out: %v output=%s", args, ctx.Err(), out)
	}
	if err == nil {
		return string(out), 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return string(out), exitErr.ExitCode()
	}
	t.Fatalf("CLI helper %v failed to start: %v output=%s", args, err, out)
	return "", -1
}

func v6b2b2CloseDB(t *testing.T) {
	t.Helper()
	if db := database.GetDB(); db != nil {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	}
}

func v6b2b2UpsertSetting(t *testing.T, key, value string) {
	t.Helper()
	db := database.GetDB()
	var setting model.Setting
	err := db.Where("key = ?", key).First(&setting).Error
	if database.IsNotFound(err) {
		if err := db.Create(&model.Setting{Key: key, Value: value}).Error; err != nil {
			t.Fatal(err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Setting{}).Where("key = ?", key).Update("value", value).Error; err != nil {
		t.Fatal(err)
	}
}

func v6b2b2Interfaces(t *testing.T, folder, dbType, dsn, domain string, port int) {
	t.Helper()
	t.Setenv("SUI_DB_FOLDER", folder)
	t.Setenv("SUI_DB_TYPE", dbType)
	t.Setenv("SUI_DB_DSN", dsn)
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	if domain != "" {
		v6b2b2UpsertSetting(t, "webDomain", domain)
	}
	if port > 0 {
		v6b2b2UpsertSetting(t, "webListen", "127.0.0.1")
		v6b2b2UpsertSetting(t, "webPort", fmt.Sprintf("%d", port))
	}
	v6b2b2CloseDB(t)
}

func v6b2b2CreateSQLiteSource(t *testing.T) string {
	t.Helper()
	savedFolder := os.Getenv("SUI_DB_FOLDER")
	savedType := os.Getenv("SUI_DB_TYPE")
	savedDSN := os.Getenv("SUI_DB_DSN")
	savedEnv := os.Getenv("SUI_DB_ENV_FILE")
	srcDir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", srcDir)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	srcPath := config.GetDBPath()
	v6b2b2CloseDB(t)
	t.Setenv("SUI_DB_FOLDER", savedFolder)
	t.Setenv("SUI_DB_TYPE", savedType)
	t.Setenv("SUI_DB_DSN", savedDSN)
	t.Setenv("SUI_DB_ENV_FILE", savedEnv)
	return srcPath
}

type v6b2b2IntentSnapshot struct {
	kind         string
	path         string
	raw          []byte
	linkPath     string
	outsideFile  string
	outsideBytes []byte
}

func v6b2b2CreateIntent(t *testing.T, folder, kind string) *v6b2b2IntentSnapshot {
	t.Helper()
	intentDir := filepath.Join(folder, ".s-ui-restore")
	switch kind {
	case "pending":
		if _, err := service.BeginRestoreIntent(strings.Repeat("a", 64)); err != nil {
			t.Fatalf("create pending intent: %v", err)
		}
		path := filepath.Join(intentDir, "intent.json")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return &v6b2b2IntentSnapshot{kind: kind, path: path, raw: raw}
	case "corrupt":
		if err := os.Mkdir(intentDir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(intentDir, "intent.json")
		raw := []byte("corrupt-restore-intent")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
		return &v6b2b2IntentSnapshot{kind: kind, path: path, raw: raw}
	case "unsafe":
		outside := t.TempDir()
		keep := filepath.Join(outside, "keep.txt")
		keepBytes := []byte("keep-outside-intent-target")
		if err := os.WriteFile(keep, keepBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, intentDir); err != nil {
			t.Fatal(err)
		}
		return &v6b2b2IntentSnapshot{kind: kind, linkPath: intentDir, outsideFile: keep, outsideBytes: keepBytes}
	default:
		t.Fatalf("unknown intent kind %q", kind)
		return nil
	}
}

func (s *v6b2b2IntentSnapshot) assertPreserved(t *testing.T) {
	t.Helper()
	switch s.kind {
	case "pending", "corrupt":
		got, err := os.ReadFile(s.path)
		if err != nil || !bytes.Equal(got, s.raw) {
			t.Errorf("intent was modified/removed: %q err=%v", got, err)
		}
	case "unsafe":
		info, err := os.Lstat(s.linkPath)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("unsafe intent symlink modified: info=%v err=%v", info, err)
		}
		got, err := os.ReadFile(s.outsideFile)
		if err != nil || !bytes.Equal(got, s.outsideBytes) {
			t.Errorf("unsafe intent outside target modified: %q err=%v", got, err)
		}
	}
}

func v6b2b2DBSnapshot(t *testing.T, folder string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	snap := map[string]string{}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "s-ui.db") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(folder, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		snap[entry.Name()] = string(data)
	}
	return snap
}

func v6b2b2AssertDBSnapshot(t *testing.T, folder string, before map[string]string) {
	t.Helper()
	after := v6b2b2DBSnapshot(t, folder)
	if len(after) != len(before) {
		t.Errorf("database file set changed: before=%v after=%v", keysOf(before), keysOf(after))
		return
	}
	for name, data := range before {
		if after[name] != data {
			t.Errorf("database file %s changed on rejected operation", name)
		}
	}
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func v6b2b2ExpectIntentRejection(t *testing.T, label, out string, code int, exactCode int, forbidden ...string) {
	t.Helper()
	if exactCode >= 0 {
		if code != exactCode {
			t.Errorf("%s exit code = %d, want %d; output=%s", label, code, exactCode, out)
		}
	} else if code == 0 {
		t.Errorf("%s unexpectedly exited 0; output=%s", label, out)
	}
	if !strings.Contains(out, "intent") || !strings.Contains(out, "manual verification") {
		t.Errorf("%s output lacks intent/manual verification guidance: %s", label, out)
	}
	for _, secret := range forbidden {
		if secret != "" && strings.Contains(out, secret) {
			t.Errorf("%s output leaked forbidden value %q: %s", label, secret, out)
		}
	}
}

func TestV6B2b2BlockedIntentRejectedAllCommandsDual(t *testing.T) {
	v6b2b1ForEachBackend(t, func(t *testing.T) {
		dbType := os.Getenv("SUI_DB_TYPE")
		dsn := os.Getenv("SUI_DB_DSN")
		for _, kind := range []string{"pending", "corrupt", "unsafe"} {
			t.Run(kind, func(t *testing.T) {
				folder := t.TempDir()
				t.Setenv("SUI_DB_FOLDER", folder)
				intent := v6b2b2CreateIntent(t, folder, kind)
				srcPath := v6b2b2CreateSQLiteSource(t)
				t.Setenv("SUI_DB_FOLDER", folder)
				t.Setenv("SUI_DB_TYPE", dbType)
				t.Setenv("SUI_DB_DSN", dsn)
				t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = listener.Close() })
				port := listener.Addr().(*net.TCPAddr).Port
				v6b2b2Interfaces(t, folder, dbType, dsn, "blocked.invalid", port)
				dbSnap := v6b2b2DBSnapshot(t, folder)

				checkRejected := func(name, out string, code, exact int, forbidden ...string) {
					t.Helper()
					v6b2b2ExpectIntentRejection(t, name, out, code, exact, forbidden...)
					v6b2b2AssertDBSnapshot(t, folder, dbSnap)
					intent.assertPreserved(t)
				}

				t.Run("backup", func(t *testing.T) {
					outDir := t.TempDir()
					outPath := filepath.Join(outDir, "blocked.suibak")
					sentinel := []byte("keep-existing-backup")
					if err := os.WriteFile(outPath, sentinel, 0o600); err != nil {
						t.Fatal(err)
					}
					out, code := v6b2b2RunCLI(t, []string{"backup", "-output", outPath})
					checkRejected("backup", out, code, -1)
					got, err := os.ReadFile(outPath)
					if err != nil || !bytes.Equal(got, sentinel) {
						t.Errorf("existing backup output modified: %q err=%v", got, err)
					}
					entries, _ := os.ReadDir(outDir)
					for _, e := range entries {
						if strings.HasPrefix(e.Name(), ".s-ui-backup-") {
							t.Errorf("backup temp file left behind: %s", e.Name())
						}
					}
				})

				sourceRaw, err := os.ReadFile(srcPath)
				if err != nil {
					t.Fatal(err)
				}
				migratePaths := func(t *testing.T) (targetPath, stateDir string) {
					t.Helper()
					targetPath = filepath.Join(t.TempDir(), "target.db")
					stateDir = t.TempDir()
					return targetPath, stateDir
				}
				t.Run("dbmigrate_preflight", func(t *testing.T) {
					targetPath, stateDir := migratePaths(t)
					out, code := v6b2b2RunCLI(t, []string{
						"dbmigrate", "preflight",
						"--source-type", "sqlite", "--source", srcPath,
						"--target-type", "sqlite", "--target", targetPath,
						"--state-dir", stateDir,
					})
					checkRejected("dbmigrate preflight", out, code, -1)
					if _, err := os.Stat(targetPath); !os.IsNotExist(err) {
						t.Errorf("dbmigrate preflight touched target: %v", err)
					}
					entries, _ := os.ReadDir(stateDir)
					if len(entries) != 0 {
						t.Errorf("dbmigrate preflight created state entries: %v", entries)
					}
					got, err := os.ReadFile(srcPath)
					if err != nil || !bytes.Equal(got, sourceRaw) {
						t.Errorf("dbmigrate preflight changed source bytes")
					}
				})
				t.Run("dbmigrate_run", func(t *testing.T) {
					targetPath, stateDir := migratePaths(t)
					out, code := v6b2b2RunCLI(t, []string{
						"dbmigrate", "run",
						"--source-type", "sqlite", "--source", srcPath,
						"--target-type", "sqlite", "--target", targetPath,
						"--state-dir", stateDir,
						"--confirm", "dummy-token",
					})
					checkRejected("dbmigrate run", out, code, -1)
					if _, err := os.Stat(targetPath); !os.IsNotExist(err) {
						t.Errorf("dbmigrate run touched target: %v", err)
					}
					entries, _ := os.ReadDir(stateDir)
					if len(entries) != 0 {
						t.Errorf("dbmigrate run created state entries: %v", entries)
					}
					got, err := os.ReadFile(srcPath)
					if err != nil || !bytes.Equal(got, sourceRaw) {
						t.Errorf("dbmigrate run changed source bytes")
					}
				})
				t.Run("admin_fresh", func(t *testing.T) {
					out, code := v6b2b2RunCLI(t, []string{"admin", "-fresh"})
					checkRejected("admin -fresh", out, code, 2)
				})
				t.Run("admin_show", func(t *testing.T) {
					out, code := v6b2b2RunCLI(t, []string{"admin", "-show"})
					checkRejected("admin -show", out, code, -1)
					if strings.Contains(out, "First admin credentials") {
						t.Errorf("admin -show leaked output on rejection: %s", out)
					}
				})
				t.Run("admin_update_default", func(t *testing.T) {
					out, code := v6b2b2RunCLI(t, []string{"admin", "-username", "blockeduser", "-password", "blockedpass"})
					checkRejected("admin update", out, code, -1, "blockedpass")
				})
				t.Run("admin_reset_yes", func(t *testing.T) {
					out, code := v6b2b2RunCLI(t, []string{"admin", "-reset", "-yes"})
					checkRejected("admin reset -yes", out, code, -1)
				})
				t.Run("setting_show", func(t *testing.T) {
					out, code := v6b2b2RunCLI(t, []string{"setting", "-show"})
					checkRejected("setting -show", out, code, -1)
					if strings.Contains(out, "Current panel settings") {
						t.Errorf("setting -show printed settings on rejection: %s", out)
					}
				})
				t.Run("setting_update_default", func(t *testing.T) {
					out, code := v6b2b2RunCLI(t, []string{"setting", "-path", "/blocked-path"})
					checkRejected("setting update", out, code, -1)
				})
				t.Run("uri", func(t *testing.T) {
					out, code := v6b2b2RunCLI(t, []string{"uri"})
					checkRejected("uri", out, code, -1)
					if strings.Contains(out, "blocked.invalid") {
						t.Errorf("uri printed address on rejection: %s", out)
					}
				})
				t.Run("migrate", func(t *testing.T) {
					out, code := v6b2b2RunCLI(t, []string{"migrate"})
					checkRejected("migrate", out, code, -1)
				})
				t.Run("healthcheck", func(t *testing.T) {
					out, code := v6b2b2RunCLI(t, []string{"healthcheck"})
					checkRejected("healthcheck", out, code, -1)
				})
				t.Run("setting_reset", func(t *testing.T) {
					out, code := v6b2b2RunCLI(t, []string{"setting", "-reset"})
					checkRejected("setting reset", out, code, -1)
				})
				t.Run("database_persisted_state_unchanged", func(t *testing.T) {
					if err := database.InitDB(config.GetDBPath()); err != nil {
						t.Fatalf("verify database state: %v", err)
					}
					var users []model.User
					if err := database.GetDB().Order("id ASC").Limit(1).Find(&users).Error; err != nil {
						v6b2b2CloseDB(t)
						t.Fatal(err)
					}
					var domain model.Setting
					err := database.GetDB().Where("key = ?", "webDomain").First(&domain).Error
					v6b2b2CloseDB(t)
					if len(users) != 1 || users[0].Username != "admin" {
						t.Errorf("rejected commands mutated admin user: %+v", users)
					}
					if err != nil || domain.Value != "blocked.invalid" {
						t.Errorf("rejected commands mutated/deleted settings: domain=%q err=%v", domain.Value, err)
					}
					intent.assertPreserved(t)
				})
			})
		}
	})
}

func TestV6B2b2UnreachablePGBlockedBeforeDialAndNoSecretEcho(t *testing.T) {
	for _, kind := range []string{"pending", "corrupt", "unsafe"} {
		t.Run(kind, func(t *testing.T) {
			folder := t.TempDir()
			t.Setenv("SUI_DB_FOLDER", folder)
			intent := v6b2b2CreateIntent(t, folder, kind)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			var accepted atomic.Int64
			acceptDone := make(chan struct{})
			go func() {
				defer close(acceptDone)
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					accepted.Add(1)
					_ = conn.Close()
				}
			}()
			secretPass := "TopSecretPassV6B2b2"
			secretToken := "TopSecretTokenV6B2b2"
			dsn := fmt.Sprintf("postgres://secretuser:%s@%s/secretdb?sslmode=disable&application_name=%s",
				secretPass, listener.Addr().String(), secretToken)
			t.Setenv("SUI_DB_FOLDER", folder)
			t.Setenv("SUI_DB_TYPE", config.DBPostgres)
			t.Setenv("SUI_DB_DSN", dsn)
			t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
			srcPath := filepath.Join(t.TempDir(), "source.suibak")
			sourceRaw := []byte("original-evidence-source-bytes")
			if err := os.WriteFile(srcPath, sourceRaw, 0o600); err != nil {
				t.Fatal(err)
			}
			outDir := t.TempDir()
			outPath := filepath.Join(outDir, "blocked.suibak")
			sentinel := []byte("keep-existing-backup")
			if err := os.WriteFile(outPath, sentinel, 0o600); err != nil {
				t.Fatal(err)
			}
			check := func(name, out string, code, exact int) {
				t.Helper()
				v6b2b2ExpectIntentRejection(t, name, out, code, exact,
					secretPass, secretToken, "secretuser", "secretdb", dsn)
				intent.assertPreserved(t)
				if _, err := os.Stat(filepath.Join(folder, "s-ui.db")); !os.IsNotExist(err) {
					t.Errorf("%s created sqlite database before intent rejection: %v", name, err)
				}
			}
			t.Run("backup", func(t *testing.T) {
				out, code := v6b2b2RunCLI(t, []string{"backup", "-output", outPath})
				check("backup", out, code, -1)
				got, err := os.ReadFile(outPath)
				if err != nil || !bytes.Equal(got, sentinel) {
					t.Errorf("backup overwrote sentinel on rejection: %q err=%v", got, err)
				}
			})

			t.Run("dbmigrate_preflight", func(t *testing.T) {
				targetPath := filepath.Join(t.TempDir(), "target.db")
				stateDir := t.TempDir()
				out, code := v6b2b2RunCLI(t, []string{
					"dbmigrate", "preflight",
					"--source-type", "sqlite", "--source", srcPath,
					"--target-type", "sqlite", "--target", targetPath,
					"--state-dir", stateDir,
				})
				check("dbmigrate preflight", out, code, -1)
				if _, err := os.Stat(targetPath); !os.IsNotExist(err) {
					t.Errorf("dbmigrate touched target: %v", err)
				}
				entries, _ := os.ReadDir(stateDir)
				if len(entries) != 0 {
					t.Errorf("dbmigrate created state: %v", entries)
				}
				got, err := os.ReadFile(srcPath)
				if err != nil || !bytes.Equal(got, sourceRaw) {
					t.Errorf("dbmigrate changed evidence bytes")
				}
			})
			t.Run("dbmigrate_run", func(t *testing.T) {
				targetPath := filepath.Join(t.TempDir(), "target.db")
				stateDir := t.TempDir()
				out, code := v6b2b2RunCLI(t, []string{
					"dbmigrate", "run",
					"--source-type", "sqlite", "--source", srcPath,
					"--target-type", "sqlite", "--target", targetPath,
					"--state-dir", stateDir,
					"--confirm", "dummy-token",
				})
				check("dbmigrate run", out, code, -1)
				if _, err := os.Stat(targetPath); !os.IsNotExist(err) {
					t.Errorf("dbmigrate run touched target: %v", err)
				}
				entries, _ := os.ReadDir(stateDir)
				if len(entries) != 0 {
					t.Errorf("dbmigrate run created state: %v", entries)
				}
				got, err := os.ReadFile(srcPath)
				if err != nil || !bytes.Equal(got, sourceRaw) {
					t.Errorf("dbmigrate run changed evidence bytes")
				}
			})
			t.Run("admin_fresh", func(t *testing.T) {
				out, code := v6b2b2RunCLI(t, []string{"admin", "-fresh"})
				check("admin -fresh", out, code, 2)
			})
			t.Run("admin_show", func(t *testing.T) {
				out, code := v6b2b2RunCLI(t, []string{"admin", "-show"})
				check("admin -show", out, code, -1)
			})
			t.Run("admin_update", func(t *testing.T) {
				out, code := v6b2b2RunCLI(t, []string{"admin", "-username", "blockeduser", "-password", "blockedpass"})
				check("admin update", out, code, -1)
			})
			t.Run("admin_reset_yes", func(t *testing.T) {
				out, code := v6b2b2RunCLI(t, []string{"admin", "-reset", "-yes"})
				check("admin reset", out, code, -1)
			})
			t.Run("setting_show", func(t *testing.T) {
				out, code := v6b2b2RunCLI(t, []string{"setting", "-show"})
				check("setting show", out, code, -1)
			})
			t.Run("setting_update", func(t *testing.T) {
				out, code := v6b2b2RunCLI(t, []string{"setting", "-path", "/blocked-path"})
				check("setting update", out, code, -1)
			})
			t.Run("uri", func(t *testing.T) {
				out, code := v6b2b2RunCLI(t, []string{"uri"})
				check("uri", out, code, -1)
			})
			t.Run("migrate", func(t *testing.T) {
				out, code := v6b2b2RunCLI(t, []string{"migrate"})
				check("migrate", out, code, -1)
			})
			t.Run("healthcheck", func(t *testing.T) {
				out, code := v6b2b2RunCLI(t, []string{"healthcheck"})
				check("healthcheck", out, code, -1)
			})
			if accepted.Load() != 0 {
				t.Errorf("intent rejection dialed PostgreSQL %d time(s)", accepted.Load())
			}
			_ = acceptDone
		})
	}
}

func TestV6B2b2MaintenanceLockHeldRejectsWritersAndHealthcheckStillWorks(t *testing.T) {
	folder := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", folder)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	port := listener.Addr().(*net.TCPAddr).Port
	v6b2b2Interfaces(t, folder, "", "", "lock.invalid", port)
	// Keep database file snapshot before parent lock begins.
	t.Setenv("SUI_DB_FOLDER", folder)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	dbSnap := v6b2b2DBSnapshot(t, folder)
	srcPath := v6b2b2CreateSQLiteSource(t)
	t.Setenv("SUI_DB_FOLDER", folder)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))

	release := holdMaintenanceLock(t)
	defer release()
	if err := service.CheckPendingRestoreIntent(); err != nil {
		t.Fatalf("unexpected pending intent in lock fixture: %v", err)
	}
	checkBusy := func(name, out string, code int, exact int) {
		t.Helper()
		if exact >= 0 {
			if code != exact {
				t.Errorf("%s exit=%d want %d output=%s", name, code, exact, out)
			}
		} else if code == 0 {
			t.Errorf("%s unexpectedly succeeded while maintenance lock held: %s", name, out)
		}
		if !strings.Contains(out, "another database operation is in progress") {
			t.Errorf("%s output lacks lock busy error: %s", name, out)
		}
	}

	t.Run("backup", func(t *testing.T) {
		outDir := t.TempDir()
		outPath := filepath.Join(outDir, "busy.suibak")
		out, code := v6b2b2RunCLI(t, []string{"backup", "-output", outPath})
		checkBusy("backup", out, code, -1)
		if _, err := os.Stat(outPath); !os.IsNotExist(err) {
			t.Errorf("busy backup created output: %v", err)
		}
	})
	t.Run("dbmigrate_preflight", func(t *testing.T) {
		targetPath := filepath.Join(t.TempDir(), "target.db")
		stateDir := t.TempDir()
		out, code := v6b2b2RunCLI(t, []string{
			"dbmigrate", "preflight",
			"--source-type", "sqlite", "--source", srcPath,
			"--target-type", "sqlite", "--target", targetPath,
			"--state-dir", stateDir,
		})
		checkBusy("dbmigrate preflight", out, code, -1)
		if _, err := os.Stat(targetPath); !os.IsNotExist(err) {
			t.Errorf("busy dbmigrate created target: %v", err)
		}
		entries, _ := os.ReadDir(stateDir)
		if len(entries) != 0 {
			t.Errorf("busy dbmigrate created state: %v", entries)
		}
	})
	t.Run("admin_fresh", func(t *testing.T) {
		out, code := v6b2b2RunCLI(t, []string{"admin", "-fresh"})
		checkBusy("admin -fresh", out, code, 2)
	})
	t.Run("admin_show", func(t *testing.T) {
		out, code := v6b2b2RunCLI(t, []string{"admin", "-show"})
		checkBusy("admin -show", out, code, -1)
	})
	t.Run("admin_update", func(t *testing.T) {
		out, code := v6b2b2RunCLI(t, []string{"admin", "-username", "lockuser", "-password", "lockpass"})
		checkBusy("admin update", out, code, -1)
	})
	t.Run("admin_reset_yes", func(t *testing.T) {
		out, code := v6b2b2RunCLI(t, []string{"admin", "-reset", "-yes"})
		checkBusy("admin reset", out, code, -1)
	})
	t.Run("setting_show", func(t *testing.T) {
		out, code := v6b2b2RunCLI(t, []string{"setting", "-show"})
		checkBusy("setting show", out, code, -1)
	})
	t.Run("setting_update", func(t *testing.T) {
		out, code := v6b2b2RunCLI(t, []string{"setting", "-path", "/busy-path"})
		checkBusy("setting update", out, code, -1)
	})
	t.Run("uri", func(t *testing.T) {
		out, code := v6b2b2RunCLI(t, []string{"uri"})
		checkBusy("uri", out, code, -1)
	})
	t.Run("migrate", func(t *testing.T) {
		out, code := v6b2b2RunCLI(t, []string{"migrate"})
		checkBusy("migrate", out, code, -1)
	})
	t.Run("healthcheck", func(t *testing.T) {
		out, code := v6b2b2RunCLI(t, []string{"healthcheck"})
		if code != 0 || !strings.Contains(out, "panel is listening on 127.0.0.1:") {
			t.Errorf("online healthcheck failed while maintenance lock held: code=%d output=%s", code, out)
		}
	})
	t.Run("setting_reset", func(t *testing.T) {
		out, code := v6b2b2RunCLI(t, []string{"setting", "-reset"})
		checkBusy("setting reset", out, code, -1)
	})
	release()
	_ = dbSnap
}

type v6b2b2InteractiveCLI struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	chunks chan string
	seen   strings.Builder
	stderr bytes.Buffer
	waited bool
}

func v6b2b2StartInteractiveCLI(t *testing.T, args []string, extraEnv ...string) *v6b2b2InteractiveCLI {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestV6B2b2CLIHelperProcess$")
	child.Env = v6b2b2ChildEnv(append([]string{
		"SUI_V6B2B2_HELPER=1",
		"SUI_V6B2B2_ARGS=" + string(raw),
	}, extraEnv...)...)
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	p := &v6b2b2InteractiveCLI{cmd: child, stdin: stdin, chunks: make(chan string, 32)}
	child.Stderr = &p.stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(p.chunks)
		buf := make([]byte, 256)
		for {
			n, readErr := stdout.Read(buf)
			if n > 0 {
				p.chunks <- string(buf[:n])
			}
			if readErr != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		if p.waited {
			return
		}
		_ = p.stdin.Close()
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		_ = p.cmd.Wait()
		p.waited = true
	})
	return p
}

func (p *v6b2b2InteractiveCLI) waitContains(t *testing.T, needle string, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		if strings.Contains(p.seen.String(), needle) {
			return
		}
		select {
		case chunk, ok := <-p.chunks:
			if !ok {
				t.Fatalf("CLI exited before %q; stdout=%s stderr=%s", needle, p.seen.String(), p.stderr.String())
			}
			p.seen.WriteString(chunk)
		case <-timer.C:
			t.Fatalf("timed out waiting for %q; stdout=%s stderr=%s", needle, p.seen.String(), p.stderr.String())
		}
	}
}

func (p *v6b2b2InteractiveCLI) waitExit(t *testing.T, timeout time.Duration) (int, string) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- p.cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-done:
	case <-time.After(timeout):
		_ = p.cmd.Process.Kill()
		<-done
		t.Fatalf("CLI did not exit within %v stdout=%s stderr=%s", timeout, p.seen.String(), p.stderr.String())
	}
	p.waited = true
	drain := time.NewTimer(2 * time.Second)
	defer drain.Stop()
	for {
		select {
		case chunk, ok := <-p.chunks:
			if !ok {
				code := 0
				if waitErr != nil {
					var exitErr *exec.ExitError
					if errors.As(waitErr, &exitErr) {
						code = exitErr.ExitCode()
					} else {
						t.Fatalf("CLI wait error: %v", waitErr)
					}
				}
				return code, p.seen.String() + p.stderr.String()
			}
			p.seen.WriteString(chunk)
		case <-drain.C:
			code := 0
			if waitErr != nil {
				var exitErr *exec.ExitError
				if errors.As(waitErr, &exitErr) {
					code = exitErr.ExitCode()
				}
			}
			return code, p.seen.String() + p.stderr.String()
		}
	}
}

func TestV6B2b2AdminResetConfirmationBeforeLockAndCancelSemantics(t *testing.T) {
	t.Run("cancel with pending intent stays cancelled and does not touch DB", func(t *testing.T) {
		folder := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", folder)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		intent := v6b2b2CreateIntent(t, folder, "pending")
		child := v6b2b2StartInteractiveCLI(t, []string{"admin", "-reset"})
		child.waitContains(t, "Type y to continue:", 5*time.Second)
		if _, err := child.stdin.Write([]byte("n\n")); err != nil {
			t.Fatal(err)
		}
		code, out := child.waitExit(t, 5*time.Second)
		if code != 0 || !strings.Contains(out, "cancelled") {
			t.Errorf("cancel did not preserve success/cancelled: code=%d out=%s", code, out)
		}
		if _, err := os.Stat(filepath.Join(folder, "s-ui.db")); !os.IsNotExist(err) {
			t.Errorf("cancelled reset touched database: %v", err)
		}
		intent.assertPreserved(t)
	})

	t.Run("prompt confirms before maintenance lock is taken", func(t *testing.T) {
		folder := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", folder)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		child := v6b2b2StartInteractiveCLI(t, []string{"admin", "-reset"})
		child.waitContains(t, "Type y to continue:", 5*time.Second)
		// While waiting for confirmation the CLI must not hold the maintenance lock.
		release := holdMaintenanceLock(t)
		if _, err := child.stdin.Write([]byte("y\n")); err != nil {
			t.Fatal(err)
		}
		code, out := child.waitExit(t, 5*time.Second)
		release()
		if code == 0 || !strings.Contains(out, "another database operation is in progress") {
			t.Errorf("confirmed reset did not find parent-held maintenance lock: code=%d out=%s", code, out)
		}
		if _, err := os.Stat(filepath.Join(folder, "s-ui.db")); !os.IsNotExist(err) {
			t.Errorf("blocked confirmed reset created database: %v", err)
		}
	})

	t.Run("confirmed reset with pending intent rejected before DB", func(t *testing.T) {
		folder := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", folder)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		intent := v6b2b2CreateIntent(t, folder, "pending")
		child := v6b2b2StartInteractiveCLI(t, []string{"admin", "-reset"})
		child.waitContains(t, "Type y to continue:", 5*time.Second)
		if _, err := child.stdin.Write([]byte("y\n")); err != nil {
			t.Fatal(err)
		}
		code, out := child.waitExit(t, 5*time.Second)
		if code == 0 || !strings.Contains(out, "intent") || !strings.Contains(out, "manual verification") {
			t.Errorf("confirmed reset did not report pending intent rejection: code=%d out=%s", code, out)
		}
		if _, err := os.Stat(filepath.Join(folder, "s-ui.db")); !os.IsNotExist(err) {
			t.Errorf("pending-intent reset created database: %v", err)
		}
		intent.assertPreserved(t)
	})

	t.Run("reset yes with pending intent rejected before DB", func(t *testing.T) {
		folder := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", folder)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		intent := v6b2b2CreateIntent(t, folder, "pending")
		out, code := v6b2b2RunCLI(t, []string{"admin", "-reset", "-yes"})
		v6b2b2ExpectIntentRejection(t, "admin reset -yes", out, code, -1)
		if _, err := os.Stat(filepath.Join(folder, "s-ui.db")); !os.IsNotExist(err) {
			t.Errorf("reset -yes created database: %v", err)
		}
		intent.assertPreserved(t)
	})
}

func TestV6B2b2HealthcheckBlockedIntentDoesNotDialOrOpenSQLite(t *testing.T) {
	for _, kind := range []string{"pending", "corrupt", "unsafe"} {
		t.Run(kind, func(t *testing.T) {
			folder := t.TempDir()
			t.Setenv("SUI_DB_FOLDER", folder)
			t.Setenv("SUI_DB_TYPE", "")
			t.Setenv("SUI_DB_DSN", "")
			t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
			intent := v6b2b2CreateIntent(t, folder, kind)
			out, code := v6b2b2RunCLI(t, []string{"healthcheck"})
			v6b2b2ExpectIntentRejection(t, "healthcheck", out, code, -1)
			for _, name := range []string{"s-ui.db", "s-ui.db-wal", "s-ui.db-shm"} {
				if _, err := os.Stat(filepath.Join(folder, name)); !os.IsNotExist(err) {
					t.Errorf("blocked healthcheck created %s: %v", name, err)
				}
			}
			intent.assertPreserved(t)
		})
	}

	t.Run("existing db and listener not touched or dialed", func(t *testing.T) {
		folder := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", folder)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		port := listener.Addr().(*net.TCPAddr).Port
		v6b2b2Interfaces(t, folder, "", "", "hc.invalid", port)
		t.Setenv("SUI_DB_FOLDER", folder)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		dbSnap := v6b2b2DBSnapshot(t, folder)
		intent := v6b2b2CreateIntent(t, folder, "pending")
		out, code := v6b2b2RunCLI(t, []string{"healthcheck"})
		v6b2b2ExpectIntentRejection(t, "healthcheck", out, code, -1)
		v6b2b2AssertDBSnapshot(t, folder, dbSnap)
		intent.assertPreserved(t)
		tcpListener := listener.(*net.TCPListener)
		_ = tcpListener.SetDeadline(time.Now().Add(150 * time.Millisecond))
		conn, err := tcpListener.Accept()
		if err == nil {
			_ = conn.Close()
			t.Fatal("blocked healthcheck dialed the fake listener")
		}
		var netErr net.Error
		if !errors.As(err, &netErr) || !netErr.Timeout() {
			t.Fatalf("unexpected accept error while proving no dial: %v", err)
		}
	})
}
