package core

import "sort"

// ActiveUsersOutside returns the number of currently connected user names that
// are not in exclude, plus up to previewLimit of those idle names in
// lexicographic order. It is a read-only summary: it takes the existing
// tracker access lock, scans the active per-user connection map without
// copying it or walking any session, and allocates only the bounded preview.
// Callers merge it with the immutable published traffic labels/order so the
// resulting list matches GetOnlines' traffic-then-sorted-idle dedup semantics.
func (t *SessionTracker) ActiveUsersOutside(exclude map[string]struct{}, previewLimit int) (int, []string) {
	if t == nil {
		return 0, []string{}
	}
	if previewLimit < 0 {
		previewLimit = 0
	}
	t.access.Lock()
	defer t.access.Unlock()
	count := 0
	preview := make([]string, 0, previewLimit)
	for user := range t.userConns {
		if user == "" {
			continue
		}
		if _, exists := exclude[user]; exists {
			continue
		}
		count++
		if previewLimit == 0 {
			continue
		}
		if len(preview) < previewLimit {
			idx := sort.SearchStrings(preview, user)
			preview = append(preview, "")
			copy(preview[idx+1:], preview[idx:])
			preview[idx] = user
			continue
		}
		if user < preview[previewLimit-1] {
			idx := sort.SearchStrings(preview, user)
			if idx < previewLimit {
				copy(preview[idx+1:], preview[idx:previewLimit-1])
				preview[idx] = user
			}
		}
	}
	return count, preview
}
