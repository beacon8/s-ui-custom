package cmd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/api"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/middleware"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/op/go-logging"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func v6b2b1PGDSN(t *testing.T) string {
	t.Helper()
	base := os.Getenv("SUI_TEST_PG_DSN")
	if base == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL test")
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		t.Fatalf("SUI_TEST_PG_DSN must be a postgres:// URL, got %q", base)
	}
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "sui_cmd_" + hex.EncodeToString(b[:])
	admin, err := gorm.Open(postgres.Open(base), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.Exec(`CREATE DATABASE "` + name + `"`).Error; err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := admin.DB(); err == nil {
		_ = sqlDB.Close()
	}
	t.Cleanup(func() {
		admin, err := gorm.Open(postgres.Open(base), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			return
		}
		sqlDB, err := admin.DB()
		if err == nil {
			defer sqlDB.Close()
		}
		_ = admin.Exec(`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`).Error
	})
	u.Path = "/" + name
	return u.String()
}

func v6b2b1ForEachBackend(t *testing.T, fn func(t *testing.T)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(dir, "absent.env"))
		t.Setenv("SUI_DB_FOLDER", dir)
		fn(t)
	})
	t.Run("postgres", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", v6b2b1PGDSN(t))
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(dir, "absent.env"))
		t.Setenv("SUI_DB_FOLDER", dir)
		fn(t)
	})
}

func v6b2b1ChildEnv(extra ...string) []string {
	base := make([]string, 0, len(os.Environ())+len(extra))
	for _, item := range os.Environ() {
		if strings.HasPrefix(item, "SUI_V6B2B1_") {
			continue
		}
		base = append(base, item)
	}
	return append(base, extra...)
}

func v6b2b1CloseDB(t *testing.T) {
	t.Helper()
	if db := database.GetDB(); db != nil {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	}
}

func v6b2b1SeedBackup(t *testing.T, backupPath, marker string) uint {
	t.Helper()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	client := &model.Client{
		Name: marker, Enable: true,
		Config:   json.RawMessage(`{"trojan":{"password":"pw"}}`),
		Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
	}
	if err := database.GetDB().Create(client).Error; err != nil {
		v6b2b1CloseDB(t)
		t.Fatal(err)
	}
	id := client.Id
	f, err := os.OpenFile(backupPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		v6b2b1CloseDB(t)
		t.Fatal(err)
	}
	_, backupErr := database.BuildBackup(f, "")
	closeErr := f.Close()
	v6b2b1CloseDB(t)
	if backupErr != nil {
		t.Fatalf("build backup: %v", backupErr)
	}
	if closeErr != nil {
		t.Fatalf("close backup: %v", closeErr)
	}
	return id
}

func v6b2b1RenameMarker(t *testing.T, id uint, name string) {
	t.Helper()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	err := database.GetDB().Model(&model.Client{}).Where("id = ?", id).Update("name", name).Error
	v6b2b1CloseDB(t)
	if err != nil {
		t.Fatal(err)
	}
}

func v6b2b1MarkerName(t *testing.T, id uint) string {
	t.Helper()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	var client model.Client
	err := database.GetDB().Where("id = ?", id).First(&client).Error
	v6b2b1CloseDB(t)
	if err != nil {
		t.Fatalf("read marker %d: %v", id, err)
	}
	return client.Name
}

func v6b2b1RunCLI(t *testing.T, mode, backupPath string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestV6B2b1CLIHelperProcess$")
	child.Env = v6b2b1ChildEnv(
		"SUI_V6B2B1_HELPER_MODE="+mode,
		"SUI_V6B2B1_HELPER_INPUT="+backupPath,
	)
	out, err := child.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("CLI helper %s timed out: %v output=%s", mode, ctx.Err(), out)
	}
	return string(out), err
}

type v6b2b1PanelChild struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  *bufio.Reader
	stderr  *bytes.Buffer
	baseURL string
	once    bool
}

func v6b2b1StartPanelChild(t *testing.T) *v6b2b1PanelChild {
	t.Helper()
	child := exec.Command(os.Args[0], "-test.run=^TestV6B2b1CLIHelperProcess$")
	child.Env = v6b2b1ChildEnv("SUI_V6B2B1_HELPER_MODE=panel-http")
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := &bytes.Buffer{}
	child.Stderr = stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	p := &v6b2b1PanelChild{cmd: child, stdin: stdin, stdout: bufio.NewReader(stdout), stderr: stderr}
	t.Cleanup(func() {
		if p.once {
			return
		}
		p.once = true
		_ = stdin.Close()
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	lineCh := make(chan string, 1)
	go func() {
		line, err := p.stdout.ReadString('\n')
		if err == nil || line != "" {
			lineCh <- strings.TrimSpace(line)
		}
	}()
	select {
	case line := <-lineCh:
		if !strings.HasPrefix(line, "LISTEN http://127.0.0.1:") {
			t.Fatalf("panel helper unexpected startup line %q stderr=%s", line, stderr.String())
		}
		p.baseURL = strings.TrimPrefix(line, "LISTEN ")
	case <-time.After(20 * time.Second):
		_ = child.Process.Kill()
		_ = child.Wait()
		p.once = true
		t.Fatalf("panel helper startup timed out stderr=%s", stderr.String())
	}
	return p
}

func (p *v6b2b1PanelChild) stop(t *testing.T) {
	t.Helper()
	if p.once {
		return
	}
	p.once = true
	_ = p.stdin.Close()
	done := make(chan error, 1)
	go func() { done <- p.cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("panel helper stop failed: %v stderr=%s", err, p.stderr.String())
		}
	case <-time.After(10 * time.Second):
		_ = p.cmd.Process.Kill()
		<-done
		t.Fatalf("panel helper stop timed out stderr=%s", p.stderr.String())
	}
}

func v6b2b1HTTPClient() *http.Client {
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
}

func v6b2b1Login(t *testing.T, baseURL string) (*http.Client, string) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := v6b2b1HTTPClient()
	client.Jar = jar
	form := url.Values{"user": {"admin"}, "pass": {"admin"}}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/login", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", baseURL)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var msg api.Msg
	_ = json.Unmarshal(raw, &msg)
	if resp.StatusCode != http.StatusOK || !msg.Success {
		t.Fatalf("panel login failed: status=%d body=%s", resp.StatusCode, raw)
	}
	cookieHeader := ""
	for _, c := range resp.Cookies() {
		if c.Name == "s-ui" {
			cookieHeader = c.Name + "=" + c.Value
		}
	}
	if cookieHeader == "" {
		t.Fatalf("panel login issued no s-ui cookie")
	}
	return client, cookieHeader
}

func v6b2b1CookieReq(t *testing.T, baseURL, rawCookie, method, path string) (int, api.Msg, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, baseURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Cookie", rawCookie)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	resp, err := v6b2b1HTTPClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var msg api.Msg
	_ = json.Unmarshal(raw, &msg)
	return resp.StatusCode, msg, raw
}

func v6b2b1ReadGeneration(t *testing.T, folder string) uint64 {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(folder, ".s-ui-session", "state.json"))
	if err != nil {
		t.Fatalf("read session state generation: %v", err)
	}
	var state struct {
		Generation uint64 `json:"generation"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("parse session state generation: %v", err)
	}
	if state.Generation == 0 {
		t.Fatalf("session state generation is zero")
	}
	return state.Generation
}

func v6b2b1WritePendingIntent(t *testing.T, dir string) (string, []byte) {
	t.Helper()
	intentDir := filepath.Join(dir, ".s-ui-restore")
	if err := os.Mkdir(intentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	intentPath := filepath.Join(intentDir, "intent.json")
	payload := []byte(`{"version":1,"operation":"cli-restore","backupSha256":"` + strings.Repeat("a", 64) + `","createdAtUnix":1700000000}`)
	if err := os.WriteFile(intentPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	return intentPath, payload
}

func TestV6B2b1CLIHelperProcess(t *testing.T) {
	mode := os.Getenv("SUI_V6B2B1_HELPER_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "panel-http":
		v6b2b1PanelHTTPHelper()
	case "cli-restore":
		os.Args = []string{"s-ui", "restore", "-input", os.Getenv("SUI_V6B2B1_HELPER_INPUT"), "-yes"}
		ParseCmd()
	case "cli-restore-rollback":
		database.MigrationCommitHook = func() error { return errors.New("injected pre-commit rollback") }
		os.Args = []string{"s-ui", "restore", "-input", os.Getenv("SUI_V6B2B1_HELPER_INPUT"), "-yes"}
		ParseCmd()
	case "cli-restore-commit-error":
		database.MigrationCommitFunc = func(tx *gorm.DB) error {
			if err := tx.Commit().Error; err != nil {
				return err
			}
			return errors.New("simulated lost commit response after real commit")
		}
		os.Args = []string{"s-ui", "restore", "-input", os.Getenv("SUI_V6B2B1_HELPER_INPUT"), "-yes"}
		ParseCmd()
	case "cli-restore-crash-after-commit":
		afterCLIRestoreCommittedHook = func() { os.Exit(42) }
		os.Args = []string{"s-ui", "restore", "-input", os.Getenv("SUI_V6B2B1_HELPER_INPUT"), "-yes"}
		ParseCmd()
	case "cli-restore-gen-fail":
		afterCLIRestoreCommittedHook = func() {
			_ = os.Chmod(filepath.Join(config.GetDBFolderPath(), ".s-ui-session", "state.json"), 0o644)
		}
		os.Args = []string{"s-ui", "restore", "-input", os.Getenv("SUI_V6B2B1_HELPER_INPUT"), "-yes"}
		ParseCmd()
	case "cli-restore-intent-clear-fail":
		afterCLIRestoreCommittedHook = func() {
			_ = os.Chmod(filepath.Join(config.GetDBFolderPath(), ".s-ui-restore"), 0o500)
		}
		os.Args = []string{"s-ui", "restore", "-input", os.Getenv("SUI_V6B2B1_HELPER_INPUT"), "-yes"}
		ParseCmd()
	case "cli-restore-intent-write-fail":
		beforeRestoreExecutionHook = func() { _ = os.Chmod(config.GetDBFolderPath(), 0o555) }
		os.Args = []string{"s-ui", "restore", "-input", os.Getenv("SUI_V6B2B1_HELPER_INPUT"), "-yes"}
		ParseCmd()
	default:
		os.Exit(2)
	}
}

func v6b2b1PanelHTTPHelper() {
	logger.InitLogger(logging.ERROR)
	gin.SetMode(gin.ReleaseMode)
	runtimeRelease, err := service.AcquireDatabaseRuntimeLock()
	if err != nil {
		fmt.Println("RUNTIME_LOCK_ERROR")
		os.Exit(1)
	}
	defer runtimeRelease()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		fmt.Println("INITDB_ERROR")
		os.Exit(1)
	}
	authKey, encKey, err := api.PanelSessionStoreKeys()
	if err != nil {
		fmt.Println("SESSION_STATE_ERROR")
		os.Exit(1)
	}
	engine := gin.New()
	store := cookie.NewStore(authKey, encKey)
	store.Options(api.BaseSessionOptions(0))
	engine.Use(sessions.Sessions("s-ui", store))
	apiv2 := api.NewAPIv2Handler(engine.Group("/apiv2"))
	api.NewAPIHandler(engine.Group("/api", middleware.SameOrigin()), apiv2)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Println("LISTEN_ERROR")
		os.Exit(1)
	}
	srv := &http.Server{Handler: engine}
	go func() { _ = srv.Serve(ln) }()
	fmt.Println("LISTEN http://" + ln.Addr().String())
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

func TestV6B2b1CLIRestoreRealHTTPCookieRollbackBusy(t *testing.T) {
	v6b2b1ForEachBackend(t, func(t *testing.T) {
		folder := config.GetDBFolderPath()
		backupPath := filepath.Join(t.TempDir(), "http-cli.suibak")
		markerID := v6b2b1SeedBackup(t, backupPath, "before-cli-marker")
		v6b2b1RenameMarker(t, markerID, "after-cli-marker")

		panel1 := v6b2b1StartPanelChild(t)
		_, oldCookie := v6b2b1Login(t, panel1.baseURL)
		genBefore := v6b2b1ReadGeneration(t, folder)

		// Busy: running panel holds the runtime lock; CLI restore fails before
		// touching the DB or session generation, and the old cookie stays valid.
		out, err := v6b2b1RunCLI(t, "cli-restore", backupPath)
		if err == nil {
			t.Fatalf("CLI restore succeeded while panel running: %s", out)
		}
		if !strings.Contains(out, "stop the running panel") && !strings.Contains(out, "offline restore") {
			t.Fatalf("busy restore output lacks hint: %s", out)
		}
		if got := v6b2b1MarkerName(t, markerID); got != "after-cli-marker" {
			t.Fatalf("busy restore changed marker to %q", got)
		}
		if gen := v6b2b1ReadGeneration(t, folder); gen != genBefore {
			t.Fatalf("busy restore changed session generation %d -> %d", genBefore, gen)
		}
		if _, err := os.Stat(filepath.Join(folder, ".s-ui-restore")); !os.IsNotExist(err) {
			t.Fatalf("busy restore left/created restore intent: %v", err)
		}
		if status, msg, raw := v6b2b1CookieReq(t, panel1.baseURL, oldCookie, http.MethodGet, "/api/clients/bootstrap"); status != http.StatusOK || !msg.Success {
			t.Fatalf("old cookie not valid while panel still running: status=%d body=%s", status, raw)
		}
		panel1.stop(t)

		// Definite rollback must not advance session generation or invalidate the
		// old cookie; a normal panel restart must keep "remember me" working.
		out, err = v6b2b1RunCLI(t, "cli-restore-rollback", backupPath)
		if err == nil {
			t.Fatalf("rollback restore unexpectedly succeeded: %s", out)
		}
		if !strings.Contains(out, "restore failed:") || strings.Contains(out, "restore completed") {
			t.Fatalf("rollback restore output shape unexpected: %s", out)
		}
		if got := v6b2b1MarkerName(t, markerID); got != "after-cli-marker" {
			t.Fatalf("definite rollback changed marker to %q", got)
		}
		if gen := v6b2b1ReadGeneration(t, folder); gen != genBefore {
			t.Fatalf("definite rollback changed session generation %d -> %d", genBefore, gen)
		}
		if _, err := os.Stat(filepath.Join(folder, ".s-ui-restore")); !os.IsNotExist(err) {
			t.Fatalf("definite rollback left restore intent behind: %v", err)
		}
		panel2 := v6b2b1StartPanelChild(t)
		if status, msg, raw := v6b2b1CookieReq(t, panel2.baseURL, oldCookie, http.MethodGet, "/api/clients/bootstrap"); status != http.StatusOK || !msg.Success {
			t.Fatalf("normal restart after rollback rejected remember-me cookie: status=%d body=%s", status, raw)
		}
		panel2.stop(t)

		// Successful CLI restore must advance the persisted generation and reject
		// the replayed old cookie on a newly started panel while fresh login works.
		out, err = v6b2b1RunCLI(t, "cli-restore", backupPath)
		if err != nil {
			t.Fatalf("CLI restore failed: %v output=%s", err, out)
		}
		if !strings.Contains(out, "restore completed") || !strings.Contains(out, "safety backup:") {
			t.Fatalf("CLI restore success output unexpected: %s", out)
		}
		safetyPath := ""
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "safety backup: ") {
				safetyPath = strings.TrimSpace(strings.TrimPrefix(line, "safety backup: "))
			}
		}
		if safetyPath == "" {
			t.Fatalf("CLI restore did not report safety backup: %s", out)
		}
		if _, err := os.Stat(safetyPath); err != nil {
			t.Fatalf("safety backup file missing: %v", err)
		}
		if got := v6b2b1MarkerName(t, markerID); got != "before-cli-marker" {
			t.Fatalf("successful restore marker = %q", got)
		}
		if _, err := os.Stat(filepath.Join(folder, ".s-ui-restore")); !os.IsNotExist(err) {
			t.Fatalf("successful restore left restore intent behind: %v", err)
		}

		panel3 := v6b2b1StartPanelChild(t)
		status, msg, raw := v6b2b1CookieReq(t, panel3.baseURL, oldCookie, http.MethodGet, "/api/clients/bootstrap")
		if status == http.StatusOK && msg.Success {
			t.Fatalf("old cookie was still accepted after CLI restore: status=%d body=%s", status, raw)
		}
		if status, msg, raw := v6b2b1CookieReq(t, panel3.baseURL, oldCookie, http.MethodGet, "/api/clients/page?limit=10&q=before-cli-marker"); status == http.StatusOK && msg.Success {
			t.Fatalf("old cookie could read clients after CLI restore: status=%d body=%s", status, raw)
		}
		genAfter := v6b2b1ReadGeneration(t, folder)
		if genAfter <= genBefore {
			t.Fatalf("session generation did not advance after CLI restore: %d -> %d", genBefore, genAfter)
		}
		client, newCookie := v6b2b1Login(t, panel3.baseURL)
		if newCookie == oldCookie {
			t.Fatalf("fresh login reused old cookie value")
		}
		req, err := http.NewRequest(http.MethodGet, panel3.baseURL+"/api/clients/page?limit=10&q=before-cli-marker", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		pageRaw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var pageMsg api.Msg
		_ = json.Unmarshal(pageRaw, &pageMsg)
		if resp.StatusCode != http.StatusOK || !pageMsg.Success || !strings.Contains(string(pageRaw), "before-cli-marker") {
			t.Fatalf("fresh login could not read restored marker: status=%d body=%s", resp.StatusCode, pageRaw)
		}
		panel3.stop(t)
	})
}

func TestV6B2b1CLIRestoreCommitErrorLeavesPendingIntentAndBlocksRetry(t *testing.T) {
	v6b2b1ForEachBackend(t, func(t *testing.T) {
		folder := config.GetDBFolderPath()
		backupPath := filepath.Join(t.TempDir(), "commit-error.suibak")
		markerID := v6b2b1SeedBackup(t, backupPath, "commit-before-marker")
		v6b2b1RenameMarker(t, markerID, "commit-after-marker")

		out, err := v6b2b1RunCLI(t, "cli-restore-commit-error", backupPath)
		if err == nil {
			t.Fatalf("commit-error restore unexpectedly exited success: %s", out)
		}
		if !strings.Contains(out, "uncertain") || !strings.Contains(out, "do not retry") {
			t.Errorf("commit-error output does not report uncertain outcome/do-not-retry: %s", out)
		}
		if !strings.Contains(out, "safety backup:") {
			t.Errorf("commit-error output lacks safety backup hint: %s", out)
		}
		if got := v6b2b1MarkerName(t, markerID); got != "commit-before-marker" {
			t.Fatalf("commit-error restore did not actually commit restored marker: %q", got)
		}
		if _, err := os.Stat(filepath.Join(folder, ".s-ui-restore", "intent.json")); err != nil {
			t.Errorf("restore intent was not preserved after uncertain commit: %v", err)
		}

		// A repeated CLI restore must be blocked before InitDB and must not write
		// the database again.
		v6b2b1RenameMarker(t, markerID, "between-retry-marker")
		out2, err2 := v6b2b1RunCLI(t, "cli-restore", backupPath)
		if err2 == nil {
			t.Errorf("repeated CLI restore succeeded despite pending uncertain commit: %s", out2)
		}
		if got := v6b2b1MarkerName(t, markerID); got != "between-retry-marker" {
			t.Errorf("repeated CLI restore wrote the database again: marker=%q", got)
		}
		if !strings.Contains(out2, "intent") || !strings.Contains(out2, "manual verification") {
			t.Errorf("repeated CLI restore output lacks pending-intent/manual-verification guidance: %s", out2)
		}
	})
}

func TestV6B2b1CLIRestoreRejectsPendingIntentBeforeInitDB(t *testing.T) {
	backupPath := createRestoreTestBackup(t, "pending-intent-marker")

	t.Run("pending directory", func(t *testing.T) {
		targetDir := setupRestoreTargetEnv(t)
		intentPath, payload := v6b2b1WritePendingIntent(t, targetDir)
		out, err := v6b2b1RunCLI(t, "cli-restore", backupPath)
		if err == nil {
			t.Fatalf("CLI restore accepted pending intent: %s", out)
		}
		if !strings.Contains(out, "intent") || !strings.Contains(out, "manual verification") {
			t.Fatalf("pending intent output lacks guidance: %s", out)
		}
		if _, err := os.Stat(filepath.Join(targetDir, "s-ui.db")); !os.IsNotExist(err) {
			t.Fatalf("pending intent CLI initialized database before blocking: %v", err)
		}
		got, err := os.ReadFile(intentPath)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("pending intent file was modified: %q err=%v", got, err)
		}
	})

	t.Run("pending symlink", func(t *testing.T) {
		targetDir := setupRestoreTargetEnv(t)
		outside := t.TempDir()
		target := filepath.Join(outside, "keep.txt")
		if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(targetDir, ".s-ui-restore")
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		out, err := v6b2b1RunCLI(t, "cli-restore", backupPath)
		if err == nil {
			t.Fatalf("CLI restore accepted symlinked pending intent: %s", out)
		}
		if !strings.Contains(out, "intent") || !strings.Contains(out, "manual verification") {
			t.Fatalf("symlinked intent output lacks guidance: %s", out)
		}
		if _, err := os.Stat(filepath.Join(targetDir, "s-ui.db")); !os.IsNotExist(err) {
			t.Fatalf("symlinked intent CLI initialized database before blocking: %v", err)
		}
		info, err := os.Lstat(link)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("pending intent symlink was replaced: info=%v err=%v", info, err)
		}
		data, err := os.ReadFile(target)
		if err != nil || string(data) != "keep" {
			t.Fatalf("pending intent symlink target changed: %q err=%v", data, err)
		}
	})
}

func TestV6B2b1CLIRestoreRejectsUnsafeSessionStateBeforeWrite(t *testing.T) {
	backupPath := createRestoreTestBackup(t, "unsafe-session-marker")

	t.Run("corrupt state file", func(t *testing.T) {
		targetDir := setupRestoreTargetEnv(t)
		sessionDir := filepath.Join(targetDir, ".s-ui-session")
		if err := os.Mkdir(sessionDir, 0o700); err != nil {
			t.Fatal(err)
		}
		statePath := filepath.Join(sessionDir, "state.json")
		bad := []byte("not-panel-session-state")
		if err := os.WriteFile(statePath, bad, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := v6b2b1RunCLI(t, "cli-restore", backupPath)
		if err == nil {
			t.Fatalf("CLI restore accepted corrupt session state: %s", out)
		}
		if !strings.Contains(out, "session state") || !strings.Contains(out, "manual verification") {
			t.Fatalf("unsafe session output lacks guidance: %s", out)
		}
		if _, err := os.Stat(filepath.Join(targetDir, "s-ui.db")); !os.IsNotExist(err) {
			t.Fatalf("unsafe session CLI initialized database before rejecting: %v", err)
		}
		got, err := os.ReadFile(statePath)
		if err != nil || !bytes.Equal(got, bad) {
			t.Fatalf("corrupt session state was overwritten: %q err=%v", got, err)
		}
		if _, err := os.Stat(filepath.Join(targetDir, ".s-ui-restore")); !os.IsNotExist(err) {
			t.Fatalf("unsafe session wrote a restore intent: %v", err)
		}
	})

	t.Run("unsafe permissions", func(t *testing.T) {
		targetDir := setupRestoreTargetEnv(t)
		sessionDir := filepath.Join(targetDir, ".s-ui-session")
		if err := os.Mkdir(sessionDir, 0o700); err != nil {
			t.Fatal(err)
		}
		statePath := filepath.Join(sessionDir, "state.json")
		if err := os.WriteFile(statePath, []byte("bad"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(statePath, 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := v6b2b1RunCLI(t, "cli-restore", backupPath)
		if err == nil {
			t.Fatalf("CLI restore accepted unsafe session permissions: %s", out)
		}
		if !strings.Contains(out, "session state") || !strings.Contains(out, "manual verification") {
			t.Fatalf("unsafe permission output lacks guidance: %s", out)
		}
		info, err := os.Stat(statePath)
		if err != nil || info.Mode().Perm() != 0o644 {
			t.Fatalf("unsafe session state permissions or existence changed: info=%v err=%v", info, err)
		}
	})

	t.Run("session directory symlink", func(t *testing.T) {
		targetDir := setupRestoreTargetEnv(t)
		outside := t.TempDir()
		link := filepath.Join(targetDir, ".s-ui-session")
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		out, err := v6b2b1RunCLI(t, "cli-restore", backupPath)
		if err == nil {
			t.Fatalf("CLI restore accepted symlinked session state: %s", out)
		}
		if !strings.Contains(out, "session state") || !strings.Contains(out, "manual verification") {
			t.Fatalf("symlinked session output lacks guidance: %s", out)
		}
		info, err := os.Lstat(link)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("session state symlink replaced: info=%v err=%v", info, err)
		}
		if _, err := os.Stat(filepath.Join(targetDir, "s-ui.db")); !os.IsNotExist(err) {
			t.Fatalf("symlinked session CLI initialized database: %v", err)
		}
	})
}

func TestV6B2b1CLIRestoreCrashAfterCommitLeavesIntentAndBlocksRetry(t *testing.T) {
	folder := setupRestoreTargetEnv(t)
	if _, _, err := api.PanelSessionStoreKeys(); err != nil {
		t.Fatalf("create panel session state: %v", err)
	}
	genBefore := v6b2b1ReadGeneration(t, folder)
	backupPath := filepath.Join(t.TempDir(), "crash-after-commit.suibak")
	markerID := v6b2b1SeedBackup(t, backupPath, "crash-before-marker")
	v6b2b1RenameMarker(t, markerID, "crash-after-marker")

	out, err := v6b2b1RunCLI(t, "cli-restore-crash-after-commit", backupPath)
	if err == nil {
		t.Fatalf("crash-after-commit child exited success: %s", out)
	}
	if got := v6b2b1MarkerName(t, markerID); got != "crash-before-marker" {
		t.Fatalf("crash-after-commit did not commit restore: %q", got)
	}
	if gen := v6b2b1ReadGeneration(t, folder); gen != genBefore {
		t.Fatalf("crash-after-commit advanced generation before crash: %d -> %d", genBefore, gen)
	}
	intentPath := filepath.Join(folder, ".s-ui-restore", "intent.json")
	raw, err := os.ReadFile(intentPath)
	if err != nil {
		t.Fatalf("crash-after-commit did not leave intent: %v", err)
	}
	if !bytes.Contains(raw, []byte("cli-restore")) || bytes.Contains(bytes.ToLower(raw), []byte("crash-before-marker")) {
		t.Fatalf("intent content unexpected: %s", raw)
	}

	v6b2b1RenameMarker(t, markerID, "between-retry-marker")
	out2, err2 := v6b2b1RunCLI(t, "cli-restore", backupPath)
	if err2 == nil {
		t.Fatalf("repeated CLI restore succeeded after crash intent: %s", out2)
	}
	if !strings.Contains(out2, "intent") || !strings.Contains(out2, "manual verification") {
		t.Fatalf("repeated CLI restore output lacks intent guidance: %s", out2)
	}
	if got := v6b2b1MarkerName(t, markerID); got != "between-retry-marker" {
		t.Fatalf("repeated CLI restore wrote DB after crash intent: %q", got)
	}
	got, err := os.ReadFile(intentPath)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("repeated CLI restore modified intent: %q err=%v", got, err)
	}
}

func TestV6B2b1CLIRestoreGenerationFailureReportsCommittedAndBlocks(t *testing.T) {
	folder := setupRestoreTargetEnv(t)
	if _, _, err := api.PanelSessionStoreKeys(); err != nil {
		t.Fatalf("create panel session state: %v", err)
	}
	statePath := filepath.Join(folder, ".s-ui-session", "state.json")
	beforeState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	genBefore := v6b2b1ReadGeneration(t, folder)
	backupPath := filepath.Join(t.TempDir(), "gen-fail.suibak")
	markerID := v6b2b1SeedBackup(t, backupPath, "gen-before-marker")
	v6b2b1RenameMarker(t, markerID, "gen-after-marker")

	out, err := v6b2b1RunCLI(t, "cli-restore-gen-fail", backupPath)
	if err == nil {
		t.Fatalf("generation-failure restore exited success: %s", out)
	}
	for _, want := range []string{"restore committed", "finalization failed", "manual verification", "do not retry", "safety backup:"} {
		if !strings.Contains(out, want) {
			t.Errorf("generation-failure output missing %q: %s", want, out)
		}
	}
	if got := v6b2b1MarkerName(t, markerID); got != "gen-before-marker" {
		t.Fatalf("generation-failure restore did not commit database: %q", got)
	}
	afterState, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(beforeState, afterState) {
		t.Fatalf("generation-failure restore overwrote session state")
	}
	info, err := os.Stat(statePath)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("generation-failure restore repaired/tampered source permissions: info=%v err=%v", info, err)
	}
	if gen := v6b2b1ReadGeneration(t, folder); gen != genBefore {
		t.Fatalf("generation changed despite failed advance: %d -> %d", genBefore, gen)
	}
	if _, err := os.Stat(filepath.Join(folder, ".s-ui-restore", "intent.json")); err != nil {
		t.Fatalf("generation failure did not preserve intent: %v", err)
	}

	v6b2b1RenameMarker(t, markerID, "between-gen-retry-marker")
	out2, err2 := v6b2b1RunCLI(t, "cli-restore", backupPath)
	if err2 == nil {
		t.Fatalf("repeated CLI restore succeeded after generation failure: %s", out2)
	}
	if !strings.Contains(out2, "intent") || !strings.Contains(out2, "manual verification") {
		t.Fatalf("repeated restore output lacks intent guidance: %s", out2)
	}
	if got := v6b2b1MarkerName(t, markerID); got != "between-gen-retry-marker" {
		t.Fatalf("repeated restore wrote DB after generation failure: %q", got)
	}
	t.Cleanup(func() { _ = os.Chmod(statePath, 0o600) })
}

func TestV6B2b1CLIRestoreIntentClearFailureReportsCommittedAndBlocks(t *testing.T) {
	folder := setupRestoreTargetEnv(t)
	if _, _, err := api.PanelSessionStoreKeys(); err != nil {
		t.Fatalf("create panel session state: %v", err)
	}
	genBefore := v6b2b1ReadGeneration(t, folder)
	backupPath := filepath.Join(t.TempDir(), "intent-clear-fail.suibak")
	markerID := v6b2b1SeedBackup(t, backupPath, "clear-before-marker")
	v6b2b1RenameMarker(t, markerID, "clear-after-marker")
	intentDir := filepath.Join(folder, ".s-ui-restore")
	t.Cleanup(func() { _ = os.Chmod(intentDir, 0o700) })

	out, err := v6b2b1RunCLI(t, "cli-restore-intent-clear-fail", backupPath)
	if err == nil {
		t.Fatalf("intent-clear-failure restore exited success: %s", out)
	}
	for _, want := range []string{"restore committed", "finalization failed", "manual verification", "do not retry", "safety backup:"} {
		if !strings.Contains(out, want) {
			t.Errorf("intent-clear-failure output missing %q: %s", want, out)
		}
	}
	if got := v6b2b1MarkerName(t, markerID); got != "clear-before-marker" {
		t.Fatalf("intent-clear-failure restore did not commit database: %q", got)
	}
	if gen := v6b2b1ReadGeneration(t, folder); gen != genBefore+1 {
		t.Fatalf("generation was not durably advanced before clear failure: %d -> %d", genBefore, gen)
	}
	if _, err := os.Stat(filepath.Join(intentDir, "intent.json")); err != nil {
		t.Fatalf("clear failure did not preserve intent: %v", err)
	}
	v6b2b1RenameMarker(t, markerID, "between-clear-retry-marker")
	out2, err2 := v6b2b1RunCLI(t, "cli-restore", backupPath)
	if err2 == nil {
		t.Fatalf("repeated CLI restore succeeded after clear failure: %s", out2)
	}
	if !strings.Contains(out2, "intent") || !strings.Contains(out2, "manual verification") {
		t.Fatalf("repeated restore after clear failure lacks intent guidance: %s", out2)
	}
	if got := v6b2b1MarkerName(t, markerID); got != "between-clear-retry-marker" {
		t.Fatalf("repeated restore wrote DB after clear failure: %q", got)
	}
}

func TestV6B2b1CLIRestoreIntentWriteFailureBlocksBeforeInitDB(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission-based intent write failure requires a non-root user")
	}
	backupPath := createRestoreTestBackup(t, "intent-write-marker")
	folder := setupRestoreTargetEnv(t)
	t.Cleanup(func() { _ = os.Chmod(folder, 0o700) })
	out, err := v6b2b1RunCLI(t, "cli-restore-intent-write-fail", backupPath)
	if err == nil {
		t.Fatalf("intent-write-failure restore exited success: %s", out)
	}
	if !strings.Contains(out, "restore failed:") || !strings.Contains(out, "intent") || !strings.Contains(out, "manual verification") {
		t.Fatalf("intent-write-failure output lacks guidance: %s", out)
	}
	if _, err := os.Stat(filepath.Join(folder, "s-ui.db")); !os.IsNotExist(err) {
		t.Fatalf("intent-write-failure CLI initialized database before intent: %v", err)
	}
	if _, err := os.Stat(filepath.Join(folder, ".s-ui-restore")); !os.IsNotExist(err) {
		t.Fatalf("intent-write-failure CLI left intent directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(folder, ".s-ui-session")); !os.IsNotExist(err) {
		t.Fatalf("intent-write-failure CLI created session state: %v", err)
	}
}
