package service

import (
	"fmt"
	"strconv"

	"github.com/alireza0/s-ui/database"
)

// Managed client history is keyed by stable client id, encoded as resource
// "client" and tag = canonical decimal id. Legacy "user" rows keep their
// original name/unmanaged meaning and are never read as client history.
const statsClientResource = "client"

func statsClientTag(clientID uint64) string {
	return strconv.FormatUint(clientID, 10)
}

// ParseStatsClientTag accepts only the canonical positive decimal form of a
// stable client id. Leading zeros, signs, whitespace and ids outside the
// 32-bit stable range are rejected rather than normalized.
func ParseStatsClientTag(tag string) (uint64, error) {
	if tag == "" || tag[0] == '0' {
		return 0, fmt.Errorf("stats client tag %q must be a canonical positive decimal client id", tag)
	}
	for i := 0; i < len(tag); i++ {
		if tag[i] < '0' || tag[i] > '9' {
			return 0, fmt.Errorf("stats client tag %q must be a canonical positive decimal client id", tag)
		}
	}
	id, err := strconv.ParseUint(tag, 10, 64)
	if err != nil || id == 0 || id > database.MaxStableClientID {
		return 0, fmt.Errorf("stats client tag %q out of range 1..%d", tag, database.MaxStableClientID)
	}
	return id, nil
}

// ClientHistoryStats returns the bounded history window for one stable client
// id. It reads only the rows written for that id under resource "client";
// legacy resource "user" rows are neither merged nor used as a fallback.
func (s *StatsService) ClientHistoryStats(clientID uint64, limit int, start, end int64) (any, error) {
	if clientID == 0 || clientID > database.MaxStableClientID {
		return nil, fmt.Errorf("client history id %d out of range 1..%d", clientID, database.MaxStableClientID)
	}
	return s.GetStats(statsClientResource, statsClientTag(clientID), limit, start, end)
}
