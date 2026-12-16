package core

import (
	"math"
	"sort"
	"sync/atomic"
	"time"
)

// MaxOutstandingTrafficBatches is kept for source compatibility with the
// earlier draft. The settlement contract now permits exactly one unacknowledged
// batch at a time: ReadTrafficBatch returns the same immutable (Instance, ID,
// payload) until it is acknowledged, so overlapping windows can never be
// mistaken for independent deltas.
const MaxOutstandingTrafficBatches = 1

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

// TrafficBatch is an immutable snapshot of all traffic accumulated since the
// previous acknowledged batch (or legacy GetStats drain). Reading never resets
// counters. Only one batch is outstanding at a time: calling ReadTrafficBatch
// again before ack returns the exact same (Instance, ID, payload); after
// AckTrafficBatch succeeds, the next read returns a new batch containing only
// traffic that arrived after the acknowledged snapshot.
type TrafficBatch struct {
	ID        uint64       `json:"id"`
	Instance  string       `json:"instance"`
	SampledAt int64        `json:"sampledAt"`
	Inbound   []TagTraffic `json:"inbound"`
	Outbound  []TagTraffic `json:"outbound"`
	// Users carries all stable-ID fragments for compatibility. Only fragments
	// explicitly listed in UserSources.Confirmed can be billed.
	Users []UserTrafficDelta `json:"users"`
	// Unmanaged carries named traffic without a stable client id (name-only or
	// non-managed/auth protocols). It must never be billed to a client row.
	Unmanaged []TagTraffic `json:"unmanaged"`
	// A nil UserSources on a batch containing Users means that the old
	// sampler did not record any source evidence.
	UserSources     *TrafficBatchUserSources `json:"userSources,omitempty"`
	CounterOverflow bool                     `json:"counterOverflow,omitempty"`
}

// TrafficBatchUserSources records positive evidence from the same counter loads
// as Users. Every other stable-ID fragment is unverified. Anonymous carries
// the no-ID traffic that has no display name for the ordinary user history.
type TrafficBatchUserSources struct {
	Confirmed []UserTrafficDelta `json:"confirmed"`
	Anonymous []TagTraffic       `json:"anonymous,omitempty"`
}

func (batch TrafficBatch) ConfirmedUsers() []UserTrafficDelta {
	if batch.UserSources == nil {
		return nil
	}
	return batch.UserSources.Confirmed
}

type identityKey struct {
	ClientID  uint64
	Name      string
	confirmed bool
}

// trafficBatchSnapshot records the exact cumulative watermarks sampled to build
// the pending batch. Delta and ack upper bound both come from the same single
// load per direction per item.
type trafficBatchSnapshot struct {
	inbound    map[string]userTrafficTotal
	outbound   map[string]userTrafficTotal
	identity   map[identityKey]userTrafficTotal
	unmanaged  map[string]userTrafficTotal
	sources    map[*unmanagedSourceCounter]userTrafficTotal
	legacyUser map[string]userTrafficTotal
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
	buckets := t.identityByID[key.ClientID]
	bucket := identityBucket{name: key.Name, counter: counter}
	if !buckets.hasFirst {
		buckets.first = bucket
		buckets.hasFirst = true
	} else {
		buckets.extra = append(buckets.extra, bucket)
	}
	t.identityByID[key.ClientID] = buckets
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

// ReadTrafficBatch returns the one outstanding immutable delta batch, creating
// it on first call. If a batch is already pending (persistence failed or the
// acknowledgment was lost), the same Instance/ID/payload is returned again;
// traffic that arrived meanwhile stays unacknowledged and appears in the next
// batch only after this one is acknowledged. Counters are never reset.
func (t *SessionTracker) ReadTrafficBatch() TrafficBatch {
	t.access.Lock()
	t.batchMode = true
	if t.pendingBatch != nil {
		batch := cloneTrafficBatch(*t.pendingBatch)
		t.access.Unlock()
		sortTrafficBatch(&batch)
		return batch
	}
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
		inbound:    make(map[string]userTrafficTotal),
		outbound:   make(map[string]userTrafficTotal),
		identity:   make(map[identityKey]userTrafficTotal),
		unmanaged:  make(map[string]userTrafficTotal),
		legacyUser: make(map[string]userTrafficTotal),
	}
	readDelta := func(acked userTrafficTotal, up, down int64) (int64, int64) {
		if up < acked.up || down < acked.down {
			batch.CounterOverflow = true
		}
		return trafficDelta(acked, up, down)
	}
	for tag, counter := range t.inbounds {
		up := counter.read.Load()
		down := counter.write.Load()
		du, dd := readDelta(t.inboundAcked[tag], up, down)
		if du > 0 || dd > 0 {
			batch.Inbound = append(batch.Inbound, TagTraffic{Tag: tag, Up: du, Down: dd})
			snapshot.inbound[tag] = userTrafficTotal{up: up, down: down}
		}
	}
	for tag, counter := range t.outbounds {
		up := counter.read.Load()
		down := counter.write.Load()
		du, dd := readDelta(t.outboundAcked[tag], up, down)
		if du > 0 || dd > 0 {
			batch.Outbound = append(batch.Outbound, TagTraffic{Tag: tag, Up: du, Down: dd})
			snapshot.outbound[tag] = userTrafficTotal{up: up, down: down}
		}
	}
	sources := TrafficBatchUserSources{}
	for key, counter := range t.identities {
		up := counter.read.Load()
		down := counter.write.Load()
		du, dd := readDelta(t.identityAcked[key], up, down)
		if du > 0 || dd > 0 {
			item := UserTrafficDelta{ClientID: key.ClientID, Name: key.Name, Up: du, Down: dd}
			batch.Users = append(batch.Users, item)
			if key.confirmed {
				sources.Confirmed = append(sources.Confirmed, item)
			}
			snapshot.identity[key] = userTrafficTotal{up: up, down: down}
		}
	}
	addNoID := func(item TagTraffic) {
		if item.Tag == "" {
			sources.Anonymous = append(sources.Anonymous, item)
		} else {
			batch.Unmanaged = append(batch.Unmanaged, item)
		}
	}
	unmanagedTotals := make(map[string]TagTraffic)
	addUnmanaged := func(name string, up, down int64) {
		item := unmanagedTotals[name]
		if item.Up > math.MaxInt64-up || item.Down > math.MaxInt64-down {
			// Preserve both fragments so settlement can reject the overflow
			// without acknowledging a wrapped value.
			batch.CounterOverflow = true
			addNoID(item)
			item = TagTraffic{}
		}
		item.Tag = name
		item.Up += up
		item.Down += down
		unmanagedTotals[name] = item
	}
	for name, counter := range t.unmanaged {
		up := counter.read.Load()
		down := counter.write.Load()
		du, dd := readDelta(t.unmanagedAcked[name], up, down)
		if du > 0 || dd > 0 {
			addUnmanaged(name, du, dd)
			snapshot.unmanaged[name] = userTrafficTotal{up: up, down: down}
		}
	}
	for name, sources := range t.unmanagedSources {
		for _, entry := range sources {
			total := entry.snapshot()
			du, dd := readDelta(entry.acked, total.up, total.down)
			if du > 0 || dd > 0 {
				addUnmanaged(name, du, dd)
				if snapshot.sources == nil {
					snapshot.sources = make(map[*unmanagedSourceCounter]userTrafficTotal)
				}
				snapshot.sources[entry] = total
			}
		}
	}
	// Legacy display-name counters are zero placeholders for routed sessions,
	// but include direct/manual writes in no-ID compatibility mode.
	for name, counter := range t.users {
		up := counter.read.Load()
		down := counter.write.Load()
		du, dd := readDelta(t.userAcked[name], up, down)
		if du > 0 || dd > 0 {
			addUnmanaged(name, du, dd)
			snapshot.legacyUser[name] = userTrafficTotal{up: up, down: down}
		}
	}
	for _, item := range unmanagedTotals {
		addNoID(item)
	}
	if len(batch.Users) > 0 || len(sources.Anonymous) > 0 {
		batch.UserSources = &sources
	}
	t.pendingBatch = &batch
	t.pendingSnapshot = snapshot
	result := cloneTrafficBatch(batch)
	t.access.Unlock()
	sortTrafficBatch(&result)
	return result
}

// PendingTrafficBatch returns the currently unacknowledged immutable batch
// without creating a new one, for 06B reconciliation after a lost response.
func (t *SessionTracker) PendingTrafficBatch() (TrafficBatch, bool) {
	t.access.Lock()
	if t.pendingBatch == nil {
		t.access.Unlock()
		return TrafficBatch{}, false
	}
	batch := cloneTrafficBatch(*t.pendingBatch)
	t.access.Unlock()
	sortTrafficBatch(&batch)
	return batch, true
}

func cloneTrafficBatch(batch TrafficBatch) TrafficBatch {
	out := batch
	out.Inbound = append([]TagTraffic(nil), batch.Inbound...)
	out.Outbound = append([]TagTraffic(nil), batch.Outbound...)
	out.Users = append([]UserTrafficDelta(nil), batch.Users...)
	out.Unmanaged = append([]TagTraffic(nil), batch.Unmanaged...)
	if batch.UserSources != nil {
		out.UserSources = &TrafficBatchUserSources{
			Confirmed: append([]UserTrafficDelta(nil), batch.UserSources.Confirmed...),
			Anonymous: append([]TagTraffic(nil), batch.UserSources.Anonymous...),
		}
	}
	return out
}

// SortedCopy returns independent, canonically ordered slices for persistence.
func (batch TrafficBatch) SortedCopy() TrafficBatch {
	out := cloneTrafficBatch(batch)
	sortTrafficBatch(&out)
	return out
}

func sortTrafficBatch(batch *TrafficBatch) {
	sortTags := func(items []TagTraffic) {
		sort.Slice(items, func(i, j int) bool {
			a, b := items[i], items[j]
			if a.Tag != b.Tag {
				return a.Tag < b.Tag
			}
			if a.Up != b.Up {
				return a.Up < b.Up
			}
			return a.Down < b.Down
		})
	}
	sortUsers := func(items []UserTrafficDelta) {
		sort.Slice(items, func(i, j int) bool {
			a, b := items[i], items[j]
			if a.ClientID != b.ClientID {
				return a.ClientID < b.ClientID
			}
			if a.Name != b.Name {
				return a.Name < b.Name
			}
			if a.Up != b.Up {
				return a.Up < b.Up
			}
			return a.Down < b.Down
		})
	}
	sortTags(batch.Inbound)
	sortTags(batch.Outbound)
	sortUsers(batch.Users)
	sortTags(batch.Unmanaged)
	if batch.UserSources != nil {
		sortUsers(batch.UserSources.Confirmed)
		sortTags(batch.UserSources.Anonymous)
	}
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

// AckTrafficBatch acknowledges the pending batch only when batchID matches it.
// New traffic that arrived after the read remains unacknowledged and appears in
// the next batch. Acking an unknown, already acknowledged or superseded id
// returns false and changes nothing, so duplicate/late acks cannot swallow new
// quantity.
func (t *SessionTracker) AckTrafficBatch(batchID uint64) bool {
	if batchID == 0 {
		return false
	}
	t.access.Lock()
	defer t.access.Unlock()
	if t.pendingBatch == nil || t.pendingBatch.ID != batchID || t.pendingBatch.CounterOverflow || t.pendingSnapshot == nil {
		return false
	}
	snapshot := t.pendingSnapshot
	t.pendingBatch = nil
	t.pendingSnapshot = nil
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
	for entry, total := range snapshot.sources {
		entry.ack(total)
		t.releaseUnmanagedSourceLocked(entry)
	}
	for name, total := range snapshot.legacyUser {
		advanceNamedAck(t.userAcked, name, total)
	}
	return true
}
