package service

import (
	"encoding/json"
	"strings"

	"gorm.io/gorm"
)

const (
	outboundBatchGraphMaxRounds = 32
	outboundBatchGraphMaxTags   = 4096 // distinct referenced tags outside the batch, including misses
	outboundBatchGraphMaxEdges  = 32768
)

type outboundBatchGraphRow struct {
	Tag     string
	Type    string
	Options json.RawMessage
}

func (row outboundBatchGraphRow) references() ([]string, error) {
	if len(row.Options) == 0 {
		return nil, nil
	}
	var options map[string]json.RawMessage
	if err := json.Unmarshal(row.Options, &options); err != nil {
		return nil, err
	}
	var refs []string
	if kind := strings.ToLower(row.Type); kind == "selector" || kind == "urltest" {
		if raw, ok := options["outbounds"]; ok {
			if err := json.Unmarshal(raw, &refs); err != nil {
				return nil, err
			}
		}
	}
	if raw, ok := options["detour"]; ok {
		var detour string
		if err := json.Unmarshal(raw, &detour); err != nil {
			return nil, err
		}
		if detour != "" {
			refs = append(refs, detour)
		}
	}
	return refs, nil
}

// Expand only stored tags reached from the batch. A tag is queried once per
// table, in a frontier of at most dataQueryChunk tags per SQL statement.
// Outbounds take precedence over endpoints, as in OutboundManager.Outbound.
func loadOutboundBatchGraph(db *gorm.DB, items []*outboundBatchPreparedItem, frontier []string, issues *outboundBatchIssues) map[string][]string {
	graph := make(map[string][]string, len(items))
	seen := make(map[string]bool, len(frontier))
	for _, tag := range frontier {
		seen[tag] = true
	}
	edges := 0
	for _, item := range items {
		if item.tag == "" {
			continue
		}
		var refs []string
		for _, ref := range item.refs {
			// Batch self references already have their own validation issue.
			if ref != item.tag {
				refs = append(refs, ref)
			}
		}
		graph[item.tag] = refs
		edges += len(refs)
	}
	if len(seen) > outboundBatchGraphMaxTags || edges > outboundBatchGraphMaxEdges {
		addOutboundBatchGraphLimit(issues)
		return nil
	}
	for round := 0; len(frontier) > 0; round++ {
		if round == outboundBatchGraphMaxRounds {
			addOutboundBatchGraphLimit(issues)
			return nil
		}
		var next []string
		for _, chunk := range chunkStringIDs(frontier) {
			rows, err := loadOutboundBatchGraphRows(db, chunk)
			if err != nil {
				issues.add(nil, "DB_ERROR", "unable to check the outbound reference graph")
				return nil
			}
			for _, row := range rows {
				refs, err := row.references()
				if err != nil {
					issues.add(nil, "OUTBOUND_REFERENCE_INVALID", "a stored outbound or endpoint has invalid references")
					return nil
				}
				edges += len(refs)
				if edges > outboundBatchGraphMaxEdges {
					addOutboundBatchGraphLimit(issues)
					return nil
				}
				graph[row.Tag] = refs
				for _, ref := range refs {
					if _, known := graph[ref]; ref == "" || known || seen[ref] {
						continue
					}
					seen[ref] = true
					if len(seen) > outboundBatchGraphMaxTags {
						addOutboundBatchGraphLimit(issues)
						return nil
					}
					next = append(next, ref)
				}
			}
		}
		frontier = next
	}
	return graph
}

func addOutboundBatchGraphLimit(issues *outboundBatchIssues) {
	issues.add(nil, "OUTBOUND_REFERENCE_GRAPH_LIMIT", "outbound references exceed the depth or size limit for cycle validation")
}

func loadOutboundBatchGraphRows(db *gorm.DB, tags []string) ([]outboundBatchGraphRow, error) {
	var outbounds []outboundBatchGraphRow
	if err := db.Table("outbounds").Select("tag", "type", "options").Where("tag IN ?", tags).Find(&outbounds).Error; err != nil {
		return nil, err
	}
	if len(outbounds) == len(tags) {
		return outbounds, nil
	}
	found := make(map[string]bool, len(outbounds))
	for _, row := range outbounds {
		found[row.Tag] = true
	}
	var remaining []string
	for _, tag := range tags {
		if !found[tag] {
			remaining = append(remaining, tag)
		}
	}
	var endpoints []outboundBatchGraphRow
	if err := db.Table("endpoints").Select("tag", "type", "options").Where("tag IN ?", remaining).Find(&endpoints).Error; err != nil {
		return nil, err
	}
	return append(outbounds, endpoints...), nil
}

// Report batch items that reach a cycle, including cycles entirely in stored
// rows. Cache each result so shared tails are traversed only once.
func flagOutboundBatchCycles(graph map[string][]string, items []*outboundBatchPreparedItem, issues *outboundBatchIssues) {
	const (
		visiting = iota + 1
		acyclic
		cyclic
	)
	state := make(map[string]int, len(graph))
	var reachesCycle func(string) bool
	reachesCycle = func(tag string) bool {
		switch state[tag] {
		case visiting, cyclic:
			return true
		case acyclic:
			return false
		}
		state[tag] = visiting
		for _, ref := range graph[tag] {
			if reachesCycle(ref) {
				state[tag] = cyclic
				return true
			}
		}
		state[tag] = acyclic
		return false
	}
	for _, item := range items {
		if item.tag != "" && reachesCycle(item.tag) {
			issues.index(item.index, "OUTBOUND_REFERENCE_CYCLE", "outbound references form a cycle")
			item.valid = false
		}
	}
}
