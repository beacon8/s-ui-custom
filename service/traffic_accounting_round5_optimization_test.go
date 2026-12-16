package service

import (
	"fmt"
	"os"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	M "github.com/sagernet/sing/common/metadata"
)

func TestTrafficAccountingHistoryPartialBucketAndRepeatedUpdateBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		cA := model.Client{Name: "hist-new-a", Enable: true}
		cB := model.Client{Name: "hist-new-b", Enable: true}
		if err := db.Create(&cA).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&cB).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: cA.Id}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: cB.Id}).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		bindTrafficTargetForTest(t, acc, db)
		instance := "hist-instance"
		const sampledAt = int64(1700000000123)
		batch1 := core.TrafficBatch{
			Instance: instance, ID: 9601, SampledAt: sampledAt,
			Inbound:     []core.TagTraffic{{Tag: "hist-in", Up: 10, Down: 20}},
			Outbound:    []core.TagTraffic{{Tag: "hist-out-a", Up: 10, Down: 20}},
			Users:       []core.UserTrafficDelta{{ClientID: uint64(cA.Id), Name: cA.Name, Up: 10, Down: 20}},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(cA.Id), Name: cA.Name, Up: 10, Down: 20}}},
			Unmanaged:   []core.TagTraffic{{Tag: "hist-unmanaged-1", Up: 1, Down: 2}},
		}
		entry1 := persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 9601, EnableTraffic: true, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(cA.Id): 0}, Batch: batch1,
		})
		if _, err := acc.Settle(nil, db); err != nil {
			t.Fatalf("settle batch1: %v", err)
		}
		// Same bucket, now with new tags/clients so the PostgreSQL existing-bucket
		// UPDATE path must also insert the missing keys without re-adding old keys
		// twice.
		batch2 := core.TrafficBatch{
			Instance: instance, ID: 9602, SampledAt: sampledAt + 500,
			Inbound:  []core.TagTraffic{{Tag: "hist-in", Up: 12, Down: 14}},
			Outbound: []core.TagTraffic{{Tag: "hist-out-a", Up: 5, Down: 6}, {Tag: "hist-out-b", Up: 7, Down: 8}},
			Users: []core.UserTrafficDelta{
				{ClientID: uint64(cA.Id), Name: cA.Name, Up: 5, Down: 6},
				{ClientID: uint64(cB.Id), Name: cB.Name, Up: 7, Down: 8},
			},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{
				{ClientID: uint64(cA.Id), Name: cA.Name, Up: 5, Down: 6},
				{ClientID: uint64(cB.Id), Name: cB.Name, Up: 7, Down: 8},
			}},
			Unmanaged: []core.TagTraffic{{Tag: "hist-unmanaged-2", Up: 3, Down: 4}},
		}
		entry2 := persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 9602, EnableTraffic: true, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(cA.Id): 0, uint64(cB.Id): 0},
			PreviousKnown: true, PreviousBatchID: 9601, PreviousDigest: entry1.BatchDigest, Batch: batch2,
		})
		if _, err := acc.Settle(nil, db); err != nil {
			t.Fatalf("settle batch2: %v", err)
		}
		// Third batch same bucket with all-existing keys exercises repeated
		// additive conflict updates.
		batch3 := core.TrafficBatch{
			Instance: instance, ID: 9603, SampledAt: sampledAt + 900,
			Inbound:  []core.TagTraffic{{Tag: "hist-in", Up: 1, Down: 1}},
			Outbound: []core.TagTraffic{{Tag: "hist-out-a", Up: 2, Down: 2}, {Tag: "hist-out-b", Up: 3, Down: 3}},
			Users: []core.UserTrafficDelta{
				{ClientID: uint64(cA.Id), Name: cA.Name, Up: 2, Down: 2},
				{ClientID: uint64(cB.Id), Name: cB.Name, Up: 3, Down: 3},
			},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{
				{ClientID: uint64(cA.Id), Name: cA.Name, Up: 2, Down: 2},
				{ClientID: uint64(cB.Id), Name: cB.Name, Up: 3, Down: 3},
			}},
			Unmanaged: []core.TagTraffic{{Tag: "hist-unmanaged-1", Up: 1, Down: 1}, {Tag: "hist-unmanaged-2", Up: 2, Down: 2}},
		}
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 9603, EnableTraffic: true, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(cA.Id): 0, uint64(cB.Id): 0},
			PreviousKnown: true, PreviousBatchID: 9602, PreviousDigest: entry2.BatchDigest, Batch: batch3,
		})
		if _, err := acc.Settle(nil, db); err != nil {
			t.Fatalf("settle batch3: %v", err)
		}
		usage, _ := database.LoadClientUsage(db, []uint{cA.Id, cB.Id})
		if u := usage[cA.Id]; u.TotalUp != 17 || u.TotalDown != 28 {
			t.Fatalf("client A usage = %+v, want 17/28", u)
		}
		if u := usage[cB.Id]; u.TotalUp != 10 || u.TotalDown != 11 {
			t.Fatalf("client B usage = %+v, want 10/11", u)
		}
		type statRow struct {
			DateTime  int64
			Resource  string
			Tag       string
			Direction bool
			Traffic   int64
		}
		var rows []statRow
		if err := db.Model(&model.Stats{}).Select("date_time, resource, tag, direction, traffic").Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		got := make(map[string]int64, len(rows))
		for _, row := range rows {
			dir := "down"
			if row.Direction {
				dir = "up"
			}
			key := fmt.Sprintf("%d/%s/%s/%s", row.DateTime, row.Resource, row.Tag, dir)
			if _, dup := got[key]; dup {
				t.Fatalf("duplicate stats row for %s", key)
			}
			got[key] = row.Traffic
		}
		clientA := statsClientResource + "/" + statsClientTag(uint64(cA.Id))
		clientB := statsClientResource + "/" + statsClientTag(uint64(cB.Id))
		want := map[string]int64{
			"1699999980/inbound/hist-in/up":         23,
			"1699999980/inbound/hist-in/down":       35,
			"1699999980/outbound/hist-out-a/up":     17,
			"1699999980/outbound/hist-out-a/down":   28,
			"1699999980/outbound/hist-out-b/up":     10,
			"1699999980/outbound/hist-out-b/down":   11,
			"1699999980/" + clientA + "/up":         17,
			"1699999980/" + clientA + "/down":       28,
			"1699999980/" + clientB + "/up":         10,
			"1699999980/" + clientB + "/down":       11,
			"1699999980/user/hist-unmanaged-1/up":   2,
			"1699999980/user/hist-unmanaged-1/down": 3,
			"1699999980/user/hist-unmanaged-2/up":   5,
			"1699999980/user/hist-unmanaged-2/down": 6,
		}
		if len(rows) != len(want) {
			t.Fatalf("stats rows = %d, want %d: %+v", len(rows), len(want), got)
		}
		for key, amount := range want {
			if got[key] != amount {
				t.Fatalf("stats %s = %d, want %d (all=%+v)", key, got[key], amount, got)
			}
		}
		if historyRows := len(rows); historyRows != 14 {
			t.Fatalf("history row count = %d", historyRows)
		}
	})
}

func TestTrafficAccountingCapacityDeterministicBucketBoundaryBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		c := model.Client{Name: "cap-000000", Enable: true}
		if err := db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: c.Id}).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		tracker := core.NewSessionTracker()
		source := M.ParseSocksaddr("10.0.0.1:1234")
		destination := M.ParseSocksaddr("example.com:443")
		readBuf := make([]byte, 4096)
		writeBuf := make([]byte, 4096)
		for i := range writeBuf {
			writeBuf[i] = 'd'
		}
		// First cycle uses a legal huge bucket width forcing bucket 0; second
		// cycle uses the normal 60s bucket at real sampled time. Both are driven
		// by real Sample timestamps (no sleep, no hand-made batch, no clock
		// mutation), making the cross-bucket transition deterministic.
		firstOpts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 1 << 40}
		secondOpts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		capacityInjectTraffic(t, tracker, 0, 0, "cap-000000", "cap-out-000000", readBuf, writeBuf, source, destination)
		if _, err := acc.Sample(tracker, db, firstOpts); err != nil {
			t.Fatalf("sample bucket0 cycle: %v", err)
		}
		if _, err := acc.Settle(tracker, db); err != nil {
			t.Fatalf("settle bucket0 cycle: %v", err)
		}
		capacityInjectTraffic(t, tracker, 0, 1, "cap-000000", "cap-out-000000", readBuf, writeBuf, source, destination)
		if _, err := acc.Sample(tracker, db, secondOpts); err != nil {
			t.Fatalf("sample real bucket cycle: %v", err)
		}
		pending, ok := tracker.PendingTrafficBatch()
		if !ok || pending.SampledAt <= 0 {
			t.Fatalf("second pending = %+v ok=%v", pending, ok)
		}
		realBucket := pending.SampledAt/1000 - (pending.SampledAt/1000)%60
		if realBucket <= 0 || realBucket == 0 {
			t.Fatalf("unexpected real bucket %d from sampledAt %d", realBucket, pending.SampledAt)
		}
		if _, err := acc.Settle(tracker, db); err != nil {
			t.Fatalf("settle real bucket cycle: %v", err)
		}
		expectedUp := []int64{capacityUp(0, 0) + capacityUp(0, 1)}
		expectedDown := []int64{capacityDown(0, 0) + capacityDown(0, 1)}
		usageObs := capacityVerifyUsage(t, db, 1, expectedUp, expectedDown, pending.SampledAt/1000)
		if usageObs.ObservedTotalUp != expectedUp[0] || usageObs.ObservedTotalDown != expectedDown[0] {
			t.Fatalf("usage observation = %+v", usageObs)
		}
		histObs := capacityVerifyHistory(t, db, backendName(t), 1, []int64{0, realBucket})
		if histObs.Buckets != 2 || histObs.RawRows != 12 || histObs.UserDistinct != 1 || histObs.OutboundDistinct != 1 || histObs.InboundDistinct != 1 {
			t.Fatalf("deterministic cross-bucket history observation = %+v", histObs)
		}
		var bucketDates []int64
		if err := db.Raw(`SELECT date_time FROM stats GROUP BY date_time ORDER BY date_time`).Scan(&bucketDates).Error; err != nil {
			t.Fatal(err)
		}
		if len(bucketDates) != 2 || bucketDates[0] != 0 || bucketDates[1] != realBucket {
			t.Fatalf("observed bucket dates = %v, want [0 %d]", bucketDates, realBucket)
		}
	})
}

func backendName(t *testing.T) string {
	t.Helper()
	if os.Getenv("SUI_DB_TYPE") == config.DBPostgres {
		return "postgres"
	}
	return "sqlite"
}
