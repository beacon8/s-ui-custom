package service

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
)

func sessionIndexFreePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

func sessionIndexEchoServer(t *testing.T) *net.TCPAddr {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return listener.Addr().(*net.TCPAddr)
}

func sessionIndexSocksConn(t *testing.T, address, user, password string, target *net.TCPAddr) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatalf("dial socks: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write([]byte{0x05, 0x01, 0x02}); err != nil {
		t.Fatalf("socks greeting: %v", err)
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("socks greeting reply: %v", err)
	}
	auth := []byte{0x01, byte(len(user))}
	auth = append(auth, user...)
	auth = append(auth, byte(len(password)))
	auth = append(auth, password...)
	if _, err := conn.Write(auth); err != nil {
		t.Fatalf("socks auth: %v", err)
	}
	if _, err := io.ReadFull(conn, reply); err != nil || reply[1] != 0x00 {
		t.Fatalf("socks auth reply: %v %v", reply, err)
	}
	ip := target.IP.To4()
	request := []byte{0x05, 0x01, 0x00, 0x01, ip[0], ip[1], ip[2], ip[3], 0, 0}
	binary.BigEndian.PutUint16(request[8:10], uint16(target.Port))
	if _, err := conn.Write(request); err != nil {
		t.Fatalf("socks connect: %v", err)
	}
	if _, err := io.ReadFull(conn, make([]byte, 10)); err != nil {
		t.Fatalf("socks connect reply: %v", err)
	}
	_ = conn.SetDeadline(time.Time{})
	return conn
}

func echoThroughProxy(t *testing.T, conn net.Conn, payload string) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	defer conn.SetDeadline(time.Time{})
	if _, err := conn.Write([]byte(payload)); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	buffer := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, buffer); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if string(buffer) != payload {
		t.Fatalf("echo = %q, want %q", buffer, payload)
	}
}

func startSessionIndexCore(t *testing.T) (*core.Core, string) {
	t.Helper()
	port := sessionIndexFreePort(t)
	config := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "socks",
			"tag": "socks-in",
			"listen": "127.0.0.1",
			"listen_port": %d,
			"users": [
				{"username": "alice", "password": "secret"},
				{"username": "bob", "password": "secret"}
			]
		}],
		"outbounds": [{"type": "direct", "tag": "direct"}]
	}`, port)
	c := core.NewCore()
	if err := c.Start([]byte(config)); err != nil {
		t.Fatalf("start core: %v", err)
	}
	prev := corePtr
	corePtr = c
	t.Cleanup(func() {
		corePtr = prev
		_ = c.Stop()
	})
	return c, fmt.Sprintf("127.0.0.1:%d", port)
}

func waitSessionTotal(t *testing.T, svc *SessionIndexService, user string, want int) core.UserSessionPage {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var page core.UserSessionPage
	for time.Now().Before(deadline) {
		var err error
		page, err = svc.UserSessions(user, "", 50)
		if err != nil {
			t.Fatal(err)
		}
		if page.Total == want {
			return page
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s session total = %d, want %d", user, page.Total, want)
	return page
}

func TestSessionIndexServiceRealSocksPageCloseAndKick(t *testing.T) {
	c, address := startSessionIndexCore(t)
	echo := sessionIndexEchoServer(t)
	svc := &SessionIndexService{}

	alice1 := sessionIndexSocksConn(t, address, "alice", "secret", echo)
	echoThroughProxy(t, alice1, "ping")
	alice2 := sessionIndexSocksConn(t, address, "alice", "secret", echo)
	echoThroughProxy(t, alice2, "ping")
	bob := sessionIndexSocksConn(t, address, "bob", "secret", echo)
	echoThroughProxy(t, bob, "ping")

	alicePage := waitSessionTotal(t, svc, "alice", 2)
	waitSessionTotal(t, svc, "bob", 1)

	// Bounded per-user pagination only returns that user's sessions.
	page1, err := svc.UserSessions("alice", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(page1.Sessions) != 1 || page1.Total != 2 || page1.NextCursor == 0 || page1.Sessions[0].User != "alice" {
		t.Fatalf("page1 = %+v", page1)
	}
	page2, err := svc.UserSessions("alice", fmt.Sprint(page1.NextCursor), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2.Sessions) != 1 || page2.Sessions[0].ID == page1.Sessions[0].ID || page2.NextCursor != 0 {
		t.Fatalf("page2 = %+v", page2)
	}

	runtime := svc.UserRuntimeSnapshot([]string{"alice", "bob", "ghost"})
	if !runtime.Running || runtime.Instance == "" || runtime.SampledAt <= 0 {
		t.Fatalf("runtime header = %+v", runtime)
	}
	if len(runtime.Users) != 3 {
		t.Fatalf("runtime users = %+v", runtime.Users)
	}
	if a := runtime.Users[0]; a.User != "alice" || a.Connections != 2 || a.IPCount != 1 || a.Up <= 0 || a.Down <= 0 {
		t.Fatalf("alice runtime = %+v", a)
	}
	if b := runtime.Users[1]; b.User != "bob" || b.Connections != 1 || b.IPCount != 1 || b.Up <= 0 || b.Down <= 0 {
		t.Fatalf("bob runtime = %+v", b)
	}
	if g := runtime.Users[2]; g.User != "ghost" || g.Connections != 0 || g.IPCount != 0 {
		t.Fatalf("ghost runtime = %+v", g)
	}

	// Reading runtime status must not drain accounting counters.
	beforeDrain := svc.UserRuntimeSnapshot([]string{"alice"}).Users[0]
	drained := c.GetInstance().SessionTracker().GetStats()
	foundDrain := false
	for _, stat := range *drained {
		if stat.Resource == "user" && stat.Tag == "alice" && stat.Traffic > 0 {
			foundDrain = true
		}
	}
	if !foundDrain {
		t.Fatalf("GetStats did not observe alice traffic: %+v", *drained)
	}
	afterDrain := svc.UserRuntimeSnapshot([]string{"alice"}).Users[0]
	if afterDrain.Up != beforeDrain.Up || afterDrain.Down != beforeDrain.Down {
		t.Fatalf("runtime changed across drain: before=%+v after=%+v", beforeDrain, afterDrain)
	}

	// Cross-user close is rejected; owned close is idempotent.
	if closed, err := svc.CloseSession("bob", alicePage.Sessions[0].ID); closed || err != nil {
		t.Fatalf("cross-user CloseSession = %v, %v", closed, err)
	}
	if page, _ := svc.UserSessions("alice", "", 50); page.Total != 2 {
		t.Fatalf("cross-user close changed alice total: %d", page.Total)
	}
	closedID := page1.Sessions[0].ID
	if closed, err := svc.CloseSession("alice", closedID); !closed || err != nil {
		t.Fatalf("CloseSession = %v, %v", closed, err)
	}
	waitSessionTotal(t, svc, "alice", 1)
	if closed, err := svc.CloseSession("alice", closedID); closed || err != nil {
		t.Fatalf("repeat CloseSession = %v, %v", closed, err)
	}
	// Unrelated bob connection keeps carrying traffic.
	echoThroughProxy(t, bob, "still-alive")

	if closed, err := svc.CloseUserSessions("alice"); err != nil || closed != 1 {
		t.Fatalf("CloseUserSessions = %d, %v", closed, err)
	}
	waitSessionTotal(t, svc, "alice", 0)
	if closed, err := svc.CloseUserSessions("alice"); err != nil || closed != 0 {
		t.Fatalf("repeat CloseUserSessions = %d, %v", closed, err)
	}
	if page, _ := svc.UserSessions("bob", "", 50); page.Total != 1 {
		t.Fatalf("bob sessions after alice kick = %d, want 1", page.Total)
	}
	echoThroughProxy(t, bob, "unrelated-ok")

	if _, err := svc.UserSessions("alice", "not-a-number", 10); err == nil {
		t.Fatal("invalid cursor accepted")
	}
}

func TestSessionIndexServiceStoppedCore(t *testing.T) {
	prev := corePtr
	corePtr = core.NewCore()
	t.Cleanup(func() { corePtr = prev })
	svc := &SessionIndexService{}

	if got := svc.UserRuntimeSnapshot([]string{"alice"}); got.Running || len(got.Users) != 0 {
		t.Fatalf("stopped runtime = %+v", got)
	}
	page, err := svc.UserSessions("alice", "", 10)
	if err != nil || page.Total != 0 || len(page.Sessions) != 0 {
		t.Fatalf("stopped sessions = %+v, %v", page, err)
	}
	if _, err := svc.CloseSession("alice", "1"); err == nil {
		t.Fatal("CloseSession succeeded on stopped core")
	}
	if _, err := svc.CloseUserSessions("alice"); err == nil {
		t.Fatal("CloseUserSessions succeeded on stopped core")
	}
}
