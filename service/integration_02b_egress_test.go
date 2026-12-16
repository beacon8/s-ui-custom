package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// V2/V3 integration cases written independently of the phase unit tests:
// real import/save paths, loopback-only mock exits, both SQLite and a private
// Unix-socket PostgreSQL instance (SUI_TEST_PG_DSN).

func iv2FreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func iv2Setup(t *testing.T, inboundType, tag string, port int) (*model.Inbound, *gorm.DB) {
	t.Helper()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	t.Cleanup(func() {
		if db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	if _, err := (&SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("settings: %v", err)
	}
	prevCore := corePtr
	prevApply := applyImportCore
	corePtr = nil
	applyImportCore = nil
	// Keep lifecycleMu held for this test so ConfigService.Save's detached
	// restart goroutine exits immediately instead of querying/starting a core
	// during SQL-count assertions.
	lifecycleMu.Lock()
	t.Cleanup(func() {
		lifecycleMu.Unlock()
		corePtr = prevCore
		applyImportCore = prevApply
	})
	inbound := &model.Inbound{
		Type: inboundType, Tag: tag, Enable: true,
		Addrs:   json.RawMessage(`[]`),
		OutJson: json.RawMessage(`{"server":"panel.example"}`),
		Options: json.RawMessage(fmt.Sprintf(`{"listen":"127.0.0.1","listen_port":%d}`, port)),
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	return inbound, db
}

func iv2WithIdleCore(fn func()) {
	prev := corePtr
	corePtr = core.NewCore()
	defer func() { corePtr = prev }()
	fn()
}

func iv2WithNilCore(fn func()) {
	prev := corePtr
	corePtr = nil
	defer func() { corePtr = prev }()
	fn()
}

func iv2ImportRequest(inboundID uint, prefix string, lines ...string) *ImportRequest {
	nodes := make([]ImportNodeInput, 0, len(lines))
	for i := range lines {
		line := lines[i]
		lineNo := i + 1
		nodes = append(nodes, ImportNodeInput{Raw: &line, Line: &lineNo})
	}
	start, width := 1, 3
	enable := true
	volumeGiB := 10.0
	up, down := 10, 50
	return &ImportRequest{
		Prefix: prefix, StartID: &start, IDWidth: &width,
		InboundIDs: []uint{inboundID}, DefaultProtocol: "socks5",
		ClientDefaults: &ImportClientDefault{
			Enable: &enable, VolumeGiB: &volumeGiB, UpMbps: &up, DownMbps: &down,
		},
		Nodes: nodes,
	}
}

func iv2Import(t *testing.T, inboundID uint, prefix, idemKey string, lines ...string) *ImportResult {
	t.Helper()
	req := iv2ImportRequest(inboundID, prefix, lines...)
	var res *ImportResult
	var ierr *ImportError
	iv2WithNilCore(func() {
		// iv2Setup holds lifecycleMu for the whole test to keep detached
		// restarts out of the SQL budget; release it only around the import
		// guard check and restore the exact same lock state afterwards.
		lifecycleMu.Unlock()
		defer lifecycleMu.Lock()
		res, ierr = (&ImportService{}).Import(req, "admin", idemKey, "panel.example")
	})
	if ierr != nil {
		t.Fatalf("import %s: %+v", prefix, ierr)
	}
	if res == nil || !res.Valid || res.Count != len(lines) {
		t.Fatalf("import %s result: %+v", prefix, res)
	}
	if res.Core.Status != "skipped" {
		t.Fatalf("import %s core status = %q, want skipped", prefix, res.Core.Status)
	}
	return res
}

func iv2CreateUnmanagedClient(t *testing.T, db *gorm.DB, name, user, pass string, inboundID uint) model.Client {
	t.Helper()
	payload := map[string]any{
		"name": name, "enable": true, "remark": name,
		"config": map[string]any{
			"socks": map[string]any{"username": user, "password": pass},
		},
		"inbounds": []uint{inboundID},
		"links":    []map[string]string{},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if _, err := (&ClientService{}).Save(tx, "new", data, "panel.example"); err != nil {
		tx.Rollback()
		t.Fatalf("create unmanaged client %s: %v", name, err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	return iv2ClientByName(t, db, name)
}

func iv2ClientByName(t *testing.T, db *gorm.DB, name string) model.Client {
	t.Helper()
	var client model.Client
	if err := db.Where("name = ?", name).First(&client).Error; err != nil {
		t.Fatalf("load client %q: %v", name, err)
	}
	return client
}

func iv2SocksCreds(t *testing.T, client model.Client) (string, string) {
	t.Helper()
	var cfg map[string]map[string]any
	if err := json.Unmarshal(client.Config, &cfg); err != nil {
		t.Fatalf("client config: %v", err)
	}
	socks := cfg["socks"]
	if socks == nil {
		t.Fatalf("client %s has no socks config: %s", client.Name, client.Config)
	}
	user, _ := socks["username"].(string)
	pass, _ := socks["password"].(string)
	if user == "" {
		user = client.Name
	}
	if pass == "" {
		t.Fatalf("client %s has empty socks password", client.Name)
	}
	return user, pass
}

func iv2BaseStoredConfig(t *testing.T) map[string]any {
	t.Helper()
	raw, err := (&SettingService{}).GetConfig()
	if err != nil {
		t.Fatalf("GetConfig setting: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("default config: %v", err)
	}
	return cfg
}

func iv2SaveConfig(t *testing.T, cfg map[string]any) {
	t.Helper()
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var saveErr error
	iv2WithNilCore(func() {
		_, saveErr = (&ConfigService{}).Save("config", "edit", data, "", "admin", "panel.example")
	})
	if saveErr != nil {
		t.Fatalf("ConfigService.Save(config): %v", saveErr)
	}
}

func iv2StoredConfigString(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var row model.Setting
	if err := db.Where("key = ?", "config").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row.Value
}

func iv2EffectiveConfig(t *testing.T) (string, map[string]any) {
	t.Helper()
	raw, err := (&ConfigService{}).GetConfig("")
	if err != nil {
		t.Fatalf("ConfigService.GetConfig: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(*raw, &cfg); err != nil {
		t.Fatalf("effective config JSON: %v", err)
	}
	return string(*raw), cfg
}

func iv2EffectiveRoute(t *testing.T, cfg map[string]any) ([]map[string]any, string) {
	t.Helper()
	route, _ := cfg["route"].(map[string]any)
	rulesAny, _ := route["rules"].([]any)
	rules := make([]map[string]any, 0, len(rulesAny))
	for _, raw := range rulesAny {
		rule, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("route rule is not object: %#v", raw)
		}
		rules = append(rules, rule)
	}
	final, _ := route["final"].(string)
	return rules, final
}

func iv2EffectiveOutbounds(t *testing.T, cfg map[string]any) []map[string]any {
	t.Helper()
	list, _ := cfg["outbounds"].([]any)
	out := make([]map[string]any, 0, len(list))
	for _, raw := range list {
		item, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("outbound is not object: %#v", raw)
		}
		out = append(out, item)
	}
	return out
}

func iv2FindOutbound(t *testing.T, cfg map[string]any, tag string) map[string]any {
	t.Helper()
	for _, outbound := range iv2EffectiveOutbounds(t, cfg) {
		if outbound["tag"] == tag {
			return outbound
		}
	}
	t.Fatalf("effective config has no outbound %q", tag)
	return nil
}

func iv2FirstRuleForUser(rules []map[string]any, user string) (int, map[string]any) {
	for i, rule := range rules {
		action, _ := rule["action"].(string)
		if action != "" && action != "route" && action != "reject" {
			continue
		}
		users := iv2RuleAuthUsers(rule)
		if len(users) == 0 {
			continue
		}
		for _, name := range users {
			if name == user {
				return i, rule
			}
		}
	}
	return -1, nil
}

func iv2RuleAuthUsers(rule map[string]any) []string {
	raw, ok := rule["auth_user"]
	if !ok || raw == nil {
		return nil
	}
	switch typed := raw.(type) {
	case string:
		return []string{typed}
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if name, ok := item.(string); ok {
				out = append(out, name)
			}
		}
		return out
	default:
		return nil
	}
}

// ---- loopback-only mock exits -------------------------------------------

func iv2StartMockSocks(t *testing.T, label, wantUser, wantPass string) (int, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("mock socks %s listen: %v", label, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var hits atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				head := make([]byte, 2)
				if _, err := io.ReadFull(conn, head); err != nil || head[0] != 0x05 {
					return
				}
				methods := make([]byte, int(head[1]))
				if _, err := io.ReadFull(conn, methods); err != nil {
					return
				}
				offeredUserPass := false
				for _, method := range methods {
					if method == 0x02 {
						offeredUserPass = true
					}
				}
				if !offeredUserPass {
					_, _ = conn.Write([]byte{0x05, 0xff})
					return
				}
				if _, err := conn.Write([]byte{0x05, 0x02}); err != nil {
					return
				}
				authHead := make([]byte, 2)
				if _, err := io.ReadFull(conn, authHead); err != nil || authHead[0] != 0x01 {
					return
				}
				userBuf := make([]byte, int(authHead[1]))
				if _, err := io.ReadFull(conn, userBuf); err != nil {
					return
				}
				passLen := make([]byte, 1)
				if _, err := io.ReadFull(conn, passLen); err != nil {
					return
				}
				passBuf := make([]byte, int(passLen[0]))
				if _, err := io.ReadFull(conn, passBuf); err != nil {
					return
				}
				if wantUser != "" && (string(userBuf) != wantUser || string(passBuf) != wantPass) {
					_, _ = conn.Write([]byte{0x01, 0x01})
					return
				}
				if _, err := conn.Write([]byte{0x01, 0x00}); err != nil {
					return
				}
				reqHead := make([]byte, 4)
				if _, err := io.ReadFull(conn, reqHead); err != nil || reqHead[0] != 0x05 || reqHead[1] != 0x01 {
					return
				}
				switch reqHead[3] {
				case 0x01:
					buf := make([]byte, 4)
					_, _ = io.ReadFull(conn, buf)
				case 0x03:
					l := make([]byte, 1)
					_, _ = io.ReadFull(conn, l)
					buf := make([]byte, int(l[0]))
					_, _ = io.ReadFull(conn, buf)
				case 0x04:
					buf := make([]byte, 16)
					_, _ = io.ReadFull(conn, buf)
				default:
					return
				}
				portBuf := make([]byte, 2)
				if _, err := io.ReadFull(conn, portBuf); err != nil {
					return
				}
				if _, err := conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}); err != nil {
					return
				}
				hits.Add(1)
				payload := make([]byte, 128)
				_, _ = conn.Read(payload)
				_, _ = conn.Write([]byte("EXIT-" + label + "\n"))
			}(conn)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, &hits
}

func iv2StartEcho(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				buf := make([]byte, 128)
				n, _ := conn.Read(buf)
				if n > 0 {
					_, _ = conn.Write([]byte("DIRECT-ECHO\n"))
				}
			}(conn)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func iv2DialSocks(t *testing.T, port int, user, pass string, targetPort int) (net.Conn, error) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
	if _, err := conn.Write([]byte{0x05, 0x01, 0x02}); err != nil {
		conn.Close()
		return nil, err
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		conn.Close()
		return nil, err
	}
	if reply[0] != 0x05 || reply[1] != 0x02 {
		conn.Close()
		return nil, fmt.Errorf("socks greeting reply %v", reply)
	}
	auth := []byte{0x01, byte(len(user))}
	auth = append(auth, user...)
	auth = append(auth, byte(len(pass)))
	auth = append(auth, pass...)
	if _, err := conn.Write(auth); err != nil {
		conn.Close()
		return nil, err
	}
	if _, err := io.ReadFull(conn, reply); err != nil {
		conn.Close()
		return nil, err
	}
	if reply[1] != 0x00 {
		conn.Close()
		return nil, fmt.Errorf("socks auth status %d", reply[1])
	}
	req := []byte{0x05, 0x01, 0x00, 0x01, 127, 0, 0, 1, 0, 0}
	req[8] = byte(targetPort >> 8)
	req[9] = byte(targetPort)
	if _, err := conn.Write(req); err != nil {
		conn.Close()
		return nil, err
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		conn.Close()
		return nil, err
	}
	if head[0] != 0x05 || head[1] != 0x00 {
		conn.Close()
		return nil, fmt.Errorf("socks connect status %d", head[1])
	}
	switch head[3] {
	case 0x01:
		buf := make([]byte, 4+2)
		_, _ = io.ReadFull(conn, buf)
	case 0x03:
		l := make([]byte, 1)
		_, _ = io.ReadFull(conn, l)
		buf := make([]byte, int(l[0])+2)
		_, _ = io.ReadFull(conn, buf)
	case 0x04:
		buf := make([]byte, 16+2)
		_, _ = io.ReadFull(conn, buf)
	}
	return conn, nil
}

func iv2ProbeSocks(t *testing.T, inboundPort int, user, pass string, targetPort int) (string, error) {
	t.Helper()
	conn, err := iv2DialSocks(t, inboundPort, user, pass, targetPort)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		return "", err
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 128)
	n, err := conn.Read(buf)
	if n > 0 {
		return string(buf[:n]), nil
	}
	return "", err
}

func iv2StartEffectiveCore(t *testing.T) *core.Core {
	t.Helper()
	raw, cfg := iv2EffectiveConfig(t)
	_ = raw
	cfg["log"] = map[string]any{"level": "error"}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := core.NewCore()
	if err := c.Start(encoded); err != nil {
		t.Fatalf("core start with effective config: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	return c
}

// ---- V2 main lifecycle + actual loopback routing -------------------------

func TestIntegrationV2ManagedEgressLifecycle(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		inboundPort := iv2FreePort(t)
		inbound, db := iv2Setup(t, "socks", "iv2-in", inboundPort)

		mockAPort, hitsA := iv2StartMockSocks(t, "A", "imp-user-a", "imp-pass-a")
		mockBPort, hitsB := iv2StartMockSocks(t, "B", "imp-user-b", "imp-pass-b")
		mockCPort, hitsC := iv2StartMockSocks(t, "C", "imp-user-b", "imp-pass-b")
		echoPort := iv2StartEcho(t)

		res := iv2Import(t, inbound.Id, "IV2", "iv2-import",
			fmt.Sprintf("127.0.0.1:%d:imp-user-a:imp-pass-a", mockAPort),
			fmt.Sprintf("127.0.0.1:%d:imp-user-b:imp-pass-b", mockBPort),
		)
		managedA := res.Items[0]
		managedB := res.Items[1]
		if managedA.OutboundTag != "out-IV2-001" || managedB.OutboundTag != "out-IV2-002" {
			t.Fatalf("import tags = %q / %q", managedA.OutboundTag, managedB.OutboundTag)
		}

		// Manual unbound outbound used only by address/rules observation.
		var manualOut model.Outbound
		iv2WithIdleCore(func() {
			tx := db.Begin()
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			if err := (&OutboundService{}).Save(tx, "new", json.RawMessage(`{"type":"socks","tag":"manual-exit","server":"127.0.0.1","server_port":1}`)); err != nil {
				tx.Rollback()
				t.Fatalf("create manual-exit: %v", err)
			}
			if err := tx.Commit().Error; err != nil {
				t.Fatal(err)
			}
		})
		if err := db.Where("tag = ?", "manual-exit").First(&manualOut).Error; err != nil {
			t.Fatal(err)
		}

		loose := iv2CreateUnmanagedClient(t, db, "loose", "loose", "loose-pass", inbound.Id)
		blocked := iv2CreateUnmanagedClient(t, db, "blocked", "blocked", "blocked-pass", inbound.Id)
		prio := iv2CreateUnmanagedClient(t, db, "prio", "prio", "prio-pass", inbound.Id)
		plain := iv2CreateUnmanagedClient(t, db, "plain", "plain", "plain-pass", inbound.Id)

		base := iv2BaseStoredConfig(t)
		rules := []any{
			map[string]any{"action": "sniff"},
			map[string]any{"protocol": []string{"dns"}, "action": "hijack-dns"},
			map[string]any{"auth_user": []string{"loose"}, "domain_suffix": []string{"cond.example"}, "action": "route", "outbound": "manual-exit"},
			map[string]any{"auth_user": []string{"blocked"}, "action": "reject"},
			map[string]any{"auth_user": []string{"prio"}, "domain_suffix": []string{"p.example"}, "action": "route", "outbound": "manual-exit"},
			map[string]any{"auth_user": []string{"prio"}, "action": "route", "outbound": "direct"},
		}
		base["route"] = map[string]any{"final": "direct", "rules": rules}
		iv2SaveConfig(t, base)

		// GetConfig: outbounds present; stored base has no managed rules; the
		// effective config inserts each binding once after sniff/hijack-dns and
		// before manual rules.
		stored := iv2StoredConfigString(t, db)
		if strings.Contains(stored, `"IV2-001"`) || strings.Contains(stored, `"out-IV2-001"`) {
			t.Fatalf("stored base config retained managed rule/outbound reference: %s", stored)
		}
		effRaw, eff := iv2EffectiveConfig(t)
		for _, tag := range []string{"direct", "out-IV2-001", "out-IV2-002", "manual-exit"} {
			_ = iv2FindOutbound(t, eff, tag)
		}
		if out := iv2FindOutbound(t, eff, "out-IV2-001"); out["server"] != "127.0.0.1" {
			t.Fatalf("effective out-IV2-001 = %#v", out)
		}
		effRules, effFinal := iv2EffectiveRoute(t, eff)
		if effFinal != "direct" {
			t.Fatalf("effective final = %q", effFinal)
		}
		idxA, ruleA := iv2FirstRuleForUser(effRules, "IV2-001")
		idxB, ruleB := iv2FirstRuleForUser(effRules, "IV2-002")
		if idxA < 2 || idxA >= len(effRules) || ruleA["outbound"] != "out-IV2-001" {
			t.Fatalf("first effective managed rule A = idx %d %#v (rules=%v)", idxA, ruleA, effRules)
		}
		if idxB < 2 || idxB >= len(effRules) || ruleB["outbound"] != "out-IV2-002" {
			t.Fatalf("first effective managed rule B = idx %d %#v", idxB, ruleB)
		}
		// Build twice: no duplicate managed rules.
		effRaw2, _ := iv2EffectiveConfig(t)
		if effRaw2 != effRaw {
			t.Fatalf("effective config not deterministic across repeated builds")
		}

		// Address page observation (not a replacement for routing).
		addrService := &OutboundAddressService{}
		page, err := addrService.GetOutboundAddresses([]string{"IV2-001", "IV2-002", "loose", "blocked", "prio", plain.Name})
		if err != nil {
			t.Fatalf("GetOutboundAddresses: %v", err)
		}
		addrA := page.Users["IV2-001"]
		if addrA.Status != OutboundAddressStatusOK || addrA.Reason != OutboundAddressReasonBinding || addrA.Outbound != "out-IV2-001" || addrA.Address != "127.0.0.1" || int(addrA.Port) != mockAPort {
			t.Fatalf("managed A address = %+v", addrA)
		}
		addrB := page.Users["IV2-002"]
		if addrB.Status != OutboundAddressStatusOK || addrB.Reason != OutboundAddressReasonBinding || addrB.Outbound != "out-IV2-002" || int(addrB.Port) != mockBPort {
			t.Fatalf("managed B address = %+v", addrB)
		}
		looseAddr := page.Users["loose"]
		if looseAddr.Reason == OutboundAddressReasonBinding {
			t.Fatalf("unmanaged loose marked binding: %+v", looseAddr)
		}
		if looseAddr.Status != OutboundAddressStatusSplit || len(looseAddr.Candidates) < 2 {
			t.Fatalf("conditional loose address = %+v, want split with conditional+final candidates", looseAddr)
		}
		candidates := make([]string, 0, len(looseAddr.Candidates))
		for _, c := range looseAddr.Candidates {
			candidates = append(candidates, c.Outbound)
		}
		if fmt.Sprint(candidates) != "[manual-exit direct]" {
			t.Fatalf("loose candidates = %v, want [manual-exit direct]", candidates)
		}
		blockedAddr := page.Users["blocked"]
		if blockedAddr.Status != OutboundAddressStatusUnbound || blockedAddr.Reason != "reject" {
			t.Fatalf("blocked address = %+v, want reject", blockedAddr)
		}
		prioAddr := page.Users["prio"]
		if prioAddr.Status != OutboundAddressStatusSplit || len(prioAddr.Candidates) != 2 {
			t.Fatalf("priority/conditional prio address = %+v, want split with 2 candidates", prioAddr)
		}
		prioOutbounds := []string{prioAddr.Candidates[0].Outbound, prioAddr.Candidates[1].Outbound}
		if fmt.Sprint(prioOutbounds) != "[manual-exit direct]" {
			t.Fatalf("prio candidate priority = %v", prioOutbounds)
		}
		plainAddr := page.Users[plain.Name]
		if plainAddr.Reason == OutboundAddressReasonBinding || plainAddr.Outbound != "direct" || plainAddr.Status != OutboundAddressStatusDirect {
			t.Fatalf("explicit final direct for plain unmanaged user = %+v", plainAddr)
		}

		// Real loopback core routing sample using the effective config.
		coreA := iv2StartEffectiveCore(t)
		credA := func(client model.Client) (string, string) { return iv2SocksCreds(t, client) }
		clientAByName := iv2ClientByName(t, db, "IV2-001")
		clientBByName := iv2ClientByName(t, db, "IV2-002")
		userA, passA := credA(clientAByName)
		userB, passB := credA(clientBByName)
		looseUser, loosePass := credA(loose)
		blockedUser, blockedPass := credA(blocked)
		prioUser, prioPass := credA(prio)

		routeProbe := func(label, user, pass, want string) {
			body, err := iv2ProbeSocks(t, inboundPort, user, pass, echoPort)
			if err != nil {
				t.Fatalf("%s probe failed: %v", label, err)
			}
			if !strings.Contains(body, want) {
				t.Fatalf("%s probe body = %q, want %q", label, body, want)
			}
		}
		routeProbe("managed A", userA, passA, "EXIT-A")
		routeProbe("managed B", userB, passB, "EXIT-B")
		routeProbe("loose final direct", looseUser, loosePass, "DIRECT-ECHO")
		routeProbe("prio falls to direct", prioUser, prioPass, "DIRECT-ECHO")
		if hitsA.Load() != 1 || hitsB.Load() != 1 {
			t.Fatalf("mock socks hits after probes = A:%d B:%d, want A:1 B:1", hitsA.Load(), hitsB.Load())
		}
		if body, err := iv2ProbeSocks(t, inboundPort, blockedUser, blockedPass, echoPort); err == nil && strings.TrimSpace(body) != "" {
			t.Fatalf("reject user received data: %q", body)
		}
		if err := coreA.Stop(); err != nil {
			t.Fatalf("stop first loopback coreA: %v", err)
		}

		// Shared explicit final = direct is legal; unset final falls back to the
		// first effective outbound (direct) for unmanaged users.
		base["route"] = map[string]any{"final": "direct", "rules": rules}
		iv2SaveConfig(t, base)
		_, effWithFinal := iv2EffectiveConfig(t)
		firstOutbound := ""
		if outs := iv2EffectiveOutbounds(t, effWithFinal); len(outs) > 0 {
			firstOutbound, _ = outs[0]["tag"].(string)
		}
		page, err = addrService.GetOutboundAddresses([]string{plain.Name, "loose"})
		if err != nil {
			t.Fatal(err)
		}
		if firstOutbound != "direct" || page.Users[plain.Name].Outbound != "direct" {
			t.Fatalf("explicit final direct: first=%q plain=%+v", firstOutbound, page.Users[plain.Name])
		}
		if page.Users["loose"].Status != OutboundAddressStatusSplit {
			t.Fatalf("shared final direct lost conditional split semantics: %+v", page.Users["loose"])
		}
		delete(base["route"].(map[string]any), "final")
		iv2SaveConfig(t, base)
		_, effNoFinal := iv2EffectiveConfig(t)
		outsNoFinal := iv2EffectiveOutbounds(t, effNoFinal)
		firstNoFinal, _ := outsNoFinal[0]["tag"].(string)
		page, err = addrService.GetOutboundAddresses([]string{plain.Name, "loose", "blocked", "prio"})
		if err != nil {
			t.Fatal(err)
		}
		plainNoFinal := page.Users[plain.Name]
		if plainNoFinal.Outbound != firstNoFinal {
			t.Fatalf("no final: plain outbound=%q, want first effective outbound %q (%+v)", plainNoFinal.Outbound, firstNoFinal, plainNoFinal)
		}
		if page.Users["loose"].Status != OutboundAddressStatusSplit {
			t.Fatalf("no final lost conditional split semantics: %+v", page.Users["loose"])
		}
		if page.Users["blocked"].Reason != "reject" || page.Users["prio"].Status != OutboundAddressStatusSplit {
			t.Fatalf("no final preserved manual semantics: blocked=%+v prio=%+v", page.Users["blocked"], page.Users["prio"])
		}
		// Restore final direct for the conflict/delete checks below.
		base["route"] = map[string]any{"final": "direct", "rules": rules}
		iv2SaveConfig(t, base)

		// Conflict rollback: final on bound outbound, manual rule claiming the
		// bound outbound, and manual rule naming the bound user must all fail
		// without changing stored/effective config or bindings.
		storedBefore := iv2StoredConfigString(t, db)
		effBefore, _ := iv2EffectiveConfig(t)
		var bindingsBefore []model.ClientEgressBinding
		if err := db.Order("client_id").Find(&bindingsBefore).Error; err != nil {
			t.Fatal(err)
		}
		tryRejectedSave := func(label string, mutate func(map[string]any)) {
			cfg := iv2BaseStoredConfig(t)
			route := map[string]any{"final": "direct", "rules": append([]any{}, rules...)}
			cfg["route"] = route
			mutate(cfg)
			data, _ := json.Marshal(cfg)
			var saveErr error
			iv2WithNilCore(func() {
				_, saveErr = (&ConfigService{}).Save("config", "edit", data, "", "admin", "panel.example")
			})
			if saveErr == nil {
				t.Fatalf("%s: config save accepted", label)
			}
			if got := iv2StoredConfigString(t, db); got != storedBefore {
				t.Fatalf("%s: rejected save changed stored config", label)
			}
			effAfter, _ := iv2EffectiveConfig(t)
			if effAfter != effBefore {
				t.Fatalf("%s: rejected save changed effective config", label)
			}
			var bindingsAfter []model.ClientEgressBinding
			if err := db.Order("client_id").Find(&bindingsAfter).Error; err != nil {
				t.Fatal(err)
			}
			if fmt.Sprintf("%+v", bindingsAfter) != fmt.Sprintf("%+v", bindingsBefore) {
				t.Fatalf("%s: rejected save changed bindings", label)
			}
		}
		tryRejectedSave("final bound outbound", func(cfg map[string]any) {
			cfg["route"] = map[string]any{"final": "out-IV2-001", "rules": rules}
		})
		tryRejectedSave("other user rule on bound outbound", func(cfg map[string]any) {
			route := cfg["route"].(map[string]any)
			route["rules"] = append(route["rules"].([]any), map[string]any{
				"auth_user": []string{"loose"}, "action": "route", "outbound": "out-IV2-001",
			})
		})
		tryRejectedSave("manual rule names bound user", func(cfg map[string]any) {
			route := cfg["route"].(map[string]any)
			route["rules"] = append(route["rules"].([]any), map[string]any{
				"auth_user": []string{"IV2-001"}, "action": "route", "outbound": "direct",
			})
		})

		// Import conflict rolls the whole batch back (same prefix/start id).
		var clientsBefore, outboundsBefore, bindingsCountBefore int64
		db.Model(&model.Client{}).Count(&clientsBefore)
		db.Model(&model.Outbound{}).Count(&outboundsBefore)
		db.Model(&model.ClientEgressBinding{}).Count(&bindingsCountBefore)
		reqConflict := iv2ImportRequest(inbound.Id, "IV2", fmt.Sprintf("127.0.0.1:%d:x:y", mockAPort))
		var conflictErr *ImportError
		iv2WithNilCore(func() {
			_, conflictErr = (&ImportService{}).Import(reqConflict, "admin", "iv2-conflict", "panel.example")
		})
		if conflictErr == nil {
			t.Fatal("conflicting import was accepted")
		}
		var clientsAfter, outboundsAfter, bindingsCountAfter int64
		db.Model(&model.Client{}).Count(&clientsAfter)
		db.Model(&model.Outbound{}).Count(&outboundsAfter)
		db.Model(&model.ClientEgressBinding{}).Count(&bindingsCountAfter)
		if clientsAfter != clientsBefore || outboundsAfter != outboundsBefore || bindingsCountAfter != bindingsCountBefore {
			t.Fatalf("conflicting import left partial rows: clients %d->%d outbounds %d->%d bindings %d->%d",
				clientsBefore, clientsAfter, outboundsBefore, outboundsAfter, bindingsCountBefore, bindingsCountAfter)
		}

		// Deleting a still-bound outbound must be refused before DB/core changes.
		var outboundBefore model.Outbound
		if err := db.Where("tag = ?", "out-IV2-001").First(&outboundBefore).Error; err != nil {
			t.Fatal(err)
		}
		storedBeforeDelete := iv2StoredConfigString(t, db)
		effBeforeDelete, _ := iv2EffectiveConfig(t)
		tx := db.Begin()
		delErr := (&OutboundService{}).Save(tx, "del", json.RawMessage(`"out-IV2-001"`))
		if delErr == nil || !strings.Contains(delErr.Error(), "exclusively bound") {
			_ = tx.Rollback().Error
			t.Fatalf("delete bound outbound err = %v, want refusal", delErr)
		}
		_ = tx.Rollback().Error
		var outboundAfter model.Outbound
		if err := db.Where("tag = ?", "out-IV2-001").First(&outboundAfter).Error; err != nil || outboundAfter.Id != outboundBefore.Id {
			t.Fatalf("refused delete changed outbound: %+v %v", outboundAfter, err)
		}
		if iv2StoredConfigString(t, db) != storedBeforeDelete {
			t.Fatal("refused delete changed stored config")
		}
		if effAfterDelete, _ := iv2EffectiveConfig(t); effAfterDelete != effBeforeDelete {
			t.Fatal("refused delete changed effective config")
		}

		// Single-user ReplaceServers changes only that user's address/route.
		// Keep the busy lifecycle rejection check first; the original valid call
		// is wrapped in a local closure that releases only this test's held
		// lifecycleMu and immediately defers re-acquiring it.
		replaceItems := []ReplaceOutboundItem{{
			Tag: "out-IV2-002", Server: "127.0.0.1", ServerPort: uint16(mockCPort), Username: "imp-user-b", Password: "imp-pass-b",
		}}
		if busyRes, busyErr := (&OutboundService{}).ReplaceServers(replaceItems); busyErr == nil || !strings.Contains(busyErr.Error(), "lifecycle is busy") {
			t.Fatalf("ReplaceServers while lifecycle held err=%v res=%+v, want explicit busy rejection", busyErr, busyRes)
		}
		_, effAfterBusy := iv2EffectiveConfig(t)
		if got := iv2FindOutbound(t, effAfterBusy, "out-IV2-002"); int(got["server_port"].(float64)) != mockBPort {
			t.Fatalf("busy rejected ReplaceServers changed managed outbound: %+v", got)
		}
		var replaceRes *ReplaceOutboundsResult
		var replaceErr error
		func() {
			lifecycleMu.Unlock()
			defer lifecycleMu.Lock()
			replaceRes, replaceErr = (&OutboundService{}).ReplaceServers(replaceItems)
		}()
		if replaceErr != nil {
			t.Fatalf("ReplaceServers: %v", replaceErr)
		}
		if replaceRes.Saved != 1 {
			t.Fatalf("ReplaceServers saved = %d", replaceRes.Saved)
		}
		var bindingA, bindingB model.ClientEgressBinding
		if err := db.Where("client_id = ?", managedA.ClientID).First(&bindingA).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("client_id = ?", managedB.ClientID).First(&bindingB).Error; err != nil {
			t.Fatal(err)
		}
		addrAfterReplace, err := addrService.GetOutboundAddresses([]string{"IV2-001", "IV2-002"})
		if err != nil {
			t.Fatal(err)
		}
		if got := addrAfterReplace.Users["IV2-001"]; got.Outbound != "out-IV2-001" || int(got.Port) != mockAPort || got.Address != "127.0.0.1" {
			t.Fatalf("ReplaceServers affected managed A: %+v", got)
		}
		if got := addrAfterReplace.Users["IV2-002"]; got.Outbound != "out-IV2-002" || int(got.Port) != mockCPort || got.Address != "127.0.0.1" {
			t.Fatalf("ReplaceServers did not update managed B: %+v", got)
		}
		if bindingA.OutboundId == 0 || bindingB.OutboundId == 0 {
			t.Fatal("ReplaceServers dropped binding")
		}
		// Second loopback core run proves only managed B now exits through C.
		coreB := iv2StartEffectiveCore(t)
		routeProbe("after replace managed A", userA, passA, "EXIT-A")
		routeProbe("after replace managed B", userB, passB, "EXIT-C")
		if hitsC.Load() != 1 {
			t.Fatalf("mock socks C hits = %d, want 1", hitsC.Load())
		}
		_ = coreB.Stop()

		// Rename keeps the stable id/outbound binding; effective rule uses new name.
		var rawA model.Client
		if err := db.First(&rawA, managedA.ClientID).Error; err != nil {
			t.Fatal(err)
		}
		inboundIDs, err := LoadClientInboundIDsProjection(db, []uint{rawA.Id})
		if err != nil {
			t.Fatal(err)
		}
		renamedName := "IV2-001-renamed"
		editPayload := map[string]any{
			"id": rawA.Id, "name": renamedName, "enable": true, "remark": rawA.Remark,
			"config": json.RawMessage(rawA.Config), "inbounds": inboundIDs[rawA.Id], "links": []map[string]string{},
		}
		editData, _ := json.Marshal(editPayload)
		tx = db.Begin()
		if _, err := (&ClientService{}).Save(tx, "edit", editData, "panel.example"); err != nil {
			tx.Rollback()
			t.Fatalf("rename managed A: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		var bindingAfterRename model.ClientEgressBinding
		if err := db.Where("client_id = ?", managedA.ClientID).First(&bindingAfterRename).Error; err != nil {
			t.Fatal(err)
		}
		if bindingAfterRename.OutboundId != bindingA.OutboundId {
			t.Fatalf("rename changed binding: %+v -> %+v", bindingA, bindingAfterRename)
		}
		_, effRenamed := iv2EffectiveConfig(t)
		rulesRenamed, _ := iv2EffectiveRoute(t, effRenamed)
		idxRenamed, ruleRenamed := iv2FirstRuleForUser(rulesRenamed, renamedName)
		if idxRenamed < 0 || ruleRenamed["outbound"] != "out-IV2-001" {
			t.Fatalf("renamed effective rule missing: %v", rulesRenamed)
		}
		if idxOld, _ := iv2FirstRuleForUser(rulesRenamed, "IV2-001"); idxOld >= 0 {
			t.Fatalf("old managed name still present in effective rules: %v", rulesRenamed)
		}
		addrRenamed, err := addrService.GetOutboundAddresses([]string{renamedName})
		if err != nil || addrRenamed.Users[renamedName].Reason != OutboundAddressReasonBinding {
			t.Fatalf("renamed address = %+v %v", addrRenamed, err)
		}

		// Delete client -> binding removed and unreferenced exclusive outbound
		// removed; same-name recreate must not inherit binding/route; same-tag
		// outbound recreate gets a new id and no binding.
		tx = db.Begin()
		if _, _, err := (&ClientService{}).DeleteClients(tx, []uint{managedA.ClientID}); err != nil {
			tx.Rollback()
			t.Fatalf("delete managed A: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		var bindingCount, outboundCount int64
		db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", managedA.ClientID).Count(&bindingCount)
		db.Model(&model.Outbound{}).Where("tag = ?", "out-IV2-001").Count(&outboundCount)
		if bindingCount != 0 || outboundCount != 0 {
			t.Fatalf("after delete managed A: binding=%d outbound=%d, want both 0", bindingCount, outboundCount)
		}
		recreatedClient := iv2CreateUnmanagedClient(t, db, renamedName, renamedName, "recreated-pass", inbound.Id)
		if recreatedClient.Id == managedA.ClientID {
			t.Fatalf("same-name recreated client reused id %d", recreatedClient.Id)
		}
		var recreatedBinding int64
		db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", recreatedClient.Id).Count(&recreatedBinding)
		if recreatedBinding != 0 {
			t.Fatalf("same-name recreated client inherited %d bindings", recreatedBinding)
		}
		_, effRecreated := iv2EffectiveConfig(t)
		rulesRecreated, _ := iv2EffectiveRoute(t, effRecreated)
		if idx, _ := iv2FirstRuleForUser(rulesRecreated, renamedName); idx >= 0 {
			t.Fatalf("same-name recreated client got a managed rule: %v", rulesRecreated)
		}
		addrRecreated, err := addrService.GetOutboundAddresses([]string{renamedName})
		if err != nil {
			t.Fatal(err)
		}
		if addrRecreated.Users[renamedName].Reason == OutboundAddressReasonBinding {
			t.Fatalf("same-name recreated client marked binding: %+v", addrRecreated.Users[renamedName])
		}
		// Recreate same-tag outbound: new outbound id, no inherited binding.
		iv2WithIdleCore(func() {
			tx = db.Begin()
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			if err := (&OutboundService{}).Save(tx, "new", json.RawMessage(fmt.Sprintf(`{"type":"socks","tag":"out-IV2-001","server":"127.0.0.1","server_port":%d}`, mockAPort))); err != nil {
				tx.Rollback()
				t.Fatalf("recreate out-IV2-001: %v", err)
			}
			if err := tx.Commit().Error; err != nil {
				t.Fatal(err)
			}
		})
		var recreatedOut model.Outbound
		if err := db.Where("tag = ?", "out-IV2-001").First(&recreatedOut).Error; err != nil {
			t.Fatal(err)
		}
		if recreatedOut.Id == outboundBefore.Id {
			t.Fatalf("recreated outbound reused id %d", recreatedOut.Id)
		}
		var inherited int64
		db.Model(&model.ClientEgressBinding{}).Where("outbound_id = ?", recreatedOut.Id).Count(&inherited)
		if inherited != 0 {
			t.Fatalf("recreated outbound inherited %d bindings", inherited)
		}
	})
}

// ---- V2 page SQL and mixed-page uncertainty ------------------------------

type iv2SQLLogger struct {
	mu      sync.Mutex
	queries []string
}

func (l *iv2SQLLogger) LogMode(gormlogger.LogLevel) gormlogger.Interface { return l }
func (l *iv2SQLLogger) Info(context.Context, string, ...interface{})     {}
func (l *iv2SQLLogger) Warn(context.Context, string, ...interface{})     {}
func (l *iv2SQLLogger) Error(context.Context, string, ...interface{})    {}
func (l *iv2SQLLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	stmt, _ := fc()
	l.mu.Lock()
	l.queries = append(l.queries, stmt)
	l.mu.Unlock()
}

func (l *iv2SQLLogger) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.queries)
}

func (l *iv2SQLLogger) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.queries...)
}

func iv2CountSQL(db *gorm.DB, fn func() error) (int, []string, error) {
	cap := &iv2SQLLogger{}
	old := db.Logger
	db.Logger = cap
	defer func() { db.Logger = old }()
	err := fn()
	return cap.count(), cap.all(), err
}

func TestIntegrationV2PageSQLAndMixedSemantics(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		inbound, db := iv2Setup(t, "socks", "iv2-page-in", iv2FreePort(t))
		lines := make([]string, 0, 50)
		for i := 0; i < 50; i++ {
			lines = append(lines, fmt.Sprintf("127.0.0.1:%d:u%02d:p%02d", 30000+i, i, i))
		}
		res := iv2Import(t, inbound.Id, "IV2P", "iv2-page-import", lines...)
		names := make([]string, 0, 50)
		for _, item := range res.Items {
			names = append(names, item.ClientName)
		}
		loose := iv2CreateUnmanagedClient(t, db, "loose-page", "loose-page", "loose-pass", inbound.Id)

		iv2WithIdleCore(func() {
			tx := db.Begin()
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			if err := (&OutboundService{}).Save(tx, "new", json.RawMessage(`{"type":"socks","tag":"page-manual","server":"127.0.0.1","server_port":1}`)); err != nil {
				tx.Rollback()
				t.Fatalf("create page-manual: %v", err)
			}
			if err := tx.Commit().Error; err != nil {
				t.Fatal(err)
			}
		})
		base := iv2BaseStoredConfig(t)
		base["route"] = map[string]any{
			"final": "direct",
			"rules": []any{
				map[string]any{"action": "sniff"},
				map[string]any{"protocol": []string{"dns"}, "action": "hijack-dns"},
				map[string]any{"auth_user": []string{loose.Name}, "domain_suffix": []string{"mix.example"}, "action": "route", "outbound": "page-manual"},
			},
		}
		iv2SaveConfig(t, base)

		svc := &OutboundAddressService{}
		// Bound-only page: 10 vs 50 names must use the same bounded SQL count
		// (the per-client lookup must not scan rules or build the full config).
		var page10, page50 *OutboundAddressResponse
		sql10, queries10, err := iv2CountSQL(db, func() error {
			var callErr error
			page10, callErr = svc.GetOutboundAddresses(names[:10])
			return callErr
		})
		if err != nil {
			t.Fatal(err)
		}
		sql50, queries50, err := iv2CountSQL(db, func() error {
			var callErr error
			page50, callErr = svc.GetOutboundAddresses(names)
			return callErr
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			addr := page50.Users[name]
			if addr.Status != OutboundAddressStatusOK || addr.Reason != OutboundAddressReasonBinding || addr.Outbound == "" || addr.Port == 0 {
				t.Fatalf("50-page binding address %s = %+v", name, addr)
			}
		}
		if page10.Users[names[0]].Reason != OutboundAddressReasonBinding {
			t.Fatalf("10-page address = %+v", page10.Users[names[0]])
		}
		if sql50 != sql10 || sql50 > 2 {
			t.Fatalf("bound page SQL changed with page size or rule scan: 10=%d 50=%d\n10 queries: %v\n50 queries: %v", sql10, sql50, queries10, queries50)
		}
		for _, query := range queries50 {
			lower := strings.ToLower(query)
			for _, table := range []string{"from inbounds", "from tls", "from services", "from endpoints"} {
				if strings.Contains(lower, table) {
					t.Fatalf("bound page built full config query: %s", query)
				}
			}
		}
		t.Logf("v2 50-user bound page SQL=%d (10-user=%d) queries=%v", sql50, sql10, queries50)

		// Mixed page: bound rows stay shortcut-backed while the unmanaged user
		// keeps conditional uncertainty (split candidates), not a false binding.
		var mixed *OutboundAddressResponse
		mixedSQL, _, err := iv2CountSQL(db, func() error {
			var callErr error
			mixed, callErr = svc.GetOutboundAddresses(append(append([]string{}, names[:5]...), loose.Name))
			return callErr
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names[:5] {
			if mixed.Users[name].Reason != OutboundAddressReasonBinding {
				t.Fatalf("mixed bound %s = %+v", name, mixed.Users[name])
			}
		}
		looseAddr := mixed.Users[loose.Name]
		if looseAddr.Reason == OutboundAddressReasonBinding {
			t.Fatalf("mixed unmanaged marked binding: %+v", looseAddr)
		}
		if looseAddr.Status != OutboundAddressStatusSplit || len(looseAddr.Candidates) != 2 {
			t.Fatalf("mixed unmanaged conditional semantics lost: %+v", looseAddr)
		}
		if looseAddr.Candidates[0].Outbound != "page-manual" || looseAddr.Candidates[1].Outbound != "direct" {
			t.Fatalf("mixed candidate order = %+v", looseAddr.Candidates)
		}
		t.Logf("v2 mixed page SQL=%d (bound %d + conditional loose)", mixedSQL, len(names[:5]))
	})
}

// ---- V2 independent defect reproductions ---------------------------------

func TestIntegrationV2ReproNewWithExistingIDBypass(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		inbound, db := iv2Setup(t, "socks", "iv2-id-in", iv2FreePort(t))
		res := iv2Import(t, inbound.Id, "IV2ID", "iv2-id-import", "127.0.0.1:31000:id-user:id-pass")
		item := res.Items[0]
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if err := database.ApplyClientUsageDelta(tx, item.ClientID, 50, 60, 1700000500); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		before := iv2ClientByName(t, db, item.ClientName)
		var bindingBefore model.ClientEgressBinding
		if err := db.Where("client_id = ?", item.ClientID).First(&bindingBefore).Error; err != nil {
			t.Fatal(err)
		}
		payload := map[string]any{
			"id": item.ClientID, "name": "iv2-id-hijack", "enable": true,
			"config":   map[string]any{"socks": map[string]any{"username": "iv2-id-hijack", "password": "x"}},
			"inbounds": []uint{inbound.Id}, "links": []map[string]string{},
		}
		data, _ := json.Marshal(payload)
		tx = db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		_, err := (&ClientService{}).Save(tx, "new", data, "panel.example")
		if err == nil {
			if commitErr := tx.Commit().Error; commitErr != nil {
				t.Fatal(commitErr)
			}
			after := model.Client{}
			_ = db.First(&after, item.ClientID).Error
			var bindingAfter model.ClientEgressBinding
			_ = db.Where("client_id = ?", item.ClientID).First(&bindingAfter).Error
			usageAfter, _ := database.LoadClientUsage(db, []uint{item.ClientID})
			var nameCount int64
			db.Model(&model.Client{}).Where("name = ?", "iv2-id-hijack").Count(&nameCount)
			t.Fatalf("new with existing id %d was accepted: original name %q -> %q, binding outbound %d -> %d, usage total_up %d, hijack rows=%d",
				item.ClientID, before.Name, after.Name, bindingBefore.OutboundId, bindingAfter.OutboundId,
				usageAfter[item.ClientID].TotalUp, nameCount)
		}
		_ = tx.Rollback().Error
		after := iv2ClientByName(t, db, item.ClientName)
		if after.Id != before.Id || after.Name != before.Name || string(after.Config) != string(before.Config) {
			t.Fatalf("rejected new-with-existing-id changed original client: before=%+v after=%+v", before, after)
		}
		var bindingAfter model.ClientEgressBinding
		if err := db.Where("client_id = ?", item.ClientID).First(&bindingAfter).Error; err != nil || bindingAfter.OutboundId != bindingBefore.OutboundId {
			t.Fatalf("rejected new-with-existing-id changed binding: %+v %v", bindingAfter, err)
		}
		usage, _ := database.LoadClientUsage(db, []uint{item.ClientID})
		if usage[item.ClientID].TotalUp != 50 || usage[item.ClientID].TotalDown != 60 {
			t.Fatalf("rejected new-with-existing-id changed usage: %+v", usage[item.ClientID])
		}
	})
}

func TestIntegrationV2ReproNewWithExplicitUnusedID(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		inbound, db := iv2Setup(t, "socks", "iv2-newid-in", iv2FreePort(t))
		const explicitID = 90001
		payload := map[string]any{
			"id": explicitID, "name": "iv2-newid", "enable": true,
			"config":   map[string]any{"socks": map[string]any{"username": "iv2-newid", "password": "x"}},
			"inbounds": []uint{inbound.Id}, "links": []map[string]string{},
		}
		data, _ := json.Marshal(payload)
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		_, err := (&ClientService{}).Save(tx, "new", data, "panel.example")
		if err == nil {
			if commitErr := tx.Commit().Error; commitErr != nil {
				t.Fatal(commitErr)
			}
			var row model.Client
			_ = db.Where("name = ?", "iv2-newid").First(&row).Error
			t.Fatalf("new with explicit unused id %d was accepted (stored id=%d); client ids must stay server-assigned", explicitID, row.Id)
		}
		_ = tx.Rollback().Error
		var count int64
		db.Model(&model.Client{}).Where("id = ? OR name = ?", explicitID, "iv2-newid").Count(&count)
		if count != 0 {
			t.Fatalf("rejected new-with-id left %d rows", count)
		}
	})
}

func TestIntegrationV2ReproImplicitDefaultSharedBound(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		inbound, db := iv2Setup(t, "socks", "iv2-default-in", iv2FreePort(t))
		res := iv2Import(t, inbound.Id, "IV2DEF", "iv2-default-import", "127.0.0.1:31100:def-user:def-pass")
		item := res.Items[0]
		loose := iv2CreateUnmanagedClient(t, db, "iv2-loose", "iv2-loose", "iv2-loose-pass", inbound.Id)
		// Make sure the stored route has no explicit final: the effective first
		// outbound is sing-box's implicit default.
		base := iv2BaseStoredConfig(t)
		base["route"] = map[string]any{
			"rules": []any{
				map[string]any{"action": "sniff"},
				map[string]any{"protocol": []string{"dns"}, "action": "hijack-dns"},
			},
		}
		iv2SaveConfig(t, base)

		// Remove the unbound default direct outbound. If the implementation
		// allows this while the first remaining outbound is an exclusive
		// binding with route.final unset, unbound users fall through onto it.
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		delErr := (&OutboundService{}).Save(tx, "del", json.RawMessage(`"direct"`))
		if delErr != nil {
			_ = tx.Rollback().Error
			// Rejecting the deletion is a valid way to prevent the implicit leak.
			return
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		_, eff := iv2EffectiveConfig(t)
		outs := iv2EffectiveOutbounds(t, eff)
		firstTag, _ := outs[0]["tag"].(string)
		_, final := iv2EffectiveRoute(t, eff)
		addrRes, err := (&OutboundAddressService{}).GetOutboundAddresses([]string{loose.Name})
		if err != nil {
			t.Fatal(err)
		}
		addr := addrRes.Users[loose.Name]
		if addr.Outbound == item.OutboundTag || firstTag == item.OutboundTag {
			t.Fatalf("implicit default leak: unmanaged %q resolved to exclusively bound outbound %q (first=%q final=%q addr=%+v)",
				loose.Name, item.OutboundTag, firstTag, final, addr)
		}
	})
}

// ---- V3 server-side usage lifecycle and failure retry --------------------

func iv3EditClientPayload(t *testing.T, db *gorm.DB, id uint, overrides map[string]any) map[string]any {
	t.Helper()
	var raw model.Client
	if err := db.First(&raw, id).Error; err != nil {
		t.Fatal(err)
	}
	inboundIDs, err := LoadClientInboundIDsProjection(db, []uint{id})
	if err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{
		"id": id, "name": raw.Name, "enable": raw.Enable, "remark": raw.Remark,
		"config": json.RawMessage(raw.Config), "inbounds": inboundIDs[id],
		"links": []map[string]string{},
	}
	for k, v := range overrides {
		payload[k] = v
	}
	return payload
}

func iv3ApplyEdit(t *testing.T, db *gorm.DB, payload map[string]any) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if _, err := (&ClientService{}).Save(tx, "edit", data, "panel.example"); err != nil {
		tx.Rollback()
		t.Fatalf("edit client: %v", err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationV3UsageLegacyResetGrowthOldColumns(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, db := iv2Setup(t, "socks", "iv3-usage-in", iv2FreePort(t))
		client := iv2CreateUnmanagedClient(t, db, "usage-user", "usage-user", "usage-pass", 1)
		// Seed old-column values without a usage row, then initialize through
		// the production compatibility helper.
		if err := db.Where("client_id = ?", client.Id).Delete(&model.ClientUsage{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Client{}).Where("id = ?", client.Id).Updates(map[string]any{
			"up": 30, "down": 40, "total_up": 70, "total_down": 80, "online_at": 1700000000,
		}).Error; err != nil {
			t.Fatal(err)
		}
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if err := database.EnsureClientUsageForClients(tx, []uint{client.Id}); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		usage, err := database.LoadClientUsage(db, []uint{client.Id})
		if err != nil {
			t.Fatal(err)
		}
		if row := usage[client.Id]; row.TotalUp != 100 || row.TotalDown != 120 || row.BaseUp != 70 || row.BaseDown != 80 || row.OnlineAt != 1700000000 {
			t.Fatalf("old values initialized usage = %+v, want total 100/120 base 70/80 online 1700000000", row)
		}
		get := func() model.Client {
			list, err := (&ClientService{}).Get(strconv.FormatUint(uint64(client.Id), 10))
			if err != nil || len(*list) != 1 {
				t.Fatalf("ClientService.Get: %v %v", list, err)
			}
			return (*list)[0]
		}
		projected := get()
		if projected.Up != 30 || projected.Down != 40 || projected.TotalUp != 70 || projected.TotalDown != 80 || projected.OnlineAt != 1700000000 {
			t.Fatalf("old value projection = up/down %d/%d total %d/%d online %d", projected.Up, projected.Down, projected.TotalUp, projected.TotalDown, projected.OnlineAt)
		}
		// Poison legacy columns after the usage row exists: they must never
		// override client_usage in admin reads or writes.
		if err := db.Model(&model.Client{}).Where("id = ?", client.Id).Updates(map[string]any{
			"up": 555, "down": 666, "total_up": 777, "total_down": 888, "online_at": 999,
		}).Error; err != nil {
			t.Fatal(err)
		}
		projected = get()
		if projected.Up != 30 || projected.Down != 40 || projected.TotalUp != 70 || projected.TotalDown != 80 || projected.OnlineAt != 1700000000 {
			t.Fatalf("legacy columns overrode usage projection: %+v", projected)
		}
		// Real frontend reset signal: up=0/down=0 and totals raised to current lifetime.
		iv3ApplyEdit(t, db, iv3EditClientPayload(t, db, client.Id, map[string]any{
			"up": 0, "down": 0, "totalUp": 100, "totalDown": 120,
		}))
		usage, _ = database.LoadClientUsage(db, []uint{client.Id})
		if row := usage[client.Id]; row.TotalUp != 100 || row.BaseUp != 100 || row.TotalDown != 120 || row.BaseDown != 120 || row.Cycle != 1 {
			t.Fatalf("usage after reset = %+v", row)
		}
		projected = get()
		if projected.Up != 0 || projected.Down != 0 || projected.TotalUp != 100 || projected.TotalDown != 120 {
			t.Fatalf("projection after reset = %+v", projected)
		}
		// Growth after reset through the production stats persistence path.
		identity, err := loadClientIdentitySnapshot(db)
		if err != nil {
			t.Fatal(err)
		}
		statsMu.Lock()
		pendingStats = nil
		pendingUsage = nil
		onlineResources = &onlines{}
		statsMu.Unlock()
		t.Cleanup(func() {
			statsMu.Lock()
			pendingStats = nil
			pendingUsage = nil
			statsMu.Unlock()
		})
		if err := (&StatsService{}).saveStatsDrained(db, identity, []model.Stats{
			{Resource: "user", Tag: client.Name, Direction: true, Traffic: 7},
		}, false, 60); err != nil {
			t.Fatalf("stats growth: %v", err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{client.Id})
		if row := usage[client.Id]; row.TotalUp != 107 || row.BaseUp != 100 || row.TotalDown != 120 || row.BaseDown != 120 || row.Cycle != 1 {
			t.Fatalf("usage after +7 = %+v", row)
		}
		projected = get()
		if projected.Up != 7 || projected.Down != 0 || projected.TotalUp != 100 || projected.TotalDown != 120 {
			t.Fatalf("projection after +7 = %+v", projected)
		}
		rawUsage := model.Client{}
		db.First(&rawUsage, client.Id)
		if rawUsage.Up != 555 || rawUsage.TotalUp != 777 {
			t.Fatalf("usage accounting wrote legacy columns: %+v", rawUsage)
		}
	})
}

func TestIntegrationV3StatsCommitFailureRetryIdentity(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, db := iv2Setup(t, "socks", "iv3-retry-in", iv2FreePort(t))
		alice := iv2CreateUnmanagedClient(t, db, "iv3-alice", "iv3-alice", "p", 1)
		bob := iv2CreateUnmanagedClient(t, db, "iv3-bob", "iv3-bob", "p", 1)
		statsMu.Lock()
		pendingStats = nil
		pendingUsage = nil
		onlineResources = &onlines{}
		statsMu.Unlock()
		prevCommit := statsCommit
		t.Cleanup(func() {
			statsCommit = prevCommit
			statsMu.Lock()
			pendingStats = nil
			pendingUsage = nil
			statsMu.Unlock()
		})
		identity1, err := loadClientIdentitySnapshot(db)
		if err != nil {
			t.Fatal(err)
		}
		statsCommit = func(tx *gorm.DB) error { return fmt.Errorf("iv3 injected commit failure") }
		err = (&StatsService{}).saveStatsDrained(db, identity1, []model.Stats{
			{Resource: "user", Tag: alice.Name, Direction: true, Traffic: 130},
			{Resource: "user", Tag: bob.Name, Direction: false, Traffic: 240},
		}, true, 60)
		if err == nil || err.Error() != "iv3 injected commit failure" {
			t.Fatalf("commit error not propagated: %v", err)
		}
		usage, _ := database.LoadClientUsage(db, []uint{alice.Id, bob.Id})
		if usage[alice.Id].TotalUp != 0 || usage[bob.Id].TotalDown != 0 {
			t.Fatalf("failed commit wrote usage: %+v", usage)
		}
		var statsRows int64
		db.Model(&model.Stats{}).Count(&statsRows)
		if statsRows != 0 {
			t.Fatalf("failed commit wrote %d stats rows", statsRows)
		}
		statsMu.Lock()
		if pendingUsage[alice.Id] == nil || pendingUsage[alice.Id].Up != 130 || pendingUsage[bob.Id] == nil || pendingUsage[bob.Id].Down != 240 {
			statsMu.Unlock()
			t.Fatalf("pending usage not preserved by stable id: %+v", pendingUsage)
		}
		statsMu.Unlock()

		// Between attempts: rename alice (same id), delete bob and recreate the
		// same name (new id), add charlie; retry must merge by stable id.
		iv3ApplyEdit(t, db, iv3EditClientPayload(t, db, alice.Id, map[string]any{"name": "iv3-alice-renamed"}))
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if _, _, err := (&ClientService{}).DeleteClients(tx, []uint{bob.Id}); err != nil {
			tx.Rollback()
			t.Fatalf("delete bob: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		newBob := iv2CreateUnmanagedClient(t, db, "iv3-bob", "iv3-bob", "p", 1)
		if newBob.Id == bob.Id {
			t.Fatalf("same-name bob reused id %d", bob.Id)
		}
		charlie := iv2CreateUnmanagedClient(t, db, "iv3-charlie", "iv3-charlie", "p", 1)
		identity2, err := loadClientIdentitySnapshot(db)
		if err != nil {
			t.Fatal(err)
		}
		statsCommit = func(tx *gorm.DB) error { return tx.Commit().Error }
		err = (&StatsService{}).saveStatsDrained(db, identity2, []model.Stats{
			{Resource: "user", Tag: "iv3-alice-renamed", Direction: true, Traffic: 9},
			{Resource: "user", Tag: "iv3-bob", Direction: false, Traffic: 11},
			{Resource: "user", Tag: "iv3-charlie", Direction: true, Traffic: 13},
		}, true, 60)
		if err != nil {
			t.Fatalf("retry failed: %v", err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{alice.Id, bob.Id, newBob.Id, charlie.Id})
		if got := usage[alice.Id]; got.TotalUp != 139 {
			t.Fatalf("renamed alice usage = %+v, want total_up 139 (130 pending + 9 new)", got)
		}
		if got := usage[newBob.Id]; got.TotalDown != 11 || got.TotalUp != 0 {
			t.Fatalf("recreated bob usage = %+v, want only new 11 down", got)
		}
		if got := usage[charlie.Id]; got.TotalUp != 13 {
			t.Fatalf("charlie usage = %+v, want 13", got)
		}
		if _, exists := usage[bob.Id]; exists {
			t.Fatalf("deleted bob id unexpectedly has usage row: %+v", usage[bob.Id])
		}
		statsMu.Lock()
		if len(pendingStats) != 0 || len(pendingUsage) != 0 {
			statsMu.Unlock()
			t.Fatalf("pending not cleared after successful retry")
		}
		statsMu.Unlock()
		db.Model(&model.Stats{}).Count(&statsRows)
		if statsRows == 0 {
			t.Fatal("successful retry did not write stats rows")
		}
		// Admin and subscription projections agree with client_usage.
		adminList, err := (&ClientService{}).Get(strconv.FormatUint(uint64(alice.Id), 10))
		if err != nil || len(*adminList) != 1 || (*adminList)[0].Up != 139 || (*adminList)[0].Name != "iv3-alice-renamed" {
			t.Fatalf("admin alice after retry = %+v %v", adminList, err)
		}
		proj, err := LoadSubscriptionClientProjection(db, []uint{alice.Id, newBob.Id, charlie.Id})
		if err != nil || len(proj) != 3 {
			t.Fatalf("subscription projection = %+v %v", proj, err)
		}
		byID := map[uint]model.Client{}
		for _, p := range proj {
			byID[p.Client.Id] = *p.Client
		}
		if byID[alice.Id].Up != 139 || byID[newBob.Id].Down != 11 || byID[charlie.Id].Up != 13 {
			t.Fatalf("projection usage mismatch: %+v", byID)
		}
	})
}

// ---- V2/V3 same-backend backup restore with exclude stats ----------------

func TestIntegrationV2V3BackupRestoreBindingsUsage(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		inbound, db := iv2Setup(t, "socks", "iv2-backup-in", iv2FreePort(t))
		res := iv2Import(t, inbound.Id, "IV2BK", "iv2-backup-import",
			"127.0.0.1:32001:bk-user-a:bk-pass-a",
			"127.0.0.1:32002:bk-user-b:bk-pass-b",
		)
		itemA, itemB := res.Items[0], res.Items[1]
		loose := iv2CreateUnmanagedClient(t, db, "backup-loose", "backup-loose", "backup-pass", inbound.Id)
		// Give usage non-zero total/baseline/current growth.
		for _, id := range []uint{itemA.ClientID, itemB.ClientID, loose.Id} {
			tx := db.Begin()
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			if err := database.ApplyClientUsageDelta(tx, id, 100, 50, 1700000100); err != nil {
				tx.Rollback()
				t.Fatal(err)
			}
			if err := database.ResetClientUsage(tx, []uint{id}); err != nil {
				tx.Rollback()
				t.Fatal(err)
			}
			if err := database.ApplyClientUsageDelta(tx, id, 7, 3, 1700000200); err != nil {
				tx.Rollback()
				t.Fatal(err)
			}
			if err := tx.Commit().Error; err != nil {
				t.Fatal(err)
			}
		}
		usageBefore, err := database.LoadClientUsage(db, []uint{itemA.ClientID, itemB.ClientID, loose.Id})
		if err != nil {
			t.Fatal(err)
		}
		var bindingsBefore []model.ClientEgressBinding
		if err := db.Order("client_id").Find(&bindingsBefore).Error; err != nil {
			t.Fatal(err)
		}
		backupPath := filepath.Join(t.TempDir(), "iv23-backup.suibak")
		f, err := os.OpenFile(backupPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		manifest, err := database.BuildBackup(f, "stats")
		if err != nil {
			f.Close()
			t.Fatalf("BuildBackup: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if len(manifest.Excluded) != 1 || manifest.Excluded[0] != "stats" {
			t.Fatalf("manifest excluded = %v, want stats", manifest.Excluded)
		}
		tableRows := map[string]int64{}
		for _, table := range manifest.Tables {
			tableRows[table.Name] = table.Rows
		}
		if tableRows["client_egress_bindings"] != 2 || tableRows["client_usage"] < 3 {
			t.Fatalf("manifest rows client_egress_bindings=%d client_usage=%d, want 2 and >=3",
				tableRows["client_egress_bindings"], tableRows["client_usage"])
		}
		if _, err := database.InspectBackup(backupPath); err != nil {
			t.Fatalf("InspectBackup: %v", err)
		}

		// Mutate live state: delete managed A (removes binding/outbound/usage),
		// corrupt managed B usage, delete loose usage.
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if _, _, err := (&ClientService{}).DeleteClients(tx, []uint{itemA.ClientID}); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("client_id = ?", itemB.ClientID).Delete(&model.ClientUsage{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("client_id = ?", loose.Id).Delete(&model.ClientUsage{}).Error; err != nil {
			t.Fatal(err)
		}

		if _, err := database.RestoreBackup(backupPath); err != nil {
			t.Fatalf("RestoreBackup: %v", err)
		}
		var bindingsAfter []model.ClientEgressBinding
		if err := db.Order("client_id").Find(&bindingsAfter).Error; err != nil {
			t.Fatal(err)
		}
		if len(bindingsAfter) != len(bindingsBefore) {
			t.Fatalf("bindings after restore = %d, want %d", len(bindingsAfter), len(bindingsBefore))
		}
		for i := range bindingsBefore {
			if bindingsAfter[i].ClientId != bindingsBefore[i].ClientId || bindingsAfter[i].OutboundId != bindingsBefore[i].OutboundId {
				t.Fatalf("binding %d changed after restore: %+v vs %+v", i, bindingsAfter[i], bindingsBefore[i])
			}
		}
		usageAfter, err := database.LoadClientUsage(db, []uint{itemA.ClientID, itemB.ClientID, loose.Id})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []uint{itemA.ClientID, itemB.ClientID, loose.Id} {
			if usageAfter[id] != usageBefore[id] {
				t.Fatalf("usage %d changed after restore: before=%+v after=%+v", id, usageBefore[id], usageAfter[id])
			}
			if usageAfter[id].TotalUp != 107 || usageAfter[id].BaseUp != 100 || usageAfter[id].Cycle != 1 {
				t.Fatalf("usage %d lost with stats excluded: %+v", id, usageAfter[id])
			}
		}
		// Restored bindings and effective config still resolve the managed exits.
		addrRes, err := (&OutboundAddressService{}).GetOutboundAddresses([]string{itemA.ClientName, itemB.ClientName})
		if err != nil {
			t.Fatal(err)
		}
		if like := addrRes.Users[itemA.ClientName]; like.Reason != OutboundAddressReasonBinding || like.Outbound != itemA.OutboundTag {
			t.Fatalf("restored managed A address = %+v", like)
		}
		if like := addrRes.Users[itemB.ClientName]; like.Reason != OutboundAddressReasonBinding || like.Outbound != itemB.OutboundTag {
			t.Fatalf("restored managed B address = %+v", like)
		}
		_, eff := iv2EffectiveConfig(t)
		effRules, _ := iv2EffectiveRoute(t, eff)
		if idx, rule := iv2FirstRuleForUser(effRules, itemA.ClientName); idx < 0 || rule["outbound"] != itemA.OutboundTag {
			t.Fatalf("restored effective rule A missing: %v", effRules)
		}
		adminList, err := (&ClientService{}).Get(strconv.FormatUint(uint64(itemA.ClientID), 10))
		if err != nil || len(*adminList) != 1 || (*adminList)[0].Up != 7 || (*adminList)[0].TotalUp != 100 {
			t.Fatalf("restored admin usage projection = %+v %v", adminList, err)
		}
		// Client sequence continues after restore.
		next := iv2CreateUnmanagedClient(t, db, "backup-after-restore", "backup-after-restore", "pass", inbound.Id)
		if next.Id <= itemB.ClientID && next.Id <= loose.Id {
			t.Fatalf("sequence after restore did not advance: next=%d", next.Id)
		}
	})
}

// TestIntegrationV2DeterministicDefaultAfterOutboundUpdate verifies that the
// implicit default outbound (route.final unset) stays the lowest-id outbound
// after a real outbound edit/UPDATE moves the row's physical tuple (notably on
// PostgreSQL), and that unmanaged default resolution, the address page and the
// effective GetConfig outbound order/options all agree.
func TestIntegrationV2DeterministicDefaultAfterOutboundUpdate(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		inbound, db := iv2Setup(t, "socks", "iv2-order-in", iv2FreePort(t))
		// There is no bound outbound yet, so removing the seeded unbound direct
		// outbound is a legal change; afterwards the lowest-id outbound is the
		// unbound manual-first one.
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if err := (&OutboundService{}).Save(tx, "del", json.RawMessage(`"direct"`)); err != nil {
			tx.Rollback()
			t.Fatalf("delete seeded direct before bindings exist: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		portFirst := iv2FreePort(t)
		portSecond := iv2FreePort(t)
		iv2WithIdleCore(func() {
			tx := db.Begin()
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			if err := (&OutboundService{}).Save(tx, "new", json.RawMessage(fmt.Sprintf(`{"type":"socks","tag":"manual-first","server":"127.0.0.1","server_port":%d}`, portFirst))); err != nil {
				tx.Rollback()
				t.Fatalf("create manual-first: %v", err)
			}
			if err := tx.Commit().Error; err != nil {
				t.Fatal(err)
			}
		})
		iv2WithIdleCore(func() {
			tx := db.Begin()
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			if err := (&OutboundService{}).Save(tx, "new", json.RawMessage(fmt.Sprintf(`{"type":"socks","tag":"manual-second","server":"127.0.0.1","server_port":%d}`, portSecond))); err != nil {
				tx.Rollback()
				t.Fatalf("create manual-second: %v", err)
			}
			if err := tx.Commit().Error; err != nil {
				t.Fatal(err)
			}
		})
		importPort := iv2FreePort(t)
		res := iv2Import(t, inbound.Id, "IV2ORD", "iv2-order-import", fmt.Sprintf("127.0.0.1:%d:ord-user:ord-pass", importPort))
		managed := res.Items[0]
		loose := iv2CreateUnmanagedClient(t, db, "loose-order", "loose-order", "loose-pass", inbound.Id)
		var first model.Outbound
		if err := db.Where("tag = ?", "manual-first").First(&first).Error; err != nil {
			t.Fatal(err)
		}
		var second model.Outbound
		if err := db.Where("tag = ?", "manual-second").First(&second).Error; err != nil {
			t.Fatal(err)
		}
		if first.Id >= second.Id {
			t.Fatalf("manual-first id %d is not lower than manual-second id %d", first.Id, second.Id)
		}

		checkConsistent := func(label string, wantPort int) {
			t.Helper()
			_, eff := iv2EffectiveConfig(t)
			outs := iv2EffectiveOutbounds(t, eff)
			if len(outs) < 3 {
				t.Fatalf("%s: effective outbounds = %v", label, outs)
			}
			if outs[0]["tag"] != "manual-first" {
				t.Fatalf("%s: effective first outbound = %v, want manual-first", label, outs[0]["tag"])
			}
			if int(outs[0]["server_port"].(float64)) != wantPort || outs[0]["server"] != "127.0.0.1" {
				t.Fatalf("%s: effective first outbound options = %+v, want port %d", label, outs[0], wantPort)
			}
			gotAll, err := (&OutboundService{}).GetAll()
			if err != nil || gotAll == nil || len(*gotAll) < 3 {
				t.Fatalf("%s: OutboundService.GetAll = %v %v", label, gotAll, err)
			}
			if (*gotAll)[0]["tag"] != "manual-first" {
				t.Fatalf("%s: GetAll first outbound = %v, want manual-first", label, (*gotAll)[0]["tag"])
			}
			page, err := (&OutboundAddressService{}).GetOutboundAddresses([]string{loose.Name, managed.ClientName})
			if err != nil {
				t.Fatalf("%s: GetOutboundAddresses: %v", label, err)
			}
			looseAddr := page.Users[loose.Name]
			if looseAddr.Reason == OutboundAddressReasonBinding || looseAddr.Outbound != "manual-first" || looseAddr.Address != "127.0.0.1" || int(looseAddr.Port) != wantPort {
				t.Fatalf("%s: unmanaged default address = %+v, want manual-first port %d", label, looseAddr, wantPort)
			}
			managedAddr := page.Users[managed.ClientName]
			if managedAddr.Reason != OutboundAddressReasonBinding || managedAddr.Outbound != managed.OutboundTag {
				t.Fatalf("%s: managed binding address = %+v, want %s", label, managedAddr, managed.OutboundTag)
			}
		}
		checkConsistent("before update", portFirst)

		// Real outbound edit updates the first row (PostgreSQL writes a new tuple,
		// SQLite keeps rowid); order must remain id ASC and every projection must
		// follow the new address/port.
		newPort := iv2FreePort(t)
		iv2WithIdleCore(func() {
			tx := db.Begin()
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			payload := fmt.Sprintf(`{"id":%d,"type":"socks","tag":"manual-first","server":"127.0.0.1","server_port":%d,"username":"ord","password":"ord-pass"}`, first.Id, newPort)
			if err := (&OutboundService{}).Save(tx, "edit", json.RawMessage(payload)); err != nil {
				tx.Rollback()
				t.Fatalf("edit manual-first: %v", err)
			}
			if err := tx.Commit().Error; err != nil {
				t.Fatal(err)
			}
		})
		checkConsistent("after first-row update", newPort)
	})
}
