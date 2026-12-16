package service

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database/model"
)

func crpRateExpectNil(up, down *float64) bool {
	return up == nil && down == nil
}

func TestClientRuntimeRateThresholdsAndConversions(t *testing.T) {
	base := core.ClientRuntimeSnapshot{
		ActivityKnown:   true,
		PeriodAvailable: true,
		PeriodDuration:  3500 * time.Millisecond,
		PeriodAge:       10 * time.Millisecond,
		SampledAt:       5_000,
	}
	known := core.ClientRuntime{PeriodKnown: true, PeriodUp: 7, PeriodDown: 14}
	up, down := clientRuntimeRates(base, known)
	if up == nil || down == nil || *up != 2 || *down != 4 {
		t.Fatalf("base rates valid=%v/%v up=%v down=%v, want 2/4", up != nil, down != nil, rateValue(up), rateValue(down))
	}
	// Burst repeated reads must produce identical values without mutation.
	for i := 0; i < 100; i++ {
		u, d := clientRuntimeRates(base, known)
		if u == nil || d == nil || *u != *up || *d != *down {
			t.Fatalf("burst read %d changed rate", i)
		}
	}

	// Unidirectional: zero direction is numeric zero when interval is reliable.
	u, d := clientRuntimeRates(base, core.ClientRuntime{PeriodKnown: true, PeriodUp: 0, PeriodDown: 14})
	if u == nil || d == nil || *u != 0 || *d != 4 {
		t.Fatalf("unidirectional rates upNil=%v downNil=%v", u == nil, d == nil)
	}
	// Proven zero-delta member: numeric 0/0.
	u, d = clientRuntimeRates(base, core.ClientRuntime{PeriodKnown: true})
	if u == nil || d == nil || *u != 0 || *d != 0 {
		t.Fatalf("empty proven member rates upNil=%v downNil=%v", u == nil, d == nil)
	}

	// No first complete interval / batch / unproven membership / overflow.
	first := base
	first.PeriodAvailable = false
	if u, d := clientRuntimeRates(first, known); !crpRateExpectNil(u, d) {
		t.Fatal("first period rates must be nil")
	}
	batch := base
	batch.ActivityKnown = false
	if u, d := clientRuntimeRates(batch, known); !crpRateExpectNil(u, d) {
		t.Fatal("batch rates must be nil")
	}
	if u, d := clientRuntimeRates(base, core.ClientRuntime{PeriodKnown: false, PeriodUp: 7}); !crpRateExpectNil(u, d) {
		t.Fatal("unproven membership rates must be nil")
	}
	if u, d := clientRuntimeRates(base, core.ClientRuntime{PeriodKnown: true, PeriodOverflow: true, PeriodUp: 7}); !crpRateExpectNil(u, d) {
		t.Fatal("overflow rates must be nil")
	}
	if u, d := clientRuntimeRates(base, core.ClientRuntime{PeriodKnown: true, PeriodUp: -1}); !crpRateExpectNil(u, d) {
		t.Fatal("negative delta rates must be nil")
	}

	// Exact monotonic duration/age thresholds: 60s is valid; 60s+1ns is not.
	exact60 := core.ClientRuntimeSnapshot{
		ActivityKnown: true, PeriodAvailable: true,
		PeriodDuration: 60 * time.Second, PeriodAge: 60 * time.Second,
	}
	if u, d := clientRuntimeRates(exact60, core.ClientRuntime{PeriodKnown: true, PeriodUp: 60, PeriodDown: 120}); u == nil || d == nil || *u != 1 || *d != 2 {
		t.Fatal("exact 60s duration/age should be valid")
	}
	tooLong := exact60
	tooLong.PeriodDuration = 60*time.Second + time.Nanosecond
	if u, d := clientRuntimeRates(tooLong, known); !crpRateExpectNil(u, d) {
		t.Fatal("duration beyond 60s must be nil")
	}
	expired := exact60
	expired.PeriodAge = 60*time.Second + time.Nanosecond
	if u, d := clientRuntimeRates(expired, known); !crpRateExpectNil(u, d) {
		t.Fatal("age older than 60s must be nil")
	}
	negativeAge := exact60
	negativeAge.PeriodAge = -time.Nanosecond
	if u, d := clientRuntimeRates(negativeAge, known); !crpRateExpectNil(u, d) {
		t.Fatal("negative age must be nil")
	}
	zeroInterval := exact60
	zeroInterval.PeriodDuration = 0
	if u, d := clientRuntimeRates(zeroInterval, known); !crpRateExpectNil(u, d) {
		t.Fatal("zero duration must be nil")
	}
	reversed := exact60
	reversed.PeriodDuration = -time.Second
	if u, d := clientRuntimeRates(reversed, known); !crpRateExpectNil(u, d) {
		t.Fatal("negative duration must be nil")
	}

	// Sub-millisecond positive duration/age are accepted (no ms truncation).
	subMillisecond := core.ClientRuntimeSnapshot{
		ActivityKnown: true, PeriodAvailable: true,
		PeriodDuration: 500 * time.Microsecond, PeriodAge: 250 * time.Microsecond,
	}
	u, d = clientRuntimeRates(subMillisecond, core.ClientRuntime{PeriodKnown: true, PeriodUp: 7, PeriodDown: 14})
	if u == nil || d == nil || math.Abs(*u-14_000) > 1e-6 || math.Abs(*d-28_000) > 1e-6 {
		t.Fatalf("sub-ms rate conversion up=%v down=%v, want 14000/28000", rateValue(u), rateValue(d))
	}

	// Exact MaxInt64 delta converted directly to float bytes/s (no int *1000).
	maxBase := core.ClientRuntimeSnapshot{
		ActivityKnown: true, PeriodAvailable: true,
		PeriodDuration: time.Second, PeriodAge: 0,
	}
	u, d = clientRuntimeRates(maxBase, core.ClientRuntime{PeriodKnown: true, PeriodUp: math.MaxInt64})
	if u == nil || d == nil || *u != float64(math.MaxInt64) || *d != 0 || math.IsInf(*u, 0) || math.IsNaN(*u) {
		t.Fatalf("max delta rates valid=%v/%v finite=%v", u != nil, d != nil, u != nil && !math.IsInf(*u, 0) && !math.IsNaN(*u))
	}
}

func rateValue(v *float64) float64 {
	if v == nil {
		return math.NaN()
	}
	return *v
}

func crpAssertRatePair(t *testing.T, label string, rt *ClientRuntime, row *ClientListRow, resp *ClientRuntimeResponse, wantUp, wantDown float64) {
	t.Helper()
	if rt == nil || row == nil || row.Runtime == nil || resp == nil || len(resp.Items) == 0 || resp.Items[0].Runtime == nil {
		t.Fatalf("%s runtime missing page=%v row=%v response=%v", label, rt != nil, row != nil && row.Runtime != nil, resp != nil && len(resp.Items) > 0 && resp.Items[0].Runtime != nil)
	}
	for _, got := range []*ClientRuntime{rt, row.Runtime, resp.Items[0].Runtime} {
		if got.UpBps == nil || got.DownBps == nil {
			t.Fatalf("%s rates nil up=%v down=%v", label, got.UpBps != nil, got.DownBps != nil)
		}
		tolUp := 1e-9 * math.Max(1, math.Abs(wantUp))
		tolDown := 1e-9 * math.Max(1, math.Abs(wantDown))
		if math.Abs(*got.UpBps-wantUp) > tolUp || math.Abs(*got.DownBps-wantDown) > tolDown {
			t.Fatalf("%s rate mismatch up=%v down=%v want=%v/%v", label, *got.UpBps, *got.DownBps, wantUp, wantDown)
		}
	}
}

func TestClientRuntimePageRateRealVLESSDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		const name = "crp-rate-alice"
		const uuid = "b831381d-6324-4d53-ad4f-8cda48b30811"
		alice := &model.Client{Name: name, Enable: true, Config: json.RawMessage(`{"vless":{"name":"crp-rate-alice","uuid":"b831381d-6324-4d53-ad4f-8cda48b30811"}}`)}
		if err := db.Create(alice).Error; err != nil {
			t.Fatal("create client row failed")
		}
		server := core.NewCore()
		previousCore := corePtr
		corePtr = server
		t.Cleanup(func() {
			corePtr = previousCore
			_ = server.Stop()
		})
		identities, err := loadClientIdentitySnapshot(db)
		if err != nil {
			t.Fatal("load identity snapshot failed")
		}
		publishStartSnapshot(&coreStartSnapshot{Identities: crpUint64Identities(identities)})
		serverPort := sessionIndexFreePort(t)
		if err := server.StartWithInboundOrigins([]byte(crpVlessServerConfig(serverPort, name, uuid)), nil, nil); err != nil {
			t.Fatal("start vless server failed")
		}
		tracker := server.GetInstance().SessionTracker()
		socksAddr := crpStartVlessClient(t, serverPort, uuid)
		echo := sessionIndexEchoServer(t)
		conn := sessionIndexSocksConn(t, socksAddr, "u", "p", echo)
		closed := false
		closeConn := func() {
			if closed {
				return
			}
			closed = true
			_ = conn.Close()
		}
		t.Cleanup(closeConn)

		echoThroughProxy(t, conn, "warm")
		crpWaitClientSessions(t, tracker, uint64(alice.Id), 1)
		crpAssertClientSessionsStable(t, tracker, uint64(alice.Id))
		crpWaitStableCumulative(t, tracker, uint64(alice.Id), 4, 4)
		first := tracker.GetStats()
		if up, down, rows := crpUserStats(*first, name); up != 4 || down != 4 || rows != 2 {
			t.Fatalf("first period up=%d down=%d rows=%d, want 4/4", up, down, rows)
		}
		svc := &ClientResourceService{}
		rtFirst, rowFirst, respFirst := crpFindPageRuntime(t, svc, alice.Id)
		if rtFirst == nil || rowFirst.Runtime == nil || respFirst.Items[0].Runtime == nil ||
			rtFirst.UpBps != nil || rtFirst.DownBps != nil ||
			rowFirst.Runtime.UpBps != nil || rowFirst.Runtime.DownBps != nil ||
			respFirst.Items[0].Runtime.UpBps != nil || respFirst.Items[0].Runtime.DownBps != nil {
			t.Fatalf("first period rates must stay null: %s", crpRuntimeFields(rtFirst))
		}

		echoThroughProxy(t, conn, "abcdef")
		crpWaitStableCumulative(t, tracker, uint64(alice.Id), 10, 10)
		second := tracker.GetStats()
		if up, down, rows := crpUserStats(*second, name); up != 6 || down != 6 || rows != 2 {
			t.Fatalf("second period up=%d down=%d rows=%d, want 6/6", up, down, rows)
		}
		observed := tracker.ClientRuntimeSummarySnapshot([]uint64{uint64(alice.Id)}, name)
		if !observed.PeriodAvailable || observed.PeriodDuration <= 0 || observed.PeriodDuration > 60*time.Second || observed.PeriodAge < 0 || observed.PeriodAge > 60*time.Second || len(observed.Clients) != 1 {
			t.Fatalf("second observed period available=%v durationPositive=%v ageValid=%v clients=%d", observed.PeriodAvailable, observed.PeriodDuration > 0, observed.PeriodAge >= 0 && observed.PeriodAge <= 60*time.Second, len(observed.Clients))
		}
		entry := observed.Clients[0]
		if !entry.PeriodKnown || entry.PeriodOverflow || entry.PeriodUp != 6 || entry.PeriodDown != 6 {
			t.Fatalf("second observed entry known=%v overflow=%v up=%d down=%d", entry.PeriodKnown, entry.PeriodOverflow, entry.PeriodUp, entry.PeriodDown)
		}
		wantUp := float64(entry.PeriodUp) / observed.PeriodDuration.Seconds()
		wantDown := float64(entry.PeriodDown) / observed.PeriodDuration.Seconds()
		for i := 0; i < 3; i++ {
			rt, row, resp := crpFindPageRuntime(t, svc, alice.Id)
			crpAssertRatePair(t, "second-period poll", rt, row, resp, wantUp, wantDown)
			again := tracker.ClientRuntimeSummarySnapshot([]uint64{uint64(alice.Id)}, name)
			if again.PeriodAvailable != observed.PeriodAvailable || again.PeriodDuration != observed.PeriodDuration || again.Clients[0].PeriodUp != 6 || again.Clients[0].PeriodDown != 6 {
				t.Fatal("repeated service polls changed tracked period")
			}
		}

		// Next period increment must stay exact and rates update to the new boundary.
		echoThroughProxy(t, conn, "xyz")
		crpWaitStableCumulative(t, tracker, uint64(alice.Id), 13, 13)
		third := tracker.GetStats()
		if up, down, rows := crpUserStats(*third, name); up != 3 || down != 3 || rows != 2 {
			t.Fatalf("third period up=%d down=%d rows=%d, want 3/3", up, down, rows)
		}
		observed3 := tracker.ClientRuntimeSummarySnapshot([]uint64{uint64(alice.Id)}, name)
		if !observed3.PeriodAvailable || observed3.PeriodDuration <= 0 || observed3.PeriodDuration > 60*time.Second || observed3.PeriodAge < 0 || observed3.PeriodAge > 60*time.Second || !observed3.Clients[0].PeriodKnown || observed3.Clients[0].PeriodOverflow || observed3.Clients[0].PeriodUp != 3 || observed3.Clients[0].PeriodDown != 3 {
			t.Fatal("third observed period metadata invalid")
		}
		wantUp3 := float64(observed3.Clients[0].PeriodUp) / observed3.PeriodDuration.Seconds()
		wantDown3 := float64(observed3.Clients[0].PeriodDown) / observed3.PeriodDuration.Seconds()
		rt3, row3, resp3 := crpFindPageRuntime(t, svc, alice.Id)
		crpAssertRatePair(t, "third-period", rt3, row3, resp3, wantUp3, wantDown3)
		closeConn()

		// Core/Box restart creates a new tracker; no first complete interval, so
		// old rates must not be reused.
		if err := server.Stop(); err != nil {
			t.Fatal("stop core failed")
		}
		if err := server.StartWithInboundOrigins([]byte(crpVlessServerConfig(serverPort, name, uuid)), nil, nil); err != nil {
			t.Fatal("restart core failed")
		}
		rtAfter, rowAfter, respAfter := crpFindPageRuntime(t, svc, alice.Id)
		if rtAfter == nil || rowAfter.Runtime == nil || respAfter.Items[0].Runtime == nil ||
			rtAfter.Online || rtAfter.UpBps != nil || rtAfter.DownBps != nil ||
			rowAfter.Runtime.UpBps != nil || rowAfter.Runtime.DownBps != nil ||
			respAfter.Items[0].Runtime.UpBps != nil || respAfter.Items[0].Runtime.DownBps != nil {
			t.Fatalf("restart rates must be nil: %s", crpRuntimeFields(rtAfter))
		}
	})
}
