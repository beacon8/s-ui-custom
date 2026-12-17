package service

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
	anytlsClient "github.com/anytls/sing-anytls"
	sbLog "github.com/sagernet/sing-box/log"
	shadowtlsClient "github.com/sagernet/sing-shadowtls"
	M "github.com/sagernet/sing/common/metadata"
	"gorm.io/gorm"
)

type threePair [2]int64

func (p threePair) add(other threePair) threePair { return threePair{p[0] + other[0], p[1] + other[1]} }

type threeLedger struct {
	usage   map[uint]threePair
	history map[historyKey260]threePair
	rows    int
}

func readThreeLedger(t *testing.T, db *gorm.DB) threeLedger {
	t.Helper()
	var usageRows []model.ClientUsage
	if err := db.Find(&usageRows).Error; err != nil {
		t.Fatal(err)
	}
	var historyRows []model.Stats
	if err := db.Find(&historyRows).Error; err != nil {
		t.Fatal(err)
	}
	out := threeLedger{usage: map[uint]threePair{}, history: map[historyKey260]threePair{}, rows: len(historyRows)}
	for _, row := range usageRows {
		out.usage[row.ClientId] = threePair{row.TotalUp, row.TotalDown}
	}
	for _, row := range historyRows {
		key := historyKey260{row.Resource, row.Tag}
		pair := out.history[key]
		if row.Direction {
			pair[0] += row.Traffic
		} else {
			pair[1] += row.Traffic
		}
		out.history[key] = pair
	}
	return out
}

func threeCert(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "three-usage-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}

func threeShadowTLSHandshakeServer(t *testing.T, certPEM, keyPEM string) int {
	t.Helper()
	cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp4", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		MaxVersion:   tls.VersionTLS13,
	})
	if err != nil {
		t.Fatal(err)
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
				buf := make([]byte, 4096)
				for {
					if _, err := conn.Read(buf); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func threeCred(protocol, name, password string) map[string]any {
	if protocol == "naive" {
		return map[string]any{"username": name, "password": password}
	}
	return map[string]any{"name": name, "password": password}
}

type threeTunnel struct {
	conn    net.Conn
	reader  *bufio.Reader
	cleanup func()
}

func (c *threeTunnel) exchange(t *testing.T, msg string) (up, down int) {
	t.Helper()
	_ = c.conn.SetDeadline(time.Now().Add(5 * time.Second))
	defer c.conn.SetDeadline(time.Time{})
	request := msg + "\n"
	if _, err := io.WriteString(c.conn, request); err != nil {
		t.Fatalf("three tunnel write %q: %v", msg, err)
	}
	reply, err := c.reader.ReadString('\n')
	if err != nil {
		t.Fatalf("three tunnel read %q: %v", msg, err)
	}
	want := msg + "!\n"
	if reply != want {
		t.Fatalf("three tunnel reply = %q, want %q", reply, want)
	}
	return len(request), len(reply)
}

func (c *threeTunnel) close() {
	if c.conn != nil {
		_ = c.conn.Close()
	}
	if c.cleanup != nil {
		c.cleanup()
		c.cleanup = nil
	}
}

type threeBufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *threeBufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// threeNaiveConn mirrors the Naive framing of the first eight writes/reads.
// Each framed write carries a 2-byte length plus a 1-byte padding size; the
// tracker sits below this layer and therefore counts payload bytes only.
type threeNaiveConn struct {
	net.Conn
	readPadding      int
	writePadding     int
	readRemaining    int
	paddingRemaining int
}

func (c *threeNaiveConn) Read(p []byte) (int, error) {
	if c.readRemaining > 0 {
		if len(p) > c.readRemaining {
			p = p[:c.readRemaining]
		}
		n, err := c.Conn.Read(p)
		if err != nil {
			return n, err
		}
		c.readRemaining -= n
		return n, nil
	}
	if c.paddingRemaining > 0 {
		if _, err := io.CopyN(io.Discard, c.Conn, int64(c.paddingRemaining)); err != nil {
			return 0, err
		}
		c.paddingRemaining = 0
	}
	if c.readPadding < 8 {
		var header [3]byte
		if _, err := io.ReadFull(c.Conn, header[:]); err != nil {
			return 0, err
		}
		originalDataSize := int(binary.BigEndian.Uint16(header[:2]))
		paddingSize := int(header[2])
		if len(p) > originalDataSize {
			p = p[:originalDataSize]
		}
		n, err := c.Conn.Read(p)
		if err != nil {
			return n, err
		}
		c.readPadding++
		c.readRemaining = originalDataSize - n
		c.paddingRemaining = paddingSize
		return n, nil
	}
	return c.Conn.Read(p)
}

func (c *threeNaiveConn) Write(p []byte) (int, error) {
	if c.writePadding < 8 {
		frame := make([]byte, 3+len(p))
		binary.BigEndian.PutUint16(frame[:2], uint16(len(p)))
		frame[2] = 0
		copy(frame[3:], p)
		if _, err := c.Conn.Write(frame); err != nil {
			return 0, err
		}
		c.writePadding++
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func threeOpenNaive(t *testing.T, port int, user, password string, targetPort int) *threeTunnel {
	t.Helper()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp4", fmt.Sprintf("127.0.0.1:%d", port), &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "localhost",
		NextProtos:         []string{"http/1.1"},
	})
	if err != nil {
		t.Fatalf("naive dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	target := fmt.Sprintf("127.0.0.1:%d", targetPort)
	auth := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\nPadding: test\r\n\r\n", target, target, auth); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	status, err := reader.ReadString('\n')
	if err != nil || len(status) < 12 || status[:12] != "HTTP/1.1 200" {
		t.Fatalf("naive connect status=%q err=%v", status, err)
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("naive headers: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}
	_ = conn.SetDeadline(time.Time{})
	buffered := &threeBufferedConn{Conn: conn, reader: reader}
	framed := &threeNaiveConn{Conn: buffered}
	return &threeTunnel{conn: framed, reader: bufio.NewReader(framed)}
}

func threeOpenAnytls(t *testing.T, port int, password string, targetPort int) *threeTunnel {
	t.Helper()
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	client, err := anytlsClient.NewClient(context.Background(), anytlsClient.ClientConfig{
		Password:     password,
		DisableReuse: true,
		DialOut: func(context.Context) (net.Conn, error) {
			return tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp4", addr, &tls.Config{
				InsecureSkipVerify: true,
				ServerName:         "localhost",
			})
		},
		Logger: sbLog.NewNOPFactory().Logger(),
	})
	if err != nil {
		t.Fatalf("anytls client: %v", err)
	}
	stream, err := client.CreateProxy(context.Background(), M.ParseSocksaddr(fmt.Sprintf("127.0.0.1:%d", targetPort)))
	if err != nil {
		_ = client.Close()
		t.Fatalf("anytls create proxy: %v", err)
	}
	return &threeTunnel{conn: stream, reader: bufio.NewReader(stream), cleanup: func() { _ = client.Close() }}
}

func threeSocksConnect(t *testing.T, conn net.Conn, targetPort int) {
	t.Helper()
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	greeting := make([]byte, 2)
	if _, err := io.ReadFull(conn, greeting); err != nil || greeting[0] != 5 || greeting[1] != 0 {
		t.Fatalf("socks inner greeting=%v err=%v", greeting, err)
	}
	req := []byte{5, 1, 0, 1, 127, 0, 0, 1, byte(targetPort >> 8), byte(targetPort)}
	if _, err := conn.Write(req); err != nil {
		t.Fatal(err)
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil || head[0] != 5 || head[1] != 0 {
		t.Fatalf("socks inner connect=%v err=%v", head, err)
	}
	tailLen := 0
	switch head[3] {
	case 1:
		tailLen = 4 + 2
	case 3:
		l := make([]byte, 1)
		if _, err := io.ReadFull(conn, l); err != nil {
			t.Fatal(err)
		}
		tailLen = int(l[0]) + 2
	case 4:
		tailLen = 16 + 2
	default:
		t.Fatalf("socks inner atyp %d", head[3])
	}
	if _, err := io.ReadFull(conn, make([]byte, tailLen)); err != nil {
		t.Fatal(err)
	}
}

func threeOpenShadowtls(t *testing.T, port int, password string, targetPort int) *threeTunnel {
	t.Helper()
	tlsConfig := &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "localhost",
		MinVersion:         tls.VersionTLS13,
		MaxVersion:         tls.VersionTLS13,
	}
	client, err := shadowtlsClient.NewClient(shadowtlsClient.ClientConfig{
		Version:      3,
		Password:     password,
		Server:       M.ParseSocksaddr(fmt.Sprintf("127.0.0.1:%d", port)),
		TLSHandshake: shadowtlsClient.DefaultTLSHandshakeFunc(password, tlsConfig),
		Logger:       sbLog.NewNOPFactory().Logger(),
	})
	if err != nil {
		t.Fatalf("shadowtls client: %v", err)
	}
	conn, err := client.DialContext(context.Background())
	if err != nil {
		t.Fatalf("shadowtls dial: %v", err)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	threeSocksConnect(t, conn, targetPort)
	_ = conn.SetDeadline(time.Time{})
	return &threeTunnel{conn: conn, reader: bufio.NewReader(conn)}
}

func threeOpen(t *testing.T, protocol string, port int, user, password string, targetPort int) *threeTunnel {
	t.Helper()
	switch protocol {
	case "naive":
		return threeOpenNaive(t, port, user, password, targetPort)
	case "anytls":
		return threeOpenAnytls(t, port, password, targetPort)
	case "shadowtls":
		return threeOpenShadowtls(t, port, password, targetPort)
	default:
		t.Fatalf("unknown three protocol %s", protocol)
		return nil
	}
}

func threeAddInbound(t *testing.T, payload map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func threeStaticInbounds(t *testing.T, protocol, tag, userName, password, certPEM, keyPEM string, handshakePort int) (panel []byte, innerTag string) {
	t.Helper()
	tlsOptions := map[string]any{
		"enabled": true, "server_name": "localhost",
		"certificate": certPEM, "key": keyPEM,
	}
	payload := map[string]any{
		"type": protocol, "tag": tag,
		"listen": "127.0.0.1", "listen_port": iv2FreePort(t),
	}
	switch protocol {
	case "naive":
		payload["users"] = []any{map[string]any{"username": userName, "password": password}}
		payload["tls"] = tlsOptions
	case "anytls":
		payload["users"] = []any{map[string]any{"name": userName, "password": password}}
		payload["tls"] = tlsOptions
	case "shadowtls":
		innerTag = tag + "-inner"
		inner := map[string]any{
			"type": "socks", "tag": innerTag,
			"listen": "127.0.0.1", "listen_port": iv2FreePort(t),
		}
		if err := corePtr.AddInbound(threeAddInbound(t, inner)); err != nil {
			t.Fatalf("add static shadowtls inner: %v", err)
		}
		payload["version"] = 3
		payload["users"] = []any{map[string]any{"name": userName, "password": password}}
		payload["handshake"] = map[string]any{"server": "127.0.0.1", "server_port": handshakePort}
		payload["detour"] = innerTag
	}
	return threeAddInbound(t, payload), innerTag
}

func TestUsageThreeProtocolsDefaultBilling(t *testing.T) {
	for _, protocol := range []string{"naive", "shadowtls", "anytls"} {
		protocol := protocol
		t.Run(protocol, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				runUsageThreeProtocol(t, protocol)
			})
		})
	}
}

func runUsageThreeProtocol(t *testing.T, protocol string) {
	t.Helper()
	audit252Isolate(t)
	db, _, _ := setupProductionApplyCore(t, nil)
	config := &ConfigService{}
	prevCommit := statsCommit
	t.Cleanup(func() { statsCommit = prevCommit })

	certPEM, keyPEM := threeCert(t)
	tlsRow := model.Tls{Name: "three-" + protocol, Client: json.RawMessage(`{}`)}
	serverTLS := map[string]any{"enabled": true, "server_name": "localhost", "certificate": certPEM, "key": keyPEM}
	tlsRow.Server, _ = json.Marshal(serverTLS)
	if protocol != "shadowtls" {
		if err := db.Create(&tlsRow).Error; err != nil {
			t.Fatal(err)
		}
	}
	var handshakePort int
	if protocol == "shadowtls" {
		handshakePort = threeShadowTLSHandshakeServer(t, certPEM, keyPEM)
	}
	tag := "three-" + protocol + "-panel"
	port := iv2FreePort(t)
	panelPayload := map[string]any{
		"type": protocol, "tag": tag, "enable": true,
		"addrs": []any{}, "out_json": map[string]any{"server": "panel.example"},
		"listen": "127.0.0.1", "listen_port": port,
	}
	innerPanelTag := ""
	if protocol == "shadowtls" {
		innerPanelTag = tag + "-inner"
		inner := map[string]any{
			"type": "socks", "tag": innerPanelTag,
			"listen": "127.0.0.1", "listen_port": iv2FreePort(t),
		}
		if err := corePtr.AddInbound(threeAddInbound(t, inner)); err != nil {
			t.Fatalf("add panel shadowtls inner: %v", err)
		}
		panelPayload["version"] = 3
		panelPayload["handshake"] = map[string]any{"server": "127.0.0.1", "server_port": handshakePort}
		panelPayload["detour"] = innerPanelTag
	} else {
		panelPayload["tls_id"] = tlsRow.Id
	}
	if _, err := config.Save("inbounds", "new", threeAddInbound(t, panelPayload), "", "admin", "panel.example"); err != nil {
		t.Fatalf("save %s inbound: %v", protocol, err)
	}
	var inbound model.Inbound
	if err := db.Where("tag = ?", tag).First(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	panelHistoryInbound := tag
	if protocol == "shadowtls" {
		panelHistoryInbound = innerPanelTag
	}

	oldName := "three-" + protocol + "-old"
	newName := "three-" + protocol + "-new"
	quotaName := "three-" + protocol + "-quota"
	const aPass = "three-panel-a-pass"
	const cPass = "three-panel-c-pass"
	const quotaPass = "three-panel-q-pass"
	createClient := func(name, password string, volume int64) model.Client {
		t.Helper()
		payload := map[string]any{
			"name": name, "enable": true, "remark": name, "volume": volume,
			"config":   map[string]any{protocol: threeCred(protocol, name, password)},
			"inbounds": []uint{inbound.Id}, "links": []any{},
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := config.Save("clients", "new", raw, "", "admin", "panel.example"); err != nil {
			t.Fatalf("save client %s: %v", name, err)
		}
		return iv2ClientByName(t, db, name)
	}
	alice := createClient(oldName, aPass, 1000)
	idle := createClient("three-"+protocol+"-idle", "three-panel-idle-pass", 1000)
	quota := createClient(quotaName, quotaPass, 5)
	if alice.Id == 0 || idle.Id == 0 || quota.Id == 0 || alice.Id == idle.Id || alice.Id == quota.Id || idle.Id == quota.Id {
		t.Fatalf("panel client IDs must be distinct: A=%d B=%d Q=%d", alice.Id, idle.Id, quota.Id)
	}
	box := corePtr.GetInstance()
	if box == nil || !corePtr.IsRunning() {
		t.Fatal("panel core is not running")
	}
	tracker := box.SessionTracker()
	targetPort := iv306aStartEcho(t)

	exchange := func(protocol, user, password string, wantID uint64, wantInbound, msg string) threePair {
		t.Helper()
		tunnel := threeOpen(t, protocol, port, user, password, targetPort)
		up, down := tunnel.exchange(t, msg)
		want := threePair{int64(up), int64(down)}
		session := waitWireCounter(t, tracker, user, up, down)
		if session.ClientID != wantID || session.Inbound != wantInbound {
			t.Fatalf("%s %s session=%+v want id=%d inbound=%q bytes=%v", protocol, msg, session, wantID, wantInbound, want)
		}
		tunnel.close()
		finalWaitSessions(t, tracker, 0)
		return want
	}

	aOld := exchange(protocol, oldName, aPass, uint64(alice.Id), panelHistoryInbound, "a-old")
	if err := saveClientEdit(t, alice, func(payload map[string]any) { payload["name"] = newName }); err != nil {
		t.Fatalf("rename %s client: %v", protocol, err)
	}
	var renamed model.Client
	if err := db.First(&renamed, alice.Id).Error; err != nil || renamed.Name != newName {
		t.Fatalf("rename did not keep ID %d: row=%+v err=%v", alice.Id, renamed, err)
	}
	reused := createClient(oldName, cPass, 1000)
	if reused.Id == 0 || reused.Id == alice.Id || reused.Id == idle.Id || reused.Id == quota.Id {
		t.Fatalf("reused name got wrong ID %d (A=%d B=%d Q=%d)", reused.Id, alice.Id, idle.Id, quota.Id)
	}
	ids := corePtr.ClientIdentities()
	if ids[oldName] != uint64(reused.Id) || ids[newName] != uint64(alice.Id) {
		t.Fatalf("identity snapshot after rename/reuse = %v", ids)
	}
	aNew := exchange(protocol, newName, aPass, uint64(alice.Id), panelHistoryInbound, "a-newer")
	reuse := exchange(protocol, oldName, cPass, uint64(reused.Id), panelHistoryInbound, "c")

	staticTag := "three-" + protocol + "-static"
	staticRaw, staticInnerTag := threeStaticInbounds(t, protocol, staticTag, oldName, "three-static-pass", certPEM, keyPEM, handshakePort)
	if err := corePtr.AddInbound(staticRaw); err != nil {
		t.Fatalf("add static %s inbound: %v", protocol, err)
	}
	var staticPayload map[string]any
	if err := json.Unmarshal(staticRaw, &staticPayload); err != nil {
		t.Fatal(err)
	}
	staticPort := int(staticPayload["listen_port"].(float64))
	staticTunnel := threeOpen(t, protocol, staticPort, oldName, "three-static-pass", targetPort)
	staticUp, staticDown := staticTunnel.exchange(t, "st")
	staticPair := threePair{int64(staticUp), int64(staticDown)}
	staticSession := waitWireCounter(t, tracker, oldName, staticUp, staticDown)
	if staticSession.ClientID != 0 {
		t.Fatalf("static same-name %s claimed panel ID %d", protocol, staticSession.ClientID)
	}
	staticTunnel.close()
	finalWaitSessions(t, tracker, 0)
	staticHistoryInbound := staticTag
	if protocol == "shadowtls" {
		staticHistoryInbound = staticInnerTag
	}

	qPair := exchange(protocol, quotaName, quotaPass, uint64(quota.Id), panelHistoryInbound, "q-msg")

	wantAlice := aOld.add(aNew)
	wantReused := reuse
	wantQuota := qPair
	wantUsage := map[uint]threePair{
		alice.Id:  wantAlice,
		idle.Id:   {},
		reused.Id: wantReused,
		quota.Id:  wantQuota,
	}
	wantHistory := map[historyKey260]threePair{
		{"user", oldName}:                 aOld.add(reuse).add(staticPair),
		{"user", newName}:                 aNew,
		{"user", quotaName}:               wantQuota,
		{"inbound", panelHistoryInbound}:  wantAlice.add(reuse).add(wantQuota),
		{"inbound", staticHistoryInbound}: staticPair,
		{"outbound", "direct"}:            wantAlice.add(reuse).add(wantQuota).add(staticPair),
	}

	stats := &StatsService{}
	confirmedRollback := errors.New("three-protocol test confirmed rollback")
	statsCommit = func(tx *gorm.DB) error {
		var historyRows int64
		if err := tx.Model(&model.Stats{}).Count(&historyRows).Error; err != nil || historyRows != int64(2*len(wantHistory)) {
			return fmt.Errorf("pending history rows=%d err=%v want=%d", historyRows, err, len(wantHistory)*2)
		}
		var totals struct{ Up, Down int64 }
		if err := tx.Model(&model.ClientUsage{}).Select("COALESCE(SUM(total_up),0) AS up, COALESCE(SUM(total_down),0) AS down").Scan(&totals).Error; err != nil {
			return err
		}
		wantTotals := wantAlice.add(wantReused).add(wantQuota)
		if totals.Up != wantTotals[0] || totals.Down != wantTotals[1] {
			return fmt.Errorf("pending usage totals=%+v want=%v", totals, wantTotals)
		}
		if err := tx.Rollback().Error; err != nil {
			return err
		}
		return confirmedRollback
	}
	if err := stats.SaveStats(true, 60); !errors.Is(err, confirmedRollback) || statsCommitBarrier() != nil {
		statsCommit = prevCommit
		t.Fatalf("rollback SaveStats err=%v barrier=%v", err, statsCommitBarrier())
	}
	statsCommit = prevCommit
	rolledBack := readThreeLedger(t, db)
	if rolledBack.rows != 0 {
		t.Fatalf("rolled back history leaked: %+v", rolledBack)
	}
	for id, usage := range rolledBack.usage {
		if usage != (threePair{}) {
			t.Fatalf("rolled back client %d usage leaked: %+v", id, usage)
		}
	}
	if err := stats.SaveStats(true, 60); err != nil {
		t.Fatalf("retry SaveStats: %v", err)
	}
	committed := readThreeLedger(t, db)
	if committed.rows != len(wantHistory)*2 || !maps.Equal(committed.history, wantHistory) {
		t.Fatalf("%s history rows=%d got=%v want=%v", protocol, committed.rows, committed.history, wantHistory)
	}
	for id, want := range wantUsage {
		if got := committed.usage[id]; got != want {
			t.Fatalf("%s client %d usage=%v want=%v", protocol, id, got, want)
		}
	}
	for id, got := range committed.usage {
		if _, expected := wantUsage[id]; !expected && got != (threePair{}) {
			t.Fatalf("%s unexpected billed client %d usage=%v", protocol, id, got)
		}
	}
	for id, wantBalance := range map[uint]int64{
		alice.Id:  1000 - wantAlice[0] - wantAlice[1],
		reused.Id: 1000 - wantReused[0] - wantReused[1],
		quota.Id:  5 - wantQuota[0] - wantQuota[1],
	} {
		var row model.Client
		if err := db.First(&row, id).Error; err != nil {
			t.Fatal(err)
		}
		usage := committed.usage[id]
		balance := row.Volume - usage[0] - usage[1]
		if balance != wantBalance {
			t.Fatalf("%s client %d volume=%d usage=%v balance=%d want=%d", protocol, id, row.Volume, usage, balance, wantBalance)
		}
	}
	if paths := audit252RecordPaths(t); len(paths) != 0 {
		t.Fatalf("%s filled reconciliation retention: %v", protocol, paths)
	}
	for round := 1; round <= 2; round++ {
		if err := stats.SaveStats(true, 60); err != nil {
			t.Fatalf("empty round %d: %v", round, err)
		}
		quiet := readThreeLedger(t, db)
		if quiet.rows != committed.rows || !maps.Equal(quiet.usage, committed.usage) || !maps.Equal(quiet.history, committed.history) {
			t.Fatalf("%s empty round %d changed accounting: old=%+v new=%+v", protocol, round, committed, quiet)
		}
	}
	if _, err := (&ClientService{}).DepleteClients(); err != nil {
		t.Fatalf("quota depletion: %v", err)
	}
	if got := clientTxnReload(t, db, quota.Id); got.Enable {
		t.Fatalf("%s over-quota client remained enabled", protocol)
	}
	if got := clientTxnReload(t, db, alice.Id); !got.Enable {
		t.Fatalf("%s alice disabled by quota", protocol)
	}
	if got := clientTxnReload(t, db, reused.Id); !got.Enable {
		t.Fatalf("%s reused client disabled by quota", protocol)
	}
	if got := clientTxnReload(t, db, idle.Id); !got.Enable {
		t.Fatalf("%s idle client disabled by quota", protocol)
	}
	t.Logf("THREE_USAGE protocol=%s A=%d/%d C=%d/%d Q=%d/%d static=%d/%d balanceA=%d balanceC=%d quotaDisabled=true emptyRounds=2",
		protocol, wantAlice[0], wantAlice[1], wantReused[0], wantReused[1], wantQuota[0], wantQuota[1], staticPair[0], staticPair[1],
		1000-wantAlice[0]-wantAlice[1], 1000-wantReused[0]-wantReused[1])
}
