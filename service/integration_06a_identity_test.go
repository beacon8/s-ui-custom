package service

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

// V3 (02C 数据端 + 06A 核心采集 + 09 会话索引) cross-layer integration test.
//
// The production 05/06B wiring is intentionally NOT changed by this test:
// stable DB client ids are handed to the local real core explicitly through
// Core.SetClientIdentities (test-only seam), traffic batches are persisted in
// the test through a real database transaction using ApplyClientUsageDelta,
// and AckTrafficBatch is called only after that transaction commits. These
// manual seams prove the layers can work together; they are not presented as
// already-wired production collection.

func iv306aFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// iv306aEchoServer reads newline-framed requests and replies with the same
// text plus "!". This intentionally makes upload and download byte counts
// differ so direction accounting is checked against real asymmetric values.
func iv306aStartEcho(t *testing.T) int {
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
				reader := bufio.NewReader(conn)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					reply := strings.TrimSuffix(line, "\n") + "!\n"
					if _, err := conn.Write([]byte(reply)); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func iv306aSetupDB(t *testing.T) (*gorm.DB, *model.Inbound, int) {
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
	port := iv306aFreePort(t)
	inbound := &model.Inbound{
		Type: "vless", Tag: "iv306a-in", Enable: true,
		Addrs:   json.RawMessage(`[]`),
		OutJson: json.RawMessage(`{"server":"panel.example"}`),
		Options: json.RawMessage(fmt.Sprintf(`{"listen":"127.0.0.1","listen_port":%d}`, port)),
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	return db, inbound, port
}

func iv306aCreateVLESSClient(t *testing.T, db *gorm.DB, name, uuid string, inboundID uint) model.Client {
	t.Helper()
	payload := map[string]any{
		"name": name, "enable": true, "remark": name, "uuid": uuid,
		"config": map[string]any{
			"vless": map[string]any{"name": name, "uuid": uuid},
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
		t.Fatalf("create client %s: %v", name, err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	var row model.Client
	if err := db.Where("name = ?", name).First(&row).Error; err != nil {
		t.Fatalf("load client %s: %v", name, err)
	}
	return row
}

func iv306aIdentityMap(t *testing.T, db *gorm.DB, names ...string) map[string]uint64 {
	t.Helper()
	out := make(map[string]uint64, len(names))
	for _, name := range names {
		var row model.Client
		if err := db.Where("name = ?", name).First(&row).Error; err != nil {
			t.Fatalf("identity lookup %s: %v", name, err)
		}
		out[name] = uint64(row.Id)
	}
	return out
}

func iv306aEffectiveConfig(t *testing.T) ([]byte, map[string]any) {
	t.Helper()
	raw, err := (&ConfigService{}).GetConfig("")
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(*raw, &cfg); err != nil {
		t.Fatalf("effective config JSON: %v", err)
	}
	cfg["log"] = map[string]any{"level": "error"}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return encoded, cfg
}

func iv306aInboundJSON(t *testing.T, tag string) []byte {
	t.Helper()
	raw, err := (&ConfigService{}).GetConfig("")
	if err != nil {
		t.Fatalf("GetConfig inbound: %v", err)
	}
	var cfg struct {
		Inbounds []json.RawMessage `json:"inbounds"`
	}
	if err := json.Unmarshal(*raw, &cfg); err != nil {
		t.Fatalf("parse effective inbounds: %v", err)
	}
	for _, inbound := range cfg.Inbounds {
		var probe struct {
			Tag string `json:"tag"`
		}
		if json.Unmarshal(inbound, &probe) == nil && probe.Tag == tag {
			return inbound
		}
	}
	t.Fatalf("effective config has no inbound %q", tag)
	return nil
}

func iv306aStartClientCore(t *testing.T, serverPort int, uuid string) int {
	t.Helper()
	socksPort := iv306aFreePort(t)
	cfg := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "socks",
			"tag": "socks-in",
			"listen": "127.0.0.1",
			"listen_port": %d
		}],
		"outbounds": [{
			"type": "vless",
			"tag": "vless-out",
			"server": "127.0.0.1",
			"server_port": %d,
			"uuid": %q
		}]
	}`, socksPort, serverPort, uuid)
	client := core.NewCore()
	if err := client.Start([]byte(cfg)); err != nil {
		t.Fatalf("start vless client core: %v", err)
	}
	t.Cleanup(func() { _ = client.Stop() })
	return socksPort
}

type iv306aEchoConn struct {
	conn net.Conn
	r    *bufio.Reader
}

func iv306aOpenSocks(t *testing.T, socksPort, targetPort int) *iv306aEchoConn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", socksPort), 3*time.Second)
	if err != nil {
		t.Fatalf("dial socks client: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatalf("socks greeting: %v", err)
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil || reply[0] != 0x05 || reply[1] != 0x00 {
		t.Fatalf("socks greeting reply = %v err=%v", reply, err)
	}
	req := []byte{0x05, 0x01, 0x00, 0x01, 127, 0, 0, 1, byte(targetPort >> 8), byte(targetPort)}
	if _, err := conn.Write(req); err != nil {
		t.Fatalf("socks connect write: %v", err)
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil || head[0] != 0x05 || head[1] != 0x00 {
		t.Fatalf("socks connect reply = %v err=%v", head, err)
	}
	tail := make([]byte, 6)
	if head[3] == 0x01 {
		if _, err := io.ReadFull(conn, tail); err != nil {
			t.Fatalf("socks connect addr: %v", err)
		}
	} else {
		// Keep the fixture IPv4-only; fail clearly if the client used another shape.
		t.Fatalf("unexpected socks connect atyp %d", head[3])
	}
	_ = conn.SetDeadline(time.Time{})
	return &iv306aEchoConn{conn: conn, r: bufio.NewReader(conn)}
}

func (c *iv306aEchoConn) exchange(t *testing.T, msg string) (up, down int) {
	t.Helper()
	_ = c.conn.SetDeadline(time.Now().Add(5 * time.Second))
	defer c.conn.SetDeadline(time.Time{})
	request := msg + "\n"
	if _, err := c.conn.Write([]byte(request)); err != nil {
		t.Fatalf("echo write %q: %v", msg, err)
	}
	reply, err := c.r.ReadString('\n')
	if err != nil {
		t.Fatalf("echo read %q: %v", msg, err)
	}
	want := msg + "!\n"
	if reply != want {
		t.Fatalf("echo reply = %q, want %q", reply, want)
	}
	return len(request), len(reply)
}

func iv306aWaitSession(t *testing.T, c *core.Core, user string, clientID uint64) core.SessionInfo {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if instance := c.GetInstance(); instance != nil {
			for _, session := range instance.SessionTracker().Sessions() {
				if session.User == user && session.ClientID == clientID {
					return session
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	var seen []core.SessionInfo
	if instance := c.GetInstance(); instance != nil {
		seen = instance.SessionTracker().Sessions()
	}
	t.Fatalf("no live session user=%q clientID=%d (seen=%+v)", user, clientID, seen)
	return core.SessionInfo{}
}

func iv306aApplyBatchUsage(t *testing.T, tx *gorm.DB, batch core.TrafficBatch) {
	t.Helper()
	type total struct{ up, down int64 }
	byID := make(map[uint64]*total)
	for _, entry := range batch.Users {
		if entry.ClientID == 0 {
			continue
		}
		sum := byID[entry.ClientID]
		if sum == nil {
			sum = &total{}
			byID[entry.ClientID] = sum
		}
		sum.up += entry.Up
		sum.down += entry.Down
	}
	// TrafficBatch.SampledAt is Unix milliseconds, while client_usage.online_at
	// keeps the existing seconds unit expected by ApplyClientUsageDelta.
	onlineAt := batch.SampledAt / 1000
	ids := make([]uint64, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		sum := byID[id]
		if err := database.ApplyClientUsageDelta(tx, uint(id), sum.up, sum.down, onlineAt); err != nil {
			t.Fatalf("ApplyClientUsageDelta(%d): %v", id, err)
		}
	}
}

func iv306aCommitBatch(t *testing.T, db *gorm.DB, tracker *core.SessionTracker, batch core.TrafficBatch) {
	t.Helper()
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	iv306aApplyBatchUsage(t, tx, batch)
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if !tracker.AckTrafficBatch(batch.ID) {
		t.Fatalf("AckTrafficBatch(%d) failed after commit", batch.ID)
	}
}

func iv306aBatchUser(batch core.TrafficBatch, id uint64, name string) (core.UserTrafficDelta, bool) {
	for _, entry := range batch.Users {
		if entry.ClientID == id && entry.Name == name {
			return entry, true
		}
	}
	return core.UserTrafficDelta{}, false
}

func iv306aBatchSum(batch core.TrafficBatch, id uint64) (int64, int64) {
	var up, down int64
	for _, entry := range batch.Users {
		if entry.ClientID == id {
			up += entry.Up
			down += entry.Down
		}
	}
	return up, down
}

func iv306aBatchUnmanaged(batch core.TrafficBatch, tag string) (int64, int64) {
	var up, down int64
	for _, entry := range batch.Unmanaged {
		if entry.Tag == tag {
			up += entry.Up
			down += entry.Down
		}
	}
	return up, down
}

func iv306aUsage(t *testing.T, db *gorm.DB, id uint) (model.ClientUsage, bool) {
	t.Helper()
	usage, err := database.LoadClientUsage(db, []uint{id})
	if err != nil {
		t.Fatalf("LoadClientUsage(%d): %v", id, err)
	}
	row, ok := usage[id]
	return row, ok
}

func TestIntegrationV306AIdentityBatchAccounting(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, inboundPort := iv306aSetupDB(t)
		echoPort := iv306aStartEcho(t)

		const uuidAlice = "b831381d-6324-4d53-ad4f-8cda48b30811"
		const uuidBob = "22222222-2222-4222-8222-222222222222"
		const uuidLegacy = "33333333-3333-4333-8333-333333333333"
		const uuidAlice2 = "11111111-2222-3333-4444-555555555555"

		alice := iv306aCreateVLESSClient(t, db, "alice", uuidAlice, inbound.Id)
		bob := iv306aCreateVLESSClient(t, db, "bob", uuidBob, inbound.Id)
		legacy := iv306aCreateVLESSClient(t, db, "legacy", uuidLegacy, inbound.Id)

		cfgBytes, _ := iv306aEffectiveConfig(t)
		prevCore := corePtr
		server := core.NewCore()
		// Test-only explicit identity handoff: alice/bob get their actual DB IDs;
		// legacy is deliberately omitted so its real authenticated traffic stays
		// unmanaged (Principal.ClientID=0) even though a DB client has that name.
		server.SetClientIdentities(map[string]uint64{
			"alice": uint64(alice.Id),
			"bob":   uint64(bob.Id),
		})
		if err := server.StartWithInboundOrigins(cfgBytes, nil, nil); err != nil {
			t.Fatalf("start VLESS loopback server: %v", err)
		}
		t.Cleanup(func() {
			_ = server.Stop()
			corePtr = prevCore
		})
		corePtr = server
		tracker := server.GetInstance().SessionTracker()
		if tracker.TrafficBatchMode() {
			t.Fatal("tracker unexpectedly in batch mode before first read")
		}

		clientAlicePort := iv306aStartClientCore(t, inboundPort, uuidAlice)
		clientBobPort := iv306aStartClientCore(t, inboundPort, uuidBob)
		clientLegacyPort := iv306aStartClientCore(t, inboundPort, uuidLegacy)

		connA1 := iv306aOpenSocks(t, clientAlicePort, echoPort)
		connB1 := iv306aOpenSocks(t, clientBobPort, echoPort)
		connL1 := iv306aOpenSocks(t, clientLegacyPort, echoPort)

		up, down := connA1.exchange(t, "a1")
		if up != 3 || down != 4 {
			t.Fatalf("fixture exchange bytes = %d/%d", up, down)
		}
		connB1.exchange(t, "b1")
		connL1.exchange(t, "l1")
		iv306aWaitSession(t, server, "alice", uint64(alice.Id))
		iv306aWaitSession(t, server, "bob", uint64(bob.Id))
		iv306aWaitSession(t, server, "legacy", 0)

		// 09 read-only queries must not drain accounting counters.
		runtime := (&SessionIndexService{}).UserRuntimeSnapshot([]string{"alice", "bob"})
		if !runtime.Running || len(runtime.Users) != 2 {
			t.Fatalf("runtime snapshot = %+v", runtime)
		}
		byUser := map[string]core.UserRuntime{}
		for _, item := range runtime.Users {
			byUser[item.User] = item
		}
		if byUser["alice"].Up != 3 || byUser["alice"].Down != 4 || byUser["bob"].Up != 3 || byUser["bob"].Down != 4 {
			t.Fatalf("runtime bytes = %+v", byUser)
		}
		if _, err := (&SessionIndexService{}).UserSessions("alice", "", 10); err != nil {
			t.Fatalf("UserSessions: %v", err)
		}
		speed := tracker.UserSpeedSnapshot([]string{"alice", "bob"})
		if speed.Users["alice"].Up != 3 || speed.Users["alice"].Down != 4 {
			t.Fatalf("speed snapshot = %+v", speed.Users)
		}

		// ---- batch 1: rollback first, same pending payload reread, then commit+ack.
		batch1 := tracker.ReadTrafficBatch()
		if batch1.ID == 0 || batch1.Instance == "" {
			t.Fatalf("batch1 identity = id:%d instance:%q", batch1.ID, batch1.Instance)
		}
		if !tracker.TrafficBatchMode() {
			t.Fatal("ReadTrafficBatch did not switch tracker to batch mode")
		}
		if u, d := iv306aBatchSum(batch1, uint64(alice.Id)); u != 3 || d != 4 {
			t.Fatalf("batch1 alice = %d/%d, want 3/4", u, d)
		}
		if u, d := iv306aBatchSum(batch1, uint64(bob.Id)); u != 3 || d != 4 {
			t.Fatalf("batch1 bob = %d/%d, want 3/4", u, d)
		}
		if u, d := iv306aBatchSum(batch1, uint64(legacy.Id)); u != 0 || d != 0 {
			t.Fatalf("batch1 unmanaged legacy was charged to DB id %d: %d/%d", legacy.Id, u, d)
		}
		if u, d := iv306aBatchUnmanaged(batch1, "legacy"); u != 3 || d != 4 {
			t.Fatalf("batch1 legacy unmanaged = %d/%d, want 3/4", u, d)
		}
		pending, ok := tracker.PendingTrafficBatch()
		if !ok || !reflect.DeepEqual(pending, batch1) {
			t.Fatalf("pending batch differs immediately: pending=%+v batch=%+v", pending, batch1)
		}

		// Deliberate rollback must leave DB untouched and the batch unacknowledged.
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		iv306aApplyBatchUsage(t, tx, batch1)
		if err := tx.Rollback().Error; err != nil {
			t.Fatal(err)
		}
		for _, id := range []uint{alice.Id, bob.Id, legacy.Id} {
			row, exists := iv306aUsage(t, db, id)
			if exists && (row.TotalUp != 0 || row.TotalDown != 0) {
				t.Fatalf("rolled-back batch changed DB usage for %d: %+v", id, row)
			}
		}
		pending, ok = tracker.PendingTrafficBatch()
		if !ok || !reflect.DeepEqual(pending, batch1) {
			t.Fatalf("rolled-back batch was acked or changed: pending=%+v batch=%+v", pending, batch1)
		}
		reread := tracker.ReadTrafficBatch()
		if reread.ID != batch1.ID || reread.Instance != batch1.Instance || !reflect.DeepEqual(reread, batch1) {
			t.Fatalf("pending payload changed on reread:\nfirst=%+v\nagain=%+v", batch1, reread)
		}

		iv306aCommitBatch(t, db, tracker, batch1)
		if row, _ := iv306aUsage(t, db, alice.Id); row.TotalUp != 3 || row.TotalDown != 4 || row.BaseUp != 0 {
			t.Fatalf("batch1 committed alice usage = %+v", row)
		}
		if row, _ := iv306aUsage(t, db, bob.Id); row.TotalUp != 3 || row.TotalDown != 4 {
			t.Fatalf("batch1 committed bob usage = %+v", row)
		}
		if row, exists := iv306aUsage(t, db, legacy.Id); exists && (row.TotalUp != 0 || row.TotalDown != 0) {
			t.Fatalf("unmanaged traffic was billed to legacy DB client: %+v", row)
		}
		if _, ok := tracker.PendingTrafficBatch(); ok {
			t.Fatal("batch1 still pending after ack")
		}

		// ---- rename keeps the stable DB id; old session keeps captured old name.
		var rawAlice model.Client
		if err := db.First(&rawAlice, alice.Id).Error; err != nil {
			t.Fatal(err)
		}
		renamePayload := map[string]any{
			"id": rawAlice.Id, "name": "alice-renamed", "enable": true, "remark": rawAlice.Remark,
			"uuid": rawAlice.UUID, "config": json.RawMessage(rawAlice.Config),
			"inbounds": []uint{inbound.Id}, "links": []map[string]string{},
		}
		renameData, _ := json.Marshal(renamePayload)
		tx = db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if _, err := (&ClientService{}).Save(tx, "edit", renameData, "panel.example"); err != nil {
			tx.Rollback()
			t.Fatalf("rename alice: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		renamed := iv306aIdentityMap(t, db, "alice-renamed", "bob")
		if renamed["alice-renamed"] != uint64(alice.Id) {
			t.Fatalf("rename changed stable id: %d -> %d", alice.Id, renamed["alice-renamed"])
		}
		server.SetClientIdentities(renamed)
		if handled, err := server.UpdateInboundUsers(iv306aInboundJSON(t, inbound.Tag)); err != nil || !handled {
			t.Fatalf("apply renamed inbound users: handled=%v err=%v", handled, err)
		}

		connA1.exchange(t, "a2") // old session still captured alice / id A
		connA2 := iv306aOpenSocks(t, clientAlicePort, echoPort)
		connA2.exchange(t, "a3") // new session captured alice-renamed / id A
		iv306aWaitSession(t, server, "alice-renamed", uint64(alice.Id))

		batch2 := tracker.ReadTrafficBatch()
		if batch2.ID == batch1.ID {
			t.Fatal("batch2 reused acknowledged batch id")
		}
		oldNameEntry, okOld := iv306aBatchUser(batch2, uint64(alice.Id), "alice")
		newNameEntry, okNew := iv306aBatchUser(batch2, uint64(alice.Id), "alice-renamed")
		if !okOld || oldNameEntry.Up != 3 || oldNameEntry.Down != 4 {
			t.Fatalf("batch2 old-name entry = %+v ok=%v", oldNameEntry, okOld)
		}
		if !okNew || newNameEntry.Up != 3 || newNameEntry.Down != 4 {
			t.Fatalf("batch2 renamed entry = %+v ok=%v", newNameEntry, okNew)
		}
		if u, d := iv306aBatchSum(batch2, uint64(alice.Id)); u != 6 || d != 8 {
			t.Fatalf("batch2 alice total = %d/%d, want 6/8 across both names", u, d)
		}
		iv306aCommitBatch(t, db, tracker, batch2)
		if row, _ := iv306aUsage(t, db, alice.Id); row.TotalUp != 9 || row.TotalDown != 12 {
			t.Fatalf("renamed client usage = %+v, want total 9/12 under same ID", row)
		}
		adminRenamed, err := (&ClientService{}).Get(fmt.Sprint(alice.Id))
		if err != nil || len(*adminRenamed) != 1 || (*adminRenamed)[0].Name != "alice-renamed" || (*adminRenamed)[0].Up != 9 || (*adminRenamed)[0].Down != 12 {
			t.Fatalf("admin projection after rename = %+v err=%v", adminRenamed, err)
		}

		// ---- delete id A, recreate same name with new id A2. Old sessions keep A.
		tx = db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if _, _, err := (&ClientService{}).DeleteClients(tx, []uint{alice.Id}); err != nil {
			tx.Rollback()
			t.Fatalf("delete alice: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		if _, exists := iv306aUsage(t, db, alice.Id); exists {
			t.Fatalf("deleted client %d left usage row", alice.Id)
		}
		alice2 := iv306aCreateVLESSClient(t, db, "alice-renamed", uuidAlice2, inbound.Id)
		if alice2.Id == alice.Id {
			t.Fatalf("same-name recreate reused id %d", alice.Id)
		}
		recreatedMap := iv306aIdentityMap(t, db, "alice-renamed", "bob")
		if recreatedMap["alice-renamed"] != uint64(alice2.Id) {
			t.Fatalf("recreated identity map = %+v", recreatedMap)
		}
		server.SetClientIdentities(recreatedMap)
		if handled, err := server.UpdateInboundUsers(iv306aInboundJSON(t, inbound.Tag)); err != nil || !handled {
			t.Fatalf("apply recreated inbound users: handled=%v err=%v", handled, err)
		}

		clientAlice2Port := iv306aStartClientCore(t, inboundPort, uuidAlice2)
		connA3 := iv306aOpenSocks(t, clientAlice2Port, echoPort)
		connA3.exchange(t, "n1") // new identity A2, name alice-renamed
		iv306aWaitSession(t, server, "alice-renamed", uint64(alice2.Id))

		// Panel read for current name must show only A2, excluding old A sessions
		// that captured the same display name alice-renamed.
		runtime = (&SessionIndexService{}).UserRuntimeSnapshot([]string{"alice-renamed"})
		if len(runtime.Users) != 1 || runtime.Users[0].Up != 3 || runtime.Users[0].Down != 4 {
			t.Fatalf("post-recreate panel runtime = %+v, want only new id %d 3/4", runtime.Users, alice2.Id)
		}

		// Old sessions (id A) still send bytes; new session (A2) sends; unmanaged
		// legacy keeps sending; bob continues unaffected.
		connA1.exchange(t, "o1") // captured A / alice
		connA2.exchange(t, "o2") // captured A / alice-renamed
		connA3.exchange(t, "n2") // captured A2 / alice-renamed
		connB1.exchange(t, "b2")
		connL1.exchange(t, "l2")

		batch3 := tracker.ReadTrafficBatch()
		if u, d := iv306aBatchSum(batch3, uint64(alice.Id)); u != 6 || d != 8 {
			t.Fatalf("batch3 deleted old id A = %d/%d, want 6/8", u, d)
		}
		if u, d := iv306aBatchSum(batch3, uint64(alice2.Id)); u != 6 || d != 8 {
			// A2 has n1 from before batch3 read (3/4) plus n2 (3/4).
			t.Fatalf("batch3 recreated id A2 = %d/%d, want 6/8", u, d)
		}
		if entry, ok := iv306aBatchUser(batch3, uint64(alice2.Id), "alice"); ok && (entry.Up != 0 || entry.Down != 0) {
			t.Fatalf("A2 inherited old-name traffic: %+v", entry)
		}
		if u, d := iv306aBatchSum(batch3, uint64(bob.Id)); u != 3 || d != 4 {
			t.Fatalf("batch3 bob = %d/%d, want 3/4", u, d)
		}
		if u, d := iv306aBatchUnmanaged(batch3, "legacy"); u != 3 || d != 4 {
			t.Fatalf("batch3 unmanaged legacy = %d/%d, want 3/4", u, d)
		}
		if u, d := iv306aBatchSum(batch3, uint64(legacy.Id)); u != 0 || d != 0 {
			t.Fatalf("batch3 billed unmanaged legacy to DB id: %d/%d", u, d)
		}

		// Traffic arriving while batch3 is pending stays out of this batch and
		// must not be swallowed by duplicate/stale ack.
		connA3.exchange(t, "p1") // A2 -> next batch
		connA2.exchange(t, "p2") // deleted A -> next batch
		reread3 := tracker.ReadTrafficBatch()
		if reread3.ID != batch3.ID || reread3.Instance != batch3.Instance || !reflect.DeepEqual(reread3, batch3) {
			t.Fatalf("pending batch3 changed after new bytes arrived:\nfirst=%+v\nagain=%+v", batch3, reread3)
		}
		iv306aCommitBatch(t, db, tracker, batch3)
		if tracker.AckTrafficBatch(batch3.ID) {
			t.Fatal("duplicate acknowledgement of batch3 returned true")
		}
		// Deleted A must have no orphan usage row, and A2 gets only its own bytes.
		if _, exists := iv306aUsage(t, db, alice.Id); exists {
			t.Fatalf("deleted id %d gained orphan usage row after batch3", alice.Id)
		}
		if row, _ := iv306aUsage(t, db, alice2.Id); row.TotalUp != 6 || row.TotalDown != 8 {
			t.Fatalf("A2 usage after batch3 = %+v, want 6/8 (its own traffic only)", row)
		}
		if row, _ := iv306aUsage(t, db, bob.Id); row.TotalUp != 6 || row.TotalDown != 8 {
			t.Fatalf("bob usage after batch3 = %+v, want 6/8", row)
		}
		if row, exists := iv306aUsage(t, db, legacy.Id); !exists || row.TotalUp != 0 || row.TotalDown != 0 {
			t.Fatalf("legacy DB client was credited by name: exists=%v row=%+v", exists, row)
		}

		// Once in batch mode, GetStats returns empty and consumes nothing: the
		// bytes that arrived after batch3 must appear in batch4 exactly once.
		if rows := *tracker.GetStats(); len(rows) != 0 {
			t.Fatalf("GetStats consumed or returned rows in batch mode: %+v", rows)
		}
		batch4 := tracker.ReadTrafficBatch()
		if batch4.ID == batch3.ID || batch4.Instance != batch3.Instance {
			t.Fatalf("batch4 identity = id:%d instance:%q (batch3 id=%d instance=%q)", batch4.ID, batch4.Instance, batch3.ID, batch3.Instance)
		}
		if u, d := iv306aBatchSum(batch4, uint64(alice2.Id)); u != 3 || d != 4 {
			t.Fatalf("batch4 A2 new bytes = %d/%d, want 3/4 (p1)", u, d)
		}
		if u, d := iv306aBatchSum(batch4, uint64(alice.Id)); u != 3 || d != 4 {
			t.Fatalf("batch4 deleted A old-session bytes = %d/%d, want 3/4 (p2)", u, d)
		}
		if u, d := iv306aBatchSum(batch4, uint64(bob.Id)); u != 0 || d != 0 {
			t.Fatalf("batch4 bob swallowed old bytes: %d/%d", u, d)
		}
		if u, d := iv306aBatchSum(batch4, uint64(alice2.Id)); u == 6 {
			t.Fatalf("batch4 re-delivered old bytes: %d/%d", u, d)
		}
		iv306aCommitBatch(t, db, tracker, batch4)
		if row, _ := iv306aUsage(t, db, alice2.Id); row.TotalUp != 9 || row.TotalDown != 12 {
			t.Fatalf("A2 usage after batch4 = %+v, want total 9/12", row)
		}
		if _, exists := iv306aUsage(t, db, alice.Id); exists {
			t.Fatalf("deleted id %d gained orphan usage row after batch4", alice.Id)
		}
		// No orphan rows anywhere: every client_usage row belongs to a live client.
		var orphanCount int64
		if err := db.Table("client_usage AS cu").
			Joins("LEFT JOIN clients AS c ON c.id = cu.client_id").
			Where("c.id IS NULL").Count(&orphanCount).Error; err != nil {
			t.Fatal(err)
		}
		if orphanCount != 0 {
			t.Fatalf("orphan client_usage rows = %d", orphanCount)
		}
		// Legacy column projection must stay untouched; admin reads come from client_usage.
		for _, id := range []uint{alice2.Id, bob.Id, legacy.Id} {
			var raw model.Client
			if err := db.First(&raw, id).Error; err != nil {
				t.Fatal(err)
			}
			if raw.Up != 0 || raw.Down != 0 || raw.TotalUp != 0 || raw.TotalDown != 0 {
				t.Fatalf("legacy usage columns written for %d: up=%d down=%d total=%d/%d", id, raw.Up, raw.Down, raw.TotalUp, raw.TotalDown)
			}
		}
		var oldNameCount int64
		db.Model(&model.Client{}).Where("name = ?", "alice").Count(&oldNameCount)
		if oldNameCount != 0 {
			t.Fatalf("old display name alice still has %d client rows", oldNameCount)
		}
	})
}

// TestIntegrationV306ALegacySaveStatsIndependentTracker verifies that the
// legacy SaveStats/GetStats consumer remains compatible on a separate tracker
// and that switching that tracker to the batch consumer never double-consumes
// the same window.
func TestIntegrationV306ALegacySaveStatsIndependentTracker(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, inboundPort := iv306aSetupDB(t)
		echoPort := iv306aStartEcho(t)
		const uuidLegacy = "44444444-4444-4444-8444-444444444444"
		client := iv306aCreateVLESSClient(t, db, "legacy-save", uuidLegacy, inbound.Id)

		cfgBytes, _ := iv306aEffectiveConfig(t)
		origins := iv306aUsageOrigins(t, db)
		prevCore := corePtr
		legacyServer := core.NewCore()
		legacyServer.SetClientIdentities(map[string]uint64{"legacy-save": uint64(client.Id)})
		if err := legacyServer.StartWithInboundOrigins(cfgBytes, nil, origins); err != nil {
			t.Fatalf("start independent legacy tracker core: %v", err)
		}
		statsMu.Lock()
		pendingStats = nil
		pendingUsage = nil
		onlineResources = &onlines{}
		statsMu.Unlock()
		prevCommit := statsCommit
		t.Cleanup(func() {
			_ = legacyServer.Stop()
			corePtr = prevCore
			statsCommit = prevCommit
			statsMu.Lock()
			pendingStats = nil
			pendingUsage = nil
			statsMu.Unlock()
		})
		corePtr = legacyServer
		tracker := legacyServer.GetInstance().SessionTracker()
		if tracker.TrafficBatchMode() {
			t.Fatal("independent tracker unexpectedly in batch mode")
		}
		clientPort := iv306aStartClientCore(t, inboundPort, uuidLegacy)
		conn := iv306aOpenSocks(t, clientPort, echoPort)
		conn.exchange(t, "s1")
		iv306aWaitSession(t, legacyServer, "legacy-save", uint64(client.Id))

		// Legacy SaveStats drains GetStats and persists usage by stable id.
		if err := (&StatsService{}).SaveStats(false, 60); err != nil {
			t.Fatalf("legacy SaveStats first call: %v", err)
		}
		if row, _ := iv306aUsage(t, db, client.Id); row.TotalUp != 3 || row.TotalDown != 4 {
			t.Fatalf("legacy SaveStats usage = %+v, want 3/4", row)
		}
		if tracker.TrafficBatchMode() {
			t.Fatal("legacy SaveStats switched tracker into batch mode")
		}
		// Second legacy SaveStats with no new traffic is empty/idempotent.
		if err := (&StatsService{}).SaveStats(false, 60); err != nil {
			t.Fatalf("legacy SaveStats second call: %v", err)
		}
		if row, _ := iv306aUsage(t, db, client.Id); row.TotalUp != 3 || row.TotalDown != 4 {
			t.Fatalf("empty legacy SaveStats changed usage: %+v", row)
		}

		// New bytes after the legacy drain: switching to ReadTrafficBatch must
		// return only these new bytes, not re-deliver the consumed window.
		conn.exchange(t, "s2")
		batch := tracker.ReadTrafficBatch()
		if !tracker.TrafficBatchMode() {
			t.Fatal("ReadTrafficBatch did not switch independent tracker to batch mode")
		}
		if u, d := iv306aBatchSum(batch, uint64(client.Id)); u != 3 || d != 4 {
			t.Fatalf("batch after legacy drain = %d/%d, want only new 3/4", u, d)
		}
		// Legacy GetStats/SaveStats must now be a no-op and must not consume the
		// pending batch or new bytes.
		pending, ok := tracker.PendingTrafficBatch()
		if !ok || !reflect.DeepEqual(pending, batch) {
			t.Fatalf("pending batch before legacy call = %+v ok=%v", pending, ok)
		}
		if err := (&StatsService{}).SaveStats(false, 60); err != nil {
			t.Fatalf("SaveStats in batch mode: %v", err)
		}
		if rows := *tracker.GetStats(); len(rows) != 0 {
			t.Fatalf("GetStats in batch mode returned rows: %+v", rows)
		}
		pending, ok = tracker.PendingTrafficBatch()
		if !ok || !reflect.DeepEqual(pending, batch) {
			t.Fatalf("legacy call consumed pending batch: pending=%+v ok=%v batch=%+v", pending, ok, batch)
		}
		if row, _ := iv306aUsage(t, db, client.Id); row.TotalUp != 3 || row.TotalDown != 4 {
			t.Fatalf("legacy call in batch mode changed usage: %+v", row)
		}
		iv306aCommitBatch(t, db, tracker, batch)
		if row, _ := iv306aUsage(t, db, client.Id); row.TotalUp != 6 || row.TotalDown != 8 {
			t.Fatalf("usage after batch commit = %+v, want 6/8", row)
		}
		// One more legacy call then new traffic: still no double consumption.
		if err := (&StatsService{}).SaveStats(false, 60); err != nil {
			t.Fatal(err)
		}
		conn.exchange(t, "s3")
		batch2 := tracker.ReadTrafficBatch()
		if u, d := iv306aBatchSum(batch2, uint64(client.Id)); u != 3 || d != 4 {
			t.Fatalf("batch2 after batch mode legacy calls = %d/%d, want 3/4", u, d)
		}
		iv306aCommitBatch(t, db, tracker, batch2)
		if row, _ := iv306aUsage(t, db, client.Id); row.TotalUp != 9 || row.TotalDown != 12 {
			t.Fatalf("final usage = %+v, want 9/12", row)
		}
	})
}
