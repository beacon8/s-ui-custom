package service

import (
	"encoding/json"
	"math"
	"runtime"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database/model"
)

func crpRateWaitNextMillis(t *testing.T) {
	t.Helper()
	start := time.Now().UnixMilli()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().UnixMilli() == start {
		if time.Now().After(deadline) {
			t.Fatal("clock did not advance within bounded wait")
		}
		runtime.Gosched()
	}
}

func crpRateExpectNil(up, down *float64) bool {
	return up == nil && down == nil
}

func TestClientRuntimeRateThresholdsAndConversions(t *testing.T) {
	base := core.ClientRuntimeSnapshot{
		ActivityKnown:  true,
		PeriodComplete: true,
		PeriodStartMs:  1_000,
		PeriodEndMs:    4_500, // 3.5 seconds
		SampledAt:      5_000,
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
		t.Fatalf("unidirectional rates up=%v down=%v", u != nil, d != nil)
	}
	// Proven zero-delta member: numeric 0/0.
	u, d = clientRuntimeRates(base, core.ClientRuntime{PeriodKnown: true})
	if u == nil || d == nil || *u != 0 || *d != 0 {
		t.Fatalf("empty proven member rates up=%v down=%v", u != nil, d != nil)
	}

	// No first complete interval / batch / unproven membership / overflow.
	first := base
	first.PeriodComplete = false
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

	// Boundary duration/read expiry: exactly 60s is valid, anything past is nil.
	exact60 := core.ClientRuntimeSnapshot{
		ActivityKnown: true, PeriodComplete: true,
		PeriodStartMs: 1_000, PeriodEndMs: 61_000, SampledAt: 121_000,
	}
	if u, d := clientRuntimeRates(exact60, core.ClientRuntime{PeriodKnown: true, PeriodUp: 60, PeriodDown: 120}); u == nil || d == nil || *u != 1 || *d != 2 {
		t.Fatal("exact 60s boundary/expiry should be valid")
	}
	tooLong := exact60
	tooLong.PeriodEndMs = 61_001
	if u, d := clientRuntimeRates(tooLong, known); !crpRateExpectNil(u, d) {
		t.Fatal("interval beyond 60s must be nil")
	}
	expired := exact60
	expired.SampledAt = 121_001
	if u, d := clientRuntimeRates(expired, known); !crpRateExpectNil(u, d) {
		t.Fatal("read older than 60s must be nil")
	}
	earlyRead := exact60
	earlyRead.SampledAt = exact60.PeriodEndMs - 1
	if u, d := clientRuntimeRates(earlyRead, known); !crpRateExpectNil(u, d) {
		t.Fatal("read before end boundary must be nil")
	}
	zeroInterval := exact60
	zeroInterval.PeriodStartMs = zeroInterval.PeriodEndMs
	if u, d := clientRuntimeRates(zeroInterval, known); !crpRateExpectNil(u, d) {
		t.Fatal("zero duration must be nil")
	}
	reversed := exact60
	reversed.PeriodStartMs = reversed.PeriodEndMs + 1
	if u, d := clientRuntimeRates(reversed, known); !crpRateExpectNil(u, d) {
		t.Fatal("reversed boundaries must be nil")
	}
	zeroSample := exact60
	zeroSample.SampledAt = 0
	if u, d := clientRuntimeRates(zeroSample, known); !crpRateExpectNil(u, d) {
		t.Fatal("zero sampledAt must be nil")
	}
	epochStart := exact60
	epochStart.PeriodStartMs = 0
	epochStart.PeriodEndMs = 60_000
	epochStart.SampledAt = 120_000
	if u, d := clientRuntimeRates(epochStart, core.ClientRuntime{PeriodKnown: true, PeriodUp: 60, PeriodDown: 120}); u == nil || d == nil || *u != 1 || *d != 2 {
		t.Fatal("valid interval starting at unix epoch should be accepted")
	}

	// Exact MaxInt64 delta converted directly to float bytes/s (no int *1000).
	maxBase := core.ClientRuntimeSnapshot{
		ActivityKnown: true, PeriodComplete: true,
		PeriodStartMs: 1_000, PeriodEndMs: 2_000, SampledAt: 2_000,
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
			t.Fatal(err)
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
			t.Fatalf("load identity snapshot: %v", err)
		}
		publishStartSnapshot(&coreStartSnapshot{Identities: crpUint64Identities(identities)})
		serverPort := sessionIndexFreePort(t)
		if err := server.Start([]byte(crpVlessServerConfig(serverPort, name, uuid))); err != nil {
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
		crpRateWaitNextMillis(t)
		second := tracker.GetStats()
		if up, down, rows := crpUserStats(*second, name); up != 6 || down != 6 || rows != 2 {
			t.Fatalf("second period up=%d down=%d rows=%d, want 6/6", up, down, rows)
		}
		observed := tracker.ClientRuntimeSummarySnapshot([]uint64{uint64(alice.Id)}, name)
		if !observed.PeriodComplete || observed.PeriodEndMs <= observed.PeriodStartMs || len(observed.Clients) != 1 {
			t.Fatalf("second observed period complete=%v startPositive=%v endPositive=%v clients=%d", observed.PeriodComplete, observed.PeriodStartMs > 0, observed.PeriodEndMs > 0, len(observed.Clients))
		}
		entry := observed.Clients[0]
		if !entry.PeriodKnown || entry.PeriodOverflow || entry.PeriodUp != 6 || entry.PeriodDown != 6 {
			t.Fatalf("second observed entry known=%v overflow=%v up=%d down=%d", entry.PeriodKnown, entry.PeriodOverflow, entry.PeriodUp, entry.PeriodDown)
		}
		durationMs := observed.PeriodEndMs - observed.PeriodStartMs
		wantUp := float64(entry.PeriodUp) / (float64(durationMs) / 1000.0)
		wantDown := float64(entry.PeriodDown) / (float64(durationMs) / 1000.0)
		for i := 0; i < 3; i++ {
			rt, row, resp := crpFindPageRuntime(t, svc, alice.Id)
			crpAssertRatePair(t, "second-period poll", rt, row, resp, wantUp, wantDown)
			again := tracker.ClientRuntimeSummarySnapshot([]uint64{uint64(alice.Id)}, name)
			if again.PeriodStartMs != observed.PeriodStartMs || again.PeriodEndMs != observed.PeriodEndMs || again.Clients[0].PeriodUp != 6 || again.Clients[0].PeriodDown != 6 {
				t.Fatal("repeated service polls changed tracked period")
			}
		}

		// Next period increment must stay exact and rates update to the new boundary.
		echoThroughProxy(t, conn, "xyz")
		crpWaitStableCumulative(t, tracker, uint64(alice.Id), 13, 13)
		crpRateWaitNextMillis(t)
		third := tracker.GetStats()
		if up, down, rows := crpUserStats(*third, name); up != 3 || down != 3 || rows != 2 {
			t.Fatalf("third period up=%d down=%d rows=%d, want 3/3", up, down, rows)
		}
		observed3 := tracker.ClientRuntimeSummarySnapshot([]uint64{uint64(alice.Id)}, name)
		if !observed3.PeriodComplete || observed3.PeriodEndMs <= observed3.PeriodStartMs || !observed3.Clients[0].PeriodKnown || observed3.Clients[0].PeriodOverflow || observed3.Clients[0].PeriodUp != 3 || observed3.Clients[0].PeriodDown != 3 {
			t.Fatal("third observed period metadata invalid")
		}
		duration3 := observed3.PeriodEndMs - observed3.PeriodStartMs
		wantUp3 := float64(observed3.Clients[0].PeriodUp) / (float64(duration3) / 1000.0)
		wantDown3 := float64(observed3.Clients[0].PeriodDown) / (float64(duration3) / 1000.0)
		rt3, row3, resp3 := crpFindPageRuntime(t, svc, alice.Id)
		crpAssertRatePair(t, "third-period", rt3, row3, resp3, wantUp3, wantDown3)
		closeConn()

		// Core/Box restart creates a new tracker; no first complete interval, so
		// old rates must not be reused.
		if err := server.Stop(); err != nil {
			t.Fatal("stop core failed")
		}
		if err := server.Start([]byte(crpVlessServerConfig(serverPort, name, uuid))); err != nil {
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
