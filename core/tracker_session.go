package core

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/rateconv"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/trafficcontrol"
	"github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	"github.com/sagernet/sing/common/bufio/deadline"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"golang.org/x/time/rate"
)

type Counter struct {
	read  *atomic.Int64
	write *atomic.Int64
}

// trackerInstanceSeq distinguishes trackers across core restarts. The panel
// uses it to drop a stale speed baseline instead of comparing counters from
// two different boxes.
var trackerInstanceSeq atomic.Uint64

// userTrafficTotal is a cumulative traffic watermark used by the accounting
// acknowledgment maps. Live counters are monotonic, so reads never reset them.
type userTrafficTotal struct {
	up   int64
	down int64
}

// UserTraffic is one user's cumulative bytes in a speed snapshot. Up is what
// the client sent into the proxy, Down is what the proxy sent back.
type UserTraffic struct {
	Up   int64 `json:"up"`
	Down int64 `json:"down"`
}

// UserSpeedSnapshot is a read-only, non-destructive view of per-user byte
// counters. SampledAt is Unix milliseconds; the panel divides byte deltas by
// the actual interval between two snapshots.
type UserSpeedSnapshot struct {
	Running   bool                   `json:"running"`
	Instance  string                 `json:"instance"`
	SampledAt int64                  `json:"sampledAt"`
	Users     map[string]UserTraffic `json:"users"`
}

// UserRuntime is the bounded per-user status a client page needs: live
// connections, distinct IP details and cumulative traffic, all sampled at the
// same instant. It is read-only and never drains counters.
type UserRuntime struct {
	User        string       `json:"user"`
	Connections int          `json:"connections"`
	IPCount     int          `json:"ipCount"`
	IPs         []UserIPInfo `json:"ips"`
	Up          int64        `json:"up"`
	Down        int64        `json:"down"`
}

// UserRuntimeSnapshot is the response for a bounded page of users. Users keeps
// the request order and has one entry per distinct requested name.
type UserRuntimeSnapshot struct {
	Running   bool          `json:"running"`
	Instance  string        `json:"instance"`
	SampledAt int64         `json:"sampledAt"`
	Users     []UserRuntime `json:"users"`
}

// ClientRuntime is the stable-id runtime view for one managed client. Traffic
// is cumulative from the id's captured-name buckets (old and new names of the
// same id); connections and IPs come from stable-id indexes, never a current
// display-name lookup. Unmanaged same-name traffic is excluded.
type ClientRuntime struct {
	ClientID    uint64       `json:"clientId"`
	Connections int          `json:"connections"`
	IPCount     int          `json:"ipCount"`
	IPs         []UserIPInfo `json:"ips"`
	Up          int64        `json:"up"`
	Down        int64        `json:"down"`
	// Online follows the legacy online definition: a live routed connection
	// (including idle) or traffic drained in the most recent normal GetStats
	// cycle. ActivityKnown is false in batch mode, where no second online
	// publication exists; callers must not treat Online=false as trusted
	// offline without a live connection.
	Online bool `json:"online"`
	// Ambiguous is set when an unmanaged same-display-name live session or
	// recent unmanaged traffic exists for this target name. The display name
	// only vetoes attribution; it never affirms this stable id is online.
	Ambiguous bool `json:"ambiguous,omitempty"`
	// PeriodUp/PeriodDown are exact bytes drained in the most recent normal
	// GetStats period; PeriodKnown proves this stable id belonged to that
	// period (active delta or same-id membership at the previous boundary);
	// PeriodOverflow marks an unchecked sum across rename buckets.
	PeriodUp       int64 `json:"-"`
	PeriodDown     int64 `json:"-"`
	PeriodKnown    bool  `json:"-"`
	PeriodOverflow bool  `json:"-"`
}

// ClientRuntimeSnapshot is the batch response for stable client ids. Running
// is the availability flag (false when the core/tracker is not running; then
// SampledAt is zero and Clients is empty). When running, SampledAt is Unix
// milliseconds, Instance identifies the tracker generation, and Clients keeps
// the requested order with one zero-valued entry for unknown ids (ClientID 0
// is not addressable and is omitted). Rate is computed by callers from two
// snapshots of Up/Down with the same Instance and real elapsed time.
type ClientRuntimeSnapshot struct {
	Running   bool   `json:"running"`
	Instance  string `json:"instance"`
	SampledAt int64  `json:"sampledAt"`
	// ActivityKnown reports whether the recent-traffic online projection is
	// available (legacy GetStats mode). In batch mode it is false and a row
	// with zero connections cannot prove offline.
	ActivityKnown bool `json:"activityKnown"`
	// PeriodAvailable is true only after two consecutive normal GetStats
	// boundaries; PeriodDuration uses monotonic time.Sub and PeriodAge is the
	// same-lock snapshot now.Sub(lastBoundary). Internal rate fields never
	// appear in the existing JSON shape.
	PeriodAvailable bool            `json:"-"`
	PeriodDuration  time.Duration   `json:"-"`
	PeriodAge       time.Duration   `json:"-"`
	Clients         []ClientRuntime `json:"clients"`
}

// ClientSessionPage is one bounded page of a stable client id's live routed
// sessions, newest first. Running follows the same availability convention as
// ClientRuntimeSnapshot; Running=false has zero SampledAt and no sessions.
// NextCursor is passed back as beforeID/cursor for the next page.
type ClientSessionPage struct {
	ClientID   uint64        `json:"clientId"`
	Running    bool          `json:"running"`
	Total      int           `json:"total"`
	Sessions   []SessionInfo `json:"sessions"`
	NextCursor uint64        `json:"nextCursor,omitempty"`
	SampledAt  int64         `json:"sampledAt"`
}

// StrictClientSessionPage is the bounded stable-id session page for the
// strict continuation endpoint: the anchor must still exist in the same
// client index (O(1) lookup, invalid rather than falling back), the tracker
// instance must match, and Ambiguous reports unmanaged same-name activity.
type StrictClientSessionPage struct {
	ClientID        uint64
	Instance        string
	Total           int
	Sessions        []SessionInfo
	NextAnchor      uint64
	SampledAt       int64
	AnchorValid     bool
	InstanceMatched bool
	Ambiguous       bool
}

// UserRate is a client's bandwidth cap in Mbps. Zero means unlimited.
type UserRate struct {
	UpMbps   int `json:"upMbps"`
	DownMbps int `json:"downMbps"`
}

// rateWaiter is the part of rate.Limiter the forwarding path uses. Tests can
// substitute a fake without waiting on wall-clock time.
type rateWaiter interface {
	WaitN(ctx context.Context, n int) error
	Burst() int
}

type limiterBox struct {
	limiter rateWaiter
	changed chan struct{}
	mbps    int
}

// rateLimiter turns rate.Limiter's blocking wait into an interruptible one.
// When a user's rate changes the old box's changed channel is closed, so a
// queued read/write cancels its reservation and retries against the new box
// instead of sleeping out the old delay.
type rateLimiter struct {
	limiter *rate.Limiter
	changed <-chan struct{}
}

func (l *rateLimiter) Burst() int {
	return l.limiter.Burst()
}

func (l *rateLimiter) WaitN(ctx context.Context, n int) error {
	now := time.Now()
	reservation := l.limiter.ReserveN(now, n)
	if !reservation.OK() {
		return errors.New("rate limiter reservation is not possible")
	}
	delay := reservation.DelayFrom(now)
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		reservation.Cancel()
		return ctx.Err()
	case <-l.changed:
		reservation.Cancel()
		return errRateChanged
	}
}

// userRate is shared by every session of one client. The pointers are
// replaced atomically, so changing a rate or switching between limited and
// unlimited reaches connections that are already open.
type userRate struct {
	up   atomic.Pointer[limiterBox]
	down atomic.Pointer[limiterBox]
	// caps are owned by SessionTracker.access. They let SetUserRates tell an
	// unchanged direction from a changed one, so saving another client does
	// not refill this client's burst.
	upMbps   int
	downMbps int
}

var errRateChanged = errors.New("rate limit changed")

const (
	// A single forwarding call is capped so one read/write cannot ask for more
	// tokens than a bucket holds. Packet payloads are kept whole and their
	// tokens are requested in several chunks instead.
	maxRateChunk = 32 * 1024
)

// Session is one routed connection. The same counters it exposes are also
// wired into the aggregate maps below, so draining stats never has to walk the
// session list and traffic of a session that closed mid-cycle is not lost.
type Session struct {
	ID       uint64
	Inbound  string
	User     string
	Outbound string
	Network  string
	Source   M.Socksaddr
	// Client is the verified client address when a trusted relay supplied
	// one; otherwise it is Source.
	Client      M.Socksaddr
	Destination M.Socksaddr
	// Domain is the name the connection is really for: what the client asked
	// for, or what sniffing found when the client only sent an address.
	Domain    string
	Rule      string
	CreatedAt time.Time
	Upload    *atomic.Int64
	Download  *atomic.Int64

	// ClientID is the stable client id captured at authentication (0 for
	// unmanaged/unidentified traffic). IdentityName is the authenticated display
	// name captured with it; renaming later never changes an existing session.
	ClientID     uint64
	IdentityName string

	closer         io.Closer
	authGen        *identity.AuthGeneration
	usageUnmanaged bool
	usageSource    *unmanagedSourceCounter
	rate           *userRate
	ipKey          netip.Prefix
	listElem       *list.Element
	clientListElem *list.Element
	tagLinks       [4]tagSessionLink
	trafficDrain   trafficDrainCandidate
}

// SessionInfo is the snapshot handed to the API; the live atomics stay inside.
type SessionInfo struct {
	ID          string `json:"id"`
	ClientID    uint64 `json:"clientId,omitempty"`
	Inbound     string `json:"inbound,omitempty"`
	User        string `json:"user,omitempty"`
	Outbound    string `json:"outbound,omitempty"`
	Network     string `json:"network,omitempty"`
	Source      string `json:"source,omitempty"`
	Client      string `json:"client,omitempty"`
	Destination string `json:"destination,omitempty"`
	Domain      string `json:"domain,omitempty"`
	Rule        string `json:"rule,omitempty"`
	CreatedAt   int64  `json:"createdAt"`
	Upload      int64  `json:"up"`
	Download    int64  `json:"down"`
}

// userIPState is one distinct client IP of a user. sessions is the number of
// live routed connections using it; since is when the first of them arrived.
type userIPState struct {
	sessions int
	since    time.Time
	// order is the tracker-local first-created generation for this prefix;
	// orderElem is its position in clientIPOrder (clients only).
	order     uint64
	orderElem *list.Element
}

// UserIPInfo is one entry of the per-user IP list.
type UserIPInfo struct {
	IP       string `json:"ip"`
	Sessions int    `json:"sessions"`
	Since    int64  `json:"since"`
}

// UserIPSummary is the response of the per-user IP endpoint.
type UserIPSummary struct {
	Count int          `json:"count"`
	Limit int          `json:"limit"`
	IPs   []UserIPInfo `json:"ips"`
}

// UserSessionPage is one bounded page of a single user's live routed
// sessions, newest first. NextCursor is the last returned ID when another
// page exists and is passed back as beforeID.
type UserSessionPage struct {
	User       string        `json:"user,omitempty"`
	Total      int           `json:"total"`
	Sessions   []SessionInfo `json:"sessions"`
	NextCursor uint64        `json:"nextCursor,omitempty"`
	SampledAt  int64         `json:"sampledAt"`
}

const (
	DefaultSessionPageLimit = 50
	MaxSessionPageLimit     = 200
)

// userSessionIndex keeps one user's sessions in creation order (newest first)
// so reading or closing a user never walks every session on the server.
type userSessionIndex struct {
	live map[uint64]*Session
	// unmanaged counts live ClientID 0 sessions in this same-name bucket so
	// runtime ambiguity checks are O(1) per requested target name.
	unmanaged int
	order     *list.List
}

type tagSessionKey struct {
	resource string
	tag      string
}

type tagSessionLink struct {
	prev, next *Session
}

type tagSessionIndex struct {
	head  *Session
	total int
}

// tagSessionSlot must match tagSessionKeys. An endpoint shared by both sides
// uses the inbound slot, so the same session appears once in the union.
func tagSessionSlot(session *Session, key tagSessionKey) int {
	switch key.resource {
	case "inbound":
		if session.Inbound == key.tag {
			return 0
		}
	case "outbound":
		if session.Outbound == key.tag {
			return 1
		}
	case "endpoint":
		if session.Inbound == key.tag {
			return 2
		}
		if session.Outbound == key.tag {
			return 3
		}
	}
	return -1
}

// tagSessionKeys gives a session one endpoint membership per distinct side.
func tagSessionKeys(session *Session) [4]tagSessionKey {
	keys := [4]tagSessionKey{
		{"inbound", session.Inbound},
		{"outbound", session.Outbound},
		{"endpoint", session.Inbound},
	}
	if session.Outbound != session.Inbound {
		keys[3] = tagSessionKey{"endpoint", session.Outbound}
	}
	return keys
}

func takeSessionPage(index *userSessionIndex, beforeID uint64, limit int, elemOf func(*Session) *list.Element) ([]*Session, uint64) {
	var start *list.Element
	if beforeID > 0 {
		if cursor := index.live[beforeID]; cursor != nil {
			if elem := elemOf(cursor); elem != nil {
				start = elem.Next()
			}
		}
		if start == nil {
			start = index.order.Front()
			for start != nil && start.Value.(*Session).ID >= beforeID {
				start = start.Next()
			}
		}
	} else {
		start = index.order.Front()
	}
	picked := make([]*Session, 0, limit)
	var next uint64
	for elem := start; elem != nil; elem = elem.Next() {
		if len(picked) == limit {
			next = picked[len(picked)-1].ID
			break
		}
		picked = append(picked, elem.Value.(*Session))
	}
	return picked, next
}

// identityBuckets keeps the primary captured-name counter inline and only
// allocates a slice for rename history, so a 100k-client index stays compact.
type identityBucket struct {
	name    string
	counter Counter
}

type identityBuckets struct {
	first            identityBucket
	hasFirst         bool
	extra            []identityBucket
	firstBoundarySeq uint64
}

// periodTraffic is the exact per-stable-id delta for one normal GetStats
// period. overflow keeps the id active/online while making its rate unknown.
type periodTraffic struct {
	up       int64
	down     int64
	overflow bool
}

var _ adapter.ConnectionTracker = (*SessionTracker)(nil)

// SessionTracker replaces the former StatsTracker/ConnTracker pair: one wrap
// per connection that both counts traffic and keeps the session closable, so a
// user who was just removed from an inbound can actually be cut off.
type SessionTracker struct {
	access         sync.Mutex
	inbounds       map[string]Counter
	outbounds      map[string]Counter
	users          map[string]Counter
	sessions       map[uint64]*Session
	userSessions   map[string]*userSessionIndex
	clientSessions map[uint64]*userSessionIndex
	tagSessions    map[tagSessionKey]tagSessionIndex
	authSessions   map[*identity.AuthGeneration]map[uint64]*Session
	userLimits     map[string]int
	userConns      map[string]int
	userRates      map[string]*userRate

	userIPLimits  map[string]int
	userIPs       map[string]map[netip.Prefix]*userIPState
	clientIPs     map[uint64]map[netip.Prefix]*userIPState
	clientIPOrder map[uint64]*list.List
	nextIPOrder   uint64
	ipv4PrefixLen int
	ipv6PrefixLen int
	ipLimitDryRun bool

	instanceID string
	// Stable-id accounting ledger (see tracker_usage.go): monotonic counters
	// plus per-category acknowledgment watermarks and immutable read batches.
	identities            map[identityKey]Counter
	identityByID          map[uint64]identityBuckets
	unmanaged             map[string]Counter // pre-source compatibility counters
	unmanagedSources      map[string]map[unmanagedSourceKey]*unmanagedSourceCounter
	unmanagedCompleted    map[string]userTrafficTotal // cumulative only, grouped by name
	nextUnmanagedSourceID uint64
	inboundAcked          map[string]userTrafficTotal
	outboundAcked         map[string]userTrafficTotal
	userAcked             map[string]userTrafficTotal
	identityAcked         map[identityKey]userTrafficTotal
	unmanagedAcked        map[string]userTrafficTotal
	// recentTraffic is the read-only stable-id projection maintained under
	// access in the existing GetStats identities loop: exact per-id du/dd for
	// the most recent normal period, cleared by the next normal period.
	recentTraffic        map[uint64]periodTraffic
	recentUnmanagedNames map[string]struct{}
	statsBoundarySeq     uint64
	statsPrevBoundary    time.Time
	statsLastBoundary    time.Time
	nextBatchID          uint64
	pendingBatch         *TrafficBatch
	pendingSnapshot      *trafficBatchSnapshot
	batchMode            bool
	// identityRegistry is the current authorization snapshot (name -> client
	// id) for panel/speed display filtering; nil in standalone trackers falls
	// back to the newest authenticated identity seen per name.
	identityRegistry atomic.Pointer[identity.Registry]
	activeIdentity   map[string]uint64
	activeNameByID   map[uint64]string
	// nextID only has to be unique among live sessions, so it is a counter
	// rather than a UUID: this runs on every connection.
	nextID uint64
	// trafficDrain is the per-tracker admission/completion gate. It is inert
	// until SealTrafficDrain is called; guarded by access.
	trafficDrain trafficDrainState
}

func NewSessionTracker() *SessionTracker {
	return &SessionTracker{
		inbounds:             make(map[string]Counter),
		outbounds:            make(map[string]Counter),
		users:                make(map[string]Counter),
		sessions:             make(map[uint64]*Session),
		userSessions:         make(map[string]*userSessionIndex),
		clientSessions:       make(map[uint64]*userSessionIndex),
		authSessions:         make(map[*identity.AuthGeneration]map[uint64]*Session),
		userLimits:           make(map[string]int),
		userConns:            make(map[string]int),
		userRates:            make(map[string]*userRate),
		userIPLimits:         make(map[string]int),
		userIPs:              make(map[string]map[netip.Prefix]*userIPState),
		clientIPs:            make(map[uint64]map[netip.Prefix]*userIPState),
		clientIPOrder:        make(map[uint64]*list.List),
		ipv4PrefixLen:        32,
		ipv6PrefixLen:        64,
		instanceID:           fmt.Sprintf("%d-%d", time.Now().UnixNano(), trackerInstanceSeq.Add(1)),
		identities:           make(map[identityKey]Counter),
		identityByID:         make(map[uint64]identityBuckets),
		unmanaged:            make(map[string]Counter),
		inboundAcked:         make(map[string]userTrafficTotal),
		outboundAcked:        make(map[string]userTrafficTotal),
		userAcked:            make(map[string]userTrafficTotal),
		identityAcked:        make(map[identityKey]userTrafficTotal),
		unmanagedAcked:       make(map[string]userTrafficTotal),
		recentTraffic:        make(map[uint64]periodTraffic),
		recentUnmanagedNames: make(map[string]struct{}),
		nextBatchID:          uint64(time.Now().UnixNano()),
		activeIdentity:       make(map[string]uint64),
		activeNameByID:       make(map[uint64]string),
	}
}

// SetIdentityRegistry attaches the current authorization snapshot used by
// panel speed/runtime reads to keep old ids or unmanaged same-name traffic out
// of a managed client's display name. Core.NewBox wires the per-core registry.
func (t *SessionTracker) SetIdentityRegistry(registry *identity.Registry) {
	t.identityRegistry.Store(registry)
}

// IdentityRegistryMatches reports whether this tracker is attached to the
// exact authorization registry instance. Internal sample checks use it to prove
// the tracker and identity snapshot belong to the same Core/Box.
func (t *SessionTracker) IdentityRegistryMatches(registry *identity.Registry) bool {
	return t != nil && registry != nil && t.identityRegistry.Load() == registry
}

// SetUserIPLimits replaces the per-user distinct-IP limits. A limit <= 0
// means unlimited. Lowering a limit never evicts an IP that is already online:
// only a new IP is refused.
func (t *SessionTracker) SetUserIPLimits(limits map[string]int) {
	copied := make(map[string]int, len(limits))
	for user, limit := range limits {
		if user != "" && limit > 0 {
			copied[user] = limit
		}
	}
	t.access.Lock()
	t.userIPLimits = copied
	t.access.Unlock()
}

// SetIPPrefixes sets how addresses are collapsed into one IP. IPv4 defaults to
// /32 and IPv6 to /64 (one subscriber), so a rotating address inside the same
// IPv6 prefix is not counted as a new IP.
func (t *SessionTracker) SetIPPrefixes(ipv4PrefixLen, ipv6PrefixLen int) {
	t.access.Lock()
	defer t.access.Unlock()
	if ipv4PrefixLen > 0 && ipv4PrefixLen <= 32 {
		t.ipv4PrefixLen = ipv4PrefixLen
	}
	if ipv6PrefixLen > 0 && ipv6PrefixLen <= 128 {
		t.ipv6PrefixLen = ipv6PrefixLen
	}
}

// SetIPLimitDryRun only logs a would-be rejection; the connection is admitted
// and the IP is counted.
func (t *SessionTracker) SetIPLimitDryRun(enabled bool) {
	t.access.Lock()
	t.ipLimitDryRun = enabled
	t.access.Unlock()
}

// ActiveIPCounts returns the number of distinct IPs per user with a live
// session, for the client list overview.
func (t *SessionTracker) ActiveIPCounts() map[string]int {
	t.access.Lock()
	defer t.access.Unlock()
	counts := make(map[string]int, len(t.userIPs))
	for user, ips := range t.userIPs {
		if len(ips) > 0 {
			counts[user] = len(ips)
		}
	}
	return counts
}

// ActiveIPCountsFor returns the same counts narrowed to the requested users.
// Only those users' IP maps are inspected; no full map copy is made.
func (t *SessionTracker) ActiveIPCountsFor(users []string) map[string]int {
	t.access.Lock()
	defer t.access.Unlock()
	counts := make(map[string]int, len(users))
	for _, user := range users {
		if user == "" {
			continue
		}
		if ips := t.userIPs[user]; len(ips) > 0 {
			counts[user] = len(ips)
		}
	}
	return counts
}

type rawUserIP struct {
	prefix   netip.Prefix
	sessions int
	since    time.Time
}

// copyUserIPsLocked copies only the requested users' IP entries. The caller
// must hold access and formats addresses after releasing it.
func (t *SessionTracker) copyUserIPsLocked(users []string) (map[string][]rawUserIP, map[string]int) {
	raw := make(map[string][]rawUserIP, len(users))
	limits := make(map[string]int, len(users))
	for _, user := range users {
		if _, seen := raw[user]; seen {
			continue
		}
		ips := t.userIPs[user]
		items := make([]rawUserIP, 0, len(ips))
		for prefix, state := range ips {
			items = append(items, rawUserIP{prefix: prefix, sessions: state.sessions, since: state.since})
		}
		raw[user] = items
		limits[user] = t.userIPLimits[user]
	}
	return raw, limits
}

func formatUserIPSummary(items []rawUserIP, limit int) UserIPSummary {
	summary := UserIPSummary{Limit: limit, IPs: make([]UserIPInfo, 0, len(items))}
	for _, item := range items {
		summary.IPs = append(summary.IPs, UserIPInfo{
			IP:       item.prefix.String(),
			Sessions: item.sessions,
			Since:    item.since.Unix(),
		})
	}
	summary.Count = len(summary.IPs)
	sort.Slice(summary.IPs, func(i, j int) bool {
		return summary.IPs[i].Since > summary.IPs[j].Since
	})
	return summary
}

// UserIPs lists the distinct IPs of one user, newest first.
func (t *SessionTracker) UserIPs(user string) UserIPSummary {
	return t.UserIPSummaries([]string{user})[user]
}

// UserIPSummaries is the batch form of UserIPs for a client page. Only the
// requested users are copied under the lock; address formatting and sorting run
// after it is released.
func (t *SessionTracker) UserIPSummaries(users []string) map[string]UserIPSummary {
	t.access.Lock()
	raw, limits := t.copyUserIPsLocked(users)
	t.access.Unlock()
	summaries := make(map[string]UserIPSummary, len(raw))
	for user, items := range raw {
		summaries[user] = formatUserIPSummary(items, limits[user])
	}
	return summaries
}

// SetUserLimits replaces the per-user concurrent connection limits.
// A limit <= 0 means unlimited.
func (t *SessionTracker) SetUserLimits(limits map[string]int) {
	t.access.Lock()
	defer t.access.Unlock()
	next := make(map[string]int, len(limits))
	for user, limit := range limits {
		if user != "" && limit > 0 {
			next[user] = limit
		}
	}
	t.userLimits = next
}

// ActiveConns returns the current number of active tracked sessions for a user.
func (t *SessionTracker) ActiveConns(user string) int {
	t.access.Lock()
	defer t.access.Unlock()
	return t.userConns[user]
}

// ActiveConnections returns a snapshot of the active tracked sessions per user.
// The map is a copy: callers can read it after the tracker moves on.
func (t *SessionTracker) ActiveConnections() map[string]int {
	t.access.Lock()
	defer t.access.Unlock()
	active := make(map[string]int, len(t.userConns))
	for user, count := range t.userConns {
		active[user] = count
	}
	return active
}

// ActiveConnectionsFor narrows the active connection snapshot to the requested
// users. Users without live connections are omitted, matching ActiveConnections.
func (t *SessionTracker) ActiveConnectionsFor(users []string) map[string]int {
	t.access.Lock()
	defer t.access.Unlock()
	active := make(map[string]int, len(users))
	for _, user := range users {
		if user == "" {
			continue
		}
		if count := t.userConns[user]; count > 0 {
			active[user] = count
		}
	}
	return active
}

// SetUserRates replaces the per-user bandwidth caps. It updates the shared
// states in place: existing connections pick the new limits up on their next
// read or write, and a user missing from the map becomes unlimited.
func (t *SessionTracker) SetUserRates(rates map[string]UserRate) {
	t.access.Lock()
	defer t.access.Unlock()
	// Existing users first: a user missing from the map becomes unlimited,
	// while an unchanged user keeps both limiter objects (and their tokens).
	for user, state := range t.userRates {
		t.applyUserRateLocked(state, rates[user])
	}
	for user, caps := range rates {
		if user == "" {
			continue
		}
		state := t.userRates[user]
		if state == nil {
			state = &userRate{}
			t.userRates[user] = state
		}
		t.applyUserRateLocked(state, caps)
	}
}

// SetUserRateChanges is the narrow counterpart of SetUserRates: only the
// listed users are inspected or updated, so a dynamic policy transition for one
// account never walks or refills every other user's limiter. A zero cap makes
// that user unlimited, exactly as a missing entry does in SetUserRates.
func (t *SessionTracker) SetUserRateChanges(changes map[string]UserRate) {
	if len(changes) == 0 {
		return
	}
	t.access.Lock()
	defer t.access.Unlock()
	for user, caps := range changes {
		if user == "" {
			continue
		}
		state := t.userRates[user]
		if state == nil {
			if caps.UpMbps <= 0 && caps.DownMbps <= 0 {
				continue
			}
			state = &userRate{}
			t.userRates[user] = state
		}
		t.applyUserRateLocked(state, caps)
	}
}

// SetUserRate is the single-user form of SetUserRateChanges.
func (t *SessionTracker) SetUserRate(user string, caps UserRate) {
	if user == "" {
		return
	}
	t.SetUserRateChanges(map[string]UserRate{user: caps})
}

func (t *SessionTracker) applyUserRateLocked(state *userRate, caps UserRate) {
	if caps.UpMbps < 0 {
		caps.UpMbps = 0
	}
	if caps.DownMbps < 0 {
		caps.DownMbps = 0
	}
	if state.upMbps != caps.UpMbps {
		next, err := newRateLimiter(caps.UpMbps)
		if err == nil {
			old := state.up.Swap(next)
			if old != nil {
				close(old.changed)
			}
			state.upMbps = caps.UpMbps
		}
	}
	if state.downMbps != caps.DownMbps {
		next, err := newRateLimiter(caps.DownMbps)
		if err == nil {
			old := state.down.Swap(next)
			if old != nil {
				close(old.changed)
			}
			state.downMbps = caps.DownMbps
		}
	}
}

// rateStateLocked returns the shared rate state for a user, creating an
// unlimited one when needed. Keeping an entry for every authenticated user is
// what lets a later 0 -> limit change reach connections that started
// unlimited. The caller must hold access.
func (t *SessionTracker) rateStateLocked(user string) *userRate {
	if user == "" {
		return nil
	}
	state := t.userRates[user]
	if state == nil {
		state = &userRate{}
		t.userRates[user] = state
	}
	return state
}

func newRateLimiter(mbps int) (*limiterBox, error) {
	if mbps <= 0 {
		return nil, nil
	}
	bytesPerSecond, err := rateconv.BytesPerSecond(mbps)
	if err != nil {
		return nil, err
	}
	burst := bytesPerSecond / 8
	if burst < 16*1024 {
		burst = 16 * 1024
	}
	if burst > 256*1024 {
		burst = 256 * 1024
	}
	changed := make(chan struct{})
	return &limiterBox{
		limiter: &rateLimiter{
			limiter: rate.NewLimiter(rate.Limit(bytesPerSecond), int(burst)),
			changed: changed,
		},
		changed: changed,
		mbps:    mbps,
	}, nil
}

// waitN requests n tokens in chunks no larger than the bucket's burst. A UDP
// packet larger than the burst is therefore still sent whole, after several
// waits, rather than split.
func waitN(ctx context.Context, load func() rateWaiter, n int) error {
	for n > 0 {
		limiter := load()
		if limiter == nil {
			return nil
		}
		burst := limiter.Burst()
		if burst < 1 {
			burst = 1
		}
		chunk := n
		if chunk > burst {
			chunk = burst
		}
		if err := limiter.WaitN(ctx, chunk); err != nil {
			if errors.Is(err, errRateChanged) {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				continue
			}
			return err
		}
		n -= chunk
	}
	return nil
}

// rateConn sits between the raw inbound connection and the traffic counter, so
// every copy path (including buffer-based and spliced ones) passes through it.
type rateConn struct {
	N.ExtendedConn
	ctx  context.Context
	rate *userRate
	// appliedUpMbps records the upload cap whose receive buffer is already in
	// place, so hot updates only issue one syscall and unlimited connections
	// never touch the kernel's autotuning.
	appliedUpMbps atomic.Int32
}

// uploadReadBufferSize returns the receive buffer for an upload cap: roughly
// 300 ms of BDP, clamped high enough for a 250-500 ms RTT link but low enough
// that a short speed test cannot hide megabytes of kernel-buffered data ahead
// of the user-space limiter.
func uploadReadBufferSize(mbps int) int {
	bytesPerSecond := int64(mbps) * rateconv.BytesPerMbps
	target := bytesPerSecond * 3 / 10
	if target < 64*1024 {
		target = 64 * 1024
	}
	if target > 512*1024 {
		target = 512 * 1024
	}
	return int(target)
}

// applyReadBuffer walks the safe Upstream()/NetConn() chain for a connection
// that can tune its receive buffer and applies size. It never uses unsafe or
// reflection and leaves unsupported bottoms untouched.
func applyReadBuffer(conn any, size int) bool {
	current := conn
	for depth := 0; depth < 64 && current != nil; depth++ {
		if setter, ok := current.(interface{ SetReadBuffer(int) error }); ok {
			return setter.SetReadBuffer(size) == nil
		}
		if upstream, ok := current.(interface{ Upstream() any }); ok {
			current = upstream.Upstream()
			continue
		}
		if netConn, ok := current.(interface{ NetConn() net.Conn }); ok {
			current = netConn.NetConn()
			continue
		}
		return false
	}
	return false
}

func (c *rateConn) ensureUploadReadBuffer() {
	if c.rate == nil {
		return
	}
	box := c.rate.up.Load()
	if box == nil || box.mbps <= 0 {
		c.appliedUpMbps.Store(0)
		return
	}
	if c.appliedUpMbps.Load() == int32(box.mbps) {
		return
	}
	applyReadBuffer(c.ExtendedConn, uploadReadBufferSize(box.mbps))
	c.appliedUpMbps.Store(int32(box.mbps))
}

func (c *rateConn) limiter(upload bool) rateWaiter {
	var box *limiterBox
	if upload {
		box = c.rate.up.Load()
	} else {
		box = c.rate.down.Load()
	}
	if box == nil {
		return nil
	}
	return box.limiter
}

func (c *rateConn) wait(upload bool, n int) error {
	if n <= 0 {
		return nil
	}
	return waitN(c.ctx, func() rateWaiter {
		return c.limiter(upload)
	}, n)
}

func (c *rateConn) Read(p []byte) (int, error) {
	c.ensureUploadReadBuffer()
	if len(p) > maxRateChunk {
		p = p[:maxRateChunk]
	}
	n, err := c.ExtendedConn.Read(p)
	if n > 0 {
		if waitErr := c.wait(true, n); waitErr != nil {
			return n, waitErr
		}
	}
	return n, err
}

func (c *rateConn) ReadBuffer(buffer *buf.Buffer) error {
	c.ensureUploadReadBuffer()
	if err := c.ExtendedConn.ReadBuffer(buffer); err != nil {
		return err
	}
	if buffer.Len() > 0 {
		return c.wait(true, buffer.Len())
	}
	return nil
}

func (c *rateConn) Write(p []byte) (int, error) {
	total := 0
	for total < len(p) {
		chunk := p[total:]
		if len(chunk) > maxRateChunk {
			chunk = chunk[:maxRateChunk]
		}
		if err := c.wait(false, len(chunk)); err != nil {
			return total, err
		}
		n, err := c.ExtendedConn.Write(chunk)
		total += n
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}

func (c *rateConn) WriteBuffer(buffer *buf.Buffer) error {
	if buffer.Len() > 0 {
		if err := c.wait(false, buffer.Len()); err != nil {
			return err
		}
	}
	return c.ExtendedConn.WriteBuffer(buffer)
}

// Forward the optional framing hints so buffer allocation still reserves the
// headroom a protocol needs. Calculate* walks the wrapped chain without
// exposing Upstream() here, so the limiter stays in the unwrap chain.
func (c *rateConn) FrontHeadroom() int {
	return N.CalculateFrontHeadroom(c.ExtendedConn)
}

func (c *rateConn) RearHeadroom() int {
	return N.CalculateRearHeadroom(c.ExtendedConn)
}

// Forward the handshake callbacks through the limiter instead of exposing
// Upstream(). common.Cast stops at rateConn, so the callback is delivered and
// the data copy still has to pass through the limiter below it.
func (c *rateConn) HandshakeSuccess() error {
	return N.ReportHandshakeSuccess(c.ExtendedConn)
}

func (c *rateConn) HandshakeFailure(err error) error {
	return N.ReportHandshakeFailure(c.ExtendedConn, err)
}

func (c *rateConn) ConnHandshakeSuccess(conn net.Conn) error {
	return N.ReportConnHandshakeSuccess(c.ExtendedConn, conn)
}

// ratePacketConn mirrors rateConn for UDP: the payload stays in one packet,
// only the token request is split across the bucket's burst.
type ratePacketConn struct {
	N.PacketConn
	ctx  context.Context
	rate *userRate
}

func (c *ratePacketConn) wait(upload bool, n int) error {
	if n <= 0 {
		return nil
	}
	return waitN(c.ctx, func() rateWaiter {
		var box *limiterBox
		if upload {
			box = c.rate.up.Load()
		} else {
			box = c.rate.down.Load()
		}
		if box == nil {
			return nil
		}
		return box.limiter
	}, n)
}

func (c *ratePacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	destination, err := c.PacketConn.ReadPacket(buffer)
	if err == nil && buffer.Len() > 0 {
		if waitErr := c.wait(true, buffer.Len()); waitErr != nil {
			return destination, waitErr
		}
	}
	return destination, err
}

func (c *ratePacketConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	if buffer.Len() > 0 {
		if err := c.wait(false, buffer.Len()); err != nil {
			return err
		}
	}
	return c.PacketConn.WritePacket(buffer, destination)
}

func (c *ratePacketConn) FrontHeadroom() int {
	return N.CalculateFrontHeadroom(c.PacketConn)
}

func (c *ratePacketConn) RearHeadroom() int {
	return N.CalculateRearHeadroom(c.PacketConn)
}

func (c *ratePacketConn) HandshakeSuccess() error {
	return N.ReportHandshakeSuccess(c.PacketConn)
}

func (c *ratePacketConn) HandshakeFailure(err error) error {
	return N.ReportHandshakeFailure(c.PacketConn, err)
}

func (c *ratePacketConn) PacketConnHandshakeSuccess(conn net.PacketConn) error {
	return N.ReportPacketConnHandshakeSuccess(c.PacketConn, conn)
}

// ipKeyLocked collapses a client address into the prefix used for counting.
// The caller must hold access.
func (t *SessionTracker) ipKeyLocked(addr M.Socksaddr) netip.Prefix {
	if !addr.IsValid() || !addr.Addr.IsValid() {
		return netip.Prefix{}
	}
	ip := addr.Addr.Unmap()
	bits := 32
	prefixLen := t.ipv4PrefixLen
	if ip.Is6() {
		bits = 128
		prefixLen = t.ipv6PrefixLen
	}
	if prefixLen < 0 || prefixLen > bits {
		prefixLen = bits
	}
	return netip.PrefixFrom(ip, prefixLen).Masked()
}

func trackIPEntry(ips map[netip.Prefix]*userIPState, prefix netip.Prefix) {
	state := ips[prefix]
	if state == nil {
		state = &userIPState{since: time.Now()}
		ips[prefix] = state
	}
	state.sessions++
}

func releaseIPEntry(ips map[netip.Prefix]*userIPState, prefix netip.Prefix) {
	state := ips[prefix]
	if state == nil {
		return
	}
	state.sessions--
	if state.sessions <= 0 {
		delete(ips, prefix)
	}
}

func (t *SessionTracker) trackIPLocked(session *Session) {
	if !session.ipKey.IsValid() {
		return
	}
	if session.User != "" {
		ips := t.userIPs[session.User]
		if ips == nil {
			ips = make(map[netip.Prefix]*userIPState)
			t.userIPs[session.User] = ips
		}
		trackIPEntry(ips, session.ipKey)
	}
	if session.ClientID > 0 {
		t.trackClientIPLocked(session.ClientID, session.ipKey)
	}
}

func (t *SessionTracker) releaseIPLocked(session *Session) {
	if !session.ipKey.IsValid() {
		return
	}
	if session.User != "" {
		if ips := t.userIPs[session.User]; ips != nil {
			releaseIPEntry(ips, session.ipKey)
			if len(ips) == 0 {
				delete(t.userIPs, session.User)
			}
		}
	}
	if session.ClientID > 0 {
		t.releaseClientIPLocked(session.ClientID, session.ipKey)
	}
}

func formatIPKeys(ips map[netip.Prefix]*userIPState) string {
	keys := make([]string, 0, len(ips))
	for prefix := range ips {
		keys = append(keys, prefix.String())
	}
	sort.Strings(keys)
	result := ""
	for i, key := range keys {
		if i > 0 {
			result += ", "
		}
		result += key
	}
	return result
}

func (t *SessionTracker) loadOrCreateCounter(obj map[string]Counter, name string) Counter {
	counter, loaded := obj[name]
	if loaded {
		return counter
	}
	counter = Counter{read: &atomic.Int64{}, write: &atomic.Int64{}}
	obj[name] = counter
	return counter
}

// newSession registers a session without an authenticated identity context.
// It is retained for tests and callers that only have routing metadata.
func (t *SessionTracker) newSession(metadata adapter.InboundContext, matchedRule adapter.Rule, matchOutbound adapter.Outbound, network string) (*Session, []*atomic.Int64, []*atomic.Int64) {
	return t.newSessionWithContext(context.Background(), metadata, matchedRule, matchOutbound, network)
}

// newSessionWithContext registers the session and returns the counter slices
// to hand to the counting conn: index 0 is the session's own counter, the rest
// are the aggregates read by GetStats/TrafficBatch. The authenticated identity
// is read from ctx once here and never looked up again for the session's life.
func (t *SessionTracker) newSessionWithContext(ctx context.Context, metadata adapter.InboundContext, matchedRule adapter.Rule, matchOutbound adapter.Outbound, network string) (*Session, []*atomic.Int64, []*atomic.Int64) {
	principal, hasPrincipal := identity.PrincipalFromContext(ctx)
	identityName := metadata.User
	clientID := uint64(0)
	if hasPrincipal {
		clientID = principal.ClientID
		identityName = principal.Name
		if identityName == "" {
			identityName = metadata.User
		}
	}
	if hasPrincipal && !principal.AuthValidForInbound(metadata.Inbound) {
		return nil, nil, nil
	}
	var evidence trafficOriginEvidence
	if ctx != nil {
		evidence, _ = ctx.Value(trafficOriginContextKey{}).(trafficOriginEvidence)
	}
	origin := TrafficOriginUnknown
	confirmed := false
	switch evidence.origin {
	case TrafficOriginStatic:
		origin = TrafficOriginStatic
	case TrafficOriginPanel:
		if evidence.clientID == 0 || evidence.clientID == clientID {
			origin = TrafficOriginPanel
			confirmed = evidence.clientID != 0
		}
	}
	usageUnmanaged := clientID == 0 || origin == TrafficOriginStatic
	usageClientID := clientID
	if usageUnmanaged {
		usageClientID = 0
	}
	// An authenticated HTTP pipe has a separate accounting ID. Do not use
	// it for admission, Session.ClientID, or the old name-only close indexes.
	if ctx != nil && !hasPrincipal && origin != TrafficOriginStatic && network == N.NetworkTCP &&
		metadata.LastInbound == "" && metadata.InboundDetour == "" {
		if owner, ok := ctx.Value(httpPipeUsageKey{}).(httpPipeUsageOwner); ok && owner.clientID != 0 &&
			owner.inbound == metadata.Inbound && owner.name == metadata.User {
			usageClientID = owner.clientID
			confirmed = true
		}
	}
	user := metadata.User
	if user == "" && hasPrincipal && identityName != "" {
		user = identityName
	}
	// The router fills RouteRule and RouteOutbound in just before it calls the
	// trackers, so both are reused rather than formatted a second time: a rule's
	// String() is not free and this runs per connection.
	outbound := metadata.RouteOutbound
	if target := managedRouteTargetFromContext(ctx); target != "" {
		outbound = target
	}
	if outbound == "" && matchOutbound != nil {
		outbound = matchOutbound.Tag()
	}
	client := metadata.ClientAddr
	if !client.IsValid() {
		client = metadata.Source
	}
	session := &Session{
		Inbound:        metadata.Inbound,
		User:           user,
		ClientID:       clientID,
		IdentityName:   identityName,
		Outbound:       outbound,
		Network:        network,
		Source:         metadata.Source,
		Client:         client,
		Destination:    metadata.Destination,
		CreatedAt:      time.Now(),
		Upload:         &atomic.Int64{},
		Download:       &atomic.Int64{},
		usageUnmanaged: usageUnmanaged,
	}
	if hasPrincipal {
		session.authGen = principal.AuthGeneration()
	}
	// Same precedence as the clash API: what sniffing found wins, because the
	// destination is only a name when the client sent one.
	if metadata.Domain != "" {
		session.Domain = metadata.Domain
	} else {
		session.Domain = metadata.Destination.Fqdn
	}
	session.Rule = metadata.RouteRule
	if session.Rule == "" && matchedRule != nil {
		session.Rule = matchedRule.String()
	}

	readCounter := []*atomic.Int64{session.Upload}
	writeCounter := []*atomic.Int64{session.Download}

	t.access.Lock()
	defer t.access.Unlock()
	if t.trafficDrain.sealed {
		t.trafficDrain.rejected++
		t.notifyTrafficDrainLocked()
		return nil, nil, nil
	}
	// Re-check under the tracker lock: retirement happens before the revoke
	// scan, so either this rejects now or the revoke scan sees the session.
	if hasPrincipal && !principal.AuthValidForInbound(metadata.Inbound) {
		return nil, nil, nil
	}
	if session.User != "" {
		if limit := t.userLimits[session.User]; limit > 0 && t.userConns[session.User] >= limit {
			return nil, nil, nil
		}
	}
	if session.User != "" || clientID > 0 {
		session.ipKey = t.ipKeyLocked(session.Client)
	}
	if session.User != "" {
		if limit := t.userIPLimits[session.User]; limit > 0 && session.ipKey.IsValid() {
			ips := t.userIPs[session.User]
			if _, exists := ips[session.ipKey]; !exists && len(ips) >= limit {
				message := []any{"client ", session.User, " IP limit ", limit, ": refusing new IP ", session.ipKey}
				if len(ips) > 0 {
					message = append(message, ", online IPs: ", formatIPKeys(ips))
				}
				if t.ipLimitDryRun {
					logger.Warning(append(message, " (dry run)")...)
				} else {
					logger.Warning(message...)
					return nil, nil, nil
				}
			}
		}
	}
	t.nextID++
	session.ID = t.nextID
	if session.Inbound != "" {
		counter := t.loadOrCreateCounter(t.inbounds, session.Inbound)
		readCounter = append(readCounter, counter.read)
		writeCounter = append(writeCounter, counter.write)
	}
	if session.Outbound != "" {
		counter := t.loadOrCreateCounter(t.outbounds, session.Outbound)
		readCounter = append(readCounter, counter.read)
		writeCounter = append(writeCounter, counter.write)
	}
	if session.User != "" {
		// Keep the legacy display-name map entry for compatibility and direct
		// test writes, but routed sessions only increment the single canonical
		// identity/unmanaged bucket below so GetStats and batches share one
		// sample source and confirmation boundary.
		_ = t.loadOrCreateCounter(t.users, session.User)
		t.userConns[session.User]++
		session.rate = t.rateStateLocked(session.User)
	}
	if !usageUnmanaged {
		// Track the newest authenticated id/name pair only for standalone
		// trackers without an authorization registry. A same-name recreation
		// replaces the old id; a rename of the same id drops the old name
		// mapping so old and new names never double count in fallback mode.
		if t.identityRegistry.Load() == nil {
			if oldName, ok := t.activeNameByID[clientID]; ok && oldName != identityName {
				if t.activeIdentity[oldName] == clientID {
					delete(t.activeIdentity, oldName)
				}
			}
			if oldID, ok := t.activeIdentity[identityName]; ok && oldID != clientID {
				if t.activeNameByID[oldID] == identityName {
					delete(t.activeNameByID, oldID)
				}
			}
			t.activeIdentity[identityName] = clientID
			t.activeNameByID[clientID] = identityName
		}
	}
	if usageClientID != 0 {
		counter := t.loadOrCreateIdentityCounterLocked(identityKey{ClientID: usageClientID, Name: identityName, confirmed: confirmed})
		readCounter = append(readCounter, counter.read)
		writeCounter = append(writeCounter, counter.write)
	} else {
		counter, source := t.loadUnmanagedSourceLocked(identityName, unmanagedSourceKey{
			inbound: session.Inbound, generation: session.authGen, origin: origin, hasPrincipal: hasPrincipal,
		})
		session.usageSource = source
		readCounter = append(readCounter, counter.read)
		writeCounter = append(writeCounter, counter.write)
	}
	t.sessions[session.ID] = session
	for slot, key := range tagSessionKeys(session) {
		if key.tag == "" {
			continue
		}
		if t.tagSessions == nil {
			t.tagSessions = make(map[tagSessionKey]tagSessionIndex)
		}
		index := t.tagSessions[key]
		if index.head != nil {
			index.head.tagLinks[tagSessionSlot(index.head, key)].prev = session
		}
		session.tagLinks[slot].next = index.head
		index.head = session
		index.total++
		t.tagSessions[key] = index
	}
	if session.User != "" {
		index := t.userSessions[session.User]
		if index == nil {
			index = &userSessionIndex{live: make(map[uint64]*Session), order: list.New()}
			t.userSessions[session.User] = index
		}
		index.live[session.ID] = session
		if session.usageUnmanaged {
			index.unmanaged++
		}
		session.listElem = index.order.PushFront(session)
	}
	if session.ClientID > 0 {
		index := t.clientSessions[session.ClientID]
		if index == nil {
			index = &userSessionIndex{live: make(map[uint64]*Session), order: list.New()}
			t.clientSessions[session.ClientID] = index
		}
		index.live[session.ID] = session
		session.clientListElem = index.order.PushFront(session)
	}
	if session.authGen != nil {
		index := t.authSessions[session.authGen]
		if index == nil {
			index = make(map[uint64]*Session)
			t.authSessions[session.authGen] = index
		}
		index[session.ID] = session
	}
	t.trackIPLocked(session)
	t.registerTrafficDrainCandidateLocked(session, network)
	return session, readCounter, writeCounter
}

// removeSessionLocked unlinks a session from every index and releases the
// user's connection/IP counts. It returns false when the session is no longer
// live, so repeated closes can never double-release counters.
func (t *SessionTracker) removeSessionLocked(session *Session) bool {
	if _, ok := t.sessions[session.ID]; !ok {
		return false
	}
	delete(t.sessions, session.ID)
	for slot, key := range tagSessionKeys(session) {
		if key.tag == "" {
			continue
		}
		index := t.tagSessions[key]
		link := session.tagLinks[slot]
		if link.prev == nil {
			index.head = link.next
		} else {
			link.prev.tagLinks[tagSessionSlot(link.prev, key)].next = link.next
		}
		if link.next != nil {
			link.next.tagLinks[tagSessionSlot(link.next, key)].prev = link.prev
		}
		index.total--
		if index.total == 0 {
			delete(t.tagSessions, key)
		} else {
			t.tagSessions[key] = index
		}
	}
	session.tagLinks = [4]tagSessionLink{}
	if len(t.tagSessions) == 0 {
		t.tagSessions = nil
	}
	if session.User != "" {
		if index := t.userSessions[session.User]; index != nil {
			delete(index.live, session.ID)
			if session.usageUnmanaged && index.unmanaged > 0 {
				index.unmanaged--
			}
			if session.listElem != nil {
				index.order.Remove(session.listElem)
				session.listElem = nil
			}
			if len(index.live) == 0 {
				delete(t.userSessions, session.User)
			}
		}
		if n := t.userConns[session.User] - 1; n > 0 {
			t.userConns[session.User] = n
		} else {
			delete(t.userConns, session.User)
		}
	}
	if session.ClientID > 0 {
		if index := t.clientSessions[session.ClientID]; index != nil {
			delete(index.live, session.ID)
			if session.clientListElem != nil {
				index.order.Remove(session.clientListElem)
				session.clientListElem = nil
			}
			if len(index.live) == 0 {
				delete(t.clientSessions, session.ClientID)
			}
		}
	}
	if session.authGen != nil {
		if index := t.authSessions[session.authGen]; index != nil {
			delete(index, session.ID)
			if len(index) == 0 {
				delete(t.authSessions, session.authGen)
			}
		}
	}
	// A published connection wrapper can still reach the manager between
	// unlink and Close. Keep the source until either Close resolves an
	// unhanded route or the manager completes a taken-over route.
	candidate := session.trafficDrain
	canReachManager := candidate.state == trafficDrainCandidateUnhanded && session.closer != nil
	if !canReachManager && candidate.state != trafficDrainCandidateManagedTCP && candidate.state != trafficDrainCandidateManagedPacket {
		session.releaseUsageSourceLocked()
	}
	t.releaseIPLocked(session)
	return true
}

func (t *SessionTracker) leave(session *Session) {
	t.access.Lock()
	defer t.access.Unlock()
	t.removeSessionLocked(session)
	t.leaveTrafficDrainCandidateLocked(session)
	if session.trafficDrain.state != trafficDrainCandidateManagedTCP && session.trafficDrain.state != trafficDrainCandidateManagedPacket {
		session.releaseUsageSourceLocked()
	}
}

// cachedStreamConn owns the initial sniff buffers detached from one or more
// upstream bufio.CachedConn wrappers before any copy goroutine starts. The
// upstream CachedConn mutates a plain buffer field in both Read and Close,
// which races session close (reboot/kick/apply) against connectionCopy reads.
// The mutex here protects only bounded memory copies (never blocking network
// I/O or the underlying Close), so Close can still interrupt a blocked Read.
type cachedStreamConn struct {
	net.Conn
	mu          sync.Mutex
	buffers     []*buf.Buffer
	hasBuffered atomic.Bool
}

var _ N.ExtendedConn = (*cachedStreamConn)(nil)

func isTransparentStreamWrapper(current any) bool {
	switch current.(type) {
	case *bufio.CounterConn, trafficcontrol.Tracker:
		return true
	}
	replaceable, ok := current.(interface {
		ReaderReplaceable() bool
		WriterReplaceable() bool
	})
	return ok && replaceable.ReaderReplaceable() && replaceable.WriterReplaceable()
}

func isTransparentPacketWrapper(current any) bool {
	switch current.(type) {
	case *bufio.CounterPacketConn, trafficcontrol.Tracker:
		return true
	}
	replaceable, ok := current.(interface {
		ReaderReplaceable() bool
		WriterReplaceable() bool
	})
	return ok && replaceable.ReaderReplaceable() && replaceable.WriterReplaceable()
}

// retargetCachedStreamBuffers replaces the route's contiguous cached chain in
// place: the outer CachedConn's embedded Conn becomes a safe cachedStreamConn
// serving all detached buffers in order before the original bottom conn. The
// CachedConn itself stays in the wrapper chain, so outer counters, rate
// limiters and non-transparent transforms still see every cached byte exactly
// once, and the mutable CachedConn.buffer field is never touched again.
func retargetCachedStreamBuffers(conn net.Conn) {
	current := any(conn)
	for depth := 0; depth < 64 && current != nil; depth++ {
		switch current.(type) {
		case *deadline.Conn, *deadline.SerialConn:
			return
		case *bufio.CachedConn:
			retargetCachedConnChain(current.(*bufio.CachedConn))
			return
		}
		if !isTransparentStreamWrapper(current) {
			return
		}
		upstream, ok := current.(interface{ Upstream() any })
		if !ok {
			return
		}
		next := upstream.Upstream()
		if next == nil {
			return
		}
		current = next
	}
}

func retargetCachedConnChain(outer *bufio.CachedConn) {
	var buffers []*buf.Buffer
	current := outer
	var bottom net.Conn
	for current != nil {
		if buffer := current.ReadCached(); buffer != nil {
			if buffer.Len() > 0 {
				buffers = append(buffers, buffer)
			} else {
				buffer.Release()
			}
		}
		next := current.Conn
		if next == nil {
			break
		}
		if nextCached, ok := next.(*bufio.CachedConn); ok {
			current = nextCached
			continue
		}
		bottom = next
		break
	}
	if bottom == nil || len(buffers) == 0 {
		for _, buffer := range buffers {
			buffer.Release()
		}
		return
	}
	c := &cachedStreamConn{Conn: bottom, buffers: buffers}
	c.hasBuffered.Store(true)
	outer.Conn = c
}

func (c *cachedStreamConn) popBufferLocked() *buf.Buffer {
	for len(c.buffers) > 0 {
		buffer := c.buffers[0]
		c.buffers = c.buffers[1:]
		c.hasBuffered.Store(len(c.buffers) > 0)
		if buffer.Len() > 0 {
			return buffer
		}
		buffer.Release()
	}
	return nil
}

func (c *cachedStreamConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		c.mu.Lock()
		if len(c.buffers) == 0 {
			c.mu.Unlock()
			return c.Conn.Read(p)
		}
		buffer := c.buffers[0]
		if buffer.Len() == 0 {
			c.buffers = c.buffers[1:]
			c.hasBuffered.Store(len(c.buffers) > 0)
			c.mu.Unlock()
			buffer.Release()
			continue
		}
		n, err := buffer.Read(p)
		exhausted := buffer.Len() == 0
		if exhausted {
			c.buffers = c.buffers[1:]
			c.hasBuffered.Store(len(c.buffers) > 0)
		}
		c.mu.Unlock()
		if exhausted {
			buffer.Release()
		}
		if n > 0 {
			return n, nil
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return n, err
		}
	}
}

func (c *cachedStreamConn) ReadBuffer(buffer *buf.Buffer) error {
	if c.hasBuffered.Load() {
		return (&bufio.ExtendedReaderWrapper{Reader: c}).ReadBuffer(buffer)
	}
	if reader, ok := c.Conn.(N.ExtendedReader); ok {
		return reader.ReadBuffer(buffer)
	}
	return (&bufio.ExtendedReaderWrapper{Reader: c.Conn}).ReadBuffer(buffer)
}

type shortWriteGuard struct {
	writer io.Writer
}

func (w shortWriteGuard) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	if err == nil && n != len(p) {
		return n, io.ErrShortWrite
	}
	return n, err
}

func (c *cachedStreamConn) WriteBuffer(buffer *buf.Buffer) error {
	if writer, ok := c.Conn.(N.ExtendedWriter); ok {
		return writer.WriteBuffer(buffer)
	}
	// Reuse the installed adapter: it defers buffer.Release until Write
	// returns, and shortWriteGuard turns a short nil-error write into an error.
	return (&bufio.ExtendedWriterWrapper{Writer: shortWriteGuard{writer: c.Conn}}).WriteBuffer(buffer)
}

func (c *cachedStreamConn) ReadCached() *buf.Buffer {
	c.mu.Lock()
	buffer := c.popBufferLocked()
	c.mu.Unlock()
	return buffer
}

func (c *cachedStreamConn) WriteTo(w io.Writer) (int64, error) {
	c.mu.Lock()
	buffers := c.buffers
	c.buffers = nil
	c.hasBuffered.Store(false)
	c.mu.Unlock()
	var written int64
	for i, buffer := range buffers {
		if buffer.Len() > 0 {
			n, err := w.Write(buffer.Bytes())
			written += int64(n)
			if err != nil {
				for _, rest := range buffers[i:] {
					rest.Release()
				}
				return written, err
			}
			if n != buffer.Len() {
				for _, rest := range buffers[i:] {
					rest.Release()
				}
				return written, io.ErrShortWrite
			}
		}
		buffer.Release()
	}
	if wt, ok := c.Conn.(io.WriterTo); ok {
		n, err := wt.WriteTo(w)
		return written + n, err
	}
	n, err := bufio.Copy(w, c.Conn)
	return written + n, err
}

func (c *cachedStreamConn) ReadFrom(r io.Reader) (int64, error) {
	return bufio.Copy(c.Conn, r)
}

func (c *cachedStreamConn) Close() error {
	c.mu.Lock()
	buffers := c.buffers
	c.buffers = nil
	c.hasBuffered.Store(false)
	c.mu.Unlock()
	for _, buffer := range buffers {
		buffer.Release()
	}
	return c.Conn.Close()
}

func (c *cachedStreamConn) Upstream() any {
	return c.Conn
}

func (c *cachedStreamConn) ReaderReplaceable() bool {
	return !c.hasBuffered.Load()
}

func (c *cachedStreamConn) WriterReplaceable() bool {
	return true
}

func (c *cachedStreamConn) UpstreamReader() any {
	return c.Conn
}

func (c *cachedStreamConn) UpstreamWriter() any {
	return c.Conn
}

type cachedPacketEntry struct {
	buffer      *buf.Buffer
	destination M.Socksaddr
}

// cachedPacketConn owns initial sniffed packet buffers detached from upstream
// bufio.CachedPacketConn wrappers, avoiding the same mutable-buffer Close/read
// race as cachedStreamConn. The mutex protects only buffer ownership, never
// blocking packet I/O or underlying Close.
type cachedPacketConn struct {
	N.PacketConn
	mu          sync.Mutex
	packets     []cachedPacketEntry
	hasBuffered atomic.Bool
}

// retargetCachedPacketBuffers is the packet counterpart: replace the
// contiguous CachedPacketConn chain in place below outer counters/transforms.
func retargetCachedPacketBuffers(conn N.PacketConn) {
	current := any(conn)
	for depth := 0; depth < 64 && current != nil; depth++ {
		switch current.(type) {
		case *deadline.PacketConn, *deadline.SerialPacketConn:
			return
		case *bufio.CachedPacketConn:
			retargetCachedPacketChain(current.(*bufio.CachedPacketConn))
			return
		}
		if !isTransparentPacketWrapper(current) {
			return
		}
		upstream, ok := current.(interface{ Upstream() any })
		if !ok {
			return
		}
		next := upstream.Upstream()
		if next == nil {
			return
		}
		current = next
	}
}

func retargetCachedPacketChain(outer *bufio.CachedPacketConn) {
	var entries []cachedPacketEntry
	current := outer
	var bottom N.PacketConn
	for current != nil {
		if packet := current.ReadCachedPacket(); packet != nil {
			if packet.Buffer != nil && packet.Buffer.Len() > 0 {
				entries = append(entries, cachedPacketEntry{buffer: packet.Buffer, destination: packet.Destination})
			} else if packet.Buffer != nil {
				packet.Buffer.Release()
			}
			N.PutPacketBuffer(packet)
		}
		next := current.PacketConn
		if next == nil {
			break
		}
		if nextCached, ok := next.(*bufio.CachedPacketConn); ok {
			current = nextCached
			continue
		}
		bottom = next
		break
	}
	if bottom == nil || len(entries) == 0 {
		for _, entry := range entries {
			entry.buffer.Release()
		}
		return
	}
	c := &cachedPacketConn{PacketConn: bottom, packets: entries}
	c.hasBuffered.Store(true)
	outer.PacketConn = c
}

func (c *cachedPacketConn) popPacketLocked() *cachedPacketEntry {
	if len(c.packets) == 0 {
		return nil
	}
	entry := c.packets[0]
	c.packets = c.packets[1:]
	c.hasBuffered.Store(len(c.packets) > 0)
	return &entry
}

func (c *cachedPacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	c.mu.Lock()
	entry := c.popPacketLocked()
	c.mu.Unlock()
	if entry == nil {
		return c.PacketConn.ReadPacket(buffer)
	}
	_, err := buffer.ReadOnceFrom(entry.buffer)
	entry.buffer.Release()
	if err != nil {
		return M.Socksaddr{}, err
	}
	return entry.destination, nil
}

func (c *cachedPacketConn) ReadCachedPacket() *N.PacketBuffer {
	c.mu.Lock()
	entry := c.popPacketLocked()
	c.mu.Unlock()
	if entry == nil {
		return nil
	}
	packet := N.NewPacketBuffer()
	*packet = N.PacketBuffer{Buffer: entry.buffer, Destination: entry.destination}
	return packet
}

func (c *cachedPacketConn) Close() error {
	c.mu.Lock()
	packets := c.packets
	c.packets = nil
	c.hasBuffered.Store(false)
	c.mu.Unlock()
	for _, entry := range packets {
		entry.buffer.Release()
	}
	return c.PacketConn.Close()
}

func (c *cachedPacketConn) Upstream() any {
	return c.PacketConn
}

func (c *cachedPacketConn) ReaderReplaceable() bool {
	return !c.hasBuffered.Load()
}

func (c *cachedPacketConn) WriterReplaceable() bool {
	return true
}

func (c *cachedPacketConn) UpstreamReader() any {
	return c.PacketConn
}

// attachSessionCloser publishes the closer only while the session is still
// live after its pre-copy setup (absorb/build) completed outside the lock. If a
// revoke already removed the session, the caller closes the late connection
// before handing it to copy.
func (t *SessionTracker) attachSessionCloser(session *Session, closer io.Closer) bool {
	t.access.Lock()
	defer t.access.Unlock()
	if t.trafficDrain.sealed {
		return false
	}
	current, ok := t.sessions[session.ID]
	if !ok || current != session {
		return false
	}
	session.closer = closer
	return true
}

func (t *SessionTracker) RoutedConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, matchedRule adapter.Rule, matchOutbound adapter.Outbound) net.Conn {
	session, readCounter, writeCounter := t.newSessionWithContext(ctx, metadata, matchedRule, matchOutbound, N.NetworkTCP)
	if session == nil {
		_ = conn.Close()
		if t.trafficDrainIsSealed() {
			return &trafficDrainRejectedConn{Conn: conn, tracker: t}
		}
		return conn
	}
	retargetCachedStreamBuffers(conn)
	var cancel context.CancelFunc
	extended := bufio.NewExtendedConn(conn)
	if session.rate != nil {
		var rateCtx context.Context
		rateCtx, cancel = context.WithCancel(context.Background())
		rate := &rateConn{ExtendedConn: extended, ctx: rateCtx, rate: session.rate}
		rate.ensureUploadReadBuffer()
		extended = rate
	}
	// The limiter goes inside the counter so the copy/splice fast paths still
	// observe it; the counter itself is not replaceable, so unwrapping stops
	// there.
	tracked := &sessionConn{
		ExtendedConn: bufio.NewInt64CounterConn(extended, readCounter, writeCounter),
		tracker:      t,
		session:      session,
		cancel:       cancel,
	}
	if !t.attachSessionCloser(session, tracked) {
		t.rejectUnhandedTrafficDrainCandidate(session)
		_ = tracked.Close()
	}
	return tracked
}

func (t *SessionTracker) RoutedPacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext, matchedRule adapter.Rule, matchOutbound adapter.Outbound) N.PacketConn {
	session, readCounter, writeCounter := t.newSessionWithContext(ctx, metadata, matchedRule, matchOutbound, N.NetworkUDP)
	if session == nil {
		_ = conn.Close()
		if t.trafficDrainIsSealed() {
			return &trafficDrainRejectedPacketConn{PacketConn: conn, tracker: t}
		}
		return conn
	}
	retargetCachedPacketBuffers(conn)
	var cancel context.CancelFunc
	extended := conn
	if session.rate != nil {
		var rateCtx context.Context
		rateCtx, cancel = context.WithCancel(context.Background())
		extended = &ratePacketConn{PacketConn: conn, ctx: rateCtx, rate: session.rate}
	}
	tracked := &sessionPacketConn{
		PacketConn: bufio.NewInt64CounterPacketConn(extended, readCounter, nil, writeCounter, nil),
		tracker:    t,
		session:    session,
		cancel:     cancel,
	}
	if !t.attachSessionCloser(session, tracked) {
		t.rejectUnhandedTrafficDrainCandidate(session)
		_ = tracked.Close()
	}
	return tracked
}

func (t *SessionTracker) RoutedFlow(ctx context.Context, metadata adapter.InboundContext, matchedRule adapter.Rule, matchOutbound adapter.Outbound) tun.FlowTracker {
	return nil
}

func addPeriodBytes(cur, delta int64) (int64, bool) {
	if delta <= 0 {
		return cur, true
	}
	if cur > math.MaxInt64-delta {
		return cur, false
	}
	return cur + delta, true
}

// LegacyStatsSample contains compatibility and source-aware views of one drain.
type LegacyStatsSample struct {
	// Stats keeps the legacy history and online projection, including mixed
	// user rows that may already be represented in Users and Unmanaged.
	// Never use these rows to charge a client.
	Stats []model.Stats
	// Users preserves the existing captured-ID projection for compatibility.
	// For settlement that requires independently proven credential ownership,
	// use ConfirmedUsers. Neither a name nor an unverified ID claim is proof.
	Users []UserTrafficDelta
	// ConfirmedUsers and UnverifiedUsers partition Users without re-sampling.
	// UnverifiedUsers retains the legacy ID claims for investigation only.
	ConfirmedUsers  []UserTrafficDelta
	UnverifiedUsers []UserTrafficDelta
	// Unmanaged is the existing name-only projection. Tags can repeat and do
	// not establish client ownership. UnmanagedSources also preserves origin
	// and per-source amounts, including anonymous flows. All slices are unordered.
	Unmanaged        []TagTraffic
	UnmanagedSources []UnmanagedTrafficSource
	// HistoryOverflow means a name's compatibility projection exceeded int64.
	// The raw Users and Unmanaged fragments do not depend on that projection.
	HistoryOverflow bool
}

// GetStats returns the legacy projection of all traffic accumulated since the
// previous GetStats call (or previous batch acknowledgment). It keeps the
// original model.Stats shape and display-name/tag projection. Routed traffic is
// sampled once from the same identity/unmanaged counters and acknowledgment
// watermarks used by ReadTrafficBatch, so switching from legacy drains to batch
// mode cannot lose or double-count bytes at the boundary. Once batch mode is
// active this returns empty and consumes nothing.
func (t *SessionTracker) GetStats() *[]model.Stats {
	return t.drainLegacyStats(nil)
}

// DrainLegacyStats consumes the same window as GetStats and additionally
// returns its exact per-source accounting deltas. In batch mode it returns
// an empty sample and leaves the batch consumer's watermarks untouched.
func (t *SessionTracker) DrainLegacyStats() LegacyStatsSample {
	var sample LegacyStatsSample
	sample.Stats = *t.drainLegacyStats(&sample)
	return sample
}

func (t *SessionTracker) drainLegacyStats(sample *LegacyStatsSample) *[]model.Stats {
	t.access.Lock()
	defer t.access.Unlock()
	if t.batchMode {
		s := []model.Stats{}
		return &s
	}
	// Capture the clock only after queueing so the timestamp and the period
	// boundary correspond to the same lock acquisition.
	now := time.Now()
	if sample == nil {
		return t.getStatsAtLocked(now)
	}
	return t.collectLegacyStatsAtLocked(now, sample)
}

// getStatsAtLocked runs with t.access already held and batch mode disabled.
// Its explicit clock is also used by the runtime period tests.
func (t *SessionTracker) getStatsAtLocked(now time.Time) *[]model.Stats {
	return t.collectLegacyStatsAtLocked(now, nil)
}

func (t *SessionTracker) collectLegacyStatsAtLocked(now time.Time, sample *LegacyStatsSample) *[]model.Stats {
	s := []model.Stats{}
	if t.statsBoundarySeq == 0 {
		t.statsLastBoundary = now
	} else {
		t.statsPrevBoundary = t.statsLastBoundary
		t.statsLastBoundary = now
	}
	t.statsBoundarySeq++
	seq := t.statsBoundarySeq
	dt := now.Unix()
	appendStat := func(resource, tag string, down, up int64) {
		if down > 0 {
			s = append(s, model.Stats{DateTime: dt, Resource: resource, Tag: tag, Direction: false, Traffic: down})
		}
		if up > 0 {
			s = append(s, model.Stats{DateTime: dt, Resource: resource, Tag: tag, Direction: true, Traffic: up})
		}
	}
	userDeltas := make(map[string]*userTrafficTotal)
	addUserDelta := func(name string, up, down int64) {
		if name == "" || (up <= 0 && down <= 0) {
			return
		}
		total := userDeltas[name]
		if total == nil {
			total = &userTrafficTotal{}
			userDeltas[name] = total
		}
		if sample != nil && (total.up > math.MaxInt64-up || total.down > math.MaxInt64-down) {
			sample.HistoryOverflow = true
		}
		total.up += up
		total.down += down
	}

	for inbound, counter := range t.inbounds {
		up, down := counter.read.Load(), counter.write.Load()
		du, dd := trafficDelta(t.inboundAcked[inbound], up, down)
		advanceNamedAck(t.inboundAcked, inbound, userTrafficTotal{up: up, down: down})
		appendStat("inbound", inbound, dd, du)
	}
	for outbound, counter := range t.outbounds {
		up, down := counter.read.Load(), counter.write.Load()
		du, dd := trafficDelta(t.outboundAcked[outbound], up, down)
		advanceNamedAck(t.outboundAcked, outbound, userTrafficTotal{up: up, down: down})
		appendStat("outbound", outbound, dd, du)
	}
	// Each user-level counter is sampled once per direction; its delta and the
	// advanced acknowledgment watermark come from the same sampled values. The
	// same du/dd under the same lock maintains the stable-id recent-activity
	// projection used by read-only runtime summaries (cleared next normal empty
	// period; unmanaged traffic is never added).
	recentTraffic := make(map[uint64]periodTraffic)
	for key, counter := range t.identities {
		up, down := counter.read.Load(), counter.write.Load()
		du, dd := trafficDelta(t.identityAcked[key], up, down)
		advanceIdentityAck(t.identityAcked, key, userTrafficTotal{up: up, down: down})
		if key.ClientID != 0 {
			buckets := t.identityByID[key.ClientID]
			if buckets.firstBoundarySeq == 0 {
				buckets.firstBoundarySeq = seq
				t.identityByID[key.ClientID] = buckets
			}
			if du > 0 || dd > 0 {
				pt := recentTraffic[key.ClientID]
				if !pt.overflow {
					nextUp, okUp := addPeriodBytes(pt.up, du)
					nextDown, okDown := addPeriodBytes(pt.down, dd)
					if okUp && okDown {
						pt.up, pt.down = nextUp, nextDown
					} else {
						pt.overflow = true
					}
				}
				recentTraffic[key.ClientID] = pt
			}
		}
		if sample != nil && (du > 0 || dd > 0) {
			fragment := UserTrafficDelta{ClientID: key.ClientID, Name: key.Name, Up: du, Down: dd}
			sample.Users = append(sample.Users, fragment)
			if key.confirmed {
				sample.ConfirmedUsers = append(sample.ConfirmedUsers, fragment)
			} else {
				sample.UnverifiedUsers = append(sample.UnverifiedUsers, fragment)
			}
		}
		addUserDelta(key.Name, du, dd)
	}
	t.recentTraffic = recentTraffic
	recentUnmanagedNames := make(map[string]struct{})
	addUnmanaged := func(name string, up, down int64, source UnmanagedTrafficSource, compatible bool) {
		if up <= 0 && down <= 0 {
			return
		}
		if sample != nil {
			source.TagTraffic = TagTraffic{Tag: name, Up: up, Down: down}
			sample.UnmanagedSources = append(sample.UnmanagedSources, source)
			if compatible {
				sample.Unmanaged = append(sample.Unmanaged, source.TagTraffic)
			}
		}
		if name != "" {
			recentUnmanagedNames[name] = struct{}{}
			addUserDelta(name, up, down)
		}
	}
	for name, sources := range t.unmanagedSources {
		for key, entry := range sources {
			total := entry.snapshot()
			du, dd := trafficDelta(entry.acked, total.up, total.down)
			entry.ack(total)
			t.releaseUnmanagedSourceLocked(entry)
			addUnmanaged(name, du, dd, UnmanagedTrafficSource{
				SourceID: entry.id, Origin: key.origin, Inbound: key.inbound, HasPrincipal: key.hasPrincipal,
			}, name != "")
		}
	}
	for name, counter := range t.unmanaged {
		up, down := counter.read.Load(), counter.write.Load()
		du, dd := trafficDelta(t.unmanagedAcked[name], up, down)
		advanceNamedAck(t.unmanagedAcked, name, userTrafficTotal{up: up, down: down})
		addUnmanaged(name, du, dd, UnmanagedTrafficSource{Origin: TrafficOriginUnknown}, true)
	}
	// Legacy display-name counters are normally zero placeholders for routed
	// sessions, but direct/manual writes and old callers remain supported.
	for name, counter := range t.users {
		up, down := counter.read.Load(), counter.write.Load()
		du, dd := trafficDelta(t.userAcked[name], up, down)
		advanceNamedAck(t.userAcked, name, userTrafficTotal{up: up, down: down})
		addUnmanaged(name, du, dd, UnmanagedTrafficSource{Origin: TrafficOriginUnknown}, true)
	}
	t.recentUnmanagedNames = recentUnmanagedNames
	names := make([]string, 0, len(userDeltas))
	for name := range userDeltas {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		total := userDeltas[name]
		appendStat("user", name, total.down, total.up)
	}
	return &s
}

// UserSpeedSnapshot returns cumulative per-user byte counters without draining
// them. Counters are monotonic, so speed polling never consumes accounting data
// and short connections stay visible between two 10s cycles. For a name that
// maps to a current stable client id, only that id's captured-name buckets are
// summed (old deleted ids and unmanaged same-name traffic are excluded).
func (t *SessionTracker) identityTrafficByIDLocked(id uint64) UserTraffic {
	var total UserTraffic
	buckets := t.identityByID[id]
	if buckets.hasFirst {
		total.Up += buckets.first.counter.read.Load()
		total.Down += buckets.first.counter.write.Load()
	}
	for _, bucket := range buckets.extra {
		total.Up += bucket.counter.read.Load()
		total.Down += bucket.counter.write.Load()
	}
	return total
}

func (t *SessionTracker) unmanagedTrafficLocked(name string) UserTraffic {
	completed := t.unmanagedCompleted[name]
	total := UserTraffic{Up: completed.up, Down: completed.down}
	for _, entry := range t.unmanagedSources[name] {
		value := entry.snapshot()
		total.Up += value.up
		total.Down += value.down
	}
	if counter, loaded := t.unmanaged[name]; loaded {
		total.Up += counter.read.Load()
		total.Down += counter.write.Load()
	}
	if counter, loaded := t.users[name]; loaded {
		total.Up += counter.read.Load()
		total.Down += counter.write.Load()
	}
	return total
}

func (t *SessionTracker) acquireIdentitySnapshot() *identity.Snapshot {
	if registry := t.identityRegistry.Load(); registry != nil {
		return registry.Acquire()
	}
	return nil
}

func (t *SessionTracker) userTrafficLocked(snap *identity.Snapshot, user string) UserTraffic {
	if user == "" {
		return UserTraffic{}
	}
	if snap != nil {
		if currentID, ok := snap.Lookup(user); ok {
			return t.identityTrafficByIDLocked(currentID)
		}
		// Name is not a current managed client under this immutable snapshot:
		// old managed sessions and renamed-away names are excluded; only
		// unmanaged/legacy no-ID traffic can belong to this display name.
	} else if currentID, ok := t.activeIdentity[user]; ok {
		return t.identityTrafficByIDLocked(currentID)
	}
	return t.unmanagedTrafficLocked(user)
}

// fullUserTrafficLocked builds the unfiltered speed map in one linear pass:
// managed buckets are attributed through id -> current display name, never by
// scanning all identities for each requested name.
func (t *SessionTracker) fullUserTrafficLocked(snap *identity.Snapshot, users map[string]UserTraffic) {
	if snap != nil {
		// Visit the current authorized names once from the one immutable
		// snapshot acquired for this call, and sum that id's captured buckets
		// (including rename history) through the direct by-id index.
		snap.ForEachName(func(currentName string, id uint64) {
			users[currentName] = t.identityTrafficByIDLocked(id)
		})
		// unmanaged/legacy names: skip any name that maps to a current managed
		// client in this same snapshot; ensure a known current name exists even
		// with zero traffic.
		names := t.unmanagedNamesLocked()
		for name := range names {
			if _, ok := snap.Lookup(name); ok {
				if _, exists := users[name]; !exists {
					users[name] = UserTraffic{}
				}
				continue
			}
			total := t.unmanagedTrafficLocked(name)
			_, unmanagedExists := t.unmanaged[name]
			if !unmanagedExists && len(t.unmanagedSources[name]) == 0 && total.Up == 0 && total.Down == 0 {
				continue
			}
			existing := users[name]
			existing.Up += total.Up
			existing.Down += total.Down
			users[name] = existing
		}
		return
	}

	// Standalone tracker without registry: use newest authenticated identity
	// per id/name; stale ids skipped so same-name recreation does not leak.
	for id := range t.identityByID {
		name, ok := t.activeNameByID[id]
		if !ok || t.activeIdentity[name] != id {
			continue
		}
		users[name] = t.identityTrafficByIDLocked(id)
	}
	names := t.unmanagedNamesLocked()
	for name := range names {
		if _, ok := t.activeIdentity[name]; ok {
			if _, exists := users[name]; !exists {
				users[name] = UserTraffic{}
			}
			continue
		}
		total := t.unmanagedTrafficLocked(name)
		if _, unmanagedExists := t.unmanaged[name]; !unmanagedExists && len(t.unmanagedSources[name]) == 0 && total.Up == 0 && total.Down == 0 {
			continue
		}
		existing := users[name]
		existing.Up += total.Up
		existing.Down += total.Down
		users[name] = existing
	}
}

func (t *SessionTracker) UserSpeedSnapshot(users []string) UserSpeedSnapshot {
	t.access.Lock()
	defer t.access.Unlock()
	snapshot := UserSpeedSnapshot{
		Running:   true,
		Instance:  t.instanceID,
		SampledAt: time.Now().UnixMilli(),
		Users:     make(map[string]UserTraffic, len(users)),
	}
	identitySnapshot := t.acquireIdentitySnapshot()
	if len(users) == 0 {
		t.fullUserTrafficLocked(identitySnapshot, snapshot.Users)
		return snapshot
	}
	seen := make(map[string]struct{}, len(users))
	for _, user := range users {
		if user == "" {
			continue
		}
		if _, loaded := seen[user]; loaded {
			continue
		}
		seen[user] = struct{}{}
		snapshot.Users[user] = t.userTrafficLocked(identitySnapshot, user)
	}
	return snapshot
}

// UserRuntimeSnapshot returns connections, distinct IP details and cumulative
// traffic for a bounded batch of users, all sampled under one lock acquisition.
// Only the requested users are read; an empty batch reads nothing. Address
// formatting and sorting happen after the lock is released. Like
// UserSpeedSnapshot it is read-only and never drains GetStats counters.
func (t *SessionTracker) UserRuntimeSnapshot(users []string) UserRuntimeSnapshot {
	unique := make([]string, 0, len(users))
	seen := make(map[string]struct{}, len(users))
	for _, user := range users {
		if user == "" {
			continue
		}
		if _, loaded := seen[user]; loaded {
			continue
		}
		seen[user] = struct{}{}
		unique = append(unique, user)
	}
	snapshot := UserRuntimeSnapshot{
		Running: true,
		Users:   make([]UserRuntime, 0, len(unique)),
	}
	t.access.Lock()
	snapshot.Instance = t.instanceID
	snapshot.SampledAt = time.Now().UnixMilli()
	identitySnapshot := t.acquireIdentitySnapshot()
	rawIPs, limits := t.copyUserIPsLocked(unique)
	traffic := make(map[string]UserTraffic, len(unique))
	connections := make(map[string]int, len(unique))
	for _, user := range unique {
		connections[user] = t.userConns[user]
		traffic[user] = t.userTrafficLocked(identitySnapshot, user)
	}
	t.access.Unlock()

	for _, user := range unique {
		summary := formatUserIPSummary(rawIPs[user], limits[user])
		snapshot.Users = append(snapshot.Users, UserRuntime{
			User:        user,
			Connections: connections[user],
			IPCount:     summary.Count,
			IPs:         summary.IPs,
			Up:          traffic[user].Up,
			Down:        traffic[user].Down,
		})
	}
	return snapshot
}

func sessionInfo(session *Session) SessionInfo {
	return SessionInfo{
		ID:          strconv.FormatUint(session.ID, 10),
		ClientID:    session.ClientID,
		Inbound:     session.Inbound,
		User:        session.User,
		Outbound:    session.Outbound,
		Network:     session.Network,
		Source:      session.Source.String(),
		Client:      session.Client.String(),
		Destination: session.Destination.String(),
		Domain:      session.Domain,
		Rule:        session.Rule,
		CreatedAt:   session.CreatedAt.Unix(),
		Upload:      session.Upload.Load(),
		Download:    session.Download.Load(),
	}
}

// Sessions returns a snapshot of the live sessions, newest counters included.
func (t *SessionTracker) Sessions() []SessionInfo {
	// Only the list is taken under the lock. Formatting every address of a
	// busy server takes milliseconds, and holding the tracker that long would
	// stall every connection being opened or closed meanwhile; a session's
	// fields do not change after it is created, and its counters are atomic.
	t.access.Lock()
	live := make([]*Session, 0, len(t.sessions))
	for _, session := range t.sessions {
		live = append(live, session)
	}
	t.access.Unlock()

	sessions := make([]SessionInfo, 0, len(live))
	for _, session := range live {
		sessions = append(sessions, sessionInfo(session))
	}
	return sessions
}

// StrictTagSessionPage describes one page of an exact resource and tag.
type StrictTagSessionPage struct {
	Instance        string
	Sessions        []SessionInfo
	Total           int
	NextAnchor      uint64
	AnchorValid     bool
	InstanceMatched bool
}

// TagSessionsStrict reads an inbound, outbound or endpoint page in descending
// registration ID. A continuation needs the original instance and a live
// anchor in this exact resource and tag. An endpoint includes both sides.
func (t *SessionTracker) TagSessionsStrict(resource, tag string, beforeID uint64, expectedInstance string, limit int) StrictTagSessionPage {
	if limit <= 0 {
		limit = DefaultSessionPageLimit
	}
	limit = min(limit, MaxSessionPageLimit)
	page := StrictTagSessionPage{
		Instance:        t.instanceID,
		Sessions:        []SessionInfo{},
		InstanceMatched: expectedInstance == t.instanceID || (expectedInstance == "" && beforeID == 0),
	}
	if !page.InstanceMatched {
		return page
	}
	picked := t.takeTagSessionPage(tagSessionKey{resource, tag}, beforeID, limit, &page)
	if len(picked) != 0 {
		page.Sessions = make([]SessionInfo, 0, len(picked))
		for _, session := range picked {
			page.Sessions = append(page.Sessions, sessionInfo(session))
		}
	}
	return page
}

func (t *SessionTracker) takeTagSessionPage(key tagSessionKey, beforeID uint64, limit int, page *StrictTagSessionPage) []*Session {
	t.access.Lock()
	defer t.access.Unlock()
	index := t.tagSessions[key]
	page.AnchorValid = beforeID == 0
	if index.total == 0 {
		return nil
	}
	page.Total = index.total
	next := index.head
	if beforeID != 0 {
		anchor := t.sessions[beforeID]
		if anchor == nil {
			return nil
		}
		slot := tagSessionSlot(anchor, key)
		if slot < 0 {
			return nil
		}
		page.AnchorValid = true
		next = anchor.tagLinks[slot].next
	}
	if next == nil {
		return nil
	}
	picked := make([]*Session, 0, min(limit, page.Total))
	for next != nil && len(picked) < limit {
		picked = append(picked, next)
		next = next.tagLinks[tagSessionSlot(next, key)].next
	}
	if next != nil {
		page.NextAnchor = picked[len(picked)-1].ID
	}
	return picked
}

// UserSessions returns one bounded page of a user's live routed sessions,
// newest first (descending ID). beforeID is the NextCursor of the previous
// page, or 0 for the first page. Only this user's index is touched and only
// the selected sessions are copied under the lock; address formatting happens
// after it is released. The limit is clamped between 1 and MaxSessionPageLimit.
func (t *SessionTracker) UserSessions(user string, beforeID uint64, limit int) UserSessionPage {
	if limit <= 0 {
		limit = DefaultSessionPageLimit
	}
	if limit > MaxSessionPageLimit {
		limit = MaxSessionPageLimit
	}
	page := UserSessionPage{
		User:      user,
		Sessions:  []SessionInfo{},
		SampledAt: time.Now().UnixMilli(),
	}
	if user == "" {
		page.SampledAt = time.Now().UnixMilli()
		return page
	}

	t.access.Lock()
	index := t.userSessions[user]
	if index == nil {
		t.access.Unlock()
		page.SampledAt = time.Now().UnixMilli()
		return page
	}
	page.Total = len(index.live)
	page.SampledAt = time.Now().UnixMilli()
	picked, next := takeSessionPage(index, beforeID, limit, func(session *Session) *list.Element {
		return session.listElem
	})
	page.NextCursor = next
	t.access.Unlock()

	for _, session := range picked {
		page.Sessions = append(page.Sessions, sessionInfo(session))
	}
	return page
}

// ClientSessions returns one bounded page of a stable client id's live routed
// sessions, newest first (descending ID). It uses the stable-id session index,
// so old credentials/ids and unmanaged same-name sessions are never included.
// ClientID 0 is unmanaged and returns an empty available page.
func (t *SessionTracker) ClientSessions(clientID uint64, beforeID uint64, limit int) ClientSessionPage {
	if limit <= 0 {
		limit = DefaultSessionPageLimit
	}
	if limit > MaxSessionPageLimit {
		limit = MaxSessionPageLimit
	}
	page := ClientSessionPage{
		ClientID:  clientID,
		Running:   true,
		Sessions:  []SessionInfo{},
		SampledAt: time.Now().UnixMilli(),
	}
	if clientID == 0 {
		return page
	}
	t.access.Lock()
	index := t.clientSessions[clientID]
	if index == nil {
		page.SampledAt = time.Now().UnixMilli()
		t.access.Unlock()
		return page
	}
	page.Total = len(index.live)
	page.SampledAt = time.Now().UnixMilli()
	picked, next := takeSessionPage(index, beforeID, limit, func(session *Session) *list.Element {
		return session.clientListElem
	})
	page.NextCursor = next
	t.access.Unlock()
	for _, session := range picked {
		page.Sessions = append(page.Sessions, sessionInfo(session))
	}
	return page
}

// ClientSessionsStrict returns one bounded page from the same stable-id
// session index without takeSessionPage's fallback scan: beforeID must locate
// a live anchor in O(1) (or be zero for the first page), a missing/deleted
// anchor marks AnchorValid=false, and a tail anchor returns only an empty
// page. expectedInstance rejects cursors from a different tracker instance.
func (t *SessionTracker) ClientSessionsStrict(clientID uint64, beforeID uint64, expectedInstance string, limit int, targetName string) StrictClientSessionPage {
	if limit <= 0 {
		limit = DefaultSessionPageLimit
	}
	if limit > MaxSessionPageLimit {
		limit = MaxSessionPageLimit
	}
	page := StrictClientSessionPage{
		ClientID:        clientID,
		Sessions:        []SessionInfo{},
		AnchorValid:     true,
		InstanceMatched: true,
	}
	t.access.Lock()
	page.Instance = t.instanceID
	page.SampledAt = time.Now().UnixMilli()
	if expectedInstance != "" && expectedInstance != t.instanceID {
		page.InstanceMatched = false
		page.AnchorValid = false
		t.access.Unlock()
		return page
	}
	page.Ambiguous = t.hasUnmanagedSameNameActivityLocked(targetName)
	if clientID == 0 {
		t.access.Unlock()
		return page
	}
	index := t.clientSessions[clientID]
	if index == nil {
		if beforeID > 0 {
			page.AnchorValid = false
		}
		t.access.Unlock()
		return page
	}
	page.Total = len(index.live)
	var start *list.Element
	if beforeID > 0 {
		anchor := index.live[beforeID]
		if anchor == nil || anchor.clientListElem == nil {
			page.AnchorValid = false
			t.access.Unlock()
			return page
		}
		start = anchor.clientListElem.Next()
	} else {
		start = index.order.Front()
	}
	picked := make([]*Session, 0, limit)
	for elem := start; elem != nil && len(picked) < limit; elem = elem.Next() {
		picked = append(picked, elem.Value.(*Session))
	}
	if len(picked) > 0 {
		last := picked[len(picked)-1]
		if last.clientListElem != nil && last.clientListElem.Next() != nil {
			page.NextAnchor = last.ID
		}
	}
	t.access.Unlock()
	for _, session := range picked {
		page.Sessions = append(page.Sessions, sessionInfo(session))
	}
	return page
}

// StrictClientSessionClose is the result of the instance-bound single
// stable-id session close. Removed is separate from CloseErr: removal from the
// tracker index happens under the lock, while the slow closer runs outside it.
type StrictClientSessionClose struct {
	Instance        string
	InstanceMatched bool
	Removed         bool
	Ambiguous       bool
	CloseErr        error
}

// CloseClientSessionStrict removes exactly one live session from the same
// stable-client index, only when the bound tracker instance and client/session
// ids still match. The index lookup and removal are one locked operation, so a
// stale ref can never remove a replacement target; the slow closer runs after
// unlocking.
func (t *SessionTracker) CloseClientSessionStrict(clientID uint64, sessionID uint64, expectedInstance string, targetName string) StrictClientSessionClose {
	out := StrictClientSessionClose{}
	if clientID == 0 || sessionID == 0 {
		return out
	}
	t.access.Lock()
	out.Instance = t.instanceID
	out.InstanceMatched = expectedInstance != "" && expectedInstance == t.instanceID
	if !out.InstanceMatched {
		t.access.Unlock()
		return out
	}
	out.Ambiguous = t.hasUnmanagedSameNameActivityLocked(targetName)
	if out.Ambiguous {
		t.access.Unlock()
		return out
	}
	var session *Session
	if index := t.clientSessions[clientID]; index != nil {
		session = index.live[sessionID]
	}
	if session == nil || session.ClientID != clientID {
		t.access.Unlock()
		return out
	}
	if !t.removeSessionLocked(session) {
		t.access.Unlock()
		return out
	}
	out.Removed = true
	closer := session.closer
	t.access.Unlock()
	if closer != nil {
		out.CloseErr = closer.Close()
	}
	return out
}

// ClientRuntimeSnapshot returns live connections, distinct client IPs with
// details and cumulative traffic for a bounded batch of stable client ids. It
// is read-only and never touches the batch accounting consumer. Requested
// nonzero ids are returned in request order (deduplicated); an id with no data
// has zero fields and an empty IP slice. ClientID 0 is not addressable and is
// omitted. List/page polling should prefer ClientRuntimeSummarySnapshot when
// only IPCount is needed.
func (t *SessionTracker) ClientRuntimeSnapshot(clientIDs []uint64, targetNames ...string) ClientRuntimeSnapshot {
	return t.clientRuntimeSnapshot(clientIDs, targetNames, true, nil)
}

// ClientRuntimeSummarySnapshot returns the same stable-id runtime sample as
// ClientRuntimeSnapshot (same Instance/SampledAt/connections/traffic) but
// computes IPCount with len() only: no per-IP copy or sort. IPs is an empty
// slice. Use this for list/page polling; use ClientRuntimeSnapshot only when
// the client's IP details are actually displayed. Optional targetNames is
// aligned with clientIDs and only used as a same-name ambiguity veto.
func (t *SessionTracker) ClientRuntimeSummarySnapshot(clientIDs []uint64, targetNames ...string) ClientRuntimeSnapshot {
	return t.clientRuntimeSnapshot(clientIDs, targetNames, false, nil)
}

// clientRuntimeSnapshotAt is the private deterministic-time read helper used by
// tests with time.Now().Add offsets; production calls pass nil so time.Now() is
// sampled after acquiring t.access in the same lock as the tracker state.
func (t *SessionTracker) clientRuntimeSnapshotAt(clientIDs []uint64, targetNames []string, includeIPs bool, now time.Time) ClientRuntimeSnapshot {
	return t.clientRuntimeSnapshot(clientIDs, targetNames, includeIPs, &now)
}

func unmanagedCounterPending(counter Counter, acked userTrafficTotal, useAck bool) bool {
	up, down := counter.read.Load(), counter.write.Load()
	if !useAck {
		return up > 0 || down > 0
	}
	return up > acked.up || down > acked.down
}

// unmanagedSourcePendingLocked compares each source independently, per
// direction, against its own watermark (or zero on the first period). It must
// never sum the two int64 buckets or the two ACK watermarks: max-value sources
// that are individually valid would otherwise overflow and hide pending bytes.
func (t *SessionTracker) unmanagedSourcePendingLocked(name string, useAck bool) bool {
	for _, entry := range t.unmanagedSources[name] {
		total := entry.snapshot()
		if !useAck {
			if total.up > 0 || total.down > 0 {
				return true
			}
		} else if total.up > entry.acked.up || total.down > entry.acked.down {
			return true
		}
	}
	if counter, ok := t.unmanaged[name]; ok && unmanagedCounterPending(counter, t.unmanagedAcked[name], useAck) {
		return true
	}
	if counter, ok := t.users[name]; ok && unmanagedCounterPending(counter, t.userAcked[name], useAck) {
		return true
	}
	return false
}

func (t *SessionTracker) hasUnmanagedSameNameActivityLocked(name string) bool {
	if name == "" {
		return false
	}
	if index := t.userSessions[name]; index != nil && index.unmanaged > 0 {
		return true
	}
	if t.batchMode {
		// Batch mode has no second publication. Each existing unmanaged/legacy
		// source versus its own ACK watermark still proves pending traffic for
		// this name without reading or consuming a batch.
		return t.unmanagedSourcePendingLocked(name, true)
	}
	if t.statsBoundarySeq > 0 {
		_, ok := t.recentUnmanagedNames[name]
		return ok
	}
	return t.unmanagedSourcePendingLocked(name, false)
}

func (t *SessionTracker) clientRuntimeSnapshot(clientIDs []uint64, targetNames []string, includeIPs bool, fixedNow *time.Time) ClientRuntimeSnapshot {
	unique := make([]uint64, 0, len(clientIDs))
	uniqueNames := make([]string, 0, len(clientIDs))
	seen := make(map[uint64]struct{}, len(clientIDs))
	for idx, id := range clientIDs {
		if id == 0 {
			continue
		}
		if _, loaded := seen[id]; loaded {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
		name := ""
		if idx < len(targetNames) {
			name = targetNames[idx]
		}
		uniqueNames = append(uniqueNames, name)
	}
	type rawEntry struct {
		id             uint64
		connections    int
		ipCount        int
		rawIPs         []rawUserIP
		traffic        UserTraffic
		online         bool
		ambiguous      bool
		periodUp       int64
		periodDown     int64
		periodKnown    bool
		periodOverflow bool
	}
	entries := make([]rawEntry, 0, len(unique))
	snapshot := ClientRuntimeSnapshot{
		Running: true,
		Clients: make([]ClientRuntime, 0, len(unique)),
	}
	t.access.Lock()
	var now time.Time
	if fixedNow != nil {
		now = *fixedNow
	} else {
		now = time.Now()
	}
	snapshot.Instance = t.instanceID
	snapshot.SampledAt = now.UnixMilli()
	snapshot.ActivityKnown = !t.batchMode
	if !t.batchMode {
		if t.statsBoundarySeq >= 2 {
			snapshot.PeriodAvailable = true
			snapshot.PeriodDuration = t.statsLastBoundary.Sub(t.statsPrevBoundary)
		}
		if t.statsBoundarySeq > 0 {
			snapshot.PeriodAge = now.Sub(t.statsLastBoundary)
		}
	}
	for idx, id := range unique {
		entry := rawEntry{id: id}
		if index := t.clientSessions[id]; index != nil {
			entry.connections = len(index.live)
		}
		entry.traffic = t.identityTrafficByIDLocked(id)
		entry.online = entry.connections > 0
		if !t.batchMode {
			if t.statsBoundarySeq > 0 {
				if pt, ok := t.recentTraffic[id]; ok {
					entry.online = true
					entry.periodKnown = true
					entry.periodUp, entry.periodDown = pt.up, pt.down
					entry.periodOverflow = pt.overflow
				} else {
					buckets := t.identityByID[id]
					if buckets.firstBoundarySeq != 0 && buckets.firstBoundarySeq <= t.statsBoundarySeq-1 {
						entry.periodKnown = true
					}
				}
			} else if entry.traffic.Up > 0 || entry.traffic.Down > 0 {
				// Before the first normal cycle the counters hold the pending
				// period; test each direction so MaxInt64+MaxInt64 cannot
				// overflow into a false offline.
				entry.online = true
			}
		}
		entry.ambiguous = t.hasUnmanagedSameNameActivityLocked(uniqueNames[idx])
		if ips := t.clientIPs[id]; includeIPs {
			entry.ipCount = len(ips)
			if len(ips) > 0 {
				entry.rawIPs = make([]rawUserIP, 0, len(ips))
				for prefix, state := range ips {
					entry.rawIPs = append(entry.rawIPs, rawUserIP{prefix: prefix, sessions: state.sessions, since: state.since})
				}
			}
		} else {
			entry.ipCount = len(t.clientIPs[id])
		}
		entries = append(entries, entry)
	}
	t.access.Unlock()
	for _, entry := range entries {
		ipCount := entry.ipCount
		ips := []UserIPInfo{}
		if includeIPs {
			summary := formatUserIPSummary(entry.rawIPs, 0)
			ipCount = summary.Count
			ips = summary.IPs
		}
		snapshot.Clients = append(snapshot.Clients, ClientRuntime{
			ClientID:       entry.id,
			Connections:    entry.connections,
			IPCount:        ipCount,
			IPs:            ips,
			Up:             entry.traffic.Up,
			Down:           entry.traffic.Down,
			Online:         entry.online,
			Ambiguous:      entry.ambiguous,
			PeriodUp:       entry.periodUp,
			PeriodDown:     entry.periodDown,
			PeriodKnown:    entry.periodKnown,
			PeriodOverflow: entry.periodOverflow,
		})
	}
	return snapshot
}

// CloseSession closes one routed connection belonging to user. It returns
// false when the session is gone or belongs to another user, so a repeated or
// cross-user close cannot disconnect someone else or release counters twice.
// The session is unlinked before the closer runs outside the lock; a closer
// error is returned while the counters stay released.
func (t *SessionTracker) CloseSession(user string, id uint64) (bool, error) {
	if user == "" || id == 0 {
		return false, nil
	}
	t.access.Lock()
	index := t.userSessions[user]
	var session *Session
	if index != nil {
		session = index.live[id]
	}
	if session == nil {
		t.access.Unlock()
		return false, nil
	}
	removed := t.removeSessionLocked(session)
	closer := session.closer
	t.access.Unlock()
	if !removed {
		return false, nil
	}
	if closer == nil {
		return true, nil
	}
	return true, closer.Close()
}

// takeSessions removes every matching session and returns the number removed.
// Closing happens outside the lock: a closer runs leave(), which takes the same
// lock. Matching sessions with no closer yet (locked setup in progress) are
// still counted; their attach step will close the late connection before copy.
func (t *SessionTracker) takeSessions(match func(*Session) bool) int {
	t.access.Lock()
	var closers []io.Closer
	closed := 0
	for _, session := range t.sessions {
		if !match(session) {
			continue
		}
		if !t.removeSessionLocked(session) {
			continue
		}
		closed++
		if session.closer != nil {
			closers = append(closers, session.closer)
		}
	}
	t.access.Unlock()

	for _, closer := range closers {
		_ = closer.Close()
	}
	return closed
}

// CloseByInbound closes every session of an inbound, for a restart or a config
// change that invalidates all of them.
func (t *SessionTracker) CloseByInbound(inbound string) int {
	return t.takeSessions(func(session *Session) bool {
		return session.Inbound == inbound
	})
}

// CloseByInboundUsers closes the sessions of an inbound whose user is no longer
// in keepUsers, i.e. users just disabled or removed.
func (t *SessionTracker) CloseByInboundUsers(inbound string, keepUsers map[string]struct{}) int {
	return t.takeSessions(func(session *Session) bool {
		if session.Inbound != inbound {
			return false
		}
		_, keep := keepUsers[session.User]
		return !keep
	})
}

// CloseByUser closes every routed connection of a user across all inbounds.
// It uses the per-user index, so unrelated users' sessions are never scanned
// and are never closed.
func (t *SessionTracker) CloseByUser(user string) int {
	if user == "" {
		return 0
	}
	t.access.Lock()
	var closers []io.Closer
	index := t.userSessions[user]
	closed := 0
	if index != nil {
		sessions := make([]*Session, 0, len(index.live))
		for _, session := range index.live {
			sessions = append(sessions, session)
		}
		for _, session := range sessions {
			if !t.removeSessionLocked(session) {
				continue
			}
			closed++
			if session.closer != nil {
				closers = append(closers, session.closer)
			}
		}
	}
	t.access.Unlock()
	for _, closer := range closers {
		_ = closer.Close()
	}
	return closed
}

// CloseClientSession closes one routed connection only when it belongs to the
// stable clientID. A session of an old id, a same-name new id or an unmanaged
// session with the same name is rejected without side effects. Repeated or
// cross-id closes are harmless. Protocol-level multiplex carrier sessions are
// still indexed by name in core/usersession and are not addressed here.
func (t *SessionTracker) CloseClientSession(clientID uint64, sessionID uint64) (bool, error) {
	if clientID == 0 || sessionID == 0 {
		return false, nil
	}
	t.access.Lock()
	var session *Session
	if index := t.clientSessions[clientID]; index != nil {
		session = index.live[sessionID]
	}
	if session == nil {
		t.access.Unlock()
		return false, nil
	}
	removed := t.removeSessionLocked(session)
	closer := session.closer
	t.access.Unlock()
	if !removed {
		return false, nil
	}
	if closer == nil {
		return true, nil
	}
	return true, closer.Close()
}

// CloseClientSessions closes every routed connection of one stable client id
// across all captured display names without touching old ids, same-name
// recreated ids or unmanaged sessions with the same name.
func (t *SessionTracker) CloseClientSessions(clientID uint64) int {
	if clientID == 0 {
		return 0
	}
	t.access.Lock()
	var closers []io.Closer
	closed := 0
	if index := t.clientSessions[clientID]; index != nil {
		sessions := make([]*Session, 0, len(index.live))
		for _, session := range index.live {
			sessions = append(sessions, session)
		}
		for _, session := range sessions {
			if !t.removeSessionLocked(session) {
				continue
			}
			closed++
			if session.closer != nil {
				closers = append(closers, session.closer)
			}
		}
	}
	t.access.Unlock()
	for _, closer := range closers {
		_ = closer.Close()
	}
	return closed
}

// CloseByAuthGenerations closes routed sessions registered with exactly the
// listed retired authentication generations using the per-generation index.
// Other credentials/generations, other inbounds, unmanaged sessions and
// unrelated connections are untouched. Tokens must be retired before calling:
// newSessionWithContext rejects a retired token under the same lock, so a late
// registration cannot escape this pass. Closers run outside the lock.
func (t *SessionTracker) CloseByAuthGenerations(generations []*identity.AuthGeneration) int {
	wanted := make(map[*identity.AuthGeneration]struct{}, len(generations))
	for _, gen := range generations {
		if gen != nil {
			wanted[gen] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		return 0
	}
	t.access.Lock()
	var closers []io.Closer
	closed := 0
	for gen := range wanted {
		index := t.authSessions[gen]
		if len(index) == 0 {
			continue
		}
		sessions := make([]*Session, 0, len(index))
		for _, session := range index {
			sessions = append(sessions, session)
		}
		for _, session := range sessions {
			if session.authGen != gen {
				continue
			}
			if !t.removeSessionLocked(session) {
				continue
			}
			closed++
			if session.closer != nil {
				closers = append(closers, session.closer)
			}
		}
	}
	t.access.Unlock()
	for _, closer := range closers {
		_ = closer.Close()
	}
	return closed
}

type sessionConn struct {
	N.ExtendedConn
	tracker   *SessionTracker
	session   *Session
	cancel    context.CancelFunc
	closeOnce sync.Once
}

func (c *sessionConn) Close() error {
	if c.cancel != nil {
		c.cancel()
	}
	c.closeOnce.Do(func() {
		c.tracker.leave(c.session)
	})
	return c.ExtendedConn.Close()
}

func (c *sessionConn) Upstream() any {
	return c.ExtendedConn
}

func (c *sessionConn) ReaderReplaceable() bool {
	return true
}

func (c *sessionConn) WriterReplaceable() bool {
	return true
}

type sessionPacketConn struct {
	N.PacketConn
	tracker   *SessionTracker
	session   *Session
	cancel    context.CancelFunc
	closeOnce sync.Once
}

func (c *sessionPacketConn) Close() error {
	if c.cancel != nil {
		c.cancel()
	}
	c.closeOnce.Do(func() {
		c.tracker.leave(c.session)
	})
	return c.PacketConn.Close()
}

func (c *sessionPacketConn) Upstream() any {
	return c.PacketConn
}

func (c *sessionPacketConn) ReaderReplaceable() bool {
	return true
}

func (c *sessionPacketConn) WriterReplaceable() bool {
	return true
}
