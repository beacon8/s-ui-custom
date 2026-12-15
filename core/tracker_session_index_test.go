package core

import (
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

func testSessionMetadata(user, clientAddr string) adapter.InboundContext {
	metadata := adapter.InboundContext{
		User:   user,
		Source: M.ParseSocksaddr("198.51.100.9:40000"),
	}
	if clientAddr != "" {
		metadata.ClientAddr = M.ParseSocksaddr(clientAddr)
	}
	return metadata
}

func newTestSession(tracker *SessionTracker, user, clientAddr string) *Session {
	session, _, _ := tracker.newSession(testSessionMetadata(user, clientAddr), nil, nil, N.NetworkTCP)
	return session
}

func benchmarkFixture(b *testing.B, users, perUser int) (*SessionTracker, []string) {
	b.Helper()
	tracker := NewSessionTracker()
	names := make([]string, 0, users)
	for u := 0; u < users; u++ {
		user := fmt.Sprintf("u%05d", u)
		names = append(names, user)
		for i := 0; i < perUser; i++ {
			if newTestSession(tracker, user, fmt.Sprintf("192.0.2.%d:50000", u%250+1)) == nil {
				b.Fatal("session rejected")
			}
		}
	}
	return tracker, names
}

func TestSessionTrackerUserSessionsPagination(t *testing.T) {
	tracker := NewSessionTracker()
	alice := make([]*Session, 0, 5)
	for i := 0; i < 5; i++ {
		session := testSession(tracker, "alice", fmt.Sprintf("192.0.2.%d:50000", 10+i))
		if session == nil {
			t.Fatalf("alice session %d rejected", i)
		}
		alice = append(alice, session)
	}
	for i := 0; i < 3; i++ {
		if session := testSession(tracker, "bob", fmt.Sprintf("198.51.100.%d:50000", 10+i)); session == nil {
			t.Fatalf("bob session %d rejected", i)
		}
	}
	defer tracker.CloseByUser("alice")
	defer tracker.CloseByUser("bob")

	page1 := tracker.UserSessions("alice", 0, 2)
	if page1.Total != 5 || len(page1.Sessions) != 2 {
		t.Fatalf("page1 = %+v, want total 5 len 2", page1)
	}
	if page1.Sessions[0].ID != strconv.FormatUint(alice[4].ID, 10) ||
		page1.Sessions[1].ID != strconv.FormatUint(alice[3].ID, 10) {
		t.Fatalf("page1 not newest first: %+v", page1.Sessions)
	}
	if page1.NextCursor == 0 || page1.SampledAt <= 0 {
		t.Fatalf("page1 cursor/time missing: %+v", page1)
	}

	page2 := tracker.UserSessions("alice", page1.NextCursor, 2)
	if len(page2.Sessions) != 2 || page2.Total != 5 {
		t.Fatalf("page2 = %+v", page2)
	}
	if page2.Sessions[0].ID != strconv.FormatUint(alice[2].ID, 10) ||
		page2.Sessions[1].ID != strconv.FormatUint(alice[1].ID, 10) {
		t.Fatalf("page2 wrong: %+v", page2.Sessions)
	}

	page3 := tracker.UserSessions("alice", page2.NextCursor, 2)
	if len(page3.Sessions) != 1 || page3.Sessions[0].ID != strconv.FormatUint(alice[0].ID, 10) || page3.NextCursor != 0 {
		t.Fatalf("page3 = %+v", page3)
	}

	// A cursor session that closed between pages falls back to filtering IDs.
	tracker.leave(alice[3])
	afterClosedCursor := tracker.UserSessions("alice", alice[3].ID, 2)
	if len(afterClosedCursor.Sessions) != 2 ||
		afterClosedCursor.Sessions[0].ID != strconv.FormatUint(alice[2].ID, 10) ||
		afterClosedCursor.Sessions[1].ID != strconv.FormatUint(alice[1].ID, 10) {
		t.Fatalf("cursor after close = %+v", afterClosedCursor)
	}
	if afterClosedCursor.Total != 4 {
		t.Fatalf("total after close = %d, want 4", afterClosedCursor.Total)
	}

	// Bob's index is separate; unknown and empty users are empty pages.
	bobPage := tracker.UserSessions("bob", 0, 0)
	if bobPage.Total != 3 || len(bobPage.Sessions) != 3 {
		t.Fatalf("bob page = %+v", bobPage)
	}
	for _, session := range bobPage.Sessions {
		if session.User != "bob" {
			t.Fatalf("bob page leaked another user: %+v", session)
		}
	}
	if empty := tracker.UserSessions("ghost", 0, 10); empty.Total != 0 || len(empty.Sessions) != 0 {
		t.Fatalf("ghost page = %+v", empty)
	}
}

func TestSessionTrackerBatchUserRuntimeAndForQueries(t *testing.T) {
	tracker := NewSessionTracker()
	defer tracker.CloseByUser("alice")
	defer tracker.CloseByUser("bob")

	if testSession(tracker, "alice", "192.0.2.10:50000") == nil ||
		testSession(tracker, "alice", "192.0.2.11:50001") == nil {
		t.Fatal("alice sessions rejected")
	}
	if testSession(tracker, "bob", "198.51.100.20:40000") == nil {
		t.Fatal("bob session rejected")
	}
	tracker.users["alice"].read.Add(100)
	tracker.users["alice"].write.Add(50)

	first := tracker.UserRuntimeSnapshot([]string{"alice", "bob", "ghost", "alice", ""})
	if !first.Running || first.Instance == "" || first.SampledAt <= 0 {
		t.Fatalf("runtime header incomplete: %+v", first)
	}
	if len(first.Users) != 3 {
		t.Fatalf("runtime users = %+v, want 3 distinct users", first.Users)
	}
	alice := first.Users[0]
	if alice.User != "alice" || alice.Connections != 2 || alice.IPCount != 2 || alice.Up != 100 || alice.Down != 50 {
		t.Fatalf("alice runtime = %+v", alice)
	}
	bob := first.Users[1]
	if bob.User != "bob" || bob.Connections != 1 || bob.IPCount != 1 || bob.Up != 0 || bob.Down != 0 {
		t.Fatalf("bob runtime = %+v", bob)
	}
	ghost := first.Users[2]
	if ghost.User != "ghost" || ghost.Connections != 0 || ghost.IPCount != 0 || ghost.IPs == nil {
		t.Fatalf("ghost runtime = %+v", ghost)
	}

	// Draining through GetStats must not change the read-only runtime totals.
	tracker.GetStats()
	second := tracker.UserRuntimeSnapshot([]string{"alice"})
	if got := second.Users[0]; got.Up != 100 || got.Down != 50 {
		t.Fatalf("after drain = %+v, want 100/50", got)
	}
	tracker.users["alice"].read.Add(25)
	third := tracker.UserRuntimeSnapshot([]string{"alice"})
	if got := third.Users[0]; got.Up != 125 || got.Down != 50 {
		t.Fatalf("after live bytes = %+v, want 125/50", got)
	}

	// An empty batch must read nothing rather than all users.
	if none := tracker.UserRuntimeSnapshot(nil); len(none.Users) != 0 || !none.Running {
		t.Fatalf("empty batch = %+v", none)
	}

	conns := tracker.ActiveConnectionsFor([]string{"alice", "ghost", "", "bob"})
	if len(conns) != 2 || conns["alice"] != 2 || conns["bob"] != 1 {
		t.Fatalf("ActiveConnectionsFor = %v", conns)
	}
	ips := tracker.ActiveIPCountsFor([]string{"alice", "ghost", "bob"})
	if len(ips) != 2 || ips["alice"] != 2 || ips["bob"] != 1 {
		t.Fatalf("ActiveIPCountsFor = %v", ips)
	}
	summaries := tracker.UserIPSummaries([]string{"alice", "ghost", "alice"})
	if len(summaries) != 2 || summaries["alice"].Count != 2 || summaries["ghost"].Count != 0 {
		t.Fatalf("UserIPSummaries = %+v", summaries)
	}
	if summaries["ghost"].IPs == nil {
		t.Fatalf("empty summary IPs should be an empty slice: %+v", summaries["ghost"])
	}
}

func TestSessionTrackerCloseSessionIsOwnedAndIdempotent(t *testing.T) {
	tracker := NewSessionTracker()
	aliceClient1, aliceConn1 := trackConn(t, tracker, "in", "alice")
	defer aliceClient1.Close()
	defer aliceConn1.Close()
	aliceClient2, aliceConn2 := trackConn(t, tracker, "in", "alice")
	defer aliceClient2.Close()
	defer aliceConn2.Close()
	bobClient, bobConn := trackConn(t, tracker, "in", "bob")
	defer bobClient.Close()
	defer bobConn.Close()

	alicePage := tracker.UserSessions("alice", 0, 10)
	if len(alicePage.Sessions) != 2 {
		t.Fatalf("alice sessions = %+v", alicePage.Sessions)
	}
	firstID, _ := strconv.ParseUint(alicePage.Sessions[0].ID, 10, 64)

	// Cross-user close must do nothing.
	if closed, err := tracker.CloseSession("bob", firstID); closed || err != nil {
		t.Fatalf("cross-user close = %v, %v", closed, err)
	}
	if tracker.ActiveConns("alice") != 2 || tracker.ActiveConns("bob") != 1 {
		t.Fatalf("counts changed after cross-user close")
	}

	closed, err := tracker.CloseSession("alice", firstID)
	if err != nil || !closed {
		t.Fatalf("CloseSession = %v, %v", closed, err)
	}
	if tracker.ActiveConns("alice") != 1 || tracker.ActiveConns("bob") != 1 {
		t.Fatalf("after close alice=%d bob=%d", tracker.ActiveConns("alice"), tracker.ActiveConns("bob"))
	}
	remaining := tracker.UserSessions("alice", 0, 10)
	if len(remaining.Sessions) != 1 || remaining.Sessions[0].ID == strconv.FormatUint(firstID, 10) {
		t.Fatalf("alice remaining = %+v", remaining.Sessions)
	}

	// Repeated close reports false and leaves the remaining session alone.
	if closed, err := tracker.CloseSession("alice", firstID); closed || err != nil {
		t.Fatalf("repeat close = %v, %v", closed, err)
	}
	if tracker.ActiveConns("alice") != 1 {
		t.Fatalf("repeat close changed count: %d", tracker.ActiveConns("alice"))
	}
	if tracker.ActiveConns("bob") != 1 {
		t.Fatalf("bob disconnected")
	}
	go func() { _, _ = bobClient.Write([]byte("x")) }()
	buffer := make([]byte, 1)
	if _, err := bobConn.Read(buffer); err != nil {
		t.Fatalf("bob connection was cut: %v", err)
	}

	if closed := tracker.CloseByUser("alice"); closed != 1 {
		t.Fatalf("CloseByUser closed = %d, want 1", closed)
	}
	if closed := tracker.CloseByUser("alice"); closed != 0 {
		t.Fatalf("repeat CloseByUser = %d, want 0", closed)
	}
	if tracker.ActiveConns("bob") != 1 {
		t.Fatalf("bob disconnected by alice close")
	}
}

type failingCloser struct {
	err   error
	calls int
}

func (f *failingCloser) Close() error {
	f.calls++
	return f.err
}

func TestSessionTrackerCloseFailureReleasesOnce(t *testing.T) {
	tracker := NewSessionTracker()
	session := testSession(tracker, "alice", "192.0.2.10:50000")
	if session == nil {
		t.Fatal("session rejected")
	}
	closer := &failingCloser{err: errors.New("close failed")}
	session.closer = closer

	closed, err := tracker.CloseSession("alice", session.ID)
	if !closed || err == nil || closer.calls != 1 {
		t.Fatalf("CloseSession = %v, %v calls=%d", closed, err, closer.calls)
	}
	if tracker.ActiveConns("alice") != 0 || len(tracker.ActiveIPCountsFor([]string{"alice"})) != 0 {
		t.Fatalf("failed close leaked counts: conns=%d ips=%v", tracker.ActiveConns("alice"), tracker.ActiveIPCountsFor([]string{"alice"}))
	}
	// Neither a repeat close nor the connection's own later leave may
	// double-release the user's counts or call the closer again.
	if closed, err := tracker.CloseSession("alice", session.ID); closed || err != nil {
		t.Fatalf("repeat close = %v, %v", closed, err)
	}
	tracker.leave(session)
	if closer.calls != 1 {
		t.Fatalf("closer called %d times, want 1", closer.calls)
	}
	tracker.access.Lock()
	defer tracker.access.Unlock()
	if len(tracker.sessions) != 0 || len(tracker.userSessions) != 0 || len(tracker.userConns) != 0 || len(tracker.userIPs) != 0 {
		t.Fatalf("indexes not empty after failed close: %d %d %v %v",
			len(tracker.sessions), len(tracker.userSessions), tracker.userConns, tracker.userIPs)
	}
}

func TestSessionTrackerConcurrentReadCloseAndCreate(t *testing.T) {
	tracker := NewSessionTracker()
	users := []string{"alice", "bob", "carol"}
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				user := users[(worker+i)%len(users)]
				session := testSession(tracker, user, fmt.Sprintf("192.0.2.%d:5000%d", (worker+i)%7, i%10))
				if session == nil {
					continue
				}
				switch i % 4 {
				case 0:
					tracker.leave(session)
				case 1:
					_, _ = tracker.CloseSession(user, session.ID)
				case 2:
					tracker.UserSessions(user, 0, 5)
				case 3:
					tracker.UserRuntimeSnapshot(users)
				}
				if i%17 == 0 {
					tracker.CloseByUser(users[worker%len(users)])
				}
				tracker.leave(session)
			}
		}(worker)
	}
	wg.Wait()
	for _, user := range users {
		tracker.CloseByUser(user)
		if got := tracker.ActiveConns(user); got != 0 {
			t.Fatalf("%s active conns = %d, want 0", user, got)
		}
	}
	tracker.access.Lock()
	defer tracker.access.Unlock()
	if len(tracker.sessions) != 0 || len(tracker.userSessions) != 0 || len(tracker.userConns) != 0 || len(tracker.userIPs) != 0 {
		t.Fatalf("leftover state: sessions=%d indexes=%d conns=%v ips=%v",
			len(tracker.sessions), len(tracker.userSessions), tracker.userConns, tracker.userIPs)
	}
}

func TestSetUserRateChangesOnlyTouchesAffected(t *testing.T) {
	tracker := NewSessionTracker()
	tracker.SetUserRates(map[string]UserRate{
		"alice": {UpMbps: 2, DownMbps: 8},
		"bob":   {UpMbps: 3, DownMbps: 9},
	})
	tracker.access.Lock()
	aliceState := tracker.userRates["alice"]
	bobState := tracker.userRates["bob"]
	aliceUp := aliceState.up.Load()
	aliceDown := aliceState.down.Load()
	bobUp := bobState.up.Load()
	bobDown := bobState.down.Load()
	tracker.access.Unlock()

	// Change only alice's download cap.
	tracker.SetUserRateChanges(map[string]UserRate{"alice": {UpMbps: 2, DownMbps: 4}})

	tracker.access.Lock()
	if aliceState.up.Load() != aliceUp {
		t.Fatal("unchanged alice upload limiter was replaced")
	}
	if aliceState.down.Load() == aliceDown || aliceState.downMbps != 4 {
		t.Fatal("alice download limiter was not updated")
	}
	if tracker.userRates["bob"] != bobState || bobState.up.Load() != bobUp || bobState.down.Load() != bobDown || bobState.upMbps != 3 || bobState.downMbps != 9 {
		t.Fatal("unrelated bob limiter state was touched")
	}
	tracker.access.Unlock()

	// Zero clears only the named user's caps and keeps its state reachable.
	tracker.SetUserRateChanges(map[string]UserRate{"bob": {}})
	tracker.access.Lock()
	if tracker.userRates["bob"] != bobState || bobState.up.Load() != nil || bobState.down.Load() != nil {
		t.Fatal("bob was not made unlimited")
	}
	if tracker.userRates["alice"] != aliceState || aliceState.up.Load() != aliceUp {
		t.Fatal("alice changed when bob was cleared")
	}
	tracker.access.Unlock()

	// A zero change for an unknown user does not allocate an entry.
	tracker.SetUserRateChanges(map[string]UserRate{"ghost": {}})
	tracker.access.Lock()
	if _, ok := tracker.userRates["ghost"]; ok {
		t.Fatal("zero change for unknown user created state")
	}
	tracker.access.Unlock()
}

func TestUserSessionPageAllocationIsBounded(t *testing.T) {
	tracker := NewSessionTracker()
	users := 40
	perUser := 50
	for u := 0; u < users; u++ {
		user := fmt.Sprintf("u%02d", u)
		for i := 0; i < perUser; i++ {
			if testSession(tracker, user, fmt.Sprintf("192.0.2.%d:50000", u)) == nil {
				t.Fatal("session rejected")
			}
		}
	}
	defer func() {
		for u := 0; u < users; u++ {
			tracker.CloseByUser(fmt.Sprintf("u%02d", u))
		}
	}()

	pageUsers := make([]string, 0, 50)
	for u := 0; u < users; u++ {
		pageUsers = append(pageUsers, fmt.Sprintf("u%02d", u))
	}
	pageAllocs := testing.AllocsPerRun(20, func() {
		page := tracker.UserSessions("u01", 0, 10)
		if len(page.Sessions) != 10 {
			t.Fatalf("page len = %d", len(page.Sessions))
		}
	})
	allAllocs := testing.AllocsPerRun(5, func() {
		if got := tracker.Sessions(); len(got) != users*perUser {
			t.Fatalf("all len = %d", len(got))
		}
	})
	batchAllocs := testing.AllocsPerRun(20, func() {
		snapshot := tracker.UserRuntimeSnapshot(pageUsers)
		if len(snapshot.Users) != users {
			t.Fatalf("batch len = %d", len(snapshot.Users))
		}
	})
	t.Logf("allocations: page=%.0f allSessions=%.0f batch=%.0f (full session count=%d)",
		pageAllocs, allAllocs, batchAllocs, users*perUser)
	if pageAllocs >= 400 {
		t.Fatalf("single-user page allocations = %.0f, want bounded independent of total sessions", pageAllocs)
	}
	if allAllocs <= pageAllocs*2 {
		t.Fatalf("full Sessions allocations %.0f not clearly larger than bounded page %.0f", allAllocs, pageAllocs)
	}
	if batchAllocs >= allAllocs {
		t.Fatalf("batch allocations %.0f not below full Sessions baseline %.0f", batchAllocs, allAllocs)
	}
}

func TestSessionTrackerUserSessionsBenchmarkFixture(t *testing.T) {
	// Keeps the benchmark fixture honest in regular test runs too.
	tracker := NewSessionTracker()
	if session := testSession(tracker, "alice", "192.0.2.10:50000"); session == nil {
		t.Fatal("session rejected")
	}
	if page := tracker.UserSessions("alice", 0, 50); len(page.Sessions) != 1 {
		t.Fatalf("page = %+v", page)
	}
}

func BenchmarkUserSessionsPageVsFullSessions(b *testing.B) {
	tracker, names := benchmarkFixture(b, 2000, 10)
	target := names[len(names)/2]
	b.Run("all-sessions", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if len(tracker.Sessions()) != 20000 {
				b.Fatal("wrong count")
			}
		}
	})
	b.Run("single-user-page", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if page := tracker.UserSessions(target, 0, 50); len(page.Sessions) != 10 {
				b.Fatal("wrong page")
			}
		}
	})
}

func BenchmarkBatchUserRuntimeVsFullMaps(b *testing.B) {
	tracker, names := benchmarkFixture(b, 2000, 10)
	page := names[:50]
	b.Run("full-maps-and-speed", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = tracker.ActiveConnections()
			_ = tracker.ActiveIPCounts()
			_ = tracker.UserSpeedSnapshot(nil)
		}
	})
	b.Run("batch-50-users", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if got := tracker.UserRuntimeSnapshot(page); len(got.Users) != 50 {
				b.Fatal("wrong batch")
			}
		}
	})
}
