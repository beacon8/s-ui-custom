package core

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"
	suiAnytls "github.com/alireza0/s-ui/core/protocol/anytls"
	suiHysteria "github.com/alireza0/s-ui/core/protocol/hysteria"
	suiHysteria2 "github.com/alireza0/s-ui/core/protocol/hysteria2"
	suiShadowsocks "github.com/alireza0/s-ui/core/protocol/shadowsocks"
	suiSnell "github.com/alireza0/s-ui/core/protocol/snell"
	suiTrojan "github.com/alireza0/s-ui/core/protocol/trojan"
	suiTuic "github.com/alireza0/s-ui/core/protocol/tuic"
	suiVmess "github.com/alireza0/s-ui/core/protocol/vmess"
	"github.com/alireza0/s-ui/core/usageorigin"

	"github.com/sagernet/sing-box/adapter"
	sbLog "github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	trojanTransport "github.com/sagernet/sing-box/transport/trojan"
	shadowsocks2 "github.com/sagernet/sing-shadowsocks2"
	vmessClient "github.com/sagernet/sing-vmess"
	"github.com/sagernet/sing/common/auth"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// usage264Fixture mirrors the 253/260 fixture fields. Rows are bound with
// usageorigin.Capture/Bind exactly like the service renderer, from synthetic
// in-memory config bytes only.
type usage264Fixture struct {
	typ     string
	key     string
	field   string
	fields  map[string]any
	second  string
	options string
}

var usage264Fixtures = []usage264Fixture{
	{"shadowsocks", "shadowsocks", "password", map[string]any{"name": "source253-ss", "password": "pw-ss-253"}, "second-ss", `{"method":"aes-128-gcm"}`},
	{"vmess", "vmess", "uuid", map[string]any{"name": "source253-vmess", "uuid": "11111111-1111-4111-8111-111111111111", "alterId": 0}, "11111111-1111-4111-8111-111111111112", `{}`},
	{"trojan", "trojan", "password", map[string]any{"name": "source253-trojan", "password": "pw-trojan-253"}, "second-trojan", `{}`},
	{"hysteria", "hysteria", "auth_str", map[string]any{"name": "source253-hysteria", "auth_str": "auth-hysteria-253"}, "second-hysteria", `{}`},
	{"hysteria2", "hysteria2", "password", map[string]any{"name": "source253-hy2", "password": "pw-hy2-253"}, "second-hy2", `{}`},
	{"tuic", "tuic", "uuid", map[string]any{"name": "source253-tuic", "uuid": "22222222-2222-4222-8222-222222222222", "password": "pw-tuic-253"}, "22222222-2222-4222-8222-222222222223", `{}`},
	{"snell", "snell", "userkey", map[string]any{"name": "source253-snell", "userkey": "key-snell-253"}, "second-snell", `{"version":5,"psk":"synthetic-snell-key"}`},
}

// The upstream three fixture shapes match 260. Their auth paths only deliver
// a display name (or nothing), never a judged row index.
var usage264UpstreamFixtures = []usage264Fixture{
	{"naive", "naive", "password", map[string]any{"username": "source253-naive", "password": "pw-naive-253"}, "second-naive", `{}`},
	{"shadowtls", "shadowtls", "password", map[string]any{"name": "source253-shadowtls", "password": "pw-shadowtls-253"}, "second-shadowtls", `{"version":3}`},
	{"anytls", "anytls", "password", map[string]any{"name": "source253-anytls", "password": "pw-anytls-253"}, "second-anytls", `{}`},
}

func usage264FixtureFor(t *testing.T, typ string) usage264Fixture {
	t.Helper()
	for _, fixture := range usage264Fixtures {
		if fixture.typ == typ {
			return fixture
		}
	}
	t.Fatalf("missing fixture for %s", typ)
	return usage264Fixture{}
}

func usage264Config(t *testing.T, fixture usage264Fixture, names, credentials []string) []byte {
	t.Helper()
	if len(names) != len(credentials) {
		t.Fatal("names/credentials length mismatch")
	}
	var inbound map[string]any
	if err := json.Unmarshal([]byte(fixture.options), &inbound); err != nil {
		t.Fatal(err)
	}
	if inbound == nil {
		inbound = make(map[string]any)
	}
	inbound["type"] = fixture.typ
	inbound["tag"] = "usage264-" + fixture.typ
	users := make([]map[string]any, len(names))
	for i := range names {
		fields := maps.Clone(fixture.fields)
		if fixture.typ == "naive" {
			fields["username"] = names[i]
		} else {
			fields["name"] = names[i]
		}
		fields[fixture.field] = credentials[i]
		users[i] = fields
	}
	inbound["users"] = users
	raw, err := json.Marshal(inbound)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func usage264Decode(t *testing.T, raw []byte) option.Inbound {
	t.Helper()
	c := NewCore()
	var inbound option.Inbound
	if err := inbound.UnmarshalJSONContext(c.GetCtx(), raw); err != nil {
		t.Fatalf("decode inbound: %v", err)
	}
	return inbound
}

func usage264Rows(t *testing.T, fixture usage264Fixture, names, credentials []string, ids []uint64, static bool) ([]byte, usageorigin.Rows, option.Inbound) {
	t.Helper()
	raw := usage264Config(t, fixture, names, credentials)
	decoded := usage264Decode(t, raw)
	if static {
		rows := usageorigin.BindStatic(decoded).Rows
		if rows.Len() != len(ids) {
			t.Fatalf("static rows=%d want=%d", rows.Len(), len(ids))
		}
		return raw, rows, decoded
	}
	rendered := usageorigin.Capture(1, raw, ids)
	rows := rendered.Bind(raw, decoded).Rows
	if rows.Len() != len(ids) {
		t.Fatalf("panel rows=%d want=%d", rows.Len(), len(ids))
	}
	return raw, rows, decoded
}

type usage264Router struct {
	adapter.Router
	tracker *SessionTracker
	inbound string
	conns   chan net.Conn
	mu      sync.Mutex
	metas   []adapter.InboundContext
}

func newUsage264Router(tracker *SessionTracker, inbound string) *usage264Router {
	return &usage264Router{tracker: tracker, inbound: inbound, conns: make(chan net.Conn, 16)}
}

func (r *usage264Router) route(ctx context.Context, conn net.Conn, metadata adapter.InboundContext) {
	if metadata.Inbound == "" {
		metadata.Inbound = r.inbound
	}
	r.mu.Lock()
	r.metas = append(r.metas, metadata)
	r.mu.Unlock()
	tracked := r.tracker.RoutedConnection(ctx, conn, metadata, nil, nil)
	r.conns <- tracked
}

func (r *usage264Router) RouteConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext) error {
	r.route(ctx, conn, metadata)
	return nil
}

func (r *usage264Router) RouteConnectionEx(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, _ func(error)) {
	r.route(ctx, conn, metadata)
}

func (r *usage264Router) RoutePacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext) error {
	r.RoutePacketConnectionEx(ctx, conn, metadata, nil)
	return nil
}

func (r *usage264Router) RoutePacketConnectionEx(_ context.Context, conn N.PacketConn, _ adapter.InboundContext, _ func(error)) {
	_ = conn.Close()
}

func (r *usage264Router) takeConn(t *testing.T) net.Conn {
	t.Helper()
	select {
	case conn := <-r.conns:
		return conn
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for routed connection")
		return nil
	}
}

func usage264Cert(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "usage264-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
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

type usage264Env struct {
	fixture   usage264Fixture
	raw       []byte
	decoded   option.Inbound
	names     []string
	creds     []string
	reg       *identity.Registry
	ctx       context.Context
	router    *usage264Router
	backend   adapter.Inbound
	tag       string
	createErr error
}

func usage264NewEnv(t *testing.T, fixture usage264Fixture, names, credentials []string, rows usageorigin.Rows, identities map[string]uint64, decoded option.Inbound, raw []byte) (*usage264Env, error) {
	t.Helper()
	reg := identity.NewRegistry()
	reg.Replace(identities)
	ctx := NewCore().GetCtx()
	ctx = usageorigin.WithOriginBinder(ctx, bindInboundUsageOrigin)
	ctx = usageorigin.WithRows(ctx, rows)
	ctx = identity.ContextWithRegistry(ctx, reg)
	tag := "usage264-" + fixture.typ
	router := newUsage264Router(NewSessionTracker(), tag)
	env := &usage264Env{
		fixture: fixture, raw: raw, decoded: decoded, names: names, creds: credentials,
		reg: reg, ctx: ctx, router: router, tag: tag,
	}
	certPEM, keyPEM := usage264Cert(t)
	tls := &option.InboundTLSOptions{
		Enabled:     true,
		Certificate: badoption.Listable[string]{certPEM},
		Key:         badoption.Listable[string]{keyPEM},
	}
	logger := sbLog.NewNOPFactory().Logger()
	var err error
	switch o := decoded.Options.(type) {
	case *option.ShadowsocksInboundOptions:
		env.backend, err = suiShadowsocks.NewInbound(ctx, router, logger, tag, *o)
	case *option.VMessInboundOptions:
		env.backend, err = suiVmess.NewInbound(ctx, router, logger, tag, *o)
	case *option.TrojanInboundOptions:
		env.backend, err = suiTrojan.NewInbound(ctx, router, logger, tag, *o)
	case *option.HysteriaInboundOptions:
		o.UpMbps, o.DownMbps = 100, 100
		o.TLS = tls
		env.backend, err = suiHysteria.NewInbound(ctx, router, logger, tag, *o)
	case *option.Hysteria2InboundOptions:
		o.UpMbps, o.DownMbps = 100, 100
		o.TLS = tls
		env.backend, err = suiHysteria2.NewInbound(ctx, router, logger, tag, *o)
	case *option.TUICInboundOptions:
		o.TLS = tls
		env.backend, err = suiTuic.NewInbound(ctx, router, logger, tag, *o)
	case *option.SnellInboundOptions:
		env.backend, err = suiSnell.NewInbound(ctx, router, logger, tag, *o)
	default:
		return nil, fmt.Errorf("unknown inbound options %T", decoded.Options)
	}
	env.createErr = err
	return env, err
}

func usage264MustEnv(t *testing.T, fixture usage264Fixture, names, credentials []string, rows usageorigin.Rows, identities map[string]uint64, decoded option.Inbound, raw []byte) *usage264Env {
	t.Helper()
	env, err := usage264NewEnv(t, fixture, names, credentials, rows, identities, decoded, raw)
	if err != nil {
		t.Fatalf("create %s inbound: %v", fixture.typ, err)
	}
	return env
}

func (e *usage264Env) principal(row int) identity.Principal {
	name := e.names[row]
	p := e.reg.Principal(name)
	p.Name = name
	switch e.fixture.typ {
	case "shadowsocks", "snell":
		p.Index = row
	default:
		p.Index = usageorigin.RowSlots(e.names)[row]
	}
	return p
}

func (e *usage264Env) open(t *testing.T, row int) (tracked net.Conn, client net.Conn, cleanup func()) {
	t.Helper()
	src := M.ParseSocksaddr("127.0.0.1:50000")
	dst := M.ParseSocksaddr("example.com:443")
	metadata := adapter.InboundContext{Source: src, Destination: dst}
	closeBoth := func(a, b net.Conn) func() {
		return func() {
			_ = a.Close()
			_ = b.Close()
		}
	}
	switch e.fixture.typ {
	case "hysteria":
		clientSide, serverSide := net.Pipe()
		ctx := auth.ContextWithUser(e.ctx, e.principal(row))
		e.backend.(*suiHysteria.Inbound).NewConnectionEx(ctx, serverSide, src, dst, nil)
		tracked = e.router.takeConn(t)
		return tracked, clientSide, closeBoth(tracked, clientSide)
	case "hysteria2":
		clientSide, serverSide := net.Pipe()
		ctx := auth.ContextWithUser(e.ctx, e.principal(row))
		e.backend.(*suiHysteria2.Inbound).NewConnectionEx(ctx, serverSide, src, dst, nil)
		tracked = e.router.takeConn(t)
		return tracked, clientSide, closeBoth(tracked, clientSide)
	case "tuic":
		clientSide, serverSide := net.Pipe()
		ctx := auth.ContextWithUser(e.ctx, e.principal(row))
		e.backend.(*suiTuic.Inbound).NewConnectionEx(ctx, serverSide, src, dst, nil)
		tracked = e.router.takeConn(t)
		return tracked, clientSide, closeBoth(tracked, clientSide)
	case "snell":
		clientSide, serverSide := net.Pipe()
		ctx := auth.ContextWithUser(e.ctx, e.principal(row))
		e.backend.(*suiSnell.Inbound).NewConnectionEx(ctx, serverSide, src, dst, nil)
		tracked = e.router.takeConn(t)
		return tracked, clientSide, closeBoth(tracked, clientSide)
	case "vmess":
		clientSide, serverSide := net.Pipe()
		go func() {
			e.backend.(*suiVmess.Inbound).NewConnection(e.ctx, serverSide, metadata, nil)
		}()
		vclient, err := vmessClient.NewClient(e.creds[row], "none", 0)
		if err != nil {
			t.Fatal(err)
		}
		vc, err := vclient.DialConn(clientSide, dst)
		if err != nil {
			t.Fatal(err)
		}
		tracked = e.router.takeConn(t)
		return tracked, vc, closeBoth(tracked, vc)
	case "trojan":
		clientSide, serverSide := net.Pipe()
		go func() {
			e.backend.(*suiTrojan.Inbound).NewConnection(e.ctx, serverSide, metadata, nil)
		}()
		if err := trojanTransport.ClientHandshakeRaw(clientSide, trojanTransport.Key(e.creds[row]), trojanTransport.CommandTCP, dst, nil); err != nil {
			t.Fatal(err)
		}
		tracked = e.router.takeConn(t)
		return tracked, clientSide, closeBoth(tracked, clientSide)
	case "shadowsocks":
		clientSide, serverSide := net.Pipe()
		go func() {
			e.backend.(*suiShadowsocks.MultiInbound).NewConnection(e.ctx, serverSide, metadata, nil)
		}()
		method, err := shadowsocks2.CreateMethod(context.Background(), "aes-128-gcm", shadowsocks2.MethodOptions{Password: e.creds[row]})
		if err != nil {
			t.Fatal(err)
		}
		conn, err := method.DialConn(clientSide, dst)
		if err != nil {
			t.Fatal(err)
		}
		tracked = e.router.takeConn(t)
		return tracked, conn, closeBoth(tracked, conn)
	default:
		t.Fatalf("unsupported open type %s", e.fixture.typ)
		return nil, nil, nil
	}
}

func usage264DrainEntries(entries []UserTrafficDelta) map[UserTrafficDelta]int {
	out := make(map[UserTrafficDelta]int, len(entries))
	for _, entry := range entries {
		out[entry]++
	}
	return out
}

func usage264CheckExact(t *testing.T, label string, got, want []UserTrafficDelta) {
	t.Helper()
	gotMap, wantMap := usage264DrainEntries(got), usage264DrainEntries(want)
	if len(gotMap) != len(wantMap) {
		t.Fatalf("%s: got %v want %v", label, got, want)
	}
	for entry, count := range wantMap {
		if gotMap[entry] != count {
			t.Fatalf("%s: got %v want %v", label, got, want)
		}
	}
}

func usage264History(sample LegacyStatsSample, name string) (int64, int64) {
	var up, down int64
	for _, row := range sample.Stats {
		if row.Resource != "user" || row.Tag != name {
			continue
		}
		if row.Direction {
			up += row.Traffic
		} else {
			down += row.Traffic
		}
	}
	return up, down
}

func usage264AssertEmptyDrain(t *testing.T, tracker *SessionTracker) {
	t.Helper()
	next := tracker.DrainLegacyStats()
	if len(next.Stats)+len(next.Users)+len(next.ConfirmedUsers)+len(next.UnverifiedUsers)+len(next.Unmanaged)+len(next.UnmanagedSources) != 0 {
		t.Fatalf("empty drain repeated traffic: %+v", next)
	}
}

func TestInboundUsage264ConfirmedUpdateIsolation(t *testing.T) {
	for _, fixture := range usage264Fixtures {
		t.Run(fixture.typ, func(t *testing.T) {
			names := []string{"alice-" + fixture.typ, "bob-" + fixture.typ}
			creds := []string{fixture.fields[fixture.field].(string), fixture.second}
			oldIDs := []uint64{101, 102}
			raw, rows, decoded := usage264Rows(t, fixture, names, creds, oldIDs, false)
			env := usage264MustEnv(t, fixture, names, creds, rows, map[string]uint64{names[0]: oldIDs[0], names[1]: oldIDs[1]}, decoded, raw)
			tracker := env.router.tracker

			oldA, clientA, closeA := env.open(t, 0)
			oldB, clientB, closeB := env.open(t, 1)
			defer closeA()
			defer closeB()
			exchangeTraffic(t, clientA, oldA, 3, 5)
			exchangeTraffic(t, clientB, oldB, 7, 11)
			if tracker.ActiveConns(names[0]) != 1 || tracker.ActiveConns(names[1]) != 1 {
				t.Fatalf("active conns before update = %d/%d", tracker.ActiveConns(names[0]), tracker.ActiveConns(names[1]))
			}
			if tracker.ClientSessions(oldIDs[0], 0, 10).Total != 1 {
				t.Fatalf("session control id %d total=%d", oldIDs[0], tracker.ClientSessions(oldIDs[0], 0, 10).Total)
			}

			newIDs := []uint64{201, 202}
			env.reg.Replace(map[string]uint64{names[0]: newIDs[0], names[1]: newIDs[1]})
			newRows := usageorigin.Capture(1, env.raw, newIDs).Bind(env.raw, env.decoded).Rows
			if handled, err := updateInboundUsers(env.backend, env.decoded.Options, nil, newRows); !handled || err != nil {
				t.Fatalf("in-place update handled=%v err=%v", handled, err)
			}

			// Established sessions keep their original origin across the update.
			exchangeTraffic(t, clientA, oldA, 13, 17)
			exchangeTraffic(t, clientB, oldB, 19, 23)

			newA, clientNA, closeNA := env.open(t, 0)
			newB, clientNB, closeNB := env.open(t, 1)
			defer closeNA()
			defer closeNB()
			exchangeTraffic(t, clientNA, newA, 29, 31)
			exchangeTraffic(t, clientNB, newB, 37, 41)
			if tracker.ActiveConns(names[0]) != 2 || tracker.ActiveConns(names[1]) != 2 {
				t.Fatalf("active conns after update = %d/%d", tracker.ActiveConns(names[0]), tracker.ActiveConns(names[1]))
			}
			if closed := tracker.CloseClientSessions(oldIDs[0]); closed != 1 {
				t.Fatalf("close old session control id = %d want 1", closed)
			}
			if tracker.ActiveConns(names[0]) != 1 {
				t.Fatalf("old session close affected new session: active=%d", tracker.ActiveConns(names[0]))
			}
			_ = oldA.Close()
			_ = oldB.Close()
			_ = clientA.Close()
			_ = clientB.Close()
			_ = newA.Close()
			_ = clientNA.Close()
			_ = newB.Close()
			_ = clientNB.Close()

			sample := tracker.DrainLegacyStats()
			want := []UserTrafficDelta{
				{ClientID: oldIDs[0], Name: names[0], Up: 3 + 13, Down: 5 + 17},
				{ClientID: oldIDs[1], Name: names[1], Up: 7 + 19, Down: 11 + 23},
				{ClientID: newIDs[0], Name: names[0], Up: 29, Down: 31},
				{ClientID: newIDs[1], Name: names[1], Up: 37, Down: 41},
			}
			usage264CheckExact(t, "confirmed", sample.ConfirmedUsers, want)
			usage264CheckExact(t, "users", sample.Users, want)
			if len(sample.UnverifiedUsers) != 0 || len(sample.UnmanagedSources) != 0 || len(sample.Unmanaged) != 0 {
				t.Fatalf("unexpected unverified/unmanaged: %+v", sample)
			}
			if up, down := usage264History(sample, names[0]); up != 3+13+29 || down != 5+17+31 {
				t.Fatalf("history %s = %d/%d", names[0], up, down)
			}
			if up, down := usage264History(sample, names[1]); up != 7+19+37 || down != 11+23+41 {
				t.Fatalf("history %s = %d/%d", names[1], up, down)
			}
			usage264AssertEmptyDrain(t, tracker)
		})
	}
}

func TestInboundUsage264StaticMissingAndDuplicateName(t *testing.T) {
	for _, fixture := range usage264Fixtures {
		fixture := fixture
		t.Run(fixture.typ, func(t *testing.T) {
			creds := []string{fixture.fields[fixture.field].(string), fixture.second}
			name := "static-" + fixture.typ

			t.Run("static", func(t *testing.T) {
				raw, rows, decoded := usage264Rows(t, fixture, []string{name}, creds[:1], []uint64{301}, true)
				env := usage264MustEnv(t, fixture, []string{name}, creds[:1], rows, map[string]uint64{name: 301}, decoded, raw)
				tracker := env.router.tracker
				tracked, client, closeConn := env.open(t, 0)
				defer closeConn()
				exchangeTraffic(t, client, tracked, 3, 4)
				if tracker.ClientSessions(301, 0, 10).Total != 1 {
					t.Fatalf("static changed session control id: total=%d", tracker.ClientSessions(301, 0, 10).Total)
				}
				_ = tracked.Close()
				_ = client.Close()
				sample := tracker.DrainLegacyStats()
				if len(sample.ConfirmedUsers) != 0 || len(sample.UnverifiedUsers) != 0 || len(sample.Users) != 0 {
					t.Fatalf("static reached customer stats: %+v", sample)
				}
				if len(sample.UnmanagedSources) != 1 {
					t.Fatalf("static unmanaged sources = %+v", sample.UnmanagedSources)
				}
				source := sample.UnmanagedSources[0]
				if source.Origin != TrafficOriginStatic || source.Tag != name || source.Inbound != env.tag || !source.HasPrincipal || source.Up != 3 || source.Down != 4 {
					t.Fatalf("static source = %+v", source)
				}
				if up, down := usage264History(sample, name); up != 3 || down != 4 {
					t.Fatalf("static history = %d/%d", up, down)
				}
				usage264AssertEmptyDrain(t, tracker)
			})

			t.Run("missing", func(t *testing.T) {
				raw, decoded := usage264Config(t, fixture, []string{name}, creds[:1]), usage264Decode(t, usage264Config(t, fixture, []string{name}, creds[:1]))
				rows := usageorigin.Rows{}
				env := usage264MustEnv(t, fixture, []string{name}, creds[:1], rows, map[string]uint64{name: 401}, decoded, raw)
				tracker := env.router.tracker
				tracked, client, closeConn := env.open(t, 0)
				defer closeConn()
				exchangeTraffic(t, client, tracked, 5, 6)
				_ = tracked.Close()
				_ = client.Close()
				sample := tracker.DrainLegacyStats()
				if len(sample.ConfirmedUsers) != 0 || len(sample.UnmanagedSources) != 0 {
					t.Fatalf("missing evidence reached confirmed/unmanaged: %+v", sample)
				}
				want := []UserTrafficDelta{{ClientID: 401, Name: name, Up: 5, Down: 6}}
				usage264CheckExact(t, "unverified", sample.UnverifiedUsers, want)
				usage264CheckExact(t, "users", sample.Users, want)
				if up, down := usage264History(sample, name); up != 5 || down != 6 {
					t.Fatalf("missing history = %d/%d", up, down)
				}
				usage264AssertEmptyDrain(t, tracker)
			})

			t.Run("duplicate_credential", func(t *testing.T) {
				names := []string{"cred-a-" + fixture.typ, "cred-b-" + fixture.typ}
				creds := []string{fixture.fields[fixture.field].(string), fixture.fields[fixture.field].(string)}
				ids := []uint64{601, 602}
				raw, rows, decoded := usage264Rows(t, fixture, names, creds, ids, false)
				env, err := usage264NewEnv(t, fixture, names, creds, rows, map[string]uint64{names[0]: ids[0], names[1]: ids[1]}, decoded, raw)
				if err != nil {
					if fixture.typ != "trojan" && fixture.typ != "snell" {
						t.Fatalf("duplicate credential setup: %v", err)
					}
					return
				}
				tracker := env.router.tracker
				tracked, client, closeConn := env.open(t, 0)
				defer closeConn()
				exchangeTraffic(t, client, tracked, 7, 8)
				_ = tracked.Close()
				_ = client.Close()
				sample := tracker.DrainLegacyStats()
				if len(sample.ConfirmedUsers) != 0 {
					t.Fatalf("duplicate credential confirmed: %+v", sample.ConfirmedUsers)
				}
				var up, down int64
				for _, name := range names {
					u, d := usage264History(sample, name)
					up += u
					down += d
				}
				if up != 7 || down != 8 {
					t.Fatalf("duplicate credential history = %d/%d", up, down)
				}
				usage264AssertEmptyDrain(t, tracker)
			})

			t.Run("duplicate_name", func(t *testing.T) {
				dup := "dup-" + fixture.typ
				ids := []uint64{501, 502}
				raw, rows, decoded := usage264Rows(t, fixture, []string{dup, dup}, creds, ids, false)
				env, err := usage264NewEnv(t, fixture, []string{dup, dup}, creds, rows, map[string]uint64{dup: ids[0]}, decoded, raw)
				if err != nil {
					// Trojan rejects duplicate principal names at auth-table build;
					// preserve that existing decision and record no confirmed usage.
					if fixture.typ != "trojan" {
						t.Fatalf("duplicate name setup: %v", err)
					}
					return
				}
				tracker := env.router.tracker
				tracked, client, closeConn := env.open(t, 1)
				defer closeConn()
				exchangeTraffic(t, client, tracked, 9, 10)
				_ = tracked.Close()
				_ = client.Close()
				sample := tracker.DrainLegacyStats()
				if len(sample.ConfirmedUsers) != 0 {
					t.Fatalf("duplicate name confirmed: %+v", sample.ConfirmedUsers)
				}
				if len(sample.UnverifiedUsers) == 0 {
					t.Fatalf("duplicate name lost compatibility evidence: %+v", sample)
				}
				for _, entry := range append(append([]UserTrafficDelta{}, sample.Users...), sample.ConfirmedUsers...) {
					if entry.ClientID == ids[1] {
						t.Fatalf("duplicate name attributed row 1 to wrong customer %d: %+v", ids[1], entry)
					}
				}
				if up, down := usage264History(sample, dup); up != 9 || down != 10 {
					t.Fatalf("duplicate name history = %d/%d", up, down)
				}
				usage264AssertEmptyDrain(t, tracker)
			})
		})
	}
}

func TestInboundUsage264UpstreamEntryGap(t *testing.T) {
	for _, fixture := range usage264UpstreamFixtures {
		fixture := fixture
		t.Run(fixture.typ, func(t *testing.T) {
			names := []string{"gap-a-" + fixture.typ, "gap-b-" + fixture.typ}
			creds := []string{fixture.fields[fixture.field].(string), fixture.second}
			ids := []uint64{701, 702}
			raw, rows, decoded := usage264Rows(t, fixture, names, creds, ids, false)
			if state, id := rows.At(0); state != usageorigin.Panel || id != ids[0] {
				t.Fatalf("fixture bind row0 state=%d id=%d", state, id)
			}
			if state, id := rows.At(1); state != usageorigin.Panel || id != ids[1] {
				t.Fatalf("fixture bind row1 state=%d id=%d", state, id)
			}
			_, staticRows, staticDecoded := usage264Rows(t, fixture, names, creds, ids, true)
			if state, id := staticRows.At(0); state != usageorigin.Static || id != 0 {
				t.Fatalf("fixture static row0 state=%d id=%d", state, id)
			}

			// Existing entry contexts deliver only the username string (anytls,
			// shadowtls) or no authenticated user (naive). No row index exists.
			route := func(label string, sourceRows usageorigin.Rows, sourceDecoded option.Inbound) {
				_ = sourceRows
				_ = sourceDecoded
				tracker := NewSessionTracker()
				metadata := adapter.InboundContext{
					Inbound:     "usage264-" + fixture.typ,
					InboundType: fixture.typ,
					User:        names[0],
					Source:      M.ParseSocksaddr("127.0.0.1:50000"),
					Destination: M.ParseSocksaddr("example.com:443"),
				}
				ctx := context.Background()
				if fixture.typ == "anytls" || fixture.typ == "shadowtls" {
					ctx = auth.ContextWithUser(ctx, names[0])
				}
				clientSide, serverSide := net.Pipe()
				tracked := tracker.RoutedConnection(ctx, serverSide, metadata, nil, nil)
				exchangeTraffic(t, clientSide, tracked, 2, 4)
				if tracker.ActiveConns(names[0]) != 1 {
					t.Fatalf("%s: session missing before close", label)
				}
				if tracker.CloseClientSessions(ids[0]) != 0 {
					t.Fatalf("%s: panel row ID entered session control", label)
				}
				_ = tracked.Close()
				_ = clientSide.Close()
				sample := tracker.DrainLegacyStats()
				if len(sample.ConfirmedUsers) != 0 || len(sample.UnverifiedUsers) != 0 || len(sample.Users) != 0 {
					t.Fatalf("%s: gap entry reached customer stats: %+v", label, sample)
				}
				if len(sample.UnmanagedSources) != 1 {
					t.Fatalf("%s: unmanaged sources=%+v", label, sample.UnmanagedSources)
				}
				source := sample.UnmanagedSources[0]
				if source.Origin != TrafficOriginUnknown || source.Tag != names[0] || source.Inbound != metadata.Inbound || source.HasPrincipal || source.Up != 2 || source.Down != 4 {
					t.Fatalf("%s: gap source=%+v", label, source)
				}
				if up, down := usage264History(sample, names[0]); up != 2 || down != 4 {
					t.Fatalf("%s: history=%d/%d", label, up, down)
				}
				usage264AssertEmptyDrain(t, tracker)
			}
			route("panel-fixture", rows, decoded)
			route("static-fixture", staticRows, staticDecoded)

			// Core update handling for the gap classes: naive/shadowtls are not
			// in-place updatable (rebuild path); anytls updates users only.
			handled, err := updateInboundUsers(nil, decoded.Options, nil, rows)
			if err != nil {
				t.Fatal(err)
			}
			switch fixture.typ {
			case "naive", "shadowtls":
				if handled {
					t.Fatalf("%s unexpectedly claimed in-place metadata update", fixture.typ)
				}
			case "anytls":
				backend, newErr := suiAnytls.NewInbound(context.Background(), newUsage264Router(NewSessionTracker(), "usage264-anytls"), sbLog.NewNOPFactory().Logger(), "usage264-anytls", *decoded.Options.(*option.AnyTLSInboundOptions))
				if newErr != nil {
					t.Fatal(newErr)
				}
				handled, err = updateInboundUsers(backend, decoded.Options, nil, rows)
				if err != nil || !handled {
					t.Fatalf("anytls update handler handled=%v err=%v", handled, err)
				}
			}
			_ = raw
		})
	}
}

func TestUsageOrigin264HolderConcurrentSnapshot(t *testing.T) {
	holder := usageorigin.NewHolder(context.Background(), usageorigin.Rows{})
	done := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				holder.Store(usageorigin.Rows{})
				_ = holder.Apply(context.Background(), 0, uint64(id))
				_ = holder.ApplySlot(context.Background(), 0, uint64(id))
				_ = holder.Rows()
			}
		}(i)
	}
	time.Sleep(10 * time.Millisecond)
	close(done)
	wg.Wait()
}
