package service

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

type routeOutboundEnv struct {
	*routeGuardEnv
	exitCPort int
	hitsC     *atomic.Int32
}

// routeOutboundStartExit is a loopback-only persistent SOCKS5 marker exit.
// It validates the configured credentials, sends one marker line after the
// first payload line and then echoes later lines with the marker prefix so a
// single real long stream can be observed on both sides of a control action.
func routeOutboundStartExit(t *testing.T, marker, wantUser, wantPass string) (int, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("exit %s listen: %v", marker, err)
	}
	var hits atomic.Int32
	var mu sync.Mutex
	active := map[net.Conn]bool{}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for c := range active {
			_ = c.Close()
		}
		mu.Unlock()
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				mu.Lock()
				active[c] = true
				mu.Unlock()
				defer func() {
					mu.Lock()
					delete(active, c)
					mu.Unlock()
				}()
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				br := bufio.NewReader(c)
				head := make([]byte, 2)
				if _, err := io.ReadFull(br, head); err != nil || head[0] != 0x05 {
					return
				}
				methods := make([]byte, int(head[1]))
				if _, err := io.ReadFull(br, methods); err != nil {
					return
				}
				offered := false
				for _, m := range methods {
					if m == 0x02 {
						offered = true
					}
				}
				if !offered {
					_, _ = c.Write([]byte{0x05, 0xff})
					return
				}
				if _, err := c.Write([]byte{0x05, 0x02}); err != nil {
					return
				}
				authHead := make([]byte, 2)
				if _, err := io.ReadFull(br, authHead); err != nil || authHead[0] != 0x01 {
					return
				}
				user := make([]byte, int(authHead[1]))
				if _, err := io.ReadFull(br, user); err != nil {
					return
				}
				plen := make([]byte, 1)
				if _, err := io.ReadFull(br, plen); err != nil {
					return
				}
				pass := make([]byte, int(plen[0]))
				if _, err := io.ReadFull(br, pass); err != nil {
					return
				}
				if string(user) != wantUser || string(pass) != wantPass {
					_, _ = c.Write([]byte{0x01, 0x01})
					return
				}
				if _, err := c.Write([]byte{0x01, 0x00}); err != nil {
					return
				}
				req := make([]byte, 4)
				if _, err := io.ReadFull(br, req); err != nil || req[0] != 0x05 || req[1] != 0x01 {
					return
				}
				switch req[3] {
				case 0x01:
					buf := make([]byte, 4)
					_, _ = io.ReadFull(br, buf)
				case 0x03:
					l := make([]byte, 1)
					_, _ = io.ReadFull(br, l)
					buf := make([]byte, int(l[0]))
					_, _ = io.ReadFull(br, buf)
				case 0x04:
					buf := make([]byte, 16)
					_, _ = io.ReadFull(br, buf)
				default:
					return
				}
				portBuf := make([]byte, 2)
				if _, err := io.ReadFull(br, portBuf); err != nil {
					return
				}
				if _, err := c.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
					return
				}
				hits.Add(1)
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				if _, err := br.ReadString('\n'); err != nil {
					return
				}
				if _, err := c.Write([]byte(marker + "\n")); err != nil {
					return
				}
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimRight(line, "\r\n")
					if _, err := c.Write([]byte(marker + ":" + line + "\n")); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, &hits
}

func routeOutboundSetup(t *testing.T) *routeOutboundEnv {
	t.Helper()
	db, inbound, inboundPort := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
	prevApply := applyImportCore
	applyImportCore = nil
	t.Cleanup(func() {
		applyImportCore = prevApply
		coreApplyCommitHook = nil
		coreApplyApplyHook = nil
	})

	base := iv2BaseStoredConfig(t)
	base["route"] = map[string]any{"final": "direct"}
	data, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&ConfigService{}).Save("config", "edit", data, "", "admin", "panel.example"); err != nil {
		t.Fatalf("save base route config: %v", err)
	}

	exitAPort, hitsA := routeOutboundStartExit(t, "EXIT-RG-A", "rg-user-a", "rg-pass-a")
	exitBPort, hitsB := routeOutboundStartExit(t, "EXIT-RG-B", "rg-user-b", "rg-pass-b")
	exitCPort, hitsC := routeOutboundStartExit(t, "EXIT-RG-C", "rg-user-c", "rg-pass-c")
	echoPort := iv2StartEcho(t)
	req := iv2ImportRequest(inbound.Id, "RG",
		fmt.Sprintf("127.0.0.1:%d:rg-user-a:rg-pass-a", exitAPort),
		fmt.Sprintf("127.0.0.1:%d:rg-user-b:rg-pass-b", exitBPort),
	)
	res := importStoppedCoreStartReapply(t, &ConfigService{}, req, "route-outbound-import", "panel.example")
	if res == nil || !res.Valid || res.Count != 2 || res.Core.Status != "applied" {
		t.Fatalf("unexpected import result: %+v", res)
	}
	var clientA, clientB model.Client
	if err := db.Where("name = ?", "RG-001").First(&clientA).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("name = ?", "RG-002").First(&clientB).Error; err != nil {
		t.Fatal(err)
	}
	bob := saveVLESSClientMany(t, "rg-bob", "f1f1f1f1-f1f1-41f1-81f1-f1f1f1f1f111", []uint{inbound.Id})
	bobEchoPort := iv306aStartEcho(t)
	env := &routeGuardEnv{
		db: db, inbound: inbound, inboundPort: inboundPort, echoPort: echoPort,
		exitAPort: exitAPort, exitBPort: exitBPort, hitsA: hitsA, hitsB: hitsB,
		clientA: clientA, clientB: clientB, bob: bob, bobEchoPort: bobEchoPort, cfg: &ConfigService{},
	}
	return &routeOutboundEnv{routeGuardEnv: env, exitCPort: exitCPort, hitsC: hitsC}
}

func routeOutboundRow(t *testing.T, db *gorm.DB, tag string) model.Outbound {
	t.Helper()
	var row model.Outbound
	if err := db.Where("tag = ?", tag).First(&row).Error; err != nil {
		t.Fatalf("load outbound %q: %v", tag, err)
	}
	return row
}

func routeOutboundEditPayload(t *testing.T, row model.Outbound, mutate func(map[string]any)) []byte {
	t.Helper()
	raw, err := row.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	payload["id"] = row.Id
	if mutate != nil {
		mutate(payload)
	}
	out, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func routeOutboundOptionValues(t *testing.T, row model.Outbound) map[string]any {
	t.Helper()
	var opts map[string]any
	if len(row.Options) > 0 {
		if err := json.Unmarshal(row.Options, &opts); err != nil {
			t.Fatalf("parse outbound options: %v", err)
		}
	}
	if opts == nil {
		opts = map[string]any{}
	}
	return opts
}

func routeOutboundServerPort(t *testing.T, row model.Outbound) int {
	t.Helper()
	opts := routeOutboundOptionValues(t, row)
	port, _ := opts["server_port"].(float64)
	return int(port)
}

func routeOutboundCreateManual(t *testing.T, env *routeOutboundEnv, tag string, port int, user, pass string, withAuth bool) uint {
	t.Helper()
	payload := map[string]any{
		"type": "socks", "tag": tag, "server": "127.0.0.1", "server_port": port,
	}
	if withAuth {
		payload["username"] = user
		payload["password"] = pass
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.cfg.Save("outbounds", "new", data, "", "admin", "panel.example"); err != nil {
		t.Fatalf("create unbound outbound %s: %v", tag, err)
	}
	return routeOutboundRow(t, env.db, tag).Id
}

func routeOutboundStreamMarker(t *testing.T, env *routeOutboundEnv, uuid string) *iv306aEchoConn {
	t.Helper()
	socksPort := startApplySmuxClient(t, env.inboundPort, uuid)
	conn := iv306aOpenSocks(t, socksPort, env.echoPort)
	t.Cleanup(func() { _ = conn.conn.Close() })
	if _, err := conn.conn.Write([]byte("stream-init\n")); err != nil {
		t.Fatalf("stream init write: %v", err)
	}
	_ = conn.conn.SetDeadline(time.Now().Add(4 * time.Second))
	line, err := conn.r.ReadString('\n')
	_ = conn.conn.SetDeadline(time.Time{})
	if err != nil {
		t.Fatalf("stream init marker: %v", err)
	}
	if strings.TrimSpace(line) == "" {
		t.Fatal("stream init marker empty")
	}
	return conn
}

func routeOutboundStreamExchange(t *testing.T, conn *iv306aEchoConn, msg string) (string, error) {
	t.Helper()
	_ = conn.conn.SetDeadline(time.Now().Add(4 * time.Second))
	defer conn.conn.SetDeadline(time.Time{})
	if _, err := conn.conn.Write([]byte(msg + "\n")); err != nil {
		return "", err
	}
	line, err := conn.r.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func routeOutboundTryMarker(t *testing.T, env *routeOutboundEnv, uuid string) (string, error) {
	t.Helper()
	socksPort := startApplySmuxClient(t, env.inboundPort, uuid)
	srvConn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", socksPort), 2*time.Second)
	if err != nil {
		return "", err
	}
	defer srvConn.Close()
	_ = srvConn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := srvConn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return "", err
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(srvConn, reply); err != nil || reply[0] != 0x05 || reply[1] != 0x00 {
		return "", fmt.Errorf("local socks greeting reply=%v err=%v", reply, err)
	}
	req := []byte{0x05, 0x01, 0x00, 0x01, 127, 0, 0, 1, byte(env.echoPort >> 8), byte(env.echoPort)}
	if _, err := srvConn.Write(req); err != nil {
		return "", err
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(srvConn, head); err != nil || head[0] != 0x05 || head[1] != 0x00 {
		return "", fmt.Errorf("local socks connect reply=%v err=%v", head, err)
	}
	tail := make([]byte, 6)
	if head[3] == 0x01 {
		if _, err := io.ReadFull(srvConn, tail); err != nil {
			return "", err
		}
	} else {
		return "", fmt.Errorf("unexpected socks atyp %d", head[3])
	}
	if _, err := srvConn.Write([]byte("probe\n")); err != nil {
		return "", err
	}
	line, err := bufio.NewReader(srvConn).ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func routeOutboundAssertNoCoreChanges(t *testing.T, before, after routeGuardSnapshot, boxBefore any, label string) {
	t.Helper()
	routeGuardRequireUnchanged(t, label, before, after)
	if corePtr.GetInstance() != boxBefore {
		t.Fatalf("%s replaced the running Box", label)
	}
}

type routeOutboundApplyCounts struct {
	mu       sync.Mutex
	upserts  map[string]int
	reloads  int
	versions int
}

func routeOutboundCaptureApplyHooks() *routeOutboundApplyCounts {
	c := &routeOutboundApplyCounts{upserts: map[string]int{}}
	coreApplyApplyHook = func(version uint64, kind, target string) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.versions++
		if kind == "reload_config" {
			c.reloads++
		}
		if kind == "outbound_upsert" {
			c.upserts[target]++
		}
		return nil
	}
	return c
}

func (c *routeOutboundApplyCounts) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.upserts = map[string]int{}
	c.reloads = 0
	c.versions = 0
}

func (c *routeOutboundApplyCounts) snapshot() (map[string]int, int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]int{}
	for k, v := range c.upserts {
		out[k] = v
	}
	return out, c.reloads, c.versions
}

func routeOutboundPendingRequest(t *testing.T, env *routeOutboundEnv) CoreApplyRequest {
	t.Helper()
	state, err := loadCoreApplyStateTx(env.db, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Pending) == 0 {
		t.Fatal("pending core apply task missing")
	}
	return state.Pending[len(state.Pending)-1].Req
}

func TestCoreApplyRouteOutboundOnlineManagedTagRenameRejected(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeOutboundSetup(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		routeGuardAssertExits(t, env.routeGuardEnv, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
		boxBefore := corePtr.GetInstance()
		aLong := routeOutboundStreamMarker(t, env, env.clientA.UUID)
		bLong := routeOutboundStreamMarker(t, env, env.clientB.UUID)
		bobLong := routeGuardOpenBobLongStream(t, env.routeGuardEnv)

		before := routeGuardSnapshotNow(t)
		rowA := routeOutboundRow(t, env.db, "out-RG-001")
		payload := routeOutboundEditPayload(t, rowA, func(p map[string]any) {
			p["tag"] = "out-RG-001-online"
		})
		if _, err := env.cfg.Save("outbounds", "edit", payload, "", "admin", "panel.example"); err != nil {
			t.Fatalf("online bound outbound tag rename: %v", err)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("online bound tag rename replaced the running Box")
		}
		after := routeGuardSnapshotNow(t)
		if after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending != 0 || !reflectEqualBindings(before.Bindings, after.Bindings) {
			t.Fatal("online bound tag rename progression/binding unexpected")
		}
		rowAfter := routeOutboundRow(t, env.db, "out-RG-001-online")
		if rowAfter.Id != rowA.Id {
			t.Fatal("online tag rename changed stable outbound id")
		}
		if line, err := routeOutboundStreamExchange(t, aLong, "after-rename"); err != nil || line != "EXIT-RG-A:after-rename" {
			t.Fatalf("A long stream after rename = %q err=%v", line, err)
		}
		if line, err := routeOutboundStreamExchange(t, bLong, "after-rename-b"); err != nil || line != "EXIT-RG-B:after-rename-b" {
			t.Fatalf("B long stream after rename = %q err=%v", line, err)
		}
		if line, err := routeOutboundStreamExchange(t, bobLong, "after-rename-bob"); err != nil || line != "after-rename-bob!" {
			t.Fatalf("Bob long stream after rename = %q err=%v", line, err)
		}
		routeGuardAssertExits(t, env.routeGuardEnv, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
	})
}

func TestCoreApplyRouteOutboundOnlineManagedReplaceRejected(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeOutboundSetup(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		routeGuardAssertExits(t, env.routeGuardEnv, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
		manualID := routeOutboundCreateManual(t, env, "rg-manual", env.exitAPort, "rg-user-a", "rg-pass-a", true)
		boxBefore := corePtr.GetInstance()
		bLong := routeOutboundStreamMarker(t, env, env.clientB.UUID)
		bobLong := routeGuardOpenBobLongStream(t, env.routeGuardEnv)

		before := routeGuardSnapshotNow(t)
		res, err := (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
			Tag: "out-RG-002", Server: "127.0.0.1", ServerPort: uint16(env.exitCPort), Username: "rg-user-c", Password: "rg-pass-c",
		}, {
			Tag: "rg-manual", Server: "127.0.0.1", ServerPort: uint16(env.exitCPort), Username: "rg-user-c", Password: "rg-pass-c",
		}})
		if err != nil {
			t.Fatalf("online mixed bound ReplaceServers: %v", err)
		}
		if res.Saved != 2 || !res.Applied || res.Warning != "" {
			t.Fatalf("online mixed bound Replace result Saved=%d Applied=%v Warning=%q", res.Saved, res.Applied, res.Warning)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("online mixed Replace replaced the Box")
		}
		if got := routeOutboundServerPort(t, routeOutboundRow(t, env.db, "out-RG-002")); got != env.exitCPort {
			t.Fatalf("bound outbound port = %d, want %d", got, env.exitCPort)
		}
		if got := routeOutboundServerPort(t, routeOutboundRow(t, env.db, "rg-manual")); got != env.exitCPort {
			t.Fatalf("manual outbound port = %d, want %d", got, env.exitCPort)
		}
		after := routeGuardSnapshotNow(t)
		if after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending != 0 {
			t.Fatal("online mixed Replace progression unexpected")
		}
		_ = manualID
		if line, err := routeOutboundStreamExchange(t, bLong, "after-replace"); err != nil || line != "EXIT-RG-B:after-replace" {
			t.Fatalf("B long stream after Replace = %q err=%v", line, err)
		}
		if line, err := routeOutboundStreamExchange(t, bobLong, "after-replace-bob"); err != nil || line != "after-replace-bob!" {
			t.Fatalf("Bob long stream after Replace = %q err=%v", line, err)
		}
		routeGuardAssertExits(t, env.routeGuardEnv, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-C", "DIRECT-ECHO")
	})
}

func routeNormalizeOutboundPort(t *testing.T, row model.Outbound) int {
	t.Helper()
	return routeOutboundServerPort(t, row)
}

func TestCoreApplyRouteOutboundNoOpAndMixedUnboundOnline(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeOutboundSetup(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		routeGuardAssertExits(t, env.routeGuardEnv, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
		manualID := routeOutboundCreateManual(t, env, "rg-manual", env.exitCPort, "rg-user-c", "rg-pass-c", true)
		plainID := routeOutboundCreateManual(t, env, "rg-plain", env.exitCPort, "", "", false)
		hooks := routeOutboundCaptureApplyHooks()
		boxBefore := corePtr.GetInstance()
		aLong := routeOutboundStreamMarker(t, env, env.clientA.UUID)
		bobLong := routeGuardOpenBobLongStream(t, env.routeGuardEnv)

		// Same effective managed outbound config with different JSON formatting
		// and reversed key order is a no-op and must not tear down A.
		rowA := routeOutboundRow(t, env.db, "out-RG-001")
		var opts map[string]json.RawMessage
		if err := json.Unmarshal(rowA.Options, &opts); err != nil {
			t.Fatal(err)
		}
		keys := make([]string, 0, len(opts))
		for k := range opts {
			keys = append(keys, k)
		}
		sort.Sort(sort.Reverse(sort.StringSlice(keys)))
		var b strings.Builder
		b.WriteString(fmt.Sprintf("{\n  \"id\": %d,\n  \"tag\": \"out-RG-001\",\n  \"type\": \"socks\",", rowA.Id))
		for i, k := range keys {
			if i > 0 {
				b.WriteString(",")
			}
			kb, _ := json.Marshal(k)
			b.WriteString("\n   ")
			b.WriteString(string(kb))
			b.WriteString(" :  ")
			b.Write(opts[k])
		}
		b.WriteString("\n}")
		hooks.reset()
		before := routeGuardSnapshotNow(t)
		if _, err := env.cfg.Save("outbounds", "edit", json.RawMessage(b.String()), "", "admin", "panel.example"); err != nil {
			t.Fatalf("same effective managed outbound edit should succeed online: %v", err)
		}
		upserts, reloads, versions := hooks.snapshot()
		if len(upserts) != 0 || reloads != 0 || versions != 0 {
			t.Fatalf("same effective managed edit applied core changes: upserts=%v reloads=%d versions=%d", upserts, reloads, versions)
		}
		after := routeGuardSnapshotNow(t)
		if after.AuditCount != before.AuditCount+1 || after.LastUpdate == 123 {
			t.Fatalf("same effective managed edit did not preserve audit/LastUpdate contract")
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("same effective managed edit replaced Box")
		}
		if !reflectEqualBindings(before.Bindings, after.Bindings) {
			t.Fatal("same effective managed edit changed binding")
		}
		if line, err := routeOutboundStreamExchange(t, aLong, "after-same-edit"); err != nil || line != "EXIT-RG-A:after-same-edit" {
			t.Fatalf("A long stream after same effective edit = %q err=%v", line, err)
		}
		if line, err := routeOutboundStreamExchange(t, bobLong, "after-same-edit-bob"); err != nil || line != "after-same-edit-bob!" {
			t.Fatalf("Bob long stream after same effective edit = %q err=%v", line, err)
		}

		// Same effective bound ReplaceServers (exact same server/port/auth) is
		// also a no-op and must keep the in-use outbound/carrier intact.
		rowA = routeOutboundRow(t, env.db, "out-RG-001")
		optVals := routeOutboundOptionValues(t, rowA)
		server, _ := optVals["server"].(string)
		port, _ := optVals["server_port"].(float64)
		user, _ := optVals["username"].(string)
		pass, _ := optVals["password"].(string)
		hooks.reset()
		res, err := (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
			Tag: "out-RG-001", Server: server, ServerPort: uint16(port), Username: user, Password: pass,
		}})
		if err != nil {
			t.Fatalf("same effective bound ReplaceServers should succeed online: %v", err)
		}
		if res.Saved != 1 {
			t.Fatalf("same effective bound Replace Saved = %d, want 1", res.Saved)
		}
		upserts, reloads, versions = hooks.snapshot()
		if len(upserts) != 0 || reloads != 0 || versions != 0 {
			t.Fatalf("same effective bound Replace applied core changes: upserts=%v reloads=%d versions=%d", upserts, reloads, versions)
		}
		if line, err := routeOutboundStreamExchange(t, aLong, "after-same-replace"); err != nil || line != "EXIT-RG-A:after-same-replace" {
			t.Fatalf("A long stream after same effective Replace = %q err=%v", line, err)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("same effective bound Replace replaced Box")
		}

		// Missing credentials and explicit empty credentials have the same
		// effective no-auth config: Replace on unbound plain outbound is no-op.
		rowPlain := routeOutboundRow(t, env.db, "rg-plain")
		hooks.reset()
		res, err = (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
			Tag: "rg-plain", Server: "127.0.0.1", ServerPort: uint16(env.exitCPort), Username: "", Password: "",
		}})
		if err != nil {
			t.Fatalf("same effective empty-auth Replace should succeed: %v", err)
		}
		if res.Saved != 1 || rowPlain.Id == 0 {
			t.Fatal("same effective empty-auth Replace preserved Saved/id contract wrong")
		}
		upserts, reloads, versions = hooks.snapshot()
		if len(upserts) != 0 || reloads != 0 || versions != 0 {
			t.Fatalf("same effective empty-auth Replace applied core changes: upserts=%v reloads=%d versions=%d", upserts, reloads, versions)
		}
		if routeOutboundRow(t, env.db, "rg-plain").Id != plainID {
			t.Fatal("empty-auth no-op Replace changed outbound id")
		}

		// Mixed Replace: bound A identical + unbound actual change. Only the
		// unbound outbound is applied; A remains live with its long stream.
		boundVals := routeOutboundOptionValues(t, routeOutboundRow(t, env.db, "out-RG-001"))
		hooks.reset()
		before = routeGuardSnapshotNow(t)
		changedPort := env.exitCPort + 1
		res, err = (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
			Tag: "out-RG-001", Server: boundVals["server"].(string), ServerPort: uint16(boundVals["server_port"].(float64)), Username: boundVals["username"].(string), Password: boundVals["password"].(string),
		}, {
			Tag: "rg-manual", Server: "127.0.0.1", ServerPort: uint16(changedPort), Username: "rg-user-c", Password: "rg-pass-c",
		}})
		if err != nil {
			t.Fatalf("mixed same-bound + unbound-change Replace should stay narrow: %v", err)
		}
		if res.Saved != 2 {
			t.Fatalf("mixed Replace Saved = %d, want 2", res.Saved)
		}
		upserts, reloads, versions = hooks.snapshot()
		if len(upserts) != 1 || upserts["rg-manual"] != 1 || upserts["out-RG-001"] != 0 || reloads != 0 || versions != 1 {
			t.Fatalf("mixed Replace applied wrong core ops: upserts=%v reloads=%d versions=%d", upserts, reloads, versions)
		}
		after = routeGuardSnapshotNow(t)
		if after.AuditCount != before.AuditCount+1 || !reflectEqualBindings(before.Bindings, after.Bindings) {
			t.Fatal("mixed Replace audit/binding contract changed unexpectedly")
		}
		if routeOutboundServerPort(t, routeOutboundRow(t, env.db, "rg-manual")) != changedPort {
			t.Fatal("mixed Replace did not update unbound outbound")
		}
		if line, err := routeOutboundStreamExchange(t, aLong, "after-mixed-replace"); err != nil || line != "EXIT-RG-A:after-mixed-replace" {
			t.Fatalf("A long stream after mixed Replace = %q err=%v", line, err)
		}
		routeGuardAssertExits(t, env.routeGuardEnv, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		// Unbound actual edit remains an online narrow path: only unbound
		// outbound upsert applies, no reload and no guard.
		rowManual := routeOutboundRow(t, env.db, "rg-manual")
		hooks.reset()
		editManual := routeOutboundEditPayload(t, rowManual, func(p map[string]any) {
			p["server_port"] = env.exitCPort + 2
		})
		if _, err := env.cfg.Save("outbounds", "edit", editManual, "", "admin", "panel.example"); err != nil {
			t.Fatalf("unbound actual outbound edit should succeed online: %v", err)
		}
		upserts, reloads, versions = hooks.snapshot()
		if upserts["rg-manual"] != 1 || upserts["out-RG-001"] != 0 || reloads != 0 || versions == 0 {
			t.Fatalf("unbound edit applied wrong core ops: upserts=%v reloads=%d versions=%d", upserts, reloads, versions)
		}
		if routeOutboundRow(t, env.db, "rg-manual").Id != manualID {
			t.Fatal("unbound edit changed outbound id")
		}
		if line, err := routeOutboundStreamExchange(t, aLong, "after-unbound-edit"); err != nil || line != "EXIT-RG-A:after-unbound-edit" {
			t.Fatalf("A long stream after unbound edit = %q err=%v", line, err)
		}
		if line, err := routeOutboundStreamExchange(t, bobLong, "after-unbound-edit-bob"); err != nil || line != "after-unbound-edit-bob!" {
			t.Fatalf("Bob long stream after unbound edit = %q err=%v", line, err)
		}
	})
}

func reflectEqualBindings(a, b map[uint]uint) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestCoreApplyRouteOutboundLifecycleBusyAndStoppedReplace(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeOutboundSetup(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		routeGuardAssertExits(t, env.routeGuardEnv, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
		manualID := routeOutboundCreateManual(t, env, "rg-manual", env.exitAPort, "rg-user-a", "rg-pass-a", true)
		boxBefore := corePtr.GetInstance()
		bLong := routeOutboundStreamMarker(t, env, env.clientB.UUID)
		bobLong := routeGuardOpenBobLongStream(t, env.routeGuardEnv)

		// Running core + occupied lifecycleMu commits a pending Replace; the old
		// state keeps serving until the lock frees and drains hot.
		before := routeGuardSnapshotNow(t)
		lifecycleMu.Lock()
		res, err := (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
			Tag: "out-RG-002", Server: "127.0.0.1", ServerPort: uint16(env.exitCPort), Username: "rg-user-c", Password: "rg-pass-c",
		}, {
			Tag: "rg-manual", Server: "127.0.0.1", ServerPort: uint16(env.exitCPort), Username: "rg-user-c", Password: "rg-pass-c",
		}})
		lifecycleMu.Unlock()
		if err != nil {
			t.Fatalf("lifecycle-busy bound Replace: %v", err)
		}
		if res.Saved != 2 || res.Applied || res.Warning == "" {
			t.Fatalf("lifecycle-busy Replace result Saved=%d Applied=%v Warning=%q", res.Saved, res.Applied, res.Warning)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("lifecycle-busy Replace replaced Box")
		}
		if got := routeGuardProbe(t, env.inboundPort, env.clientB.UUID, env.echoPort, "busy-b"); got != "EXIT-RG-B" {
			t.Fatalf("B before drain = %q, want old EXIT-RG-B", got)
		}
		if line, err := routeOutboundStreamExchange(t, bLong, "after-busy-b"); err != nil || line != "EXIT-RG-B:after-busy-b" {
			t.Fatalf("B long after busy = %q err=%v", line, err)
		}
		if line, err := routeOutboundStreamExchange(t, bobLong, "after-busy-bob"); err != nil || line != "after-busy-bob!" {
			t.Fatalf("Bob long after busy = %q err=%v", line, err)
		}
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("drain busy Replace: %v", err)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("draining Replace replaced Box")
		}
		state, err := loadCoreApplyStateTx(env.db, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Pending) != 0 || state.Applied != state.Version {
			t.Fatalf("state not converged after busy drain: version=%d applied=%d pending=%d", state.Version, state.Applied, len(state.Pending))
		}
		if got := routeGuardProbe(t, env.inboundPort, env.clientB.UUID, env.echoPort, "drained-b"); got != "EXIT-RG-C" {
			t.Fatalf("B after drain = %q, want EXIT-RG-C", got)
		}
		if line, err := routeOutboundStreamExchange(t, bLong, "after-drain-b"); err != nil || line != "EXIT-RG-B:after-drain-b" {
			t.Fatalf("B long after drain = %q err=%v", line, err)
		}
		if line, err := routeOutboundStreamExchange(t, bobLong, "after-drain-bob"); err != nil || line != "after-drain-bob!" {
			t.Fatalf("Bob long after drain = %q err=%v", line, err)
		}

		// Stopped maintenance mixed Replace persists ManagedRoutes/upserts and
		// applies from the committed snapshot on explicit start.
		if err := env.cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		if corePtr.IsRunning() {
			t.Fatal("core running after maintenance on")
		}
		before = routeGuardSnapshotNow(t)
		boundID := routeOutboundRow(t, env.db, "out-RG-002").Id
		res, err = (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
			Tag: "out-RG-002", Server: "127.0.0.1", ServerPort: uint16(env.exitBPort), Username: "rg-user-b", Password: "rg-pass-b",
		}, {
			Tag: "rg-manual", Server: "127.0.0.1", ServerPort: uint16(env.exitBPort), Username: "rg-user-b", Password: "rg-pass-b",
		}})
		if err != nil {
			t.Fatalf("stopped maintenance mixed Replace: %v", err)
		}
		if res.Saved != 2 || res.Applied || res.Warning == "" {
			t.Fatalf("stopped maintenance mixed Replace result Saved=%d Applied=%v Warning=%q", res.Saved, res.Applied, res.Warning)
		}
		after := routeGuardSnapshotNow(t)
		if after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending == 0 || !reflectEqualBindings(before.Bindings, after.Bindings) {
			t.Fatal("stopped maintenance mixed Replace progression/binding unexpected")
		}
		req := routeOutboundPendingRequest(t, env)
		if !req.ManagedRoutes || !containsUint(req.OutboundUpsertIDs, boundID) || !containsUint(req.OutboundUpsertIDs, manualID) {
			t.Fatalf("stopped mixed Replace pending request missing ManagedRoutes/accurate upserts: %+v", req)
		}
		if corePtr.IsRunning() {
			t.Fatal("stopped maintenance Replace unexpectedly started core")
		}
		if err := env.cfg.SetMaintenance(false); err != nil {
			t.Fatalf("maintenance off after mixed Replace: %v", err)
		}
		if !corePtr.IsRunning() {
			t.Fatal("core not running after maintenance off")
		}
		state, err = loadCoreApplyStateTx(env.db, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Pending) != 0 || state.Applied != state.Version {
			t.Fatalf("state not converged after maintenance off: version=%d applied=%d pending=%d", state.Version, state.Applied, len(state.Pending))
		}
		if got := routeGuardProbe(t, env.inboundPort, env.clientA.UUID, env.echoPort, "after-maint-a"); got != "EXIT-RG-A" {
			t.Fatalf("A after stopped mixed Replace = %q", got)
		}
		if got := routeGuardProbe(t, env.inboundPort, env.clientB.UUID, env.echoPort, "after-maint-b"); got != "EXIT-RG-B" {
			t.Fatalf("B after stopped mixed Replace = %q, want EXIT-RG-B", got)
		}
		if got := routeGuardProbe(t, env.inboundPort, env.bob.UUID, env.echoPort, "after-maint-bob"); got != "DIRECT-ECHO" {
			t.Fatalf("Bob after stopped mixed Replace = %q", got)
		}
	})
}

func TestCoreApplyRouteOutboundStoppedManagedTagRename(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeOutboundSetup(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		routeGuardAssertExits(t, env.routeGuardEnv, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
		oldBox := corePtr.GetInstance()
		aLong := routeOutboundStreamMarker(t, env, env.clientA.UUID)
		bobLong := routeGuardOpenBobLongStream(t, env.routeGuardEnv)
		if err := env.cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		if corePtr.IsRunning() || corePtr.GetInstance() != nil {
			t.Fatal("core not detached after maintenance on")
		}
		before := routeGuardSnapshotNow(t)
		rowA := routeOutboundRow(t, env.db, "out-RG-001")
		payload := routeOutboundEditPayload(t, rowA, func(p map[string]any) { p["tag"] = "out-RG-001-maint" })
		objs, err := env.cfg.Save("outbounds", "edit", payload, "", "admin", "panel.example")
		if err != nil {
			t.Fatalf("stopped maintenance managed tag rename: %v", err)
		}
		if !routeGuardHasItem(objs, "outbounds") {
			t.Fatalf("stopped tag rename response missing outbounds object: %v", objs)
		}
		after := routeGuardSnapshotNow(t)
		if after.LastUpdate == 123 || after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending == 0 || !reflectEqualBindings(before.Bindings, after.Bindings) {
			t.Fatal("stopped tag rename progression/binding unexpected")
		}
		req := routeOutboundPendingRequest(t, env)
		if !req.ManagedRoutes || !containsUint(req.OutboundUpsertIDs, rowA.Id) || !containsString(req.OutboundRemovals, "out-RG-001") {
			t.Fatalf("stopped tag rename pending request missing ManagedRoutes/accurate upserts/removals: %+v", req)
		}
		var oldTagRow model.Outbound
		if err := env.db.Where("tag = ?", "out-RG-001").First(&oldTagRow).Error; err == nil {
			t.Fatal("old outbound tag still exists after stopped rename")
		}
		renamed := routeOutboundRow(t, env.db, "out-RG-001-maint")
		if renamed.Id != rowA.Id {
			t.Fatal("renamed outbound changed stable id")
		}
		effective, err := (&ConfigService{}).GetConfig("")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(*effective), `"out-RG-001-maint"`) {
			t.Fatal("effective config does not reference renamed managed outbound tag")
		}

		if err := env.cfg.SetMaintenance(false); err != nil {
			t.Fatalf("maintenance off after tag rename: %v", err)
		}
		if !corePtr.IsRunning() || corePtr.GetInstance() == oldBox {
			t.Fatal("maintenance off did not start a fresh Box")
		}
		state, err := loadCoreApplyStateTx(env.db, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Pending) != 0 || state.Applied != state.Version {
			t.Fatalf("state not converged after tag rename restart: version=%d applied=%d pending=%d", state.Version, state.Applied, len(state.Pending))
		}
		if got := routeGuardProbe(t, env.inboundPort, env.clientA.UUID, env.echoPort, "renamed-a"); got != "EXIT-RG-A" {
			t.Fatalf("renamed managed A exit = %q, want EXIT-RG-A", got)
		}
		if got := routeGuardProbe(t, env.inboundPort, env.clientB.UUID, env.echoPort, "renamed-b"); got != "EXIT-RG-B" {
			t.Fatalf("managed B after A tag rename = %q, want EXIT-RG-B", got)
		}
		if got := routeGuardProbe(t, env.inboundPort, env.bob.UUID, env.echoPort, "renamed-bob"); got != "DIRECT-ECHO" {
			t.Fatalf("Bob after A tag rename = %q, want DIRECT-ECHO", got)
		}
		if line, err := routeOutboundStreamExchange(t, aLong, "old-a-after-restart"); err == nil {
			t.Fatalf("old A long stream survived tag rename restart unexpectedly: %q", line)
		}
		if line, err := routeOutboundStreamExchange(t, bobLong, "old-bob-after-restart"); err == nil {
			t.Fatalf("old Bob long stream survived tag rename restart unexpectedly: %q", line)
		}
	})
}

func TestCoreApplyRouteOutboundFailureRollbackAndRelease(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeOutboundSetup(t)
		if err := env.cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		before := routeGuardSnapshotNow(t)

		// ReplaceServers commit hook failure: guard must already be held inside
		// the pre-commit hook, original error returned, rollback + release.
		injected := errors.New("injected outbound replace commit failure")
		var hookHit, hookSawLockFree bool
		coreApplyCommitHook = func(tx *gorm.DB) error {
			hookHit = true
			if lifecycleMu.TryLock() {
				hookSawLockFree = true
				lifecycleMu.Unlock()
			}
			return injected
		}
		_, err := (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
			Tag: "out-RG-002", Server: "127.0.0.1", ServerPort: uint16(env.exitCPort), Username: "rg-user-c", Password: "rg-pass-c",
		}})
		coreApplyCommitHook = nil
		if !errors.Is(err, injected) || !hookHit || !hookSawLockFree {
			t.Fatalf("Replace commit hook check failed: err=%v hit=%v lockFree=%v", err, hookHit, hookSawLockFree)
		}
		routeOutboundAssertNoCoreChanges(t, before, routeGuardSnapshotNow(t), corePtr.GetInstance(), "Replace commit failure rollback")
		if !lifecycleMu.TryLock() {
			t.Fatal("Replace commit failure leaked lifecycleMu")
		}
		lifecycleMu.Unlock()

		// ReplaceServers panic in commit hook: rollback, recover, release guard.
		hookHit, hookSawLockFree = false, false
		coreApplyCommitHook = func(tx *gorm.DB) error {
			hookHit = true
			if lifecycleMu.TryLock() {
				hookSawLockFree = true
				lifecycleMu.Unlock()
			}
			panic("injected outbound replace panic")
		}
		func() {
			defer func() {
				if recovered := recover(); recovered == nil {
					t.Fatal("expected panic from Replace commit hook")
				}
			}()
			_, _ = (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
				Tag: "out-RG-002", Server: "127.0.0.1", ServerPort: uint16(env.exitCPort), Username: "rg-user-c", Password: "rg-pass-c",
			}})
		}()
		coreApplyCommitHook = nil
		if !hookHit || !hookSawLockFree {
			t.Fatalf("Replace panic hook check failed: hit=%v lockFree=%v", hookHit, hookSawLockFree)
		}
		routeOutboundAssertNoCoreChanges(t, before, routeGuardSnapshotNow(t), corePtr.GetInstance(), "Replace panic rollback")
		if !lifecycleMu.TryLock() {
			t.Fatal("Replace panic leaked lifecycleMu")
		}
		lifecycleMu.Unlock()

		// Outbound edit commit hook failure: guard held through hook, rollback,
		// original error returned, lifecycle released.
		rowA := routeOutboundRow(t, env.db, "out-RG-001")
		payload := routeOutboundEditPayload(t, rowA, func(p map[string]any) { p["tag"] = "out-RG-001-fail" })
		editInjected := errors.New("injected outbound edit commit failure")
		hookHit, hookSawLockFree = false, false
		coreApplyCommitHook = func(tx *gorm.DB) error {
			hookHit = true
			if lifecycleMu.TryLock() {
				hookSawLockFree = true
				lifecycleMu.Unlock()
			}
			return editInjected
		}
		_, err = env.cfg.Save("outbounds", "edit", payload, "", "admin", "panel.example")
		coreApplyCommitHook = nil
		if !errors.Is(err, editInjected) || !hookHit || !hookSawLockFree {
			t.Fatalf("outbound edit commit hook check failed: err=%v hit=%v lockFree=%v", err, hookHit, hookSawLockFree)
		}
		routeOutboundAssertNoCoreChanges(t, before, routeGuardSnapshotNow(t), corePtr.GetInstance(), "outbound edit commit failure rollback")
		if !lifecycleMu.TryLock() {
			t.Fatal("outbound edit commit failure leaked lifecycleMu")
		}
		lifecycleMu.Unlock()

		// Existing Replace validation error contract remains and leaks no lock.
		if _, err := (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
			Tag: "out-RG-002", Server: "127.0.0.1", ServerPort: 1080,
		}, {
			Tag: "out-RG-002", Server: "127.0.0.1", ServerPort: 1081,
		}}); err == nil || !strings.Contains(err.Error(), "appears more than once") {
			t.Fatalf("duplicate Replace target error contract changed: %v", err)
		}
		routeOutboundAssertNoCoreChanges(t, before, routeGuardSnapshotNow(t), corePtr.GetInstance(), "invalid Replace rollback")
		if !lifecycleMu.TryLock() {
			t.Fatal("invalid Replace leaked lifecycleMu")
		}
		lifecycleMu.Unlock()
	})
}

func TestCoreApplyRouteOutboundExactNumericNoOpPreservesPersistedOptions(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeOutboundSetup(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		hooks := routeOutboundCaptureApplyHooks()
		boxBefore := corePtr.GetInstance()
		aLong := routeOutboundStreamMarker(t, env, env.clientA.UUID)

		rowA := routeOutboundRow(t, env.db, "out-RG-001")
		var opts map[string]json.RawMessage
		if err := json.Unmarshal(rowA.Options, &opts); err != nil {
			t.Fatal(err)
		}
		opts["large_integer"] = json.RawMessage(`9007199254740993`)
		opts["precision_meta"] = json.RawMessage(`{"retain":"yes","zero":0}`)
		opts["nested"] = json.RawMessage(`{"a":1,"b":{"x":0,"y":false}}`)
		opts["ordered_array"] = json.RawMessage(`[1,2,{"k":"v"}]`)
		opts["meaningful_false"] = json.RawMessage(`false`)
		opts["zero_number"] = json.RawMessage(`0`)
		delete(opts, "tls")
		exactRaw, err := json.MarshalIndent(opts, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := env.db.Model(&model.Outbound{}).Where("id = ?", rowA.Id).Update("options", exactRaw).Error; err != nil {
			t.Fatal(err)
		}
		stored := routeOutboundRow(t, env.db, "out-RG-001")
		var storedOpts map[string]json.RawMessage
		if err := json.Unmarshal(stored.Options, &storedOpts); err != nil {
			t.Fatal(err)
		}
		if string(storedOpts["large_integer"]) != "9007199254740993" {
			t.Fatalf("fixture did not preserve exact integer before save: %s", storedOpts["large_integer"])
		}

		// Same managed target, same exact integer, but compact/reordered JSON.
		req := map[string]json.RawMessage{
			"id":   json.RawMessage(fmt.Sprint(rowA.Id)),
			"type": json.RawMessage(`"socks"`),
			"tag":  json.RawMessage(`"out-RG-001"`),
		}
		for k, v := range opts {
			req[k] = v
		}
		req["precision_meta"] = json.RawMessage(`{"zero":0,"retain":"yes"}`)
		req["nested"] = json.RawMessage(`{"b":{"y":false,"x":0},"a":1}`)
		req["ordered_array"] = json.RawMessage(`[1, 2, {"k":"v"}]`)
		req["tls"] = json.RawMessage(`{"meta":"disabled-meta"}`)
		payload, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		hooks.reset()
		before := routeGuardSnapshotNow(t)
		if _, err := env.cfg.Save("outbounds", "edit", payload, "", "admin", "panel.example"); err != nil {
			t.Fatalf("same effective managed outbound with large integer should be no-op success online: %v", err)
		}
		upserts, reloads, versions := hooks.snapshot()
		if len(upserts) != 0 || reloads != 0 || versions != 0 {
			t.Fatalf("exact numeric no-op edit applied core changes: upserts=%v reloads=%d versions=%d", upserts, reloads, versions)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("exact numeric no-op edit replaced Box")
		}
		persisted := routeOutboundRow(t, env.db, "out-RG-001")
		var persistedOpts map[string]json.RawMessage
		if err := json.Unmarshal(persisted.Options, &persistedOpts); err != nil {
			t.Fatal(err)
		}
		if string(persistedOpts["large_integer"]) != "9007199254740993" {
			t.Fatalf("persisted options lost exact integer precision: got %s", persistedOpts["large_integer"])
		}
		var meta map[string]any
		if err := json.Unmarshal(persistedOpts["precision_meta"], &meta); err != nil {
			t.Fatalf("persisted precision_meta invalid: %v", err)
		}
		if meta["retain"] != "yes" || meta["zero"] != float64(0) {
			t.Fatalf("persisted non-dialing metadata lost or altered: %v", meta)
		}
		var persistedTLS map[string]any
		if err := json.Unmarshal(persistedOpts["tls"], &persistedTLS); err != nil || persistedTLS["meta"] != "disabled-meta" {
			t.Fatalf("persisted disabled-TLS metadata lost: %v", persistedTLS)
		}
		if string(persistedOpts["meaningful_false"]) != "false" || string(persistedOpts["zero_number"]) != "0" {
			t.Fatalf("meaningful false/zero changed: false=%s zero=%s", persistedOpts["meaningful_false"], persistedOpts["zero_number"])
		}
		// Disabled TLS metadata remains editable while effective TLS stays omitted.
		req["tls"] = json.RawMessage(`{"enabled":false,"meta":"edited-disabled-meta"}`)
		req["nested"] = json.RawMessage(`{"a":1,"b":{"x":0,"y":false}}`)
		req["ordered_array"] = json.RawMessage(`[1,2,{"k":"v"}]`)
		payload, err = json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		hooks.reset()
		if _, err := env.cfg.Save("outbounds", "edit", payload, "", "admin", "panel.example"); err != nil {
			t.Fatalf("disabled-TLS metadata edit should stay no-op success online: %v", err)
		}
		upserts, reloads, versions = hooks.snapshot()
		if len(upserts) != 0 || reloads != 0 || versions != 0 {
			t.Fatalf("disabled-TLS metadata edit applied core changes: upserts=%v reloads=%d versions=%d", upserts, reloads, versions)
		}
		persisted = routeOutboundRow(t, env.db, "out-RG-001")
		if err := json.Unmarshal(persisted.Options, &persistedOpts); err != nil {
			t.Fatal(err)
		}
		var editedTLS map[string]any
		if err := json.Unmarshal(persistedOpts["tls"], &editedTLS); err != nil || editedTLS["meta"] != "edited-disabled-meta" || editedTLS["enabled"] != false {
			t.Fatalf("edited disabled-TLS metadata was not persisted: %v", editedTLS)
		}
		for _, mutate := range []struct {
			name string
			set  func(map[string]json.RawMessage)
		}{
			{name: "numeric-change", set: func(m map[string]json.RawMessage) { m["large_integer"] = json.RawMessage(`9007199254740992`) }},
			{name: "array-order", set: func(m map[string]json.RawMessage) { m["ordered_array"] = json.RawMessage(`[2,1,{"k":"v"}]`) }},
			{name: "meaningful-false", set: func(m map[string]json.RawMessage) { m["meaningful_false"] = json.RawMessage(`true`) }},
			{name: "zero-change", set: func(m map[string]json.RawMessage) { m["zero_number"] = json.RawMessage(`0.0`) }},
		} {
			changedReq := map[string]json.RawMessage{}
			for k, v := range req {
				changedReq[k] = v
			}
			mutate.set(changedReq)
			changedPayload, err := json.Marshal(changedReq)
			if err != nil {
				t.Fatal(err)
			}
			beforeReject := routeGuardSnapshotNow(t)
			_, err = env.cfg.Save("outbounds", "edit", changedPayload, "", "admin", "panel.example")
			if err == nil {
				t.Fatalf("%s was treated as no-op and allowed online", mutate.name)
			}
			if strings.Contains(strings.ToLower(err.Error()), "maintenance") {
				t.Fatalf("%s unexpectedly required maintenance: %v", mutate.name, err)
			}
			routeGuardRequireUnchanged(t, mutate.name+" rejection", beforeReject, routeGuardSnapshotNow(t))
		}
		after := routeGuardSnapshotNow(t)
		if after.AuditCount != before.AuditCount+2 || after.LastUpdate == 123 || !reflectEqualBindings(before.Bindings, after.Bindings) {
			t.Fatal("exact numeric no-op edit broke audit/LastUpdate/binding contract")
		}
		if line, err := routeOutboundStreamExchange(t, aLong, "after-exact-noop"); err != nil || line != "EXIT-RG-A:after-exact-noop" {
			t.Fatalf("A long stream after exact numeric no-op = %q err=%v", line, err)
		}
	})
}

func TestCoreApplyRouteOutboundOnlineSameTagTargetAndAuthRejected(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeOutboundSetup(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		routeGuardAssertExits(t, env.routeGuardEnv, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
		boxBefore := corePtr.GetInstance()
		aLong := routeOutboundStreamMarker(t, env, env.clientA.UUID)
		bLong := routeOutboundStreamMarker(t, env, env.clientB.UUID)
		bobLong := routeGuardOpenBobLongStream(t, env.routeGuardEnv)

		// Same-tag target+auth edit applies hot; existing streams survive while
		// new connections use the new target.
		rowA := routeOutboundRow(t, env.db, "out-RG-001")
		targetPayload := routeOutboundEditPayload(t, rowA, func(p map[string]any) {
			p["server"] = "127.0.0.1"
			p["server_port"] = env.exitCPort
			p["username"] = "rg-user-c"
			p["password"] = "rg-pass-c"
		})
		if _, err := env.cfg.Save("outbounds", "edit", targetPayload, "", "admin", "panel.example"); err != nil {
			t.Fatalf("save-target online managed Save: %v", err)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("save-target replaced Box")
		}
		opts := routeOutboundOptionValues(t, routeOutboundRow(t, env.db, "out-RG-001"))
		if int(opts["server_port"].(float64)) != env.exitCPort || opts["username"] != "rg-user-c" || opts["password"] != "rg-pass-c" {
			t.Fatal("save-target did not persist new target/auth")
		}
		if got := routeGuardProbe(t, env.inboundPort, env.clientA.UUID, env.echoPort, "save-target-a"); got != "EXIT-RG-C" {
			t.Fatalf("A after save-target = %q, want EXIT-RG-C", got)
		}
		if line, err := routeOutboundStreamExchange(t, aLong, "a-old-stream"); err != nil || line != "EXIT-RG-A:a-old-stream" {
			t.Fatalf("A existing stream after save-target = %q err=%v", line, err)
		}
		if line, err := routeOutboundStreamExchange(t, bLong, "b-after-a-target"); err != nil || line != "EXIT-RG-B:b-after-a-target" {
			t.Fatalf("B existing stream after A target change = %q err=%v", line, err)
		}
		if line, err := routeOutboundStreamExchange(t, bobLong, "bob-after-a-target"); err != nil || line != "bob-after-a-target!" {
			t.Fatalf("Bob existing stream after A target change = %q err=%v", line, err)
		}

		// Same-tag auth edit applies hot; existing streams keep running and new
		// connections are rejected by the wrong exit credentials (no direct fallback).
		rowA = routeOutboundRow(t, env.db, "out-RG-001")
		authPayload := routeOutboundEditPayload(t, rowA, func(p map[string]any) {
			p["username"] = "changed-user"
			p["password"] = "changed-pass"
		})
		if _, err := env.cfg.Save("outbounds", "edit", authPayload, "", "admin", "panel.example"); err != nil {
			t.Fatalf("save-auth online managed Save: %v", err)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("save-auth replaced Box")
		}
		opts = routeOutboundOptionValues(t, routeOutboundRow(t, env.db, "out-RG-001"))
		if opts["username"] != "changed-user" || opts["password"] != "changed-pass" {
			t.Fatal("save-auth did not persist changed auth")
		}
		if line, err := routeOutboundTryMarker(t, env, env.clientA.UUID); err == nil && line == "EXIT-RG-C" {
			t.Fatal("new A connection succeeded with wrong exit credentials")
		}
		if line, err := routeOutboundStreamExchange(t, aLong, "a-old-stream-after-auth"); err != nil || line != "EXIT-RG-A:a-old-stream-after-auth" {
			t.Fatalf("A existing stream after auth change = %q err=%v", line, err)
		}

		// ReplaceServers target-only edit on B applies hot.
		rowB := routeOutboundRow(t, env.db, "out-RG-002")
		valsB := routeOutboundOptionValues(t, rowB)
		bServer, _ := valsB["server"].(string)
		bPort, _ := valsB["server_port"].(float64)
		bUser, _ := valsB["username"].(string)
		bPass, _ := valsB["password"].(string)
		if res, err := (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
			Tag: "out-RG-002", Server: "127.0.0.1", ServerPort: uint16(env.exitCPort), Username: "rg-user-c", Password: "rg-pass-c",
		}}); err != nil || !res.Applied {
			t.Fatalf("replace-target online managed Replace res=%+v err=%v", res, err)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("replace-target replaced Box")
		}
		if got := routeGuardProbe(t, env.inboundPort, env.clientB.UUID, env.echoPort, "replace-target-b"); got != "EXIT-RG-C" {
			t.Fatalf("B after replace-target = %q, want EXIT-RG-C", got)
		}
		optsB := routeOutboundOptionValues(t, routeOutboundRow(t, env.db, "out-RG-002"))
		if optsB["server"] != "127.0.0.1" || int(optsB["server_port"].(float64)) != env.exitCPort || optsB["username"] != "rg-user-c" || optsB["password"] != "rg-pass-c" {
			t.Fatal("replace-target did not persist B target")
		}
		if line, err := routeOutboundStreamExchange(t, bLong, "b-old-stream"); err != nil || line != "EXIT-RG-B:b-old-stream" {
			t.Fatalf("B existing stream after replace-target = %q err=%v", line, err)
		}

		// ReplaceServers auth-only edit on B applies hot and rejects new auth.
		if res, err := (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
			Tag: "out-RG-002", Server: bServer, ServerPort: uint16(bPort), Username: "changed-b", Password: "changed-b-pass",
		}}); err != nil || !res.Applied {
			t.Fatalf("replace-auth online managed Replace res=%+v err=%v", res, err)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("replace-auth replaced Box")
		}
		optsB = routeOutboundOptionValues(t, routeOutboundRow(t, env.db, "out-RG-002"))
		if optsB["server"] != bServer || int(optsB["server_port"].(float64)) != int(bPort) || optsB["username"] != "changed-b" || optsB["password"] != "changed-b-pass" {
			t.Fatal("replace-auth did not persist B auth")
		}
		if line, err := routeOutboundTryMarker(t, env, env.clientB.UUID); err == nil && line != "" {
			t.Fatalf("new B connection succeeded with wrong exit auth line=%q", line)
		}
		if line, err := routeOutboundStreamExchange(t, bLong, "b-old-stream-after-auth"); err != nil || line != "EXIT-RG-B:b-old-stream-after-auth" {
			t.Fatalf("B existing stream after auth change = %q err=%v", line, err)
		}
		if line, err := routeOutboundStreamExchange(t, bobLong, "bob-after-same-tag"); err != nil || line != "bob-after-same-tag!" {
			t.Fatalf("Bob existing stream after same-tag edits = %q err=%v", line, err)
		}
		_ = bUser
		_ = bPass
	})
}
