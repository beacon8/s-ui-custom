package core

// RuntimeInstanceID returns the immutable tracker generation bound by
// runtime page snapshots. It is read-only and does not touch accounting or
// session state.
func (t *SessionTracker) RuntimeInstanceID() string {
	if t == nil {
		return ""
	}
	return t.instanceID
}
