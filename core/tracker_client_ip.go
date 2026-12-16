package core

import (
	"container/list"
	"net/netip"
	"time"
)

// trackClientIPLocked registers one client-id IP prefix in the existing
// clientIPs map and its insertion-order list. Only the first connection for a
// prefix adds an order node and allocates list state; repeats do not move it.
func (t *SessionTracker) trackClientIPLocked(clientID uint64, prefix netip.Prefix) {
	ips := t.clientIPs[clientID]
	if ips == nil {
		ips = make(map[netip.Prefix]*userIPState)
		t.clientIPs[clientID] = ips
	}
	state := ips[prefix]
	if state == nil {
		state = &userIPState{since: time.Now()}
		t.nextIPOrder++
		state.order = t.nextIPOrder
		order := t.clientIPOrder[clientID]
		if order == nil {
			order = list.New()
			t.clientIPOrder[clientID] = order
		}
		state.orderElem = order.PushFront(prefix)
		ips[prefix] = state
	}
	state.sessions++
}

// releaseClientIPLocked releases one connection and removes the prefix order
// node only when the last session for it disappears; every empty client list
// is deleted so inactive clients keep no order allocations.
func (t *SessionTracker) releaseClientIPLocked(clientID uint64, prefix netip.Prefix) {
	ips := t.clientIPs[clientID]
	if ips == nil {
		return
	}
	state := ips[prefix]
	if state == nil {
		return
	}
	state.sessions--
	if state.sessions > 0 {
		return
	}
	if order := t.clientIPOrder[clientID]; order != nil && state.orderElem != nil {
		order.Remove(state.orderElem)
		state.orderElem = nil
	}
	delete(ips, prefix)
	if len(ips) == 0 {
		delete(t.clientIPs, clientID)
		delete(t.clientIPOrder, clientID)
	}
}

// StrictClientIPPage is one bounded page of active distinct source prefixes
// for one stable client id from the existing clientIPs index. Order is the
// per-client first-created sequence descending (repeated connections do not
// move a prefix); only the selected page and one lookahead node are touched
// under the tracker lock, and address formatting happens outside it.
type StrictClientIPPage struct {
	ClientID        uint64
	Instance        string
	Count           int
	Entries         []UserIPInfo
	NextAnchor      string
	NextAnchorOrder uint64
	SampledAt       int64
	InstanceMatched bool
	AnchorValid     bool
	Ambiguous       bool
}

// ClientIPsStrict returns one stable first-created-order page for a single
// stable client id. expectedInstance/anchorPrefix/anchorOrder bind
// continuation to the same tracker generation and exact IP incarnation; a
// missing, deleted or recreated anchor makes AnchorValid false.
func (t *SessionTracker) ClientIPsStrict(clientID uint64, limit int, expectedInstance string, anchorPrefix string, anchorOrder uint64, targetName string) StrictClientIPPage {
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
		prefix   netip.Prefix
		sessions int
		since    time.Time
		order    uint64
	}
	var anchorParsed netip.Prefix
	anchorParseOK := true
	if anchorPrefix != "" {
		prefix, err := netip.ParsePrefix(anchorPrefix)
		if err != nil || prefix.String() != anchorPrefix {
			anchorParseOK = false
		} else {
			anchorParsed = prefix
		}
	}
	var picked []rawEntry
	var nextAnchorPrefix netip.Prefix
	var nextAnchorOrder uint64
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
	order := t.clientIPOrder[clientID]
	var start *list.Element
	if anchorPrefix != "" {
		if !anchorParseOK || anchorOrder == 0 {
			page.AnchorValid = false
			t.access.Unlock()
			return page
		}
		state, ok := ips[anchorParsed]
		if !ok || state.order != anchorOrder || state.orderElem == nil || order == nil {
			page.AnchorValid = false
			t.access.Unlock()
			return page
		}
		start = state.orderElem.Next()
	} else if order != nil {
		start = order.Front()
	}
	if start != nil {
		picked = make([]rawEntry, 0, limit)
		var nextElem *list.Element
		for elem := start; elem != nil; elem = elem.Next() {
			if len(picked) == limit {
				nextElem = elem
				break
			}
			prefix := elem.Value.(netip.Prefix)
			state := ips[prefix]
			if state == nil {
				continue
			}
			picked = append(picked, rawEntry{prefix: prefix, sessions: state.sessions, since: state.since, order: state.order})
		}
		if nextElem != nil && len(picked) > 0 {
			last := picked[len(picked)-1]
			nextAnchorPrefix = last.prefix
			nextAnchorOrder = last.order
		}
	}
	t.access.Unlock()
	if nextAnchorOrder != 0 {
		page.NextAnchor = nextAnchorPrefix.String()
		page.NextAnchorOrder = nextAnchorOrder
	}
	for _, item := range picked {
		page.Entries = append(page.Entries, UserIPInfo{
			IP:       item.prefix.String(),
			Sessions: item.sessions,
			Since:    item.since.Unix(),
		})
	}
	return page
}
