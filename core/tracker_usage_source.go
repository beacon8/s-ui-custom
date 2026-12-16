package core

import (
	"context"
	"runtime"
	"sync/atomic"
	"weak"

	"github.com/alireza0/s-ui/core/identity"
)

// TrafficOrigin records provenance supplied by the authenticated credential
// source. A display name, a zero client ID or an auth generation alone is not
// evidence of how the credential was configured.
type TrafficOrigin string

const (
	TrafficOriginUnknown TrafficOrigin = "unknown"
	TrafficOriginStatic  TrafficOrigin = "static"
	TrafficOriginPanel   TrafficOrigin = "panel"
)

type trafficOriginContextKey struct{}

type trafficOriginEvidence struct {
	origin   TrafficOrigin
	clientID uint64
}

// WithTrafficOrigin is the accounting-side handoff for a trusted credential
// source. For panel traffic, clientID is independently verified against the
// credential; zero means only the origin is proven. It does not change the
// connection's authentication or session identity.
func WithTrafficOrigin(ctx context.Context, origin TrafficOrigin, clientID uint64) context.Context {
	return context.WithValue(ctx, trafficOriginContextKey{}, trafficOriginEvidence{origin, clientID})
}

// UnmanagedTrafficSource is one no-ID accounting fragment from the same drain
// as LegacyStatsSample.Unmanaged. SourceID is tracker-local and zero for older
// name-only counters. Auth generation tokens never leave the tracker.
type UnmanagedTrafficSource struct {
	TagTraffic
	SourceID     uint64
	Origin       TrafficOrigin
	Inbound      string
	HasPrincipal bool
}

type unmanagedSourceKey struct {
	inbound      string
	generation   *identity.AuthGeneration
	origin       TrafficOrigin
	hasPrincipal bool
}

// The atomics share one allocation. Either returned pointer keeps this holder
// alive, even when its caller has dropped the connection and counter slices.
type unmanagedSourceHolder struct {
	read     atomic.Int64
	write    atomic.Int64
	observed userTrafficTotal // protected by tracker.access
}

type unmanagedSourceCounter struct {
	id      uint64
	name    string
	key     unmanagedSourceKey
	current weak.Pointer[unmanagedSourceHolder]
	active  *unmanagedSourceHolder // retained by sessions and outstanding copy leases
	holders int                    // current holder and any awaiting finalization after reuse
	refs    int                    // sessions that still own a reference to active
	total   userTrafficTotal
	acked   userTrafficTotal
}

func (b *unmanagedSourceCounter) observe(holder *unmanagedSourceHolder) {
	up, down := holder.read.Load(), holder.write.Load()
	b.total.up += up - holder.observed.up
	b.total.down += down - holder.observed.down
	holder.observed = userTrafficTotal{up: up, down: down}
}

func (b *unmanagedSourceCounter) snapshot() userTrafficTotal {
	if holder := b.current.Value(); holder != nil {
		b.observe(holder)
	}
	// A weak reference may clear before the finalizer runs. Keep everything
	// already observed visible during that interval.
	return b.total
}

func (b *unmanagedSourceCounter) ack(total userTrafficTotal) {
	b.acked.up = max(b.acked.up, total.up)
	b.acked.down = max(b.acked.down, total.down)
}

func (t *SessionTracker) loadUnmanagedSourceLocked(name string, key unmanagedSourceKey) (Counter, *unmanagedSourceCounter) {
	if t.unmanagedSources == nil {
		t.unmanagedSources = make(map[string]map[unmanagedSourceKey]*unmanagedSourceCounter)
	}
	sources := t.unmanagedSources[name]
	if sources == nil {
		sources = make(map[unmanagedSourceKey]*unmanagedSourceCounter)
		t.unmanagedSources[name] = sources
	}
	entry := sources[key]
	if entry == nil {
		t.nextUnmanagedSourceID++
		entry = &unmanagedSourceCounter{id: t.nextUnmanagedSourceID, name: name, key: key}
		sources[key] = entry
	}
	holder := entry.current.Value()
	if holder == nil {
		holder = &unmanagedSourceHolder{}
		entry.current = weak.Make(holder)
		entry.holders++
		tracker := weak.Make(t)
		owner := weak.Make(entry)
		// Writers outside a proven copy boundary can still leave unobserved
		// bytes. Neither the tracker nor the entry is rooted by the finalizer.
		runtime.SetFinalizer(holder, func(last *unmanagedSourceHolder) {
			t, entry := tracker.Value(), owner.Value()
			if t == nil || entry == nil {
				return
			}
			t.access.Lock()
			defer t.access.Unlock()
			entry.observe(last)
			entry.holders--
			t.releaseUnmanagedSourceLocked(entry)
		})
	}
	entry.active = holder
	entry.refs++
	return Counter{read: &holder.read, write: &holder.write}, entry
}

// The final owner observes the atomics before dropping the strong reference.
// Other owners keep the same holder synchronously readable until that point.
func (s *Session) releaseUsageSourceLocked() {
	if source := s.usageSource; source != nil {
		source.refs--
		if source.refs == 0 {
			source.observe(source.active)
			source.active = nil
		}
		s.usageSource = nil
	}
}

func (t *SessionTracker) releaseUnmanagedSourceLocked(entry *unmanagedSourceCounter) {
	if entry.refs > 0 || entry.holders > 0 || entry.total.up > entry.acked.up || entry.total.down > entry.acked.down {
		return
	}
	if entry.name != "" && entry.total != (userTrafficTotal{}) {
		if t.unmanagedCompleted == nil {
			t.unmanagedCompleted = make(map[string]userTrafficTotal)
		}
		total := t.unmanagedCompleted[entry.name]
		total.up += entry.total.up
		total.down += entry.total.down
		t.unmanagedCompleted[entry.name] = total
	}
	sources := t.unmanagedSources[entry.name]
	delete(sources, entry.key)
	if len(sources) == 0 {
		delete(t.unmanagedSources, entry.name)
	}
}

func (t *SessionTracker) unmanagedSourceCounterLocked(name string, key unmanagedSourceKey) Counter {
	if entry := t.unmanagedSources[name][key]; entry != nil {
		if holder := entry.current.Value(); holder != nil {
			return Counter{read: &holder.read, write: &holder.write}
		}
	}
	return Counter{}
}

func (t *SessionTracker) unmanagedNamesLocked() map[string]struct{} {
	names := make(map[string]struct{}, len(t.unmanaged)+len(t.unmanagedSources)+len(t.unmanagedCompleted)+len(t.users))
	for name := range t.unmanaged {
		names[name] = struct{}{}
	}
	for name := range t.unmanagedSources {
		if name != "" {
			names[name] = struct{}{}
		}
	}
	for name := range t.unmanagedCompleted {
		names[name] = struct{}{}
	}
	for name := range t.users {
		names[name] = struct{}{}
	}
	return names
}
