package database

import (
	"fmt"
	"sort"
	"strings"

	"gorm.io/gorm"
)

// Four binds per client leave room below SQLite's 999-variable limit.
const usageDeltaBatchChunk = 100

// ClientUsageDelta is the drained traffic and timestamp for one stable client ID.
type ClientUsageDelta struct {
	ClientId uint
	Up       int64
	Down     int64
	OnlineAt int64
}

// ApplyClientUsageDeltas adds at most one delta per client inside the caller's
// transaction. The caller must roll back on error and retry only uncommitted
// traffic. The SELECT skips deleted clients and initializes missing usage from
// legacy columns. A short write is accepted only when it is explained by
// deleted clients. On conflict, the current totals are incremented without
// changing the baseline or cycle, so resets can interleave with accounting.
func ApplyClientUsageDeltas(tx *gorm.DB, deltas []ClientUsageDelta) error {
	rows := make([]ClientUsageDelta, 0, len(deltas))
	for _, delta := range deltas {
		if delta.Up < 0 || delta.Down < 0 {
			return fmt.Errorf("negative traffic delta")
		}
		if delta.Up != 0 || delta.Down != 0 || delta.OnlineAt != 0 {
			rows = append(rows, delta)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ClientId < rows[j].ClientId })
	for i := 1; i < len(rows); i++ {
		if rows[i-1].ClientId == rows[i].ClientId {
			return fmt.Errorf("duplicate client usage delta")
		}
	}

	// Lock client rows before their usage rows on PostgreSQL, matching the
	// deletion path. The ordered SELECT feeds conflicts in ascending id order
	// across chunks. SQLite serializes writers.
	lockClients := ""
	if tx.Dialector.Name() == "postgres" {
		lockClients = " FOR UPDATE OF c"
	}
	const placeholders = "(CAST(? AS BIGINT),CAST(? AS BIGINT),CAST(? AS BIGINT),CAST(? AS BIGINT))"
	for start := 0; start < len(rows); start += usageDeltaBatchChunk {
		chunk := rows[start:min(start+usageDeltaBatchChunk, len(rows))]
		args := make([]any, 0, len(chunk)*4)
		for _, row := range chunk {
			args = append(args, row.ClientId, row.Up, row.Down, row.OnlineAt)
		}
		values := placeholders + strings.Repeat(","+placeholders, len(chunk)-1)
		result := tx.Exec(`WITH d(client_id, up, down, online_at) AS (VALUES `+values+`)
			INSERT INTO client_usage (client_id, total_up, total_down, base_up, base_down, online_at, cycle)
			SELECT c.id, COALESCE(c.total_up,0)+COALESCE(c.up,0)+d.up, COALESCE(c.total_down,0)+COALESCE(c.down,0)+d.down,
			       COALESCE(c.total_up,0), COALESCE(c.total_down,0), d.online_at, 0
			FROM clients c JOIN d ON c.id = d.client_id
			WHERE 1 = 1 ORDER BY c.id`+lockClients+`
			ON CONFLICT (client_id) DO UPDATE SET
				total_up = client_usage.total_up + (SELECT d.up FROM d WHERE d.client_id = excluded.client_id),
				total_down = client_usage.total_down + (SELECT d.down FROM d WHERE d.client_id = excluded.client_id),
				online_at = CASE WHEN excluded.online_at > 0 THEN excluded.online_at ELSE client_usage.online_at END`, args...)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == int64(len(chunk)) {
			continue
		}
		if result.RowsAffected < 0 || result.RowsAffected > int64(len(chunk)) {
			return fmt.Errorf("client usage batch affected unexpected row count: %d for %d deltas", result.RowsAffected, len(chunk))
		}
		// The write locks live PostgreSQL clients until commit, and SQLite
		// serializes writers. Count only this chunk in the same transaction.
		ids := make([]uint, len(chunk))
		for i, row := range chunk {
			ids[i] = row.ClientId
		}
		var live int64
		if err := tx.Table("clients").Where("id IN ?", ids).Count(&live).Error; err != nil {
			return err
		}
		if result.RowsAffected != live {
			return fmt.Errorf("client usage batch affected %d rows for %d live clients", result.RowsAffected, live)
		}
	}
	return nil
}
