package service

import (
	"github.com/alireza0/s-ui/core"
)

const onlineSummaryPreviewLimit = 20

// OnlineSummaryGroup is the bounded home-page projection for one online
// resource kind. Items is a stable preview (at most 20 labels), never the full
// published list; Count is the complete deduplicated count.
type OnlineSummaryGroup struct {
	Count int      `json:"count"`
	Items []string `json:"items"`
}

type OnlineSummary struct {
	User     OnlineSummaryGroup `json:"user"`
	Inbound  OnlineSummaryGroup `json:"inbound"`
	Outbound OnlineSummaryGroup `json:"outbound"`
}

type onlineTagSummary struct {
	count int
	items []string
	index map[string]struct{}
}

type onlineSummarySnapshot struct {
	user     onlineTagSummary
	inbound  onlineTagSummary
	outbound onlineTagSummary
}

func summarizeOnlineTags(tags []string, keepIndex bool) onlineTagSummary {
	summary := onlineTagSummary{items: make([]string, 0, onlineSummaryPreviewLimit)}
	seen := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		if _, exists := seen[tag]; exists {
			continue
		}
		seen[tag] = struct{}{}
		summary.count++
		if len(summary.items) < onlineSummaryPreviewLimit {
			summary.items = append(summary.items, tag)
		}
	}
	if keepIndex {
		summary.index = seen
	}
	return summary
}

// buildOnlineSummarySnapshot runs once at publication, never under statsMu or
// the tracker lock. It deduplicates labels and keeps only at most 20 preview
// labels plus (for users) the immutable membership index needed to merge idle
// session users without a full per-request map copy.
func buildOnlineSummarySnapshot(online *onlines) *onlineSummarySnapshot {
	summary := &onlineSummarySnapshot{
		user:     onlineTagSummary{items: []string{}, index: map[string]struct{}{}},
		inbound:  onlineTagSummary{items: []string{}},
		outbound: onlineTagSummary{items: []string{}},
	}
	if online == nil {
		return summary
	}
	summary.user = summarizeOnlineTags(online.User, true)
	summary.inbound = summarizeOnlineTags(online.Inbound, false)
	summary.outbound = summarizeOnlineTags(online.Outbound, false)
	return summary
}

func onlineSummaryTracker() *core.SessionTracker {
	current := corePtr
	if current == nil || !current.IsRunning() {
		return nil
	}
	box := current.GetInstance()
	if box == nil {
		return nil
	}
	return box.SessionTracker()
}

func onlineSummaryGroupCopy(summary onlineTagSummary) OnlineSummaryGroup {
	items := make([]string, len(summary.items))
	copy(items, summary.items)
	return OnlineSummaryGroup{Count: summary.count, Items: items}
}

// GetOnlineSummary returns the same complete counts as GetOnlines while
// returning only stable previews of at most 20 labels per resource. A read
// takes statsMu only to capture the immutable published snapshot pointer; all
// work over the published lists was precomputed at publication. Idle connected
// users are merged under the tracker's existing access lock via a bounded
// read that scans the active-user map without copying it or walking sessions.
func (s *StatsService) GetOnlineSummary() (OnlineSummary, error) {
	statsMu.Lock()
	snapshot := onlineResources
	statsMu.Unlock()

	var summary *onlineSummarySnapshot
	if snapshot != nil {
		summary = snapshot.summary
	}
	if summary == nil {
		// Compatibility for values constructed directly in tests/bypassing
		// publishOnlineResources; production always carries a prebuilt summary.
		summary = buildOnlineSummarySnapshot(snapshot)
	}
	result := OnlineSummary{
		User:     onlineSummaryGroupCopy(summary.user),
		Inbound:  onlineSummaryGroupCopy(summary.inbound),
		Outbound: onlineSummaryGroupCopy(summary.outbound),
	}
	if tracker := onlineSummaryTracker(); tracker != nil {
		remaining := onlineSummaryPreviewLimit - len(result.User.Items)
		if remaining < 0 {
			remaining = 0
		}
		idleCount, idlePreview := tracker.ActiveUsersOutside(summary.user.index, remaining)
		result.User.Count += idleCount
		result.User.Items = append(result.User.Items, idlePreview...)
	}
	return result, nil
}
