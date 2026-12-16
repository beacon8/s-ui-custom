package core

import (
	"sync"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
)

type trafficTally struct {
	up   int64
	down int64
}

func (t *trafficTally) add(up, down int64) {
	t.up += up
	t.down += down
}

func tallyKey(resource, name string, clientID uint64) string {
	switch resource {
	case "identity":
		return "identity/" + name + "/" + uint64String(clientID)
	default:
		return resource + "/" + name
	}
}

func uint64String(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

func accumulateBatchTally(acc map[string]*trafficTally, batch TrafficBatch) {
	add := func(key string, up, down int64) {
		if up == 0 && down == 0 {
			return
		}
		t := acc[key]
		if t == nil {
			t = &trafficTally{}
			acc[key] = t
		}
		t.add(up, down)
	}
	for _, e := range batch.Inbound {
		add(tallyKey("inbound", e.Tag, 0), e.Up, e.Down)
	}
	for _, e := range batch.Outbound {
		add(tallyKey("outbound", e.Tag, 0), e.Up, e.Down)
	}
	for _, e := range batch.Users {
		add(tallyKey("identity", e.Name, e.ClientID), e.Up, e.Down)
	}
	for _, e := range batch.Unmanaged {
		add(tallyKey("unmanaged", e.Tag, 0), e.Up, e.Down)
	}
}

// TestTrafficBatchConcurrentWritersExactConservation reproduces the double-load
// accounting bug: counters are written concurrently without t.access while one
// settlement reader accumulates each acknowledged delta and leaves the final
// remainder unacked. Every byte of every category/direction must be accounted
// for exactly once.
func TestTrafficBatchConcurrentWritersExactConservation(t *testing.T) {
	tracker := NewSessionTracker()
	managed := identity.Principal{ClientID: 42, Name: "alice"}
	c1, t1 := trackConnWithIdentity(t, tracker, "in", "alice", &managed)
	c2, t2 := trackConnWithIdentity(t, tracker, "in-static", "static", nil)
	c3, t3 := trackConnWithIdentity(t, tracker, "in-anon", "", nil)
	defer c1.Close()
	defer t1.Close()
	defer c2.Close()
	defer t2.Close()
	defer c3.Close()
	defer t3.Close()

	tracker.access.Lock()
	counters := []struct {
		key     string
		counter Counter
	}{
		{tallyKey("inbound", "in", 0), tracker.inbounds["in"]},
		{tallyKey("outbound", "direct", 0), tracker.outbounds["direct"]},
		{tallyKey("identity", "alice", 42), tracker.identities[identityKey{ClientID: 42, Name: "alice"}]},
		{tallyKey("unmanaged", "static", 0), tracker.unmanagedSourceCounterLocked("static", unmanagedSourceKey{inbound: "in-static", origin: TrafficOriginUnknown})},
	}
	tracker.access.Unlock()

	const perDirection = 300_000
	var writers sync.WaitGroup
	start := make(chan struct{})
	for _, item := range counters {
		item := item
		writers.Add(2)
		go func() {
			defer writers.Done()
			<-start
			for i := int64(0); i < perDirection; i++ {
				item.counter.read.Add(1)
			}
		}()
		go func() {
			defer writers.Done()
			<-start
			for i := int64(0); i < perDirection; i++ {
				item.counter.write.Add(1)
			}
		}()
	}

	acked := make(map[string]*trafficTally)
	stop := make(chan struct{})
	var reader sync.WaitGroup
	reader.Add(1)
	go func() {
		defer reader.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			batch := tracker.ReadTrafficBatch()
			for _, e := range batch.Inbound {
				acked[tallyKey("inbound", e.Tag, 0)] = sumTally(acked[tallyKey("inbound", e.Tag, 0)], e.Up, e.Down)
			}
			for _, e := range batch.Outbound {
				acked[tallyKey("outbound", e.Tag, 0)] = sumTally(acked[tallyKey("outbound", e.Tag, 0)], e.Up, e.Down)
			}
			for _, e := range batch.Users {
				key := tallyKey("identity", e.Name, e.ClientID)
				acked[key] = sumTally(acked[key], e.Up, e.Down)
			}
			for _, e := range batch.Unmanaged {
				key := tallyKey("unmanaged", e.Tag, 0)
				acked[key] = sumTally(acked[key], e.Up, e.Down)
			}
			if !tracker.AckTrafficBatch(batch.ID) {
				t.Errorf("ack batch %d failed", batch.ID)
				return
			}
		}
	}()

	close(start)
	writers.Wait()
	close(stop)
	reader.Wait()

	remainder := tracker.ReadTrafficBatch()
	accumulateBatchTally(acked, remainder)

	for _, item := range counters {
		got := acked[item.key]
		if got == nil {
			got = &trafficTally{}
		}
		wantUp, wantDown := int64(perDirection), int64(perDirection)
		if got.up != wantUp || got.down != wantDown {
			t.Fatalf("%s conserved %d/%d, want %d/%d (remainder %+v)",
				item.key, got.up, got.down, wantUp, wantDown, remainder)
		}
	}
	if !tracker.AckTrafficBatch(remainder.ID) {
		t.Fatal("ack final remainder failed")
	}
	if final := tracker.ReadTrafficBatch(); len(final.Inbound)+len(final.Outbound)+len(final.Users)+len(final.Unmanaged) != 0 {
		t.Fatalf("final drain not empty: %+v", final)
	}
}

func sumTally(existing *trafficTally, up, down int64) *trafficTally {
	if existing == nil {
		existing = &trafficTally{}
	}
	existing.add(up, down)
	return existing
}

// TestGetStatsToBatchBoundaryConservation writes through the same atomic slice
// order as routed connections (inbound, outbound, legacy display name, then
// stable identity/unmanaged), consumes with legacy GetStats, then switches to
// the batch API while writers are still running. The combined output across the
// switch must equal the exact input per display name and resource.
func TestGetStatsToBatchBoundaryConservation(t *testing.T) {
	tracker := NewSessionTracker()
	pOld := identity.Principal{ClientID: 42, Name: "alice"}
	pNew := identity.Principal{ClientID: 99, Name: "alice"}
	cOld, tOld := trackConnWithIdentity(t, tracker, "in", "alice", &pOld)
	cNew, tNew := trackConnWithIdentity(t, tracker, "in", "alice", &pNew)
	cUnmanaged, tUnmanaged := trackConnWithIdentity(t, tracker, "in", "alice", nil)
	cAnon, tAnon := trackConnWithIdentity(t, tracker, "in", "", nil)
	defer cOld.Close()
	defer tOld.Close()
	defer cNew.Close()
	defer tNew.Close()
	defer cUnmanaged.Close()
	defer tUnmanaged.Close()
	defer cAnon.Close()
	defer tAnon.Close()

	tracker.access.Lock()
	inbound := tracker.inbounds["in"]
	outbound := tracker.outbounds["direct"]
	idOld := tracker.identities[identityKey{ClientID: 42, Name: "alice"}]
	idNew := tracker.identities[identityKey{ClientID: 99, Name: "alice"}]
	unmanaged := tracker.unmanagedSourceCounterLocked("alice", unmanagedSourceKey{inbound: "in", origin: TrafficOriginUnknown})
	tracker.access.Unlock()

	// Each routed chunk increments inbound, outbound and one canonical user
	// bucket (identity or unmanaged). Anonymous only touches resources.
	type stream struct {
		inbound, outbound Counter
		bucket            *Counter
	}
	streams := []stream{
		{inbound, outbound, &idOld},
		{inbound, outbound, &idNew},
		{inbound, outbound, &unmanaged},
		{inbound, outbound, nil},
	}
	const perDirection = 200_000
	var writers sync.WaitGroup
	start := make(chan struct{})
	for _, s := range streams {
		s := s
		writers.Add(1)
		go func() {
			defer writers.Done()
			<-start
			for i := int64(0); i < perDirection; i++ {
				s.inbound.read.Add(1)
				s.outbound.read.Add(1)
				if s.bucket != nil {
					s.bucket.read.Add(1)
				}
			}
		}()
		writers.Add(1)
		go func() {
			defer writers.Done()
			<-start
			for i := int64(0); i < perDirection; i++ {
				s.inbound.write.Add(1)
				s.outbound.write.Add(1)
				if s.bucket != nil {
					s.bucket.write.Add(1)
				}
			}
		}()
	}

	legacyTotals := map[string]*trafficTally{}
	collectLegacy := func() {
		rows := *tracker.GetStats()
		for _, row := range rows {
			key := row.Resource + "/" + row.Tag
			switch {
			case row.Resource == "user":
				key = "display/" + row.Tag
			case row.Resource == "inbound" || row.Resource == "outbound":
			default:
				continue
			}
			t := legacyTotals[key]
			if t == nil {
				t = &trafficTally{}
				legacyTotals[key] = t
			}
			if row.Direction {
				t.up += row.Traffic
			} else {
				t.down += row.Traffic
			}
		}
	}

	close(start)
	// Perform several legacy drains while writers are active.
	for i := 0; i < 40; i++ {
		collectLegacy()
	}

	batchTotals := map[string]*trafficTally{}
	stop := make(chan struct{})
	var reader sync.WaitGroup
	reader.Add(1)
	go func() {
		defer reader.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			batch := tracker.ReadTrafficBatch()
			for _, e := range batch.Inbound {
				batchTotals["inbound/"+e.Tag] = sumTally(batchTotals["inbound/"+e.Tag], e.Up, e.Down)
			}
			for _, e := range batch.Outbound {
				batchTotals["outbound/"+e.Tag] = sumTally(batchTotals["outbound/"+e.Tag], e.Up, e.Down)
			}
			for _, e := range batch.Users {
				batchTotals["display/"+e.Name] = sumTally(batchTotals["display/"+e.Name], e.Up, e.Down)
			}
			for _, e := range batch.Unmanaged {
				batchTotals["display/"+e.Tag] = sumTally(batchTotals["display/"+e.Tag], e.Up, e.Down)
			}
			if !tracker.AckTrafficBatch(batch.ID) {
				t.Errorf("ack failed")
				return
			}
		}
	}()

	writers.Wait()
	close(stop)
	reader.Wait()
	remainder := tracker.ReadTrafficBatch()
	for _, e := range remainder.Inbound {
		batchTotals["inbound/"+e.Tag] = sumTally(batchTotals["inbound/"+e.Tag], e.Up, e.Down)
	}
	for _, e := range remainder.Outbound {
		batchTotals["outbound/"+e.Tag] = sumTally(batchTotals["outbound/"+e.Tag], e.Up, e.Down)
	}
	for _, e := range remainder.Users {
		batchTotals["display/"+e.Name] = sumTally(batchTotals["display/"+e.Name], e.Up, e.Down)
	}
	for _, e := range remainder.Unmanaged {
		batchTotals["display/"+e.Tag] = sumTally(batchTotals["display/"+e.Tag], e.Up, e.Down)
	}

	for _, item := range []struct {
		key              string
		wantUp, wantDown int64
	}{
		{"display/alice", 3 * perDirection, 3 * perDirection},
		{"inbound/in", 4 * perDirection, 4 * perDirection},
		{"outbound/direct", 4 * perDirection, 4 * perDirection},
	} {
		var up, down int64
		if t := legacyTotals[item.key]; t != nil {
			up += t.up
			down += t.down
		}
		if t := batchTotals[item.key]; t != nil {
			up += t.up
			down += t.down
		}
		if up != item.wantUp || down != item.wantDown {
			t.Fatalf("%s conserved %d/%d, want %d/%d (legacy=%+v batch=%+v)",
				item.key, up, down, item.wantUp, item.wantDown, legacyTotals[item.key], batchTotals[item.key])
		}
	}
	if !tracker.AckTrafficBatch(remainder.ID) {
		t.Fatal("ack remainder failed")
	}
}
