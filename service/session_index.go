package service

import (
	"strconv"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/util/common"
)

// SessionIndexService is the narrow business entry for per-page runtime
// status and single-user session reads/closes. It is read-only for traffic
// counters: nothing here calls GetStats or drains accounting data. The existing
// StatsService methods stay untouched for old callers; stage 04/06 can switch
// their page paths to these methods without changing exported contracts.
type SessionIndexService struct{}

func activeSessionTracker() *core.SessionTracker {
	if corePtr == nil || !corePtr.IsRunning() {
		return nil
	}
	box := corePtr.GetInstance()
	if box == nil {
		return nil
	}
	return box.SessionTracker()
}

// UserRuntimeSnapshot returns live connections, distinct IP details and
// cumulative traffic for a bounded page of users, sampled under one tracker
// lock. Only the listed users are read; an empty list reads nothing.
func (s *SessionIndexService) UserRuntimeSnapshot(users []string) core.UserRuntimeSnapshot {
	tracker := activeSessionTracker()
	if tracker == nil {
		return core.UserRuntimeSnapshot{Running: false, Users: []core.UserRuntime{}}
	}
	return tracker.UserRuntimeSnapshot(users)
}

func parseSessionCursor(cursor string) (uint64, error) {
	if cursor == "" {
		return 0, nil
	}
	parsed, err := strconv.ParseUint(cursor, 10, 64)
	if err != nil {
		return 0, common.NewError("invalid session cursor: ", err)
	}
	return parsed, nil
}

// UserSessions returns a bounded page of one user's routed sessions. cursor is
// the NextCursor string of the previous page (empty or "0" starts at newest).
func (s *SessionIndexService) UserSessions(user string, cursor string, limit int) (core.UserSessionPage, error) {
	beforeID, err := parseSessionCursor(cursor)
	if err != nil {
		return core.UserSessionPage{}, err
	}
	page := core.UserSessionPage{
		User:      user,
		Sessions:  []core.SessionInfo{},
		SampledAt: time.Now().UnixMilli(),
	}
	tracker := activeSessionTracker()
	if tracker == nil {
		return page, nil
	}
	return tracker.UserSessions(user, beforeID, limit), nil
}

// ClientRuntimeSnapshot returns stable-id connections/IPs/cumulative traffic
// for a bounded batch of managed client ids. Read-only: it never consumes
// traffic batches. When the core is stopped, Running is false, SampledAt is 0
// and Clients is empty; when running, unknown nonzero ids return zero fields.
func (s *SessionIndexService) ClientRuntimeSnapshot(clientIDs []uint64) core.ClientRuntimeSnapshot {
	tracker := activeSessionTracker()
	if tracker == nil {
		return core.ClientRuntimeSnapshot{Running: false, Clients: []core.ClientRuntime{}}
	}
	return tracker.ClientRuntimeSnapshot(clientIDs)
}

// ClientRuntimeSummarySnapshot is the lightweight list/page variant of
// ClientRuntimeSnapshot: IPCount only (no per-IP detail copy/sort), same
// stable-id sample, traffic and availability convention. Use the detail method
// only when IPs are actually displayed.
func (s *SessionIndexService) ClientRuntimeSummarySnapshot(clientIDs []uint64) core.ClientRuntimeSnapshot {
	tracker := activeSessionTracker()
	if tracker == nil {
		return core.ClientRuntimeSnapshot{Running: false, Clients: []core.ClientRuntime{}}
	}
	return tracker.ClientRuntimeSummarySnapshot(clientIDs)
}

// ClientSessions returns a bounded page of one stable client id's routed
// sessions, newest first. cursor is the NextCursor string of the previous page.
// When the core is stopped, Running is false, SampledAt is 0 and Sessions is
// empty. ClientID 0 is unmanaged and returns an empty available page when
// running.
func (s *SessionIndexService) ClientSessions(clientID uint64, cursor string, limit int) (core.ClientSessionPage, error) {
	beforeID, err := parseSessionCursor(cursor)
	if err != nil {
		return core.ClientSessionPage{ClientID: clientID, Sessions: []core.SessionInfo{}}, err
	}
	tracker := activeSessionTracker()
	if tracker == nil {
		return core.ClientSessionPage{
			ClientID: clientID,
			Running:  false,
			Sessions: []core.SessionInfo{},
		}, nil
	}
	return tracker.ClientSessions(clientID, beforeID, limit), nil
}

// CloseSession closes one routed connection owned by user. It reports false
// when the session is already gone or belongs to another user, so repeated or
// cross-user closes are harmless.
func (s *SessionIndexService) CloseSession(user string, id string) (bool, error) {
	if user == "" {
		return false, common.NewError("empty user name")
	}
	sessionID, err := strconv.ParseUint(id, 10, 64)
	if err != nil || sessionID == 0 {
		return false, common.NewError("invalid session id: ", id)
	}
	tracker := activeSessionTracker()
	if tracker == nil {
		return false, common.NewError("core is not running")
	}
	return tracker.CloseSession(user, sessionID)
}

// CloseUserSessions disconnects every routed connection of one user and cuts
// that user's protocol-level sessions. It returns the number of routed
// connections closed; unrelated users are never scanned or disconnected.
func (s *SessionIndexService) CloseUserSessions(user string) (int, error) {
	if user == "" {
		return 0, common.NewError("empty user name")
	}
	tracker := activeSessionTracker()
	if tracker == nil {
		return 0, common.NewError("core is not running")
	}
	closed := tracker.CloseByUser(user)
	corePtr.KickUserSessions(user)
	return closed, nil
}

// CloseClientSession closes one routed connection only if it belongs to the
// stable client id. It never falls back to a name lookup, so old ids,
// same-name recreated ids and unmanaged same-name sessions stay isolated.
func (s *SessionIndexService) CloseClientSession(clientID uint64, id string) (bool, error) {
	if clientID == 0 {
		return false, common.NewError("invalid client id")
	}
	sessionID, err := strconv.ParseUint(id, 10, 64)
	if err != nil || sessionID == 0 {
		return false, common.NewError("invalid session id: ", id)
	}
	tracker := activeSessionTracker()
	if tracker == nil {
		return false, common.NewError("core is not running")
	}
	return tracker.CloseClientSession(clientID, sessionID)
}

// CloseClientSessions closes every routed connection of one stable client id
// across its captured display names. Protocol-level multiplex carrier sessions
// remain name-indexed in core/usersession and need 05/protocol wiring for a
// stable-id kick; this narrow entry deliberately does not kick by name.
func (s *SessionIndexService) CloseClientSessions(clientID uint64) (int, error) {
	if clientID == 0 {
		return 0, common.NewError("invalid client id")
	}
	tracker := activeSessionTracker()
	if tracker == nil {
		return 0, common.NewError("core is not running")
	}
	return tracker.CloseClientSessions(clientID), nil
}
