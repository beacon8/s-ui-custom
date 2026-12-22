package service

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"

	"github.com/hashicorp/yamux"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func openNodeTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "nodes.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&model.ManagedNode{}); err != nil {
		t.Fatalf("migrate managed_nodes: %v", err)
	}
	sqlDB, _ := db.DB()
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func TestParseEgressIPAndMockProbe(t *testing.T) {
	if got := ParseEgressIP([]byte("203.0.113.42\n"), false); got != "203.0.113.42" {
		t.Fatalf("valid ipv4 got %q", got)
	}
	if got := ParseEgressIP([]byte("<html>error</html>"), false); got != "" {
		t.Fatalf("html must be rejected, got %q", got)
	}
	if got := ParseEgressIP([]byte("2001:db8::1"), false); got != "" {
		t.Fatalf("ipv6 must be rejected for ipv4 probe, got %q", got)
	}
	if got := ParseEgressIP([]byte("2001:db8::1\n"), true); got != "2001:db8::1" {
		t.Fatalf("valid ipv6 got %q", got)
	}
	if got := ParseEgressIP([]byte("1.2.3.4"), true); got != "" {
		t.Fatalf("ipv4 must be rejected for ipv6 probe, got %q", got)
	}

	// Mock IPv4 echo server + garbage HTML fallback server.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html>502 Bad Gateway</html>"))
	}))
	defer badSrv.Close()
	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("198.51.100.77\n"))
	}))
	defer goodSrv.Close()

	c := NewNodeCollector(CollectorConfig{
		EgressV4URLs:  []string{badSrv.URL, goodSrv.URL},
		EgressV6URLs:  nil,
		EgressTimeout: 2 * time.Second,
	})
	v4, _ := c.ProbeEgressNow(context.Background())
	if v4 != "198.51.100.77" {
		t.Fatalf("ProbeEgressNow v4 = %q, want 198.51.100.77", v4)
	}
}

func TestVirtualInterfaceFilter(t *testing.T) {
	for _, virt := range []string{"lo", "lo0", "docker0", "vethabc123", "br-1234", "virbr0", "tun0", "tap1", "wg0", "tailscale0", "utun3", "awdl0", "llw0", "bridge0"} {
		if !isVirtualInterface(virt) {
			t.Errorf("%q should be treated as virtual", virt)
		}
	}
	for _, phys := range []string{"eth0", "ens3", "enp0s3", "en0", "wlan0"} {
		if isVirtualInterface(phys) {
			t.Errorf("%q should NOT be treated as virtual", phys)
		}
	}
}

func TestAgentHandshakeVerificationAndReplay(t *testing.T) {
	reg := NewNodeRegistry()
	rawSecret := "super-secret-value"
	hash := DeriveAgentKey(rawSecret)
	if hash == rawSecret || len(hash) != 64 {
		t.Fatalf("unexpected derived key: %q", hash)
	}
	now := time.Unix(1700001000, 0)
	ts := "1700001000"
	sig := SignAgentHandshake(hash, "nd_test", ts, "nonce1", "panel")

	if err := reg.VerifyAgentHandshake(hash, "nd_test", ts, "nonce1", "panel", sig, now); err != nil {
		t.Fatalf("valid handshake rejected: %v", err)
	}
	// Replay same nonce.
	if err := reg.VerifyAgentHandshake(hash, "nd_test", ts, "nonce1", "panel", sig, now); !errors.Is(err, ErrHandshakeReplay) {
		t.Fatalf("expected ErrHandshakeReplay, got %v", err)
	}
	// Wrong signature.
	if err := reg.VerifyAgentHandshake(hash, "nd_test", ts, "nonce2", "panel", "deadbeef", now); !errors.Is(err, ErrHandshakeSig) {
		t.Fatalf("expected ErrHandshakeSig, got %v", err)
	}
	// Expired timestamp (>120s skew).
	oldTS := "1700000800"
	oldSig := SignAgentHandshake(hash, "nd_test", oldTS, "nonce3", "panel")
	if err := reg.VerifyAgentHandshake(hash, "nd_test", oldTS, "nonce3", "panel", oldSig, now); !errors.Is(err, ErrHandshakeSkew) {
		t.Fatalf("expected ErrHandshakeSkew, got %v", err)
	}
}

func TestNodeRegistryRingBufferAndSessionPointerGuard(t *testing.T) {
	reg := NewNodeRegistry()
	for i := 0; i < 400; i++ {
		reg.RecordSnapshot("nd_ring", NodeMetricsSnapshot{
			Timestamp:  int64(1000 + i*10),
			CpuPercent: float64(i % 100),
			MemUsed:    500,
			MemTotal:   1000,
			NetUpBps:   uint64(i),
			NetDownBps: uint64(i * 2),
		}, true)
	}
	hist := reg.History("nd_ring")
	if len(hist) != NodeRingCapacity {
		t.Fatalf("history len = %d, want %d", len(hist), NodeRingCapacity)
	}
	if hist[0].Timestamp != int64(1000+40*10) || hist[len(hist)-1].Timestamp != int64(1000+399*10) {
		t.Fatalf("history bounds wrong: first=%d last=%d", hist[0].Timestamp, hist[len(hist)-1].Timestamp)
	}
	// Duplicate within <10s is ignored.
	reg.RecordSnapshot("nd_ring", NodeMetricsSnapshot{Timestamp: hist[len(hist)-1].Timestamp + 5}, true)
	if len(reg.History("nd_ring")) != NodeRingCapacity {
		t.Fatal("expected <10s sample to be throttled")
	}

	// Stale session cleanup must not mark a newer session offline.
	c1a, c1b := net.Pipe()
	c2a, c2b := net.Pipe()
	defer c1b.Close()
	defer c2b.Close()
	s1, err := yamux.Client(c1a, NewNodeYamuxConfig())
	if err != nil {
		t.Fatal(err)
	}
	s2, err := yamux.Client(c2a, NewNodeYamuxConfig())
	if err != nil {
		t.Fatal(err)
	}
	cleanup1 := reg.RegisterAgentSession("nd_guard", "panel", s1, nil)
	_ = reg.RegisterAgentSession("nd_guard", "panel", s2, nil)
	cleanup1()
	if !reg.GetState("nd_guard").Online {
		t.Fatal("stale session cleanup incorrectly marked node offline")
	}
	reg.MarkOffline("nd_guard", s2)
	if reg.GetState("nd_guard").Online {
		t.Fatal("current session MarkOffline failed to mark node offline")
	}
}

func TestNodeServiceCRUDAndRotateSecret(t *testing.T) {
	db := openNodeTestDB(t)
	reg := NewNodeRegistry()
	svc := &NodeService{DB: db, Registry: reg}

	created, err := svc.CreateNode(NodeCreateRequest{
		Name:        "JP-Edge",
		GroupName:   "Asia",
		Region:      "JP",
		ConnectMode: model.NodeConnectAgent,
		Capability:  model.NodeCapabilityPanel,
	}, "https://hub.example.com:2095/app")
	if err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	if created.Secret == "" || created.InstallCommands == nil || !strings.Contains(created.InstallCommands.Monitor, created.Secret) {
		t.Fatalf("expected one-time secret and install commands, got %+v", created)
	}
	// Ensure JSON serialization never leaks secretHash.
	rawJSON, _ := json.Marshal(created.Node)
	if strings.Contains(string(rawJSON), created.Secret) || strings.Contains(string(rawJSON), created.Node.SecretHash) {
		t.Fatalf("node JSON leaked secret material: %s", string(rawJSON))
	}

	rotated, err := svc.RotateSecret(created.Node.Id, "https://hub.example.com:2095/app")
	if err != nil {
		t.Fatalf("RotateSecret: %v", err)
	}
	if rotated.Secret == "" || rotated.Secret == created.Secret {
		t.Fatalf("RotateSecret did not produce a new secret")
	}

	newName := "JP-Edge-2"
	updated, err := svc.UpdateNode(created.Node.Id, NodeUpdateRequest{Name: &newName})
	if err != nil || updated.Name != "JP-Edge-2" {
		t.Fatalf("UpdateNode: %+v err=%v", updated, err)
	}

	if err := svc.DeleteNode(created.Node.Id); err != nil {
		t.Fatalf("DeleteNode: %v", err)
	}
	list, err := svc.ListNodes()
	if err != nil || len(list.Nodes) != 0 {
		t.Fatalf("expected 0 nodes after delete, got %d err=%v", len(list.Nodes), err)
	}
}
