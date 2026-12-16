package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

type routeGuardEnv struct {
	db          *gorm.DB
	inbound     *model.Inbound
	inboundPort int
	echoPort    int
	exitAPort   int
	exitBPort   int
	hitsA       *atomic.Int32
	hitsB       *atomic.Int32
	clientA     model.Client
	clientB     model.Client
	bob         model.Client
	bobEchoPort int
	cfg         *ConfigService
}

func routeGuardHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func routeGuardSetup(t *testing.T) *routeGuardEnv {
	t.Helper()
	db, inbound, inboundPort := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
	prevApply := applyImportCore
	applyImportCore = nil
	t.Cleanup(func() { applyImportCore = prevApply })

	base := iv2BaseStoredConfig(t)
	base["route"] = map[string]any{"final": "direct"}
	data, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&ConfigService{}).Save("config", "edit", data, "", "admin", "panel.example"); err != nil {
		t.Fatalf("save base route config: %v", err)
	}

	exitAPort, hitsA := iv2StartMockSocks(t, "RG-A", "rg-user-a", "rg-pass-a")
	exitBPort, hitsB := iv2StartMockSocks(t, "RG-B", "rg-user-b", "rg-pass-b")
	echoPort := iv2StartEcho(t)
	req := iv2ImportRequest(inbound.Id, "RG",
		fmt.Sprintf("127.0.0.1:%d:rg-user-a:rg-pass-a", exitAPort),
		fmt.Sprintf("127.0.0.1:%d:rg-user-b:rg-pass-b", exitBPort),
	)
	res := importStoppedCoreStartReapply(t, &ConfigService{}, req, "route-guard-import", "panel.example")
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
	bob := saveVLESSClientMany(t, "rg-bob", "b1b1b1b1-b1b1-41b1-81b1-b1b1b1b1b111", []uint{inbound.Id})
	bobEchoPort := iv306aStartEcho(t)
	t.Cleanup(func() {
		coreApplyCommitHook = nil
		coreApplyApplyHook = nil
	})
	return &routeGuardEnv{
		db: db, inbound: inbound, inboundPort: inboundPort, echoPort: echoPort,
		exitAPort: exitAPort, exitBPort: exitBPort, hitsA: hitsA, hitsB: hitsB,
		clientA: clientA, clientB: clientB, bob: bob, bobEchoPort: bobEchoPort, cfg: &ConfigService{},
	}
}

func routeGuardProbe(t *testing.T, inboundPort int, uuid string, targetPort int, msg string) string {
	t.Helper()
	socksPort := startApplySmuxClient(t, inboundPort, uuid)
	c := iv306aOpenSocks(t, socksPort, targetPort)
	t.Cleanup(func() { _ = c.conn.Close() })
	_ = c.conn.SetDeadline(time.Now().Add(4 * time.Second))
	if _, err := c.conn.Write([]byte(msg + "\n")); err != nil {
		t.Fatalf("probe write: %v", err)
	}
	line, err := c.r.ReadString('\n')
	if err != nil {
		t.Fatalf("probe read: %v", err)
	}
	return strings.TrimRight(line, "\r\n")
}

func routeGuardIsTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func routeGuardIsNonTimeoutDisconnect(err error) bool {
	if err == nil || routeGuardIsTimeout(err) {
		return false
	}
	return errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, net.ErrClosed) ||
		strings.Contains(strings.ToLower(err.Error()), "connection reset") ||
		strings.Contains(strings.ToLower(err.Error()), "broken pipe")
}

// routeGuardCheckRejected probes a local VLESS client's SOCKS listener step by
// step. Local dial/greeting/protocol failures, deadlines and other I/O errors
// are errors (never treated as a rejected credential). Only an explicit SOCKS
// CONNECT refusal or a non-timeout disconnect after the target CONNECT attempt
// counts as rejection; any byte returned after a successful target connection
// means the old credential is still accepted.
func routeGuardCheckRejected(socksPort, targetPort int, timeout time.Duration) (bool, string, error) {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", socksPort), timeout)
	if err != nil {
		return false, "local SOCKS dial failed", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return false, "local SOCKS greeting write failed", err
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return false, "local SOCKS greeting reply failed", err
	}
	if reply[0] != 0x05 || reply[1] != 0x00 {
		return false, "local SOCKS greeting protocol error", fmt.Errorf("greeting reply=%v", reply)
	}
	req := []byte{0x05, 0x01, 0x00, 0x01, 127, 0, 0, 1, byte(targetPort >> 8), byte(targetPort)}
	if _, err := conn.Write(req); err != nil {
		return false, "target CONNECT write failed", err
	}
	head := make([]byte, 4)
	n, err := io.ReadFull(conn, head)
	if err != nil {
		if n == 0 && routeGuardIsNonTimeoutDisconnect(err) {
			return true, "non-timeout disconnect after target CONNECT: " + err.Error(), nil
		}
		return false, "target CONNECT reply failed", err
	}
	if head[0] != 0x05 {
		return false, "target CONNECT protocol error", fmt.Errorf("socks version=%d", head[0])
	}
	if head[1] != 0x00 {
		return true, fmt.Sprintf("explicit CONNECT refusal status=%d", head[1]), nil
	}
	tail := make([]byte, 6)
	if _, err := io.ReadFull(conn, tail); err != nil {
		return false, "target CONNECT reply tail failed", err
	}
	if _, err := conn.Write([]byte("route-guard-probe\n")); err != nil {
		if routeGuardIsNonTimeoutDisconnect(err) {
			return true, "non-timeout disconnect after target connect write: " + err.Error(), nil
		}
		return false, "post-connect stream write failed", err
	}
	buf := make([]byte, 1)
	n, err = conn.Read(buf)
	if n > 0 {
		return false, fmt.Sprintf("old credential returned %d byte(s) on a valid stream", n), nil
	}
	if err == nil {
		return false, "old credential read returned zero bytes without close", nil
	}
	if routeGuardIsNonTimeoutDisconnect(err) {
		return true, "non-timeout stream close after target connect: " + err.Error(), nil
	}
	return false, "post-connect stream read failed", err
}

func routeGuardRejected(t *testing.T, inboundPort int, uuid string, targetPort int) bool {
	t.Helper()
	socksPort := startApplySmuxClient(t, inboundPort, uuid)
	rejected, detail, err := routeGuardCheckRejected(socksPort, targetPort, 4*time.Second)
	if err != nil {
		t.Fatalf("old credential rejection probe failed before reaching an explicit target result: %s: %v", detail, err)
	}
	if !rejected {
		t.Fatalf("old credential was not rejected: %s", detail)
	}
	t.Logf("old credential rejection evidence after valid local SOCKS handshake and target CONNECT: %s", detail)
	return true
}

type routeGuardControl struct {
	UUID   string
	Marker string
	Label  string
}

func routeGuardAssertRejectedWithControls(t *testing.T, env *routeGuardEnv, rejectedUUID string, controls ...routeGuardControl) {
	t.Helper()
	routeGuardRejected(t, env.inboundPort, rejectedUUID, env.echoPort)
	for _, c := range controls {
		got := routeGuardProbe(t, env.inboundPort, c.UUID, env.echoPort, c.Label)
		if got != c.Marker {
			t.Fatalf("same-round control %s exited %q, want %q", c.Label, got, c.Marker)
		}
		t.Logf("same-round control %s exited %q on same inbound port/target", c.Label, got)
	}
}

func routeGuardOpenBobLongStream(t *testing.T, env *routeGuardEnv) *iv306aEchoConn {
	t.Helper()
	socksPort := startApplySmuxClient(t, env.inboundPort, env.bob.UUID)
	conn := iv306aOpenSocks(t, socksPort, env.bobEchoPort)
	t.Cleanup(func() { _ = conn.conn.Close() })
	conn.exchange(t, "bob-long-initial")
	t.Logf("established existing Bob long stream on original Box before rejected writes")
	return conn
}

func routeGuardRenameConfig(t *testing.T, raw json.RawMessage, newName string) map[string]any {
	t.Helper()
	var cfg map[string]map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse synthetic client config: %v", err)
	}
	for _, fields := range cfg {
		if _, ok := fields["name"]; ok {
			fields["name"] = newName
		} else if _, ok := fields["username"]; ok {
			fields["username"] = newName
		}
	}
	return map[string]any{"config": cfg}
}

func routeGuardRenamePayload(t *testing.T, row model.Client, newName string) []byte {
	t.Helper()
	cfg := routeGuardRenameConfig(t, row.Config, newName)
	return clientEditPayload(t, row, func(p map[string]any) {
		p["name"] = newName
		p["config"] = cfg["config"]
	})
}

func routeGuardRotatePayload(t *testing.T, row model.Client, newUUID string) []byte {
	t.Helper()
	return clientEditPayload(t, row, func(p map[string]any) {
		p["uuid"] = newUUID
		p["remark"] = "route-guard-rotated"
		p["maxConns"] = 7
		var cfg map[string]map[string]any
		if err := json.Unmarshal(row.Config, &cfg); err != nil {
			t.Fatal(err)
		}
		if vless, ok := cfg["vless"]; ok {
			vless["uuid"] = newUUID
		}
		p["config"] = cfg
	})
}

func routeGuardEnablePayload(t *testing.T, row model.Client, enable bool) []byte {
	t.Helper()
	return clientEditPayload(t, row, func(p map[string]any) {
		p["enable"] = enable
	})
}

type routeGuardSnapshot struct {
	ClientCount        int64
	ClientDigests      map[uint]string
	ClientInbounds     map[uint][]uint
	Bindings           map[uint]uint
	BindingCount       int64
	OutboundTags       []string
	OutboundDigests    map[string]string
	SubscriptionGroups int64
	SubscriptionMember []string
	Usage              map[uint][4]int64
	AuditCount         int64
	LastUpdate         int64
	ApplyVersion       uint64
	ApplyPending       int
	ApplyApplied       uint64
	ApplyStateHash     string
}

func routeGuardSnapshotNow(t *testing.T) routeGuardSnapshot {
	t.Helper()
	db := database.GetDB()
	var snap routeGuardSnapshot
	snap.ClientDigests = map[uint]string{}
	snap.ClientInbounds = map[uint][]uint{}
	snap.Bindings = map[uint]uint{}
	snap.OutboundDigests = map[string]string{}
	snap.Usage = map[uint][4]int64{}

	var clients []model.Client
	if err := db.Order("id ASC").Find(&clients).Error; err != nil {
		t.Fatal(err)
	}
	snap.ClientCount = int64(len(clients))
	for _, row := range clients {
		snap.ClientDigests[row.Id] = fmt.Sprintf("%s|%t|%d|%d|%s|%s|%s", row.Name, row.Enable, row.MaxConns, row.IPLimit, row.Remark, routeGuardHash([]byte(row.UUID)), routeGuardHash(row.Config))
		var rels []model.ClientInbound
		if err := db.Where("client_id = ?", row.Id).Order("position ASC").Find(&rels).Error; err != nil {
			t.Fatal(err)
		}
		ids := make([]uint, 0, len(rels))
		for _, rel := range rels {
			ids = append(ids, rel.InboundId)
		}
		snap.ClientInbounds[row.Id] = ids
	}
	var bindings []model.ClientEgressBinding
	if err := db.Order("client_id ASC").Find(&bindings).Error; err != nil {
		t.Fatal(err)
	}
	snap.BindingCount = int64(len(bindings))
	for _, b := range bindings {
		snap.Bindings[b.ClientId] = b.OutboundId
	}
	var outs []model.Outbound
	if err := db.Order("id ASC").Find(&outs).Error; err != nil {
		t.Fatal(err)
	}
	snap.OutboundTags = make([]string, 0, len(outs))
	for _, o := range outs {
		snap.OutboundTags = append(snap.OutboundTags, o.Tag)
		snap.OutboundDigests[o.Tag] = fmt.Sprintf("%s|%s", o.Type, routeGuardHash(o.Options))
	}
	sort.Strings(snap.OutboundTags)
	if err := db.Model(&model.SubscriptionGroup{}).Count(&snap.SubscriptionGroups).Error; err != nil {
		t.Fatal(err)
	}
	var members []model.SubscriptionMember
	if err := db.Order("client_id ASC").Find(&members).Error; err != nil {
		t.Fatal(err)
	}
	for _, m := range members {
		snap.SubscriptionMember = append(snap.SubscriptionMember, fmt.Sprintf("%d:%d:%d:%t", m.Id, m.GroupId, m.ClientId, m.Revoked))
	}
	var usages []model.ClientUsage
	if err := db.Order("client_id ASC").Find(&usages).Error; err != nil {
		t.Fatal(err)
	}
	for _, u := range usages {
		snap.Usage[u.ClientId] = [4]int64{u.TotalUp, u.TotalDown, u.BaseUp, u.BaseDown}
	}
	if err := db.Model(&model.Changes{}).Count(&snap.AuditCount).Error; err != nil {
		t.Fatal(err)
	}
	snap.LastUpdate = atomic.LoadInt64(&LastUpdate)
	state, err := loadCoreApplyStateTx(db, false)
	if err != nil {
		t.Fatal(err)
	}
	snap.ApplyVersion = state.Version
	snap.ApplyPending = len(state.Pending)
	snap.ApplyApplied = state.Applied
	stateJSON, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	snap.ApplyStateHash = routeGuardHash(stateJSON)
	return snap
}

func routeGuardRequireUnchanged(t *testing.T, label string, before, after routeGuardSnapshot) {
	t.Helper()
	if reflect.DeepEqual(before, after) {
		return
	}
	t.Errorf("%s unexpectedly changed persisted state/version/audit", label)
}

func routeGuardHasItem(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func routeGuardAssertError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("managed route write succeeded; want rejection requiring core stop/maintenance")
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "maintenance") || !strings.Contains(msg, "core") {
		t.Fatalf("rejection error lacks core/maintenance guidance: %v", err)
	}
}

func routeGuardAssertExits(t *testing.T, env *routeGuardEnv, uuidA, uuidB, uuidBob string, wantA, wantB, wantBob string) {
	t.Helper()
	if got := routeGuardProbe(t, env.inboundPort, uuidA, env.echoPort, "probe-a"); got != wantA {
		t.Errorf("managed A exit = %q, want %q", got, wantA)
	}
	if got := routeGuardProbe(t, env.inboundPort, uuidB, env.echoPort, "probe-b"); got != wantB {
		t.Errorf("managed B exit = %q, want %q", got, wantB)
	}
	if got := routeGuardProbe(t, env.inboundPort, uuidBob, env.echoPort, "probe-bob"); got != wantBob {
		t.Errorf("unbound Bob exit = %q, want %q", got, wantBob)
	}
}

func routeGuardOpenClientLongStream(t *testing.T, env *routeGuardEnv, client model.Client) *iv306aEchoConn {
	t.Helper()
	socksPort := startApplySmuxClient(t, env.inboundPort, client.UUID)
	conn := iv306aOpenSocks(t, socksPort, env.echoPort)
	t.Cleanup(func() { _ = conn.conn.Close() })
	return conn
}

func TestCoreApplyRouteGuardOnlineManagedChangesRejected(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeGuardSetup(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
		boxBefore := corePtr.GetInstance()
		bobLong := routeGuardOpenBobLongStream(t, env)
		bLong := routeGuardOpenClientLongStream(t, env, env.clientB)

		// Online managed rename through old Save applies hot.
		before := routeGuardSnapshotNow(t)
		payload := routeGuardRenamePayload(t, env.clientA, "RG-001-renamed")
		if _, err := env.cfg.Save("clients", "edit", payload, "", "admin", "panel.example"); err != nil {
			t.Fatalf("online managed rename: %v", err)
		}
		afterRename := routeGuardSnapshotNow(t)
		if afterRename.AuditCount != before.AuditCount+1 || afterRename.ApplyVersion != before.ApplyVersion+1 || afterRename.ApplyPending != 0 || afterRename.ApplyApplied != afterRename.ApplyVersion {
			t.Fatal("online managed rename apply/audit progression unexpected")
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("online managed rename replaced the running Box")
		}
		bobLong.exchange(t, "bob-long-after-rename")
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		// Array editbulk mixing a bound rename with an unbound rename applies hot.
		var batch []json.RawMessage
		batch = append(batch, json.RawMessage(routeGuardRenamePayload(t, env.clientA, "RG-001-bulk")))
		batch = append(batch, json.RawMessage(routeGuardRenamePayload(t, env.bob, "rg-bob-bulk")))
		batchJSON, err := json.Marshal(batch)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.cfg.Save("clients", "editbulk", batchJSON, "", "admin", "panel.example"); err != nil {
			t.Fatalf("mixed array editbulk managed rename: %v", err)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("mixed editbulk rename replaced the running Box")
		}
		if got := clientApplyRawLine(t, bLong, "b-long-after-bulk"); got != "EXIT-RG-B" {
			t.Fatalf("B long after bulk = %q", got)
		}
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		// Unbound online rename remains a narrow path (no route reload/guard).
		atomic.StoreInt64(&LastUpdate, 123)
		before = routeGuardSnapshotNow(t)
		var bobRow model.Client
		if err := env.db.First(&bobRow, env.bob.Id).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := env.cfg.Save("clients", "edit", routeGuardRenamePayload(t, bobRow, "rg-bob-renamed"), "", "admin", "panel.example"); err != nil {
			t.Fatalf("unbound rename should not require stop-core guard: %v", err)
		}
		after := routeGuardSnapshotNow(t)
		if after.LastUpdate == 123 || after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending != 0 || after.ApplyApplied != after.ApplyVersion {
			t.Fatalf("unbound rename apply/audit/version progression unexpected")
		}
		if !reflect.DeepEqual(before.Bindings, after.Bindings) || after.OutboundTags == nil {
			t.Fatal("unbound rename changed bindings")
		}
		if got := routeGuardProbe(t, env.inboundPort, env.bob.UUID, env.echoPort, "bob-renamed"); got != "DIRECT-ECHO" {
			t.Fatalf("unbound renamed Bob exit = %q, want DIRECT-ECHO", got)
		}

		// Bound credential/limit/remark/credential rotation stays online narrow (no reload).
		var reloads int32
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "reload_config" {
				atomic.AddInt32(&reloads, 1)
			}
			return nil
		}
		t.Cleanup(func() { coreApplyApplyHook = nil })
		atomic.StoreInt64(&LastUpdate, 123)
		before = routeGuardSnapshotNow(t)
		var boundRow model.Client
		if err := env.db.First(&boundRow, env.clientA.Id).Error; err != nil {
			t.Fatal(err)
		}
		newUUID := "d2d2d2d2-d2d2-42d2-82d2-d2d2d2d2d211"
		if _, err := env.cfg.Save("clients", "edit", routeGuardRotatePayload(t, boundRow, newUUID), "", "admin", "panel.example"); err != nil {
			t.Fatalf("bound credential rotation should stay narrow: %v", err)
		}
		after = routeGuardSnapshotNow(t)
		if reloads != 0 {
			t.Fatalf("bound credential rotation triggered reload_config count=%d", reloads)
		}
		if after.LastUpdate == 123 || after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending != 0 || after.ApplyApplied != after.ApplyVersion {
			t.Fatalf("bound credential rotation apply/audit/version progression unexpected")
		}
		if !reflect.DeepEqual(before.Bindings, after.Bindings) || !reflect.DeepEqual(before.SubscriptionMember, after.SubscriptionMember) || !reflect.DeepEqual(before.Usage, after.Usage) {
			t.Fatal("bound credential rotation changed binding/subscription/usage")
		}
		routeGuardAssertRejectedWithControls(t, env, boundRow.UUID,
			routeGuardControl{UUID: newUUID, Marker: "EXIT-RG-A", Label: "rotated-a"},
			routeGuardControl{UUID: env.clientB.UUID, Marker: "EXIT-RG-B", Label: "rotated-b"},
			routeGuardControl{UUID: env.bob.UUID, Marker: "DIRECT-ECHO", Label: "rotated-bob"},
		)
		// Enable toggle with same name/credential also stays narrow.
		if err := env.db.First(&boundRow, env.clientA.Id).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := env.cfg.Save("clients", "edit", routeGuardEnablePayload(t, boundRow, false), "", "admin", "panel.example"); err != nil {
			t.Fatalf("bound disable should stay narrow: %v", err)
		}
		routeGuardAssertRejectedWithControls(t, env, newUUID,
			routeGuardControl{UUID: env.clientB.UUID, Marker: "EXIT-RG-B", Label: "disabled-b"},
			routeGuardControl{UUID: env.bob.UUID, Marker: "DIRECT-ECHO", Label: "disabled-bob"},
		)
		if err := env.db.First(&boundRow, env.clientA.Id).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := env.cfg.Save("clients", "edit", routeGuardEnablePayload(t, boundRow, true), "", "admin", "panel.example"); err != nil {
			t.Fatalf("bound re-enable should stay narrow: %v", err)
		}
		if got := routeGuardProbe(t, env.inboundPort, newUUID, env.echoPort, "reenabled"); got != "EXIT-RG-A" {
			t.Fatalf("re-enabled bound exit = %q, want EXIT-RG-A", got)
		}
		if reloads != 0 {
			t.Fatalf("bound enable toggles triggered reload_config count=%d", reloads)
		}
		routeGuardAssertExits(t, env, newUUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		// Unbound online delete remains narrow (no route reload).
		var bobNow model.Client
		if err := env.db.Where("name = ?", "rg-bob-renamed").First(&bobNow).Error; err != nil {
			t.Fatal(err)
		}
		atomic.StoreInt64(&LastUpdate, 123)
		before = routeGuardSnapshotNow(t)
		if _, err := env.cfg.Save("clients", "del", json.RawMessage(fmt.Sprint(bobNow.Id)), "", "admin", "panel.example"); err != nil {
			t.Fatalf("unbound delete should stay narrow: %v", err)
		}
		after = routeGuardSnapshotNow(t)
		if after.LastUpdate == 123 || after.AuditCount != before.AuditCount+1 || after.ClientCount != before.ClientCount-1 || !reflect.DeepEqual(before.Bindings, after.Bindings) || after.ApplyPending != 0 || after.ApplyApplied != after.ApplyVersion {
			t.Fatal("unbound delete apply/audit/business progression unexpected")
		}
		if reloads != 0 {
			t.Fatalf("unbound delete triggered reload_config count=%d", reloads)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("unbound online delete replaced the running Box")
		}
		routeGuardAssertRejectedWithControls(t, env, bobNow.UUID,
			routeGuardControl{UUID: newUUID, Marker: "EXIT-RG-A", Label: "after-bob-delete-a"},
			routeGuardControl{UUID: env.clientB.UUID, Marker: "EXIT-RG-B", Label: "after-bob-delete-b"},
		)
	})
}

func TestCoreApplyRouteGuardOnlineManagedDeletesRejected(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeGuardSetup(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
		boxBefore := corePtr.GetInstance()
		bobLong := routeGuardOpenBobLongStream(t, env)

		before := routeGuardSnapshotNow(t)
		if _, err := env.cfg.Save("clients", "del", json.RawMessage(fmt.Sprint(env.clientA.Id)), "", "admin", "panel.example"); err != nil {
			t.Fatalf("online managed single delete: %v", err)
		}
		after := routeGuardSnapshotNow(t)
		if after.ClientCount != before.ClientCount-1 || after.BindingCount != before.BindingCount-1 || after.OutboundDigests["out-RG-001"] != "" || after.ApplyPending != 0 || after.ApplyApplied != after.ApplyVersion {
			t.Fatalf("online managed single delete progression unexpected")
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("online managed delete replaced the running Box")
		}
		bobLong.exchange(t, "bob-long-after-delete")
		routeGuardAssertRejectedWithControls(t, env, env.clientA.UUID,
			routeGuardControl{UUID: env.clientB.UUID, Marker: "EXIT-RG-B", Label: "after-del-b"},
			routeGuardControl{UUID: env.bob.UUID, Marker: "DIRECT-ECHO", Label: "after-del-bob"},
		)

		// Mixed delbulk (managed + unbound) revokes only the listed targets.
		ids, _ := json.Marshal([]uint{env.clientB.Id, env.bob.Id})
		if _, err := env.cfg.Save("clients", "delbulk", ids, "", "admin", "panel.example"); err != nil {
			t.Fatalf("online mixed delbulk: %v", err)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("online mixed delbulk replaced the running Box")
		}
		clientApplyAssertEstablishedStreamClosed(t, bobLong, "bob-long-after-bulk-delete", "mixed delbulk bob stream")
		routeGuardAssertRejectedWithControls(t, env, env.clientB.UUID)
	})
}

func TestCoreApplyRouteGuardLifecycleBusyAndRollbackRelease(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeGuardSetup(t)
		payload := routeGuardRenamePayload(t, env.clientA, "RG-001-during-lock")
		boxBefore := corePtr.GetInstance()
		bobLong := routeGuardOpenBobLongStream(t, env)

		// A route write committed while lifecycleMu is held stays pending and
		// drains hot once the lifecycle lock is free; the Box is not replaced.
		lifecycleMu.Lock()
		if _, err := env.cfg.Save("clients", "edit", payload, "", "admin", "panel.example"); err != nil {
			lifecycleMu.Unlock()
			t.Fatalf("rename while lifecycleMu occupied: %v", err)
		}
		lifecycleMu.Unlock()
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("lifecycle-busy rename replaced Box")
		}
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("drain busy rename: %v", err)
		}
		bobLong.exchange(t, "bob-long-after-busy-rename")
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		var currentA model.Client
		if err := env.db.First(&currentA, env.clientA.Id).Error; err != nil {
			t.Fatal(err)
		}
		payload = routeGuardRenamePayload(t, currentA, "RG-001-during-lock-2")

		if err := env.cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		before := routeGuardSnapshotNow(t)
		var commitHookHit, commitHookSawUnlocked bool
		injectedCommitErr := fmt.Errorf("injected route-guard commit failure")
		coreApplyCommitHook = func(tx *gorm.DB) error {
			commitHookHit = true
			if lifecycleMu.TryLock() {
				commitHookSawUnlocked = true
				lifecycleMu.Unlock()
			}
			return injectedCommitErr
		}
		_, err := env.cfg.Save("clients", "edit", payload, "", "admin", "panel.example")
		coreApplyCommitHook = nil
		if err == nil {
			t.Fatal("stopped-core managed rename committed despite commit hook failure")
		}
		if !errors.Is(err, injectedCommitErr) {
			t.Fatalf("commit hook failure did not reach caller unchanged: %v", err)
		}
		if !commitHookHit || !commitHookSawUnlocked {
			t.Fatalf("pre-commit hook evidence invalid: hit=%v sawUnlocked=%v", commitHookHit, commitHookSawUnlocked)
		}
		routeGuardRequireUnchanged(t, "commit failure rollback", before, routeGuardSnapshotNow(t))
		if !lifecycleMu.TryLock() {
			t.Fatal("lifecycle lock leaked after commit failure rollback")
		}
		lifecycleMu.Unlock()

		before = routeGuardSnapshotNow(t)
		var panicHookHit, panicHookSawUnlocked bool
		coreApplyCommitHook = func(tx *gorm.DB) error {
			panicHookHit = true
			if lifecycleMu.TryLock() {
				panicHookSawUnlocked = true
				lifecycleMu.Unlock()
			}
			panic("route guard panic test")
		}
		func() {
			defer func() {
				if recovered := recover(); recovered == nil {
					t.Fatal("expected panic from commit hook")
				}
			}()
			_, _ = env.cfg.Save("clients", "edit", payload, "", "admin", "panel.example")
		}()
		coreApplyCommitHook = nil
		if !panicHookHit || !panicHookSawUnlocked {
			t.Fatalf("panic hook evidence invalid: hit=%v sawUnlocked=%v", panicHookHit, panicHookSawUnlocked)
		}
		routeGuardRequireUnchanged(t, "panic rollback", before, routeGuardSnapshotNow(t))
		if !lifecycleMu.TryLock() {
			t.Fatal("lifecycle lock leaked after panic rollback")
		}
		lifecycleMu.Unlock()

		// Existing name conflict error remains and does not leave lock held.
		before = routeGuardSnapshotNow(t)
		conflict := routeGuardRenamePayload(t, currentA, "rg-bob")
		if _, err := env.cfg.Save("clients", "edit", conflict, "", "admin", "panel.example"); err == nil {
			t.Fatal("conflicting managed rename unexpectedly succeeded")
		}
		routeGuardRequireUnchanged(t, "name conflict rollback", before, routeGuardSnapshotNow(t))
		if !lifecycleMu.TryLock() {
			t.Fatal("lifecycle lock leaked after conflicting stopped-core save")
		}
		lifecycleMu.Unlock()

		if err := env.cfg.SetMaintenance(false); err != nil {
			t.Fatalf("maintenance off: %v", err)
		}
		boxBefore = corePtr.GetInstance()
		bobLong = routeGuardOpenBobLongStream(t, env)
		before = routeGuardSnapshotNow(t)
		lifecycleMu.Lock()
		if _, err := env.cfg.Save("clients", "del", json.RawMessage(fmt.Sprint(env.clientA.Id)), "", "admin", "panel.example"); err != nil {
			lifecycleMu.Unlock()
			t.Fatalf("delete while lifecycleMu occupied: %v", err)
		}
		lifecycleMu.Unlock()
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("drain busy delete: %v", err)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("lifecycle-busy delete replaced Box")
		}
		bobLong.exchange(t, "bob-long-after-busy-delete")
		after := routeGuardSnapshotNow(t)
		if after.ClientCount != before.ClientCount-1 || after.BindingCount != before.BindingCount-1 {
			t.Fatal("lifecycle-busy delete did not complete after drain")
		}
		routeGuardAssertRejectedWithControls(t, env, env.clientA.UUID,
			routeGuardControl{UUID: env.clientB.UUID, Marker: "EXIT-RG-B", Label: "after-busy-delete-b"},
			routeGuardControl{UUID: env.bob.UUID, Marker: "DIRECT-ECHO", Label: "after-busy-delete-bob"},
		)
	})
}

func TestCoreApplyRouteGuardStoppedMaintenanceRenameDeleteRecreate(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeGuardSetup(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		if err := env.cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		if corePtr.IsRunning() {
			t.Fatal("core still running after maintenance on")
		}
		before := routeGuardSnapshotNow(t)
		objs, err := env.cfg.Save("clients", "edit", routeGuardRenamePayload(t, env.clientA, "RG-001-maint"), "", "admin", "panel.example")
		if err != nil {
			t.Fatalf("stopped maintenance managed rename: %v", err)
		}
		if !routeGuardHasItem(objs, "outbounds") || !routeGuardHasItem(objs, "config") {
			t.Fatalf("stopped managed rename response missing outbounds/config refresh: %v", objs)
		}
		after := routeGuardSnapshotNow(t)
		if after.LastUpdate == 123 || after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending == 0 || after.ApplyApplied >= after.ApplyVersion {
			t.Fatalf("stopped managed rename audit/version/pending progression unexpected")
		}
		if !reflect.DeepEqual(before.Bindings, after.Bindings) || !reflect.DeepEqual(before.SubscriptionMember, after.SubscriptionMember) || !reflect.DeepEqual(before.Usage, after.Usage) {
			t.Fatal("stopped managed rename changed binding/subscription/usage")
		}
		if corePtr.IsRunning() {
			t.Fatal("maintenance save unexpectedly started core")
		}
		if stPending, lerr := loadCoreApplyStateTx(env.db, false); lerr != nil || len(stPending.Pending) == 0 || !stPending.Pending[len(stPending.Pending)-1].Req.ManagedRoutes {
			t.Fatalf("stopped managed rename pending missing ManagedRoutes (err=%v pending=%d)", lerr, len(stPending.Pending))
		}
		var renamed model.Client
		if err := env.db.First(&renamed, env.clientA.Id).Error; err != nil {
			t.Fatal(err)
		}
		if renamed.Name != "RG-001-maint" {
			t.Fatalf("renamed client name = %q", renamed.Name)
		}

		// Mixed array editbulk while stopped: bound rename + unbound rename in
		// one transaction must take the guard, set ReloadConfig and refresh hints.
		mixedBatch, merr := json.Marshal([]json.RawMessage{
			json.RawMessage(routeGuardRenamePayload(t, env.clientB, "RG-002-maint")),
			json.RawMessage(routeGuardRenamePayload(t, env.bob, "rg-bob-maint")),
		})
		if merr != nil {
			t.Fatal(merr)
		}
		beforeMixed := routeGuardSnapshotNow(t)
		objs, err = env.cfg.Save("clients", "editbulk", mixedBatch, "", "admin", "panel.example")
		if err != nil {
			t.Fatalf("stopped mixed editbulk managed rename: %v", err)
		}
		if !routeGuardHasItem(objs, "outbounds") || !routeGuardHasItem(objs, "config") {
			t.Fatalf("stopped mixed editbulk response missing refresh hints: %v", objs)
		}
		afterMixed := routeGuardSnapshotNow(t)
		if afterMixed.AuditCount != beforeMixed.AuditCount+1 || afterMixed.ApplyVersion != beforeMixed.ApplyVersion+1 || afterMixed.ApplyPending == 0 || !reflect.DeepEqual(beforeMixed.Bindings, afterMixed.Bindings) || !reflect.DeepEqual(beforeMixed.SubscriptionMember, afterMixed.SubscriptionMember) || !reflect.DeepEqual(beforeMixed.Usage, afterMixed.Usage) {
			t.Fatal("stopped mixed editbulk progression/binding/subscription/usage unexpected")
		}
		if stMixed, lerr := loadCoreApplyStateTx(env.db, false); lerr != nil || len(stMixed.Pending) == 0 || !stMixed.Pending[len(stMixed.Pending)-1].Req.ManagedRoutes {
			t.Fatalf("stopped mixed editbulk pending missing ManagedRoutes (err=%v pending=%d)", lerr, len(stMixed.Pending))
		}
		var renamedB model.Client
		if err := env.db.First(&renamedB, env.clientB.Id).Error; err != nil {
			t.Fatal(err)
		}
		if renamedB.Name != "RG-002-maint" {
			t.Fatalf("mixed editbulk renamed B name = %q", renamedB.Name)
		}
		var renamedBob model.Client
		if err := env.db.First(&renamedBob, env.bob.Id).Error; err != nil {
			t.Fatal(err)
		}
		if renamedBob.Name != "rg-bob-maint" {
			t.Fatalf("mixed editbulk renamed Bob name = %q", renamedBob.Name)
		}
		if err := env.cfg.SetMaintenance(false); err != nil {
			t.Fatalf("maintenance off after rename: %v", err)
		}
		if !corePtr.IsRunning() {
			t.Fatal("core not running after maintenance off")
		}
		state, err := loadCoreApplyStateTx(env.db, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Pending) != 0 || state.Applied != state.Version {
			t.Fatalf("pending not cleared after maintenance start: version=%d applied=%d pending=%d", state.Version, state.Applied, len(state.Pending))
		}
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		// Stopped maintenance delete must commit a correct ReloadConfig and cleanup.
		if err := env.cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on for delete: %v", err)
		}
		before = routeGuardSnapshotNow(t)
		objs, err = env.cfg.Save("clients", "del", json.RawMessage(fmt.Sprint(env.clientA.Id)), "", "admin", "panel.example")
		if err != nil {
			t.Fatalf("stopped maintenance managed delete: %v", err)
		}
		if !routeGuardHasItem(objs, "outbounds") || !routeGuardHasItem(objs, "config") {
			t.Fatalf("stopped managed delete response missing outbounds/config refresh: %v", objs)
		}
		after = routeGuardSnapshotNow(t)
		if after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending == 0 || after.ClientCount != before.ClientCount-1 || after.BindingCount != before.BindingCount-1 {
			t.Fatalf("stopped managed delete business/version progression unexpected")
		}
		if after.OutboundDigests["out-RG-001"] != "" || len(after.SubscriptionMember) != len(before.SubscriptionMember)-1 {
			t.Fatal("stopped managed delete did not cleanup outbound/subscription member")
		}
		for _, entry := range after.Usage {
			_ = entry
		}
		if _, ok := after.Usage[env.clientA.Id]; ok {
			t.Fatal("stopped managed delete did not cleanup client usage")
		}
		if _, ok := after.Bindings[env.clientA.Id]; ok {
			t.Fatal("stopped managed delete retained binding")
		}
		if stDel, lerr := loadCoreApplyStateTx(env.db, false); lerr != nil || len(stDel.Pending) == 0 || !stDel.Pending[len(stDel.Pending)-1].Req.ManagedRoutes {
			t.Fatalf("stopped managed delete pending missing ManagedRoutes (err=%v pending=%d)", lerr, len(stDel.Pending))
		}

		if err := env.cfg.SetMaintenance(false); err != nil {
			t.Fatalf("maintenance off after delete: %v", err)
		}
		routeGuardAssertRejectedWithControls(t, env, env.clientA.UUID,
			routeGuardControl{UUID: env.clientB.UUID, Marker: "EXIT-RG-B", Label: "after-del-b"},
			routeGuardControl{UUID: env.bob.UUID, Marker: "DIRECT-ECHO", Label: "after-del-bob"},
		)

		// Recreate same name online: new UUID is unbound, must not inherit old A exit.
		newUUID := "e3e3e3e3-e3e3-43e3-83e3-e3e3e3e3e311"
		recreate := map[string]any{
			"name": "RG-001-maint", "enable": true, "remark": "recreated", "uuid": newUUID,
			"config":   map[string]any{"vless": map[string]any{"name": "RG-001-maint", "uuid": newUUID, "flow": ""}},
			"inbounds": []uint{env.inbound.Id}, "links": []map[string]string{},
		}
		data, err := json.Marshal(recreate)
		if err != nil {
			t.Fatal(err)
		}
		atomic.StoreInt64(&LastUpdate, 123)
		before = routeGuardSnapshotNow(t)
		if _, err := env.cfg.Save("clients", "new", data, "", "admin", "panel.example"); err != nil {
			t.Fatalf("recreate same-name client online: %v", err)
		}
		after = routeGuardSnapshotNow(t)
		if after.LastUpdate == 123 || after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ClientCount != before.ClientCount+1 || !reflect.DeepEqual(before.Bindings, after.Bindings) || after.ApplyPending != 0 || after.ApplyApplied != after.ApplyVersion {
			t.Fatal("same-name recreate online progression unexpected")
		}
		routeGuardAssertRejectedWithControls(t, env, env.clientA.UUID,
			routeGuardControl{UUID: newUUID, Marker: "DIRECT-ECHO", Label: "recreated-same-name"},
			routeGuardControl{UUID: env.clientB.UUID, Marker: "EXIT-RG-B", Label: "recreate-b"},
			routeGuardControl{UUID: env.bob.UUID, Marker: "DIRECT-ECHO", Label: "recreate-bob"},
		)
	})
}

func TestCoreApplyRouteGuardStoppedNonMaintenanceAutoStarts(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeGuardSetup(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		if err := env.cfg.StopCore(); err != nil {
			t.Fatalf("StopCore: %v", err)
		}
		if corePtr.IsRunning() {
			t.Fatal("core still running after StopCore")
		}
		before := routeGuardSnapshotNow(t)
		objs, err := env.cfg.Save("clients", "edit", routeGuardRenamePayload(t, env.clientA, "RG-001-autostart"), "", "admin", "panel.example")
		if err != nil {
			t.Fatalf("stopped non-maintenance managed rename: %v", err)
		}
		if !routeGuardHasItem(objs, "outbounds") || !routeGuardHasItem(objs, "config") {
			t.Fatalf("stopped rename response missing refresh hints: %v", objs)
		}
		if !corePtr.IsRunning() {
			t.Fatal("normal stopped-core save did not auto-start core from committed snapshot")
		}
		after := routeGuardSnapshotNow(t)
		if after.LastUpdate == 123 || after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending != 0 || after.ApplyApplied != after.ApplyVersion {
			t.Fatal("stopped non-maintenance rename apply/audit/version unexpected")
		}
		if !reflect.DeepEqual(before.Bindings, after.Bindings) || !reflect.DeepEqual(before.SubscriptionMember, after.SubscriptionMember) || !reflect.DeepEqual(before.Usage, after.Usage) {
			t.Fatal("stopped non-maintenance rename changed binding/subscription/usage")
		}
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
	})
}

func TestCoreRouteWriteGuardStableStoppedConditions(t *testing.T) {
	prevCore := corePtr
	t.Cleanup(func() { corePtr = prevCore })
	corePtr = nil
	guard, err := tryAcquireCoreRouteWriteGuard()
	if err != nil {
		t.Fatalf("uninitialized nil core should be guardable when lifecycle is stable: %v", err)
	}
	if lifecycleMu.TryLock() {
		lifecycleMu.Unlock()
		guard.release()
		t.Fatal("guard did not hold lifecycleMu")
	}
	guard.release()
	if !lifecycleMu.TryLock() {
		t.Fatal("guard release did not unlock lifecycleMu")
	}
	lifecycleMu.Unlock()

	corePtr = core.NewCore()
	guard, err = tryAcquireCoreRouteWriteGuard()
	if err != nil {
		t.Fatalf("initialized but stopped core should be guardable: %v", err)
	}
	guard.release()

	corePtr = nil
	lifecycleMu.Lock()
	if _, err := tryAcquireCoreRouteWriteGuard(); err == nil {
		lifecycleMu.Unlock()
		t.Fatal("busy lifecycle lock unexpectedly allowed route guard")
	} else {
		routeGuardAssertError(t, err)
	}
	lifecycleMu.Unlock()
}

func TestCoreApplyRouteGuardRejectionProbeNegativeControls(t *testing.T) {
	// Closed local SOCKS port: dial failure must not be counted as rejection.
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := closedLn.Addr().(*net.TCPAddr).Port
	_ = closedLn.Close()
	rejected, detail, probeErr := routeGuardCheckRejected(closedPort, 12345, 300*time.Millisecond)
	if rejected || probeErr == nil {
		t.Fatalf("local dial failure must be an error, not rejection: rejected=%v detail=%q err=%v", rejected, detail, probeErr)
	}
	t.Logf("negative control local dial failure correctly rejected as probe error: %s", detail)

	// Malformed local SOCKS greeting reply: protocol error must not pass.
	protoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = protoLn.Close() })
	protoDone := make(chan struct{})
	go func() {
		defer close(protoDone)
		conn, err := protoLn.Accept()
		if err != nil {
			return
		}
		_, _ = conn.Write([]byte{0x04, 0x00})
		_ = conn.Close()
	}()
	rejected, detail, probeErr = routeGuardCheckRejected(protoLn.Addr().(*net.TCPAddr).Port, 12345, 500*time.Millisecond)
	if rejected || probeErr == nil {
		t.Fatalf("malformed local SOCKS protocol reply must be an error: rejected=%v detail=%q err=%v", rejected, detail, probeErr)
	}
	select {
	case <-protoDone:
	case <-time.After(time.Second):
		t.Fatal("protocol-error negative control server did not finish")
	}
	t.Logf("negative control local protocol error correctly rejected as probe error: %s", detail)

	// Local SOCKS listener accepts but never replies: deadline must fail the
	// probe, never look like a rejected old credential. Short bounded deadline.
	timeoutLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = timeoutLn.Close() })
	accepted := make(chan net.Conn, 1)
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		conn, err := timeoutLn.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	rejected, detail, probeErr = routeGuardCheckRejected(timeoutLn.Addr().(*net.TCPAddr).Port, 12345, 80*time.Millisecond)
	if rejected {
		t.Fatalf("local SOCKS timeout must not count as rejection: %s", detail)
	}
	if probeErr == nil || !routeGuardIsTimeout(probeErr) {
		t.Fatalf("local SOCKS timeout must return a timeout error, got detail=%q err=%v", detail, probeErr)
	}
	select {
	case conn := <-accepted:
		_ = conn.Close()
	case <-time.After(time.Second):
		t.Fatal("timeout negative control did not accept local connection")
	}
	select {
	case <-acceptDone:
	case <-time.After(time.Second):
		t.Fatal("timeout negative control server goroutine did not finish")
	}
	t.Logf("negative control local SOCKS timeout correctly rejected as probe error: detail=%s timeoutErr=%v", detail, probeErr)
}
