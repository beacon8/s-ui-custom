package core

import (
	"sort"
	"sync/atomic"
	"time"

	"github.com/alireza0/s-ui/logger"
)

// MaxOutstandingTrafficBatches bounds how many immutable batch snapshots the
// tracker retains for late acknowledgments. Monotonic counters stay intact when
// an old snapshot is evicted, so a lost acknowledgment can always be recovered
// by reading the next batch; only the evicted id stops being ackable.
const MaxOutstandingTrafficBatches = 32

// TagTraffic is one non-user resource delta in a traffic batch.
type TagTraffic struct {
	Tag  string `json:"tag"`
	Up   int64  `json:"up"`
	Down int64  `json:"down"`
}

// UserTrafficDelta is managed client traffic keyed by the stable client id.
// Name is the display/history name captured at authentication; ClientID is the
// only settlement key.
type UserTrafficDelta struct {
	ClientID uint64 `json:"clientId"`
	Name     string `json:"name,omitempty"`
	Up       int64  `json:"up"`
	Down     int64  `json:"down"`
}

// TrafficBatch is an immutable, read-only snapshot of all traffic accumulated
// since the last acknowledgment (or legacy GetStats drain). Reading does not
// reset counters; the service can persist the batch and then AckTrafficBatch.
// If persistence fails before ack, another ReadTrafficBatch returns the same
// unacknowledged bytes plus any new traffic. Traffic arriving after the read is
// not consumed by acking an older batch.
type TrafficBatch struct {
	ID        uint64             `json:"id"`
	Instance  string             `json:"instance"`
	SampledAt int64              `json:"sampledAt"`
	Inbound   []TagTraffic       `json:"inbound"`
	Outbound  []TagTraffic       `json:"outbound"`
	Users     []UserTrafficDelta `json:"users"`
	// Unmanaged carries named traffic without a stable client id (name-only or
	// non-managed/auth protocols). It must never be billed to a client row.
	Unmanaged []TagTraffic `json:"unmanaged"`
}

type identityKey struct {
	ClientID uint64
	Name     string
}

// trafficBatchSnapshot records the cumulative watermarks of every entry
// included in an issued batch. Ack advances the acknowledgment maps with max()
// so acking an older batch after newer traffic or a newer ack can never lower
// progress or swallow new bytes.
type trafficBatchSnapshot struct {
	inbound   map[string]userTrafficTotal
	outbound  map[string]userTrafficTotal
	identity  map[identityKey]userTrafficTotal
	unmanaged map[string]userTrafficTotal
}

func trafficDelta(acked userTrafficTotal, up, down int64) (int64, int64) {
	if up < acked.up {
		up = acked.up
	}
	if down < acked.down {
		down = acked.down
	}
	return up - acked.up, down - acked.down
}

func (t *SessionTracker) loadOrCreateIdentityCounterLocked(key identityKey) Counter {
	counter, loaded := t.identities[key]
	if loaded {
		return counter
	}
	counter = Counter{read: &atomic.Int64{}, write: &atomic.Int64{}}
	t.identities[key] = counter
	return counter
}

// TrafficBatchMode reports whether this tracker has switched to batch
// accounting. The switch is one-way per tracker instance: legacy GetStats then
// returns empty so the two consumers can never both drain the same bytes.
func (t *SessionTracker) TrafficBatchMode() bool {
	t.access.Lock()
	defer t.access.Unlock()
	return t.batchMode
}

// ReadTrafficBatch returns an immutable delta snapshot and switches the tracker
// into batch-accounting mode (legacy GetStats then returns empty and consumes
// nothing). It never resets live counters, so reading is non-destructive and
// safe before a failed persistence attempt.
func (t *SessionTracker) ReadTrafficBatch() TrafficBatch {
	t.access.Lock()
	t.batchMode = true
	if t.nextBatchID == 0 {
		t.nextBatchID = uint64(time.Now().UnixNano())
	}
	t.nextBatchID++
	batch := TrafficBatch{
		ID:        t.nextBatchID,
		Instance:  t.instanceID,
		SampledAt: time.Now().UnixMilli(),
	}
	snapshot := &trafficBatchSnapshot{
		inbound:   make(map[string]userTrafficTotal),
		outbound:  make(map[string]userTrafficTotal),
		identity:  make(map[identityKey]userTrafficTotal),
		unmanaged: make(map[string]userTrafficTotal),
	}
	for tag, counter := range t.inbounds {
		up, down := trafficDelta(t.inboundAcked[tag], counter.read.Load(), counter.write.Load())
		if up > 0 || down > 0 {
			batch.Inbound = append(batch.Inbound, TagTraffic{Tag: tag, Up: up, Down: down})
			snapshot.inbound[tag] = userTrafficTotal{up: counter.read.Load(), down: counter.write.Load()}
		}
	}
	for tag, counter := range t.outbounds {
		up, down := trafficDelta(t.outboundAcked[tag], counter.read.Load(), counter.write.Load())
		if up > 0 || down > 0 {
			batch.Outbound = append(batch.Outbound, TagTraffic{Tag: tag, Up: up, Down: down})
			snapshot.outbound[tag] = userTrafficTotal{up: counter.read.Load(), down: counter.write.Load()}
		}
	}
	for key, counter := range t.identities {
		up, down := trafficDelta(t.identityAcked[key], counter.read.Load(), counter.write.Load())
		if up > 0 || down > 0 {
			batch.Users = append(batch.Users, UserTrafficDelta{
				ClientID: key.ClientID,
				Name:     key.Name,
				Up:       up,
				Down:     down,
			})
			snapshot.identity[key] = userTrafficTotal{up: counter.read.Load(), down: counter.write.Load()}
		}
	}
	for name, counter := range t.unmanaged {
		up, down := trafficDelta(t.unmanagedAcked[name], counter.read.Load(), counter.write.Load())
		if up > 0 || down > 0 {
			batch.Unmanaged = append(batch.Unmanaged, TagTraffic{Tag: name, Up: up, Down: down})
			snapshot.unmanaged[name] = userTrafficTotal{up: counter.read.Load(), down: counter.write.Load()}
		}
	}
	if t.outstandingBatch == nil {
		t.outstandingBatch = make(map[uint64]*trafficBatchSnapshot)
	}
	t.outstandingBatch[batch.ID] = snapshot
	t.outstandingOrder = append(t.outstandingOrder, batch.ID)
	for len(t.outstandingOrder) > MaxOutstandingTrafficBatches {
		oldest := t.outstandingOrder[0]
		t.outstandingOrder = t.outstandingOrder[1:]
		if _, ok := t.outstandingBatch[oldest]; ok {
			delete(t.outstandingBatch, oldest)
			logger.Warning("dropping unacknowledged traffic batch snapshot ", oldest, ": too many outstanding batches")
		}
	}
	t.access.Unlock()

	sort.Slice(batch.Inbound, func(i, j int) bool { return batch.Inbound[i].Tag < batch.Inbound[j].Tag })
	sort.Slice(batch.Outbound, func(i, j int) bool { return batch.Outbound[i].Tag < batch.Outbound[j].Tag })
	sort.Slice(batch.Users, func(i, j int) bool {
		if batch.Users[i].ClientID != batch.Users[j].ClientID {
			return batch.Users[i].ClientID < batch.Users[j].ClientID
		}
		return batch.Users[i].Name < batch.Users[j].Name
	})
	sort.Slice(batch.Unmanaged, func(i, j int) bool { return batch.Unmanaged[i].Tag < batch.Unmanaged[j].Tag })
	return batch
}

func advanceNamedAck(acked map[string]userTrafficTotal, tag string, total userTrafficTotal) {
	prev := acked[tag]
	if total.up > prev.up {
		prev.up = total.up
	}
	if total.down > prev.down {
		prev.down = total.down
	}
	acked[tag] = prev
}

func advanceIdentityAck(acked map[identityKey]userTrafficTotal, key identityKey, total userTrafficTotal) {
	prev := acked[key]
	if total.up > prev.up {
		prev.up = total.up
	}
	if total.down > prev.down {
		prev.down = total.down
	}
	acked[key] = prev
}

// AckTrafficBatch acknowledges exactly the bytes included in batchID (by
// cumulative watermark). New traffic that arrived after the read remains
// unacknowledged. Acking an unknown, evicted or already acknowledged id returns
// false and changes nothing, so duplicate acks cannot swallow new quantity.
func (t *SessionTracker) AckTrafficBatch(batchID uint64) bool {
	if batchID == 0 {
		return false
	}
	t.access.Lock()
	defer t.access.Unlock()
	snapshot, ok := t.outstandingBatch[batchID]
	if !ok {
		return false
	}
	delete(t.outstandingBatch, batchID)
	for i, id := range t.outstandingOrder {
		if id == batchID {
			t.outstandingOrder = append(t.outstandingOrder[:i], t.outstandingOrder[i+1:]...)
			break
		}
	}
	for tag, total := range snapshot.inbound {
		advanceNamedAck(t.inboundAcked, tag, total)
	}
	for tag, total := range snapshot.outbound {
		advanceNamedAck(t.outboundAcked, tag, total)
	}
	for key, total := range snapshot.identity {
		advanceIdentityAck(t.identityAcked, key, total)
	}
	for name, total := range snapshot.unmanaged {
		advanceNamedAck(t.unmanagedAcked, name, total)
	}
	return true
}
