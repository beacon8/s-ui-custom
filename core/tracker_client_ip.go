package core

import (
	"net/netip"
	"sort"
	"time"
)

// StrictClientIPPage is one bounded page of active distinct source prefixes
// for one stable client id from the existing clientIPs index. The page is
// copied from only that client's IP map under the tracker lock; sorting and
// address formatting happen after unlocking.
type StrictClientIPPage struct {
	ClientID            uint64
	Instance            string
	Count               int
	Entries             []UserIPInfo
	NextAnchor          string
	NextAnchorSinceNano int64
	SampledAt           int64
	InstanceMatched     bool
	AnchorValid         bool
	Ambiguous           bool
}

// ClientIPsStrict returns one stable-sorted page (since desc, prefix asc) for
// a single stable client id. expectedInstance/anchorPrefix/anchorSinceNano
// bind continuation to the same tracker generation and exact IP incarnation;
// a missing or replaced anchor makes AnchorValid false (INVALID_CURSOR). No
// all-client or all-session scan is performed.
func (t *SessionTracker) ClientIPsStrict(clientID uint64, limit int, expectedInstance string, anchorPrefix string, anchorSinceNano int64, targetName string) StrictClientIPPage {
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	page := StrictClientIPPage{
		ClientID:        clientID,
		Entries:         []UserIPInfo{},
		InstanceMatched: true,
		AnchorValid:     true,
	}
	type rawEntry struct {
		prefix  netip.Prefix
		session int
		since   time.Time
	}
	var raw []rawEntry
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
	ips := t.clientIPs[clientID]
	page.Count = len(ips)
	if anchorPrefix != "" {
		prefix, err := netip.ParsePrefix(anchorPrefix)
		if err != nil || prefix.String() != anchorPrefix || anchorSinceNano <= 0 {
			page.AnchorValid = false
			t.access.Unlock()
			return page
		}
		state, ok := ips[prefix]
		if !ok || state.since.UnixNano() != anchorSinceNano {
			page.AnchorValid = false
			t.access.Unlock()
			return page
		}
	}
	if len(ips) > 0 {
		raw = make([]rawEntry, 0, len(ips))
		for prefix, state := range ips {
			raw = append(raw, rawEntry{prefix: prefix, session: state.sessions, since: state.since})
		}
	}
	t.access.Unlock()

	type entry struct {
		ip        string
		sessions  int
		sinceUnix int64
		sinceNano int64
	}
	entries := make([]entry, 0, len(raw))
	for _, item := range raw {
		entries = append(entries, entry{
			ip:        item.prefix.String(),
			sessions:  item.session,
			sinceUnix: item.since.Unix(),
			sinceNano: item.since.UnixNano(),
		})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].sinceUnix != entries[j].sinceUnix {
			return entries[i].sinceUnix > entries[j].sinceUnix
		}
		return entries[i].ip < entries[j].ip
	})
	start := 0
	if anchorPrefix != "" {
		found := -1
		for i := range entries {
			if entries[i].ip == anchorPrefix {
				found = i
				break
			}
		}
		if found < 0 {
			page.AnchorValid = false
			return page
		}
		start = found + 1
	}
	end := start + limit
	if end > len(entries) {
		end = len(entries)
	}
	for _, item := range entries[start:end] {
		page.Entries = append(page.Entries, UserIPInfo{
			IP:       item.ip,
			Sessions: item.sessions,
			Since:    item.sinceUnix,
		})
	}
	if end < len(entries) && len(page.Entries) > 0 {
		last := entries[end-1]
		page.NextAnchor = last.ip
		page.NextAnchorSinceNano = last.sinceNano
	}
	return page
}
