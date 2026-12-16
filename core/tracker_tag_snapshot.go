package core

// SnapshotTagSessions captures all members of one exact inbound, outbound or
// endpoint tag in descending registration ID, subject to the caller's limit.
// Membership is fixed under the tracker lock. Counters are read once per row
// after unlocking, so the returned usage is retained by value, not synchronized
// across all connections at one instant.
func (t *SessionTracker) SnapshotTagSessions(resource, tag string, maxRows int) (rows []SessionInfo, instance string, tooLarge bool) {
	key := tagSessionKey{resource, tag}
	instance = t.instanceID
	t.access.Lock()
	index := t.tagSessions[key]
	if index.total == 0 {
		t.access.Unlock()
		return []SessionInfo{}, instance, false
	}
	if index.total > maxRows {
		t.access.Unlock()
		return []SessionInfo{}, instance, true
	}
	members := make([]*Session, 0, index.total)
	for session := index.head; session != nil; session = session.tagLinks[tagSessionSlot(session, key)].next {
		members = append(members, session)
	}
	t.access.Unlock()

	rows = make([]SessionInfo, len(members))
	for i, session := range members {
		rows[i] = sessionInfo(session)
	}
	return rows, instance, false
}
