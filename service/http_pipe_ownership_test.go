package service

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database/model"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common/auth"
	N "github.com/sagernet/sing/common/network"
	"gorm.io/gorm"
)

type httpPipeObservation248 struct {
	inbound, user, network string
	id                     uint64
}

type httpPipeObserver248 struct{ routes chan httpPipeObservation248 }

func (o httpPipeObserver248) RoutedConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, _ adapter.Rule, _ adapter.Outbound) net.Conn {
	p, _ := identity.PrincipalFromContext(ctx)
	user, _ := auth.UserFromContext[string](ctx)
	o.routes <- httpPipeObservation248{inbound: metadata.Inbound, user: user, network: conn.RemoteAddr().Network(), id: p.ClientID}
	return conn
}

func (o httpPipeObserver248) RoutedPacketConnection(_ context.Context, conn N.PacketConn, _ adapter.InboundContext, _ adapter.Rule, _ adapter.Outbound) N.PacketConn {
	return conn
}

func (o httpPipeObserver248) RoutedFlow(context.Context, adapter.InboundContext, adapter.Rule, adapter.Outbound) tun.FlowTracker {
	return nil
}

type countedHTTPRequest248 struct {
	net.Conn
	read int64
}

func (c *countedHTTPRequest248) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read += int64(n)
	return n, err
}

type httpPipeBytes248 [2]int64

func ordinaryProxyHTTP248(t *testing.T, port int, user, password, body string, atOrigin func()) httpPipeBytes248 {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ready, release := make(chan error, 1), make(chan struct{})
	result := make(chan httpPipeBytes248, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			ready <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
		counted := &countedHTTPRequest248{Conn: conn}
		req, err := http.ReadRequest(bufio.NewReader(counted))
		if err == nil && (req.Method != http.MethodGet || req.URL.Path != "/sample") {
			err = fmt.Errorf("origin received unexpected request %s %s", req.Method, req.URL.Path)
		}
		ready <- err
		if err != nil {
			return
		}
		<-release
		n, err := fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
		if err == nil {
			result <- httpPipeBytes248{counted.read, int64(n)}
		}
	}()
	defer closeOnHTTPFailure248(release)
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
	credentials := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	if _, err := fmt.Fprintf(conn, "GET http://%s/sample HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\nConnection: close\r\n\r\n", listener.Addr(), listener.Addr(), credentials); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("origin did not receive ordinary HTTP request")
	}
	if atOrigin != nil {
		atOrigin()
	}
	close(release)
	response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK || string(payload) != body {
		t.Fatalf("ordinary HTTP response: code=%d body=%q err=%v", response.StatusCode, payload, err)
	}
	select {
	case bytes := <-result:
		return bytes
	case <-time.After(3 * time.Second):
		t.Fatal("origin did not report its byte counts")
		return httpPipeBytes248{}
	}
}

func closeOnHTTPFailure248(release chan struct{}) {
	select {
	case <-release:
	default:
		close(release)
	}
}

func TestOrdinaryHTTPProxyOwnership248(t *testing.T) {
	for _, protocol := range []string{"http", "mixed"} {
		t.Run(protocol, func(t *testing.T) {
			t.Setenv("SUI_DB_TYPE", "")
			t.Setenv("SUI_DB_DSN", "")
			t.Setenv("SUI_DB_FOLDER", t.TempDir())
			fixture := prepareHTTPPipe248(t, protocol)
			alice, reuse, oldName, newName := fixture.alice, fixture.reuse, fixture.oldName, fixture.newName
			pre, post, newOwner, static := fixture.pre, fixture.post, fixture.newOwner, fixture.static
			up, down := fixture.connect[0], fixture.connect[1]

			type owner struct {
				id   uint64
				name string
			}
			sample := fixture.tracker.DrainLegacyStats()
			collect := func(rows []core.UserTrafficDelta) map[owner]httpPipeBytes248 {
				got := make(map[owner]httpPipeBytes248)
				for _, row := range rows {
					key := owner{row.ClientID, row.Name}
					previous := got[key]
					got[key] = httpPipeBytes248{previous[0] + row.Up, previous[1] + row.Down}
				}
				return got
			}
			got := collect(sample.Users)
			want := map[owner]httpPipeBytes248{
				{uint64(alice.Id), oldName}: pre, {uint64(alice.Id), newName}: {post[0] + int64(up), post[1] + int64(down)},
				{uint64(reuse.Id), oldName}: newOwner,
			}
			confirmed := collect(sample.ConfirmedUsers)
			wantConfirmed := want
			unverified := collect(sample.UnverifiedUsers)
			t.Logf("single drain kept Users=%v ConfirmedUsers=%v UnverifiedUsers=%v Unmanaged=%v", got, confirmed, unverified, sample.Unmanaged)
			if !maps.Equal(got, want) || !maps.Equal(confirmed, wantConfirmed) || len(unverified) != 0 || len(sample.Users) != len(want) || len(sample.ConfirmedUsers) != len(wantConfirmed) || sample.HistoryOverflow ||
				len(sample.Unmanaged) != 1 || sample.Unmanaged[0].Tag != oldName || (httpPipeBytes248{sample.Unmanaged[0].Up, sample.Unmanaged[0].Down}) != static {
				t.Errorf("wrong stable or static attribution: want Users=%v ConfirmedUsers=%v no UnverifiedUsers, static=%v", want, wantConfirmed, static)
			}
		})
	}
}

type httpPipeFixture248 struct {
	db                                   *gorm.DB
	tracker                              *core.SessionTracker
	alice, reuse                         model.Client
	oldName, newName, panelInbound       string
	pre, post, newOwner, static, connect httpPipeBytes248
}

func prepareHTTPPipe248(t *testing.T, protocol string) httpPipeFixture248 {
	t.Helper()
	db, inbound, port := setupProductionApplyCore(t, map[string]any{"type": protocol})
	credentials := func(name, pass string) map[string]any {
		return map[string]any{protocol: map[string]string{"username": name, "password": pass}}
	}
	create := func(name, pass string) model.Client {
		t.Helper()
		data, err := json.Marshal(map[string]any{"name": name, "enable": true, "config": credentials(name, pass), "inbounds": []uint{inbound.Id}, "links": []any{}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := (&ConfigService{}).Save("clients", "new", data, "", "admin", "panel.example"); err != nil {
			t.Fatal(err)
		}
		return iv2ClientByName(t, db, name)
	}
	const oldName, newName = "http-old", "http-renamed"
	alice := create(oldName, "local248-a-old")
	box := corePtr.GetInstance()
	tracker := box.SessionTracker()
	observer := httpPipeObserver248{routes: make(chan httpPipeObservation248, 8)}
	box.Router().AppendTracker(observer)
	checkRoute := func(name, tag, network string) httpPipeObservation248 {
		t.Helper()
		select {
		case route := <-observer.routes:
			if route.user != name || route.inbound != tag || route.network != network {
				t.Fatalf("unexpected routed authentication context: %+v", route)
			}
			t.Logf("routed after upstream verification: %+v", route)
			return route
		case <-time.After(3 * time.Second):
			t.Fatal("missing routed callback")
			return httpPipeObservation248{}
		}
	}
	pre := ordinaryProxyHTTP248(t, port, oldName, "local248-a-old", "old-response", func() {
		checkRoute(oldName, inbound.Tag, "pipe")
		if sessions := tracker.Sessions(); len(sessions) != 1 || sessions[0].ClientID != 0 {
			t.Fatalf("statistics changed the live session ID: %+v", sessions)
		}
		// Before this task, ID-only closes do not match the ordinary
		// proxy request. A statistics-only fix must preserve that.
		closed, err := (&SessionIndexService{}).CloseClientSessions(uint64(alice.Id))
		if closed != 0 || err != nil {
			t.Fatalf("statistics must not change ID-based session closing: closed=%d err=%v", closed, err)
		}
	})
	finalWaitSessions(t, tracker, 0)
	if err := saveClientEdit(t, alice, func(p map[string]any) {
		p["name"], p["config"] = newName, credentials(newName, "local248-a-new")
	}); err != nil {
		t.Fatal(err)
	}
	reuse := create(oldName, "local248-c")
	if reuse.Id == alice.Id || corePtr.GetInstance() != box {
		t.Fatal("fixture did not replace the name on the existing tracker")
	}
	post := ordinaryProxyHTTP248(t, port, newName, "local248-a-new", "renamed-response", nil)
	checkRoute(newName, inbound.Tag, "pipe")
	finalWaitSessions(t, tracker, 0)
	newOwner := ordinaryProxyHTTP248(t, port, oldName, "local248-c", "reused-name-response", nil)
	checkRoute(oldName, inbound.Tag, "pipe")
	finalWaitSessions(t, tracker, 0)
	staticPort := iv2FreePort(t)
	staticOpts := fmt.Sprintf(`{"type":%q,"tag":"local-static-248","listen":"127.0.0.1","listen_port":%d,"users":[{"username":%q,"password":"local248-static"}]}`, protocol, staticPort, oldName)
	if err := corePtr.AddInbound([]byte(staticOpts)); err != nil {
		t.Fatal(err)
	}
	static := ordinaryProxyHTTP248(t, staticPort, oldName, "local248-static", "static-response", nil)
	if route := checkRoute(oldName, "local-static-248", "pipe"); route.id != 0 {
		t.Fatal("same-name static account gained panel identity")
	}
	finalWaitSessions(t, tracker, 0)
	connect := wireClient(t, "http", port, iv306aStartEcho(t), newName, "local248-a-new")
	up, down := connect.exchange(t, "connect-control")
	if route := checkRoute(newName, inbound.Tag, "tcp"); route.id != uint64(alice.Id) {
		t.Fatal("existing CONNECT identity was lost")
	}
	_ = connect.conn.Close()
	finalWaitSessions(t, tracker, 0)
	return httpPipeFixture248{db: db, tracker: tracker, alice: alice, reuse: reuse,
		oldName: oldName, newName: newName, panelInbound: inbound.Tag, pre: pre, post: post, newOwner: newOwner,
		static: static, connect: httpPipeBytes248{int64(up), int64(down)}}
}
