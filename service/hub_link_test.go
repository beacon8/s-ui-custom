package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
)

func TestResolveHubLinkConfigPriorityAndProtectedSettings(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "hub.env")
	fileBody := `
# comment line
SUI_HUB_URL="https://file-hub.example:2095/app"
SUI_HUB_NODE_KEY='nd_file'
SUI_HUB_SECRET=file-secret-value
SUI_HUB_INSECURE=true
`
	if err := os.WriteFile(envFile, []byte(fileBody), 0o600); err != nil {
		t.Fatal(err)
	}
	dbCfg := HubLinkDBConfig{
		Enabled: true,
		HubURL:  "https://db-hub.example:2095/app",
		NodeKey: "nd_db",
		Secret:  "db-secret-value",
	}

	// 1. Explicit env wins over file & db.
	envMap := map[string]string{
		"SUI_HUB_URL":      "https://env-hub.example:2095/app",
		"SUI_HUB_NODE_KEY": "nd_env",
		"SUI_HUB_SECRET":   "env-secret-value",
	}
	cfg, src := ResolveHubLinkConfig(func(k string) string { return envMap[k] }, envFile, dbCfg, nil)
	if src != HubSourceEnv || cfg == nil || cfg.HubURL != "https://env-hub.example:2095/app" || cfg.NodeKey != "nd_env" {
		t.Fatalf("expected env priority, got src=%q cfg=%+v", src, cfg)
	}

	// 2. File wins over db when env unset.
	cfg, src = ResolveHubLinkConfig(func(string) string { return "" }, envFile, dbCfg, nil)
	if src != HubSourceFile || cfg == nil || cfg.HubURL != "https://file-hub.example:2095/app" || !cfg.Insecure {
		t.Fatalf("expected file priority, got src=%q cfg=%+v", src, cfg)
	}

	// 3. DB used when neither env nor file present.
	cfg, src = ResolveHubLinkConfig(func(string) string { return "" }, filepath.Join(dir, "missing.env"), dbCfg, nil)
	if src != HubSourceDB || cfg == nil || cfg.HubURL != "https://db-hub.example:2095/app" {
		t.Fatalf("expected db fallback, got src=%q cfg=%+v", src, cfg)
	}

	// 4. Disabled DB config yields none.
	dbOff := dbCfg
	dbOff.Enabled = false
	cfg, src = ResolveHubLinkConfig(func(string) string { return "" }, filepath.Join(dir, "missing.env"), dbOff, nil)
	if src != HubSourceNone || cfg != nil {
		t.Fatalf("expected none when disabled, got src=%q cfg=%+v", src, cfg)
	}

	// 5. Protected settings prevent leakage/overwrite via SettingService.
	for _, key := range []string{SettingHubEnabled, SettingHubUrl, SettingHubNodeKey, SettingHubSecret, SettingHubInsecure} {
		if !protectedSettings[key] {
			t.Fatalf("setting key %q must be in protectedSettings", key)
		}
	}
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveHubLinkDBConfig(nil, HubLinkSaveRequest{
		Enabled: true,
		HubURL:  "https://hub.test/app",
		NodeKey: "nd_keep",
		Secret:  "top-secret-xyz",
	}); err != nil {
		t.Fatal(err)
	}
	ss := &SettingService{}
	all, err := ss.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{SettingHubEnabled, SettingHubUrl, SettingHubNodeKey, SettingHubSecret, SettingHubInsecure} {
		if _, exists := (*all)[key]; exists {
			t.Fatalf("GetAllSetting leaked protected key %q", key)
		}
	}
	// Empty secret preserves existing secret.
	updated, err := SaveHubLinkDBConfig(nil, HubLinkSaveRequest{
		Enabled: true,
		HubURL:  "https://hub2.test/app",
		NodeKey: "nd_keep",
		Secret:  "",
	})
	if err != nil || updated.Secret != "top-secret-xyz" {
		t.Fatalf("expected existing secret preserved, got %+v err=%v", updated, err)
	}
}

func TestBuildInstallCommandsEscaping(t *testing.T) {
	cmds := BuildInstallCommands("https://hub.example.com:2095/app", "nd_abc'def", "sec$(whoami)", true)
	if !strings.Contains(cmds.PanelSystemd, "/etc/s-ui/hub.env") || !strings.Contains(cmds.PanelSystemd, "systemctl restart s-ui") {
		t.Fatalf("PanelSystemd missing expected directives: %s", cmds.PanelSystemd)
	}
	if !strings.Contains(cmds.MonitorSystemd, "s-ui-agent.service") || !strings.Contains(cmds.MonitorSystemd, "systemctl enable --now s-ui-agent") {
		t.Fatalf("MonitorSystemd missing expected directives: %s", cmds.MonitorSystemd)
	}
	if !strings.Contains(cmds.UninstallAgent, "systemctl disable --now s-ui-agent") {
		t.Fatalf("UninstallAgent missing expected command: %s", cmds.UninstallAgent)
	}
	// Single-quoted escaping neutralizes shell command substitution $(whoami).
	if !strings.Contains(cmds.Monitor, "'sec$(whoami)'") {
		t.Fatalf("Monitor command not safely single-quoted: %s", cmds.Monitor)
	}
	if !strings.Contains(cmds.Monitor, `nd_abc'\''def`) {
		t.Fatalf("Monitor nodeKey single quote not escaped: %s", cmds.Monitor)
	}
}
