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

// UserSessions returns a bounded page of one user's routed sessions. cursor is
// the NextCursor string of the previous page (empty or "0" starts at newest).
func (s *SessionIndexService) UserSessions(user string, cursor string, limit int) (core.UserSessionPage, error) {
	var beforeID uint64
	if cursor != "" {
		parsed, err := strconv.ParseUint(cursor, 10, 64)
		if err != nil {
			return core.UserSessionPage{}, common.NewError("invalid session cursor: ", err)
		}
		beforeID = parsed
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
