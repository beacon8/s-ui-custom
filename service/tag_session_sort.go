package service

import (
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"math/bits"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/alireza0/s-ui/core"
)

const (
	tagSortMaxRows    = 30000
	tagSortMaxBytes   = 64 << 20
	tagSortMaxEntries = 128
	tagSortMaxBuilds  = 2
	tagSortTTL        = 45 * time.Second
	// Reserve space for the bounded map and per-snapshot bookkeeping, including
	// timer, callback, scope strings, and allocator overhead.
	tagSortStoreReserve    = 64 << 10
	tagSortSnapshotReserve = 1 << 10
)

type tagSortScope struct {
	Auth       [32]byte
	Generation uint64
	Instance   string
	Resource   string
	Tag        [32]byte
	Direction  string
}

type tagSortSnapshot struct {
	scope     tagSortScope
	items     []TagSessionItem
	sampledAt int64
	expires   time.Time
	cost      int
	timer     *time.Timer
}

type tagSortStore struct {
	mu       sync.Mutex
	entries  map[[16]byte]*tagSortSnapshot
	bytes    int
	key      [32]byte
	builds   chan struct{}
	maxRows  int
	maxBytes int
	ttl      time.Duration
}

func newTagSortStore(maxRows, maxBytes, maxBuilds int, ttl time.Duration) *tagSortStore {
	store := &tagSortStore{entries: make(map[[16]byte]*tagSortSnapshot), builds: make(chan struct{}, maxBuilds), maxRows: maxRows, maxBytes: maxBytes, ttl: ttl}
	// crypto/rand.Read supplies all bytes or terminates the process.
	_, _ = rand.Read(store.key[:])
	return store
}

var tagSortPages = newTagSortStore(tagSortMaxRows, tagSortMaxBytes-tagSortStoreReserve, tagSortMaxBuilds, tagSortTTL)

type tagSortCapture func(maxRows int) ([]core.SessionInfo, string, bool)

func tagSortBusy() *ClientResourceError {
	return clientErr("SORT_BUSY", "session sorting is temporarily unavailable; retry or clear the sort")
}

// SortedTagSessionsPage builds a snapshot only on an explicit sort request
// without a cursor. Continuations probe tracker identity without reading usage
// or requiring the original members to still be registered.
func (s *StatsService) SortedTagSessionsPage(resource, tag, cursor string, limit int, direction string, auth [32]byte) (*TagSessionPage, *ClientResourceError) {
	limit, ce := validateTagSessionQuery(resource, tag, limit)
	if ce != nil {
		return nil, ce
	}
	if direction != "usageAsc" && direction != "usageDesc" {
		return nil, clientFieldErr("INVALID_SORT", "sort", "sort must be usageAsc or usageDesc")
	}
	if auth == ([32]byte{}) {
		if cursor != "" {
			return nil, invalidTagSessionCursor()
		}
		return nil, tagSortBusy()
	}
	generation, ok, _ := DatabaseSwitchFence.CaptureGeneration()
	if !ok {
		if cursor != "" {
			return nil, invalidTagSessionCursor()
		}
		return nil, tagSortBusy()
	}
	c := corePtr
	if c == nil || !c.IsRunning() {
		if cursor != "" {
			return nil, invalidTagSessionCursor()
		}
		return &TagSessionPage{Items: []TagSessionItem{}, SampledAt: time.Now().UnixMilli()}, nil
	}
	box := c.GetInstance()
	if box == nil || box.SessionTracker() == nil {
		if cursor != "" {
			return nil, invalidTagSessionCursor()
		}
		return nil, tagSortBusy()
	}
	tracker := box.SessionTracker()
	// An impossible expected instance makes strict paging return its identity
	// before taking the index lock or inspecting any session.
	instance := tracker.TagSessionsStrict(resource, tag, 0, "\x00", 1).Instance
	stillValid := func() bool {
		current, ok, _ := DatabaseSwitchFence.CaptureGeneration()
		return ok && current == generation && corePtr == c && c.IsRunning() && c.GetInstance() == box && box.SessionTracker() == tracker
	}
	if instance == "" || !stillValid() {
		if cursor != "" {
			return nil, invalidTagSessionCursor()
		}
		return nil, tagSortBusy()
	}
	scope := tagSortScope{Auth: auth, Generation: generation, Instance: instance, Resource: resource, Tag: sha256.Sum256([]byte(tag)), Direction: direction}
	capture := func(maxRows int) ([]core.SessionInfo, string, bool) {
		rows, captured, tooLarge := tracker.SnapshotTagSessions(resource, tag, maxRows)
		if !stillValid() {
			return nil, "", false
		}
		return rows, captured, tooLarge
	}
	page, ce := tagSortPages.page(scope, tag, cursor, limit, capture)
	if ce == nil && !stillValid() {
		if cursor != "" {
			return nil, invalidTagSessionCursor()
		}
		return nil, tagSortBusy()
	}
	return page, ce
}

func (s *tagSortStore) page(scope tagSortScope, tag, cursor string, limit int, capture tagSortCapture) (*TagSessionPage, *ClientResourceError) {
	if cursor != "" {
		id, offset, ok := s.decodeCursor(cursor)
		if !ok {
			return nil, invalidTagSessionCursor()
		}
		s.mu.Lock()
		entry := s.entries[id]
		if entry != nil && !time.Now().Before(entry.expires) {
			s.removeLocked(id)
			entry = nil
		}
		if entry == nil || entry.scope != scope || offset <= 0 || offset >= len(entry.items) {
			s.mu.Unlock()
			return nil, invalidTagSessionCursor()
		}
		page := s.response(id, entry, offset, limit)
		s.mu.Unlock()
		return page, nil
	}
	select {
	case s.builds <- struct{}{}:
		defer func() { <-s.builds }()
	default:
		return nil, tagSortBusy()
	}
	sampledAt := time.Now().UnixMilli()
	rows, instance, tooLarge := capture(s.maxRows)
	if instance == "" || instance != scope.Instance {
		return nil, tagSortBusy()
	}
	if tooLarge || len(rows) > s.maxRows {
		return nil, clientErr("SORT_LIMIT", "this tag exceeds the limit for sorting; clear the sort to browse it")
	}
	items, cost, ok := sortedTagSessionItems(rows, scope.Resource, tag, scope.Direction)
	if !ok {
		return nil, tagSortBusy()
	}
	if len(items) <= limit {
		entry := &tagSortSnapshot{items: items, sampledAt: sampledAt}
		return s.response([16]byte{}, entry, 0, limit), nil
	}
	// Query strings can be slices of a much larger request URL.
	scope.Resource = strings.Clone(scope.Resource)
	scope.Direction = strings.Clone(scope.Direction)
	scope.Instance = strings.Clone(scope.Instance)
	expires := time.Now().Add(s.ttl)
	entry := &tagSortSnapshot{scope: scope, items: items, sampledAt: sampledAt, cost: cost + tagSortSnapshotReserve + 2*len(scope.Instance), expires: expires}
	var id [16]byte
	_, _ = rand.Read(id[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries[id] != nil || len(s.entries) >= tagSortMaxEntries || entry.cost > s.maxBytes-s.bytes {
		return nil, tagSortBusy()
	}
	s.entries[id], s.bytes = entry, s.bytes+entry.cost
	entry.timer = time.AfterFunc(time.Until(expires), func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if current := s.entries[id]; current != nil && current.expires == expires {
			s.removeLocked(id)
		}
	})
	return s.response(id, entry, 0, limit), nil
}

func (s *tagSortStore) removeLocked(id [16]byte) {
	entry := s.entries[id]
	delete(s.entries, id)
	s.bytes -= entry.cost
	entry.timer.Stop()
}

func (s *tagSortStore) response(id [16]byte, entry *tagSortSnapshot, offset, limit int) *TagSessionPage {
	end := min(offset+limit, len(entry.items))
	page := &TagSessionPage{Items: slices.Clone(entry.items[offset:end]), Total: len(entry.items), SampledAt: entry.sampledAt}
	if end < len(entry.items) {
		page.NextCursor = s.encodeCursor(id, end)
	}
	return page
}

func (s *tagSortStore) encodeCursor(id [16]byte, offset int) string {
	body := make([]byte, 20, 20+sha256.Size)
	copy(body, id[:])
	binary.BigEndian.PutUint32(body[16:], uint32(offset))
	mac := hmac.New(sha256.New, s.key[:])
	_, _ = mac.Write(body)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(body))
}

func (s *tagSortStore) decodeCursor(cursor string) (id [16]byte, offset int, ok bool) {
	if len(cursor) != base64.RawURLEncoding.EncodedLen(20+sha256.Size) {
		return id, 0, false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(cursor)
	if err != nil || len(raw) != 20+sha256.Size || base64.RawURLEncoding.EncodeToString(raw) != cursor {
		return id, 0, false
	}
	mac := hmac.New(sha256.New, s.key[:])
	_, _ = mac.Write(raw[:20])
	if !hmac.Equal(raw[20:], mac.Sum(nil)) {
		return id, 0, false
	}
	copy(id[:], raw[:16])
	return id, int(binary.BigEndian.Uint32(raw[16:20])), true
}

func sortedTagSessionItems(rows []core.SessionInfo, resource, tag, direction string) ([]TagSessionItem, int, bool) {
	type ranked struct {
		item          TagSessionItem
		id, high, low uint64
	}
	order := make([]ranked, 0, len(rows))
	seen := make(map[uint64]struct{}, len(rows))
	cost := 0
	for _, info := range rows {
		id, err := strconv.ParseUint(info.ID, 10, 64)
		if err != nil || id == 0 || strconv.FormatUint(id, 10) != info.ID {
			return nil, 0, false
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		item := projectTagSession(info, resource, tag, true)
		if item.TagSide == "" {
			return nil, 0, false
		}
		// Bias both signed inputs by 2^63, then compare the full 65-bit sum.
		low, high := bits.Add64(uint64(info.Upload)^(1<<63), uint64(info.Download)^(1<<63), 0)
		order = append(order, ranked{item: item, id: id, high: high, low: low})
		// Charge the backing item array by capacity, nine detached string
		// allocations, and the standalone rule flag. The fixed padding and
		// doubled sizes conservatively cover allocator rounding.
		stringsBytes := len(item.ID) + len(item.Inbound) + len(item.Outbound) + len(item.User) + len(item.Network) + len(item.Source) + len(item.Client) + len(item.Destination) + len(item.Domain)
		cost += 2*(int(unsafe.Sizeof(item))+stringsBytes) + 10*16
	}
	slices.SortFunc(order, func(a, b ranked) int {
		comparison := cmp.Compare(a.high, b.high)
		if comparison == 0 {
			comparison = cmp.Compare(a.low, b.low)
		}
		if comparison == 0 {
			return cmp.Compare(b.id, a.id)
		}
		if direction == "usageDesc" {
			return -comparison
		}
		return comparison
	})
	items := make([]TagSessionItem, len(order))
	for i := range order {
		items[i] = order[i].item
	}
	return items, cost, true
}
