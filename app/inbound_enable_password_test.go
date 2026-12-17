package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"
)

// TestPanelInboundEnableRejectsTopLevelPasswordAndLoadsBoundClients covers the
// real panel save path: mixed and SOCKS inbounds do not have an inbound-level
// password (users come from panel clients). The former fixture with a top-level
// password only saved while disabled because pre-validation skips disabled rows;
// enabling it was rejected by ValidateInboundConfig. The valid path binds a
// panel client through clientSelection, the running core accepts that client's
// credentials, and the subscription serves nodes with the matching credentials.
func TestPanelInboundEnableRejectsTopLevelPasswordAndLoadsBoundClients(t *testing.T) {
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	webPort, subPort := appTrafficSeedSettings(t)
	appCronUpdateSetting(t, "config", `{"log":{"level":"error"},"route":{"final":"direct"}}`)
	appCronUpdateSetting(t, "maintenance", "false")
	appCronUpdateSetting(t, "subEncode", "false")
	a := appTrafficInit(t)
	t.Cleanup(appCronCloseDB)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.Stop(ctx); err != nil {
			t.Errorf("cleanup APP.Stop: %v", err)
		}
	})
	if err := a.Start(); err != nil {
		t.Fatalf("APP.Start: %v", err)
	}
	appCronWaitHTTP(t, webPort, "/app/", "panel")
	appCronWaitHTTP(t, subPort, "/sub/", "sub")

	panel, baseURL := inboundEnablePanelLogin(t, webPort)
	const secret = "synthetic-only"

	for _, proto := range []string{"mixed", "socks"} {
		t.Run("reject-top-level-password-"+proto, func(t *testing.T) {
			tag := "selftest-invalid-" + proto
			port := appCronFreePort(t)
			raw, err := json.Marshal(map[string]any{
				"type": proto, "tag": tag, "enable": true,
				"listen": "127.0.0.1", "listen_port": port,
				"addrs": []any{}, "out_json": map[string]any{},
				"password": secret,
			})
			if err != nil {
				t.Fatal(err)
			}
			form := url.Values{
				"object": {"inbounds"}, "action": {"new"}, "response": {"inboundSaved"},
				"data": {string(raw)},
			}
			var auditBefore, relationBefore, inboundBefore int64
			db := database.GetDB()
			if err := db.Model(&model.Changes{}).Count(&auditBefore).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.ClientInbound{}).Count(&relationBefore).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.Inbound{}).Count(&inboundBefore).Error; err != nil {
				t.Fatal(err)
			}
			pendingBefore, versionBefore, appliedBefore, err := service.CoreApplyPending()
			if err != nil {
				t.Fatal(err)
			}
			status, body := inboundEnablePanelForm(t, panel, baseURL, "/app/api/save", form)
			if status != http.StatusOK {
				t.Fatalf("status=%d", status)
			}
			if strings.Contains(body, secret) {
				t.Fatal("save response leaked the synthetic password")
			}
			var msg struct {
				Success bool   `json:"success"`
				Msg     string `json:"msg"`
			}
			if err := json.Unmarshal([]byte(body), &msg); err != nil {
				t.Fatalf("decode save response: %v", err)
			}
			wantMsg := fmt.Sprintf("save: invalid inbound %q: configuration rejected", tag)
			if msg.Success || msg.Msg != wantMsg {
				t.Fatalf("save response = %+v, want rejection %q", msg, wantMsg)
			}
			var auditAfter, relationAfter, inboundAfter, stored int64
			if err := db.Model(&model.Changes{}).Count(&auditAfter).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.ClientInbound{}).Count(&relationAfter).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.Inbound{}).Count(&inboundAfter).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.Inbound{}).Where("tag = ?", tag).Count(&stored).Error; err != nil {
				t.Fatal(err)
			}
			if auditAfter != auditBefore || relationAfter != relationBefore || inboundAfter != inboundBefore || stored != 0 {
				t.Fatalf("rejected save wrote data: audit=%d→%d relations=%d→%d inbounds=%d→%d stored=%d",
					auditBefore, auditAfter, relationBefore, relationAfter, inboundBefore, inboundAfter, stored)
			}
			pendingAfter, versionAfter, appliedAfter, err := service.CoreApplyPending()
			if err != nil {
				t.Fatal(err)
			}
			if pendingAfter != pendingBefore || versionAfter != versionBefore || appliedAfter != appliedBefore {
				t.Fatalf("rejected save changed core apply: pending=%d→%d version=%d→%d applied=%d→%d",
					pendingBefore, pendingAfter, versionBefore, versionAfter, appliedBefore, appliedAfter)
			}
			for _, entry := range logger.GetLogs(10000, "debug") {
				if strings.Contains(entry, secret) {
					t.Fatal("logs leaked the synthetic password")
				}
			}
		})
	}

	echoAddr := panel250StartTCPEcho(t)
	for _, tc := range []struct {
		proto, tag, user, pass string
		configKeys             []string
		nodeSchemes            []string
	}{
		// The frontend writes the same mixed username/password into mixed,
		// socks and http client configs. Inbound rendering reads config.mixed,
		// while subscription link generation reads config.socks/config.http.
		{"mixed", "selftest-inbound2", "mixed-user", "mixed-pass", []string{"mixed", "socks", "http"}, []string{"socks5", "http"}},
		{"socks", "selftest-socks-in", "socks-user", "socks-pass", []string{"socks"}, []string{"socks5"}},
	} {
		t.Run("enabled-bound-"+tc.proto, func(t *testing.T) {
			config := map[string]any{}
			for _, key := range tc.configKeys {
				config[key] = map[string]any{"username": tc.user, "password": tc.pass}
			}
			clientBody, err := json.Marshal(map[string]any{
				"name": tc.user, "enable": true, "remark": tc.user, "config": config,
			})
			if err != nil {
				t.Fatal(err)
			}
			status, raw := inboundEnablePanelJSON(t, panel, baseURL, "/app/api/clients", http.MethodPost, string(clientBody))
			if status != http.StatusOK {
				t.Fatalf("create client status=%d", status)
			}
			var created struct {
				Success bool   `json:"success"`
				Msg     string `json:"msg"`
				Obj     struct {
					ID    uint `json:"id"`
					Apply struct {
						State string `json:"state"`
					} `json:"apply"`
				} `json:"obj"`
			}
			if err := json.Unmarshal(raw, &created); err != nil {
				t.Fatalf("decode client response: %v", err)
			}
			if !created.Success || created.Obj.ID == 0 || created.Obj.Apply.State != "applied" {
				t.Fatalf("create client = %+v", created)
			}

			port := appCronFreePort(t)
			for port == webPort || port == subPort {
				port = appCronFreePort(t)
			}
			data, err := json.Marshal(map[string]any{
				"type": tc.proto, "tag": tc.tag, "enable": true,
				"listen": "127.0.0.1", "listen_port": port,
				"addrs": []any{}, "out_json": map[string]any{},
			})
			if err != nil {
				t.Fatal(err)
			}
			selection, err := json.Marshal(map[string]any{"mode": "client", "ids": []uint{created.Obj.ID}})
			if err != nil {
				t.Fatal(err)
			}
			form := url.Values{
				"object": {"inbounds"}, "action": {"new"}, "response": {"inboundSaved"},
				"data": {string(data)}, "clientSelection": {string(selection)},
			}
			status, body := inboundEnablePanelForm(t, panel, baseURL, "/app/api/save", form)
			if status != http.StatusOK {
				t.Fatalf("save status=%d", status)
			}
			var saved struct {
				Success bool   `json:"success"`
				Msg     string `json:"msg"`
				Obj     struct {
					Saved bool `json:"saved"`
					Apply struct {
						State   string `json:"state"`
						Version string `json:"version"`
					} `json:"apply"`
				} `json:"obj"`
			}
			if err := json.Unmarshal([]byte(body), &saved); err != nil {
				t.Fatalf("decode save response: %v", err)
			}
			if !saved.Success || !saved.Obj.Saved || saved.Obj.Apply.State != "applied" || saved.Obj.Apply.Version == "" {
				t.Fatalf("save = %+v", saved)
			}
			inboundEnableSocksEcho(t, port, tc.user, tc.pass, echoAddr)

			status, subResp := inboundEnablePanelForm(t, panel, baseURL, "/app/api/enableClientSubscription", url.Values{"clientId": {fmt.Sprint(created.Obj.ID)}})
			if status != http.StatusOK {
				t.Fatalf("enable subscription status=%d", status)
			}
			var enabled struct {
				Success bool   `json:"success"`
				Msg     string `json:"msg"`
				Obj     struct {
					Link string `json:"link"`
				} `json:"obj"`
			}
			if err := json.Unmarshal([]byte(subResp), &enabled); err != nil {
				t.Fatalf("decode subscription response: %v", err)
			}
			if !enabled.Success || enabled.Obj.Link == "" {
				t.Fatalf("enable subscription = %+v", enabled)
			}
			resp, err := http.Get(enabled.Obj.Link)
			if err != nil {
				t.Fatal(err)
			}
			subBody, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("subscription status=%d err=%v", resp.StatusCode, readErr)
			}
			lines := strings.Split(strings.TrimSpace(string(subBody)), "\n")
			if len(lines) != len(tc.nodeSchemes) {
				t.Fatalf("subscription nodes = %d, want %d", len(lines), len(tc.nodeSchemes))
			}
			for index, scheme := range tc.nodeSchemes {
				parsed, err := url.Parse(lines[index])
				if err != nil {
					t.Fatalf("parse subscription node %d: %v", index, err)
				}
				host, gotPort, _ := net.SplitHostPort(parsed.Host)
				gotUser := ""
				gotPass := ""
				if parsed.User != nil {
					gotUser = parsed.User.Username()
					gotPass, _ = parsed.User.Password()
				}
				if parsed.Scheme != scheme || host != "127.0.0.1" || gotPort != strconv.Itoa(port) || gotUser != tc.user || gotPass != tc.pass {
					t.Fatalf("subscription node %d mismatch: scheme=%s host=%s port=%s userMatch=%v passMatch=%v",
						index, parsed.Scheme, host, gotPort, gotUser == tc.user, gotPass == tc.pass)
				}
				if parsed.Fragment != tc.user+"-"+tc.tag {
					t.Fatalf("subscription node %d remark = %q, want %q", index, parsed.Fragment, tc.user+"-"+tc.tag)
				}
			}
		})
	}
}

func inboundEnablePanelLogin(t *testing.T, webPort int) (*http.Client, string) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", webPort)
	form := url.Values{"user": {"admin"}, "pass": {"admin"}}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/app/api/login", strings.NewReader(form.Encode()))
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
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var msg struct {
		Success bool `json:"success"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &msg) != nil || !msg.Success {
		t.Fatalf("panel login status=%d failed", resp.StatusCode)
	}
	return client, baseURL
}

func inboundEnablePanelJSON(t *testing.T, client *http.Client, baseURL, path, method, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, baseURL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", baseURL)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func inboundEnablePanelForm(t *testing.T, client *http.Client, baseURL, path string, form url.Values) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+path, strings.NewReader(form.Encode()))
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
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(raw)
}

func inboundEnableSocksEcho(t *testing.T, port int, user, pass, target string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	if err != nil {
		t.Fatalf("dial bound inbound: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte{5, 1, 2}); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil || reply[0] != 5 || reply[1] != 2 {
		t.Fatalf("socks greeting = %v err=%v", reply, err)
	}
	auth := append([]byte{1, byte(len(user))}, user...)
	auth = append(auth, byte(len(pass)))
	auth = append(auth, pass...)
	if _, err := conn.Write(auth); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, reply); err != nil || reply[1] != 0 {
		t.Fatalf("socks auth = %v err=%v", reply, err)
	}
	host, portText, err := net.SplitHostPort(target)
	if err != nil {
		t.Fatal(err)
	}
	ip := net.ParseIP(host).To4()
	targetPort, err := strconv.Atoi(portText)
	if err != nil || ip == nil {
		t.Fatalf("invalid echo target %q", target)
	}
	request := append([]byte{5, 1, 0, 1}, ip...)
	request = append(request, byte(targetPort>>8), byte(targetPort))
	if _, err := conn.Write(request); err != nil {
		t.Fatal(err)
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil || head[0] != 5 || head[1] != 0 {
		t.Fatalf("socks connect = %v err=%v", head, err)
	}
	tail := make([]byte, 6)
	if _, err := io.ReadFull(conn, tail); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "inbound-check\n"); err != nil {
		t.Fatal(err)
	}
	line := make([]byte, 0, len("inbound-check!\n"))
	one := make([]byte, 1)
	for {
		if _, err := io.ReadFull(conn, one); err != nil {
			t.Fatal(err)
		}
		line = append(line, one[0])
		if one[0] == '\n' {
			break
		}
	}
	if string(line) != "inbound-check!\n" {
		t.Fatalf("echo through bound inbound = %q", string(line))
	}
}
