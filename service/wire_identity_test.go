package service

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database/model"
)

func wireClient(t *testing.T, wire string, port, targetPort int, user, password string) *iv306aEchoConn {
	t.Helper()
	var conn net.Conn
	var err error
	if wire == "socks" {
		conn, err = iv2DialSocks(t, port, user, password, targetPort)
	} else {
		conn, err = net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	}
	if err != nil {
		t.Fatalf("%s proxy connect: %v", wire, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	reader := bufio.NewReader(conn)
	if wire == "http" {
		if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
			t.Fatal(err)
		}
		target := fmt.Sprintf("127.0.0.1:%d", targetPort)
		auth := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
		if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\n\r\n", target, target, auth); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("HTTP CONNECT %s authentication failed: %v, %v", user, resp, err)
		}
	}
	return &iv306aEchoConn{conn: conn, r: reader}
}

// openWireHandshake authenticates on the old listener but holds its CONNECT
// until the test has replaced that inbound instance.
func openWireHandshake(t *testing.T, port int, user, password string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	exchange := func(input []byte, want [2]byte) {
		t.Helper()
		if _, err := conn.Write(input); err != nil {
			t.Fatal(err)
		}
		var reply [2]byte
		if _, err := io.ReadFull(conn, reply[:]); err != nil || reply != want {
			t.Fatalf("old listener SOCKS authentication reply %v: %v", reply, err)
		}
	}
	exchange([]byte{5, 1, 2}, [2]byte{5, 2})
	request := append([]byte{1, byte(len(user))}, user...)
	request = append(append(request, byte(len(password))), password...)
	exchange(request, [2]byte{1, 0})
	return conn
}

func waitWireCounter(t *testing.T, tracker *core.SessionTracker, name string, up, down int) core.SessionInfo {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, s := range tracker.Sessions() {
			if s.User == name && s.Upload == int64(up) && s.Download == int64(down) {
				return s
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("session %q did not reach %d/%d: %+v", name, up, down, tracker.Sessions())
	return core.SessionInfo{}
}

func requireWireAuthReads(t *testing.T, phase string, queries []string, wantPlain, wantWithID int) {
	t.Helper()
	plain, withID, duplicate := 0, 0, 0
	for _, query := range queries {
		sql := strings.Join(strings.Fields(strings.ToLower(query)), " ")
		if strings.Contains(sql, "from clients where enable = true") && strings.Contains(sql, "from client_inbounds where inbound_id =") && strings.Contains(sql, "json_extract") {
			if strings.Contains(sql, "clients.id as client_id") {
				withID++
			} else {
				plain++
			}
		}
		if strings.Contains(sql, "c.config") && strings.Contains(sql, "join clients as c") {
			duplicate++
		}
	}
	if plain != wantPlain || withID != wantWithID || duplicate != 0 {
		t.Fatalf("%s authentication reads plain/with ID/duplicate = %d/%d/%d, want %d/%d/0", phase, plain, withID, duplicate, wantPlain, wantWithID)
	}
	t.Logf("%s authentication reads plain/with ID/duplicate=%d/%d/%d", phase, plain, withID, duplicate)
}

func TestWireLegacyStatsProtocolOwnership(t *testing.T) {
	for _, entry := range []struct{ name, inbound, wire string }{
		{"socks", "socks", "socks"}, {"http", "http", "http"},
		{"mixed-socks", "mixed", "socks"}, {"mixed-http", "mixed", "http"},
		{"ambiguous-socks", "socks", "socks"},
	} {
		t.Run(entry.name, func(t *testing.T) {
			t.Setenv("SUI_DB_TYPE", "")
			t.Setenv("SUI_DB_DSN", "")
			t.Setenv("SUI_DB_FOLDER", t.TempDir())
			db, inbound, port := setupProductionApplyCore(t, map[string]any{"type": entry.inbound})
			config := &ConfigService{}
			credentials := func(name, pass string) map[string]any {
				return map[string]any{entry.inbound: map[string]string{"username": name, "password": pass}}
			}
			create := func(name, pass string) model.Client {
				t.Helper()
				payload, err := json.Marshal(map[string]any{
					"name": name, "enable": true, "config": credentials(name, pass),
					"inbounds": []uint{inbound.Id}, "links": []any{},
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := config.Save("clients", "new", payload, "", "admin", "panel.example"); err != nil {
					t.Fatal(err)
				}
				return iv2ClientByName(t, db, name)
			}
			alice := create("wire-a", "local-a-old")
			bob := create("wire-b", "local-b")
			if alice.Id == 0 || bob.Id == 0 || alice.Id == bob.Id {
				t.Fatalf("bad distinct DB IDs: %d/%d", alice.Id, bob.Id)
			}
			ambiguous := entry.name == "ambiguous-socks"
			if ambiguous {
				// Older stored credential JSON can violate today's panel name
				// normalization. Leave both real passwords usable but unbound.
				legacy, err := json.Marshal(credentials(alice.Name, "local-b"))
				if err != nil {
					t.Fatal(err)
				}
				if err := db.Model(&model.Client{}).Where("id = ?", bob.Id).Update("config", json.RawMessage(legacy)).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := corePtr.Stop(); err != nil {
				t.Fatal(err)
			}
			_, startupQueries, err := iv2CountSQL(db, config.StartCore)
			if err != nil || !corePtr.IsRunning() {
				t.Fatalf("production startup: %v", err)
			}
			requireWireAuthReads(t, "cold startup", startupQueries, 0, 1)
			ids := corePtr.ClientIdentities()
			if ids[alice.Name] != uint64(alice.Id) || ids[bob.Name] != uint64(bob.Id) {
				t.Fatalf("production startup identity map: %v", ids)
			}
			tracker := corePtr.GetInstance().SessionTracker()
			targetPort := iv306aStartEcho(t)
			connA := wireClient(t, entry.wire, port, targetPort, alice.Name, "local-a-old")
			if ambiguous {
				connB := wireClient(t, entry.wire, port, targetPort, alice.Name, "local-b")
				upA, downA := connA.exchange(t, "aa")
				upB, downB := connB.exchange(t, "before-b")
				first := waitWireCounter(t, tracker, alice.Name, upA, downA)
				second := waitWireCounter(t, tracker, alice.Name, upB, downB)
				sample := tracker.DrainLegacyStats()
				if first.ID == second.ID || first.ClientID != 0 || second.ClientID != 0 || len(sample.Users) != 0 || len(sample.Unmanaged) != 1 || sample.Unmanaged[0].Tag != alice.Name || sample.Unmanaged[0].Up != 12 || sample.Unmanaged[0].Down != 14 {
					t.Fatalf("ambiguous authenticated username must have no stable owner: %+v %+v %+v", first, second, sample)
				}
				t.Logf("ambiguous credential negative control: DB IDs %d/%d, both passwords authenticated, sole drain Users=%v Unmanaged=%v", alice.Id, bob.Id, sample.Users, sample.Unmanaged)
				return
			}
			connB := wireClient(t, entry.wire, port, targetPort, bob.Name, "local-b")
			upA, downA := connA.exchange(t, "aa")
			upB, downB := connB.exchange(t, "before-b")
			oldA := waitWireCounter(t, tracker, alice.Name, upA, downA)
			oldB := waitWireCounter(t, tracker, bob.Name, upB, downB)
			if oldA.ClientID != uint64(alice.Id) || oldB.ClientID != uint64(bob.Id) {
				t.Fatalf("startup did not bind DB client IDs: %d/%d", oldA.ClientID, oldB.ClientID)
			}
			t.Logf("startup DB IDs A=%d B=%d, SessionInfo.ClientID A=%d B=%d, bytes A=%d/%d B=%d/%d", alice.Id, bob.Id, oldA.ClientID, oldB.ClientID, upA, downA, upB, downB)

			var held net.Conn
			if entry.wire == "socks" {
				held = openWireHandshake(t, port, alice.Name, "local-a-old")
			}
			const renamed = "wire-a-renamed"
			_, editQueries, err := iv2CountSQL(db, func() error {
				return saveClientEdit(t, alice, func(payload map[string]any) {
					payload["name"] = renamed
					payload["config"] = credentials(renamed, "local-a-new")
				})
			})
			if err != nil {
				t.Fatalf("panel rename and rotation: %v", err)
			}
			requireWireAuthReads(t, "panel edit prevalidation and apply", editQueries, 1, 1)
			if row := iv2ClientByName(t, db, renamed); row.Id != alice.Id {
				t.Fatalf("panel edit changed DB ID from %d to %d", alice.Id, row.Id)
			}
			ids = corePtr.ClientIdentities()
			if ids[renamed] != uint64(alice.Id) || ids[alice.Name] != 0 || ids[bob.Name] != uint64(bob.Id) || corePtr.GetInstance().SessionTracker() != tracker {
				t.Fatalf("panel edit did not update the same tracker's identity snapshot: %v", ids)
			}
			if err := connA.conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := connA.r.ReadByte(); err != io.EOF {
				t.Fatalf("old renamed session should close before sample, read error=%v", err)
			}
			reused := create(alice.Name, "local-c-reused")
			if reused.Id == alice.Id || reused.Id == bob.Id || corePtr.ClientIdentities()[alice.Name] != uint64(reused.Id) {
				t.Fatalf("same-name reuse did not publish a distinct customer ID: %d", reused.Id)
			}
			if held != nil {
				connect := []byte{5, 1, 0, 1, 127, 0, 0, 1, byte(targetPort >> 8), byte(targetPort)}
				if _, err := held.Write(connect); err != nil {
					t.Fatalf("send CONNECT to authenticated old instance: %v", err)
				}
				var reply [2]byte
				if _, err := io.ReadFull(held, reply[:]); err == nil && reply == [2]byte{5, 0} {
					t.Fatal("retired instance routed an already-authenticated old connection")
				} else if err == nil || err == io.EOF {
					t.Logf("retired instance rejected CONNECT after old credential verified: reply=%v err=%v", reply, err)
				} else {
					t.Fatalf("retired instance did not close the old verified connection: %v", err)
				}
			}
			connC := wireClient(t, entry.wire, port, targetPort, reused.Name, "local-c-reused")
			upC, downC := connC.exchange(t, "c")
			newC := waitWireCounter(t, tracker, reused.Name, upC, downC)
			if newC.ClientID != uint64(reused.Id) {
				t.Fatalf("reused name inherited old ID: %+v", newC)
			}
			newAConn := wireClient(t, entry.wire, port, targetPort, renamed, "local-a-new")
			newUpA, newDownA := newAConn.exchange(t, "after-a")
			newUpB, newDownB := connB.exchange(t, "b-still-connected")
			newA := waitWireCounter(t, tracker, renamed, newUpA, newDownA)
			newB := waitWireCounter(t, tracker, bob.Name, upB+newUpB, downB+newDownB)
			if newA.ClientID != uint64(alice.Id) || newB.ClientID != uint64(bob.Id) || oldB.ID != newB.ID || oldA.ID == newA.ID {
				t.Fatalf("wrong updated session identity: A=%+v B=%+v prior B=%+v", newA, newB, oldB)
			}
			t.Logf("after panel edit DB IDs A=%d B=%d, SessionInfo.ClientID new A=%d surviving B=%d, added bytes A=%d/%d B=%d/%d", alice.Id, bob.Id, newA.ClientID, newB.ClientID, newUpA, newDownA, newUpB, newDownB)

			// A manual listener with the same username has no panel provenance.
			staticPort := iv2FreePort(t)
			manual := fmt.Sprintf(`{"type":%q,"tag":"wire-static","listen":"127.0.0.1","listen_port":%d,"users":[{"username":%q,"password":"local-static"}]}`, entry.inbound, staticPort, reused.Name)
			if err := corePtr.AddInbound([]byte(manual)); err != nil {
				t.Fatal(err)
			}
			static := wireClient(t, entry.wire, staticPort, targetPort, reused.Name, "local-static")
			staticUp, staticDown := static.exchange(t, "static")
			if session := waitWireCounter(t, tracker, reused.Name, staticUp, staticDown); session.ClientID != 0 || session.Inbound != "wire-static" {
				t.Fatalf("manual same-name account got panel ownership: %+v", session)
			}

			// One drain includes old A's closed tail alongside new A, B, C and the static account.
			sample := tracker.DrainLegacyStats()
			if sample.HistoryOverflow || len(sample.Users) != 4 || len(sample.Unmanaged) != 1 {
				t.Fatalf("unexpected sample counts: %+v", sample)
			}
			type pair [2]int64
			type owner struct {
				id   uint64
				name string
			}
			wantOwners := map[owner]pair{
				{uint64(alice.Id), alice.Name}: {3, 4}, {uint64(alice.Id), renamed}: {8, 9},
				{uint64(bob.Id), bob.Name}: {27, 29}, {uint64(reused.Id), reused.Name}: {2, 3},
			}
			for _, delta := range sample.Users {
				key := owner{delta.ClientID, delta.Name}
				if want, ok := wantOwners[key]; !ok || want != (pair{delta.Up, delta.Down}) {
					t.Fatalf("unexpected identity delta: %+v", delta)
				}
				delete(wantOwners, key)
			}
			if delta := sample.Unmanaged[0]; delta.Tag != reused.Name || delta.Up != 7 || delta.Down != 8 {
				t.Fatalf("static account delta: %+v", delta)
			}
			wantHistory := map[string]pair{alice.Name: {12, 15}, renamed: {8, 9}, bob.Name: {27, 29}}
			history := make(map[string]pair)
			for _, stat := range sample.Stats {
				if stat.Resource != "user" {
					continue
				}
				value := history[stat.Tag]
				if stat.Direction {
					value[0] += stat.Traffic
				} else {
					value[1] += stat.Traffic
				}
				history[stat.Tag] = value
			}
			if len(history) != len(wantHistory) {
				t.Fatalf("wrong history tag count: %v", history)
			}
			for name, counts := range wantHistory {
				if history[name] != counts {
					t.Fatalf("%s legacy history=%v want=%v", name, history[name], counts)
				}
			}
			t.Logf("sole drain Users=%v Unmanaged=%v legacy user history=%v", sample.Users, sample.Unmanaged, history)

		})
	}
}
