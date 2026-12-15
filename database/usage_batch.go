package database

import (
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// UsageBatchChunk bounds how many distinct client ids one bounded set UPDATE
// touches. Each row contributes 9 bind parameters (four CASE maps plus the IN
// list), so 150 rows stay well below both SQLite's and PostgreSQL's limits.
const UsageBatchChunk = 150

// MaxStableClientID is the largest client id representable by the Go uint
// column type on 32-bit Linux (386), the smallest supported release target.
// Larger ids are rejected instead of silently truncating on 386.
const MaxStableClientID = uint64(1<<32 - 1)

// UsageBatchValidationError marks input/state problems that cannot be fixed by
// retrying the same batch (negative delta, overflow, 386 conversion, sample
// cycle ahead of the stored cycle after a restored snapshot, ...).
type UsageBatchValidationError struct {
	Reason   string
	ClientID uint64
}

func (e *UsageBatchValidationError) Error() string {
	if e.ClientID != 0 {
		return fmt.Sprintf("usage batch validation failed for client %d: %s", e.ClientID, e.Reason)
	}
	return "usage batch validation failed: " + e.Reason
}

// UsageBatchDelta is one user's traffic delta inside a batch. Several entries
// with the same stable ClientID (for example an old and a new display name
// captured before/after a rename) are merged by ClientID; names are never used
// for billing.
type UsageBatchDelta struct {
	ClientID uint64
	Name     string
	Up       int64
	Down     int64
}

// UsageBatchOptions carries the sampling boundary data recorded with the batch.
// CyclesKnown=false is only valid while the reset/sampling serialization
// boundary is held (the batch was sampled while the database was unavailable
// and no reset could interleave); the current cycle is then assigned in the
// same transaction.
type UsageBatchOptions struct {
	SampledAtMillis int64
	CyclesKnown     bool
	SampleCycles    map[uint64]int64
}

// UsageBatchResult is the auditable outcome of applying one batch. Unassigned*
// counts/bytes are deltas whose stable client id no longer exists (deleted or
// never present); they are never written as orphan rows or transferred to a
// same-name replacement.
type UsageBatchResult struct {
	InputEntries      int
	MergedClients     int
	ChangedClients    int
	UnchangedClients  int
	UnassignedClients int
	UnassignedUp      int64
	UnassignedDown    int64
	AssignedUp        int64
	AssignedDown      int64
	OldCycleClients   int
	OldCycleUp        int64
	OldCycleDown      int64
	InitializedRows   int
	Chunks            int
}

type usageBatchMerged struct {
	id   uint32
	up   int64
	down int64
}

type usageBatchRow struct {
	id         uint32
	up         int64
	down       int64
	baseUp     int64
	baseDown   int64
	onlineNext int64
}

// ApplyUsageBatch applies one batch of per-client traffic deltas to
// client_usage using bounded set-based SQL on both SQLite and PostgreSQL:
//
//   - entries are merged by stable ClientID and validated (no negative deltas,
//     no int64 overflow, client id representable on Linux 386);
//   - only existing client ids are written; deleted ids are reported as
//     unassigned counts/bytes, producing no orphan rows and never charging a
//     same-name replacement;
//   - existing rows keep their base/cycle/lifetime semantics. If the cycle
//     captured at sampling time is older than the row's current cycle (one or
//     more resets happened), the delta only advances lifetime total AND the
//     period baseline, so it never occupies the new period. A sampled cycle
//     ahead of the stored row means the database was restored to an older
//     snapshot and fails the batch instead of guessing;
//   - SampledAtMillis is converted to seconds for online_at and never moves it
//     backwards;
//   - missing usage rows for existing legacy clients are initialized with the
//     same legacy semantics as EnsureClientUsageForClients before applying;
//   - only rows whose values actually change are included in the set UPDATE,
//     one UPDATE per bounded chunk (never a SELECT/Save per client and never a
//     scan of all client identities).
//
// The caller must run it inside the settlement transaction that also advances
// the traffic checkpoint and writes history rows.
func ApplyUsageBatch(tx *gorm.DB, deltas []UsageBatchDelta, opts UsageBatchOptions) (UsageBatchResult, error) {
	var result UsageBatchResult
	result.InputEntries = len(deltas)
	if opts.SampledAtMillis < 0 {
		return result, &UsageBatchValidationError{Reason: "negative sampledAt milliseconds"}
	}
	sampledSec := opts.SampledAtMillis / 1000
	if err := validateUsageBatchInput(deltas); err != nil {
		return result, err
	}

	byID := make(map[uint64]*usageBatchMerged, len(deltas))
	for _, delta := range deltas {
		cur := byID[delta.ClientID]
		if cur == nil {
			cur = &usageBatchMerged{id: uint32(delta.ClientID)}
			byID[delta.ClientID] = cur
		}
		if delta.Up > math.MaxInt64-cur.up {
			return result, &UsageBatchValidationError{Reason: "merged upload delta overflows int64", ClientID: delta.ClientID}
		}
		if delta.Down > math.MaxInt64-cur.down {
			return result, &UsageBatchValidationError{Reason: "merged download delta overflows int64", ClientID: delta.ClientID}
		}
		cur.up += delta.Up
		cur.down += delta.Down
	}
	merged := make([]usageBatchMerged, 0, len(byID))
	for _, item := range byID {
		merged = append(merged, *item)
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].id < merged[j].id })
	result.MergedClients = len(merged)
	if len(merged) == 0 {
		return result, nil
	}

	isPG := tx.Dialector.Name() == "postgres"
	for start := 0; start < len(merged); start += UsageBatchChunk {
		end := start + UsageBatchChunk
		if end > len(merged) {
			end = len(merged)
		}
		chunk := merged[start:end]
		result.Chunks++
		ids := make([]uint, len(chunk))
		for i := range chunk {
			ids[i] = uint(chunk[i].id)
		}

		var clientRows []struct {
			Id uint `gorm:"column:id"`
		}
		clientQuery := tx.Model(&model.Client{}).Select("id").Where("id IN ?", ids).Order("id ASC")
		if isPG {
			// Lock existing client rows in stable id order before touching
			// client_usage so a concurrent client delete either commits first
			// (we classify its ids as unassigned) or waits until our commit and
			// then cascades; no missing-usage insert can race a delete into an
			// orphan or lose attribution.
			clientQuery = clientQuery.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := clientQuery.Find(&clientRows).Error; err != nil {
			return result, err
		}
		existing := make(map[uint32]bool, len(clientRows))
		for _, row := range clientRows {
			existing[uint32(row.Id)] = true
		}

		assigned := make([]usageBatchMerged, 0, len(chunk))
		var missing []uint
		for _, item := range chunk {
			if !existing[item.id] {
				result.UnassignedClients++
				result.UnassignedUp += item.up
				result.UnassignedDown += item.down
				continue
			}
			assigned = append(assigned, item)
			missing = append(missing, uint(item.id))
		}
		if len(assigned) == 0 {
			continue
		}

		rows, err := loadUsageRowsForBatch(tx, missing, isPG)
		if err != nil {
			return result, err
		}
		var absent []uint
		for _, id := range missing {
			if _, ok := rows[uint32(id)]; !ok {
				absent = append(absent, id)
			}
		}
		if len(absent) > 0 {
			if err := EnsureClientUsageForClients(tx, absent); err != nil {
				return result, err
			}
			// Count how many rows were actually inserted, then reload only the
			// previously absent ids inside this chunk.
			initialized, err := loadUsageRowsForBatch(tx, absent, isPG)
			if err != nil {
				return result, err
			}
			for id, row := range initialized {
				rows[id] = row
				result.InitializedRows++
			}
		}

		updates := make([]usageBatchRow, 0, len(assigned))
		for _, item := range assigned {
			cur, ok := rows[item.id]
			if !ok {
				// Client vanished between the existence check and the reloaded
				// usage row (concurrent delete). Treat as unassigned rather
				// than creating an orphan row.
				result.UnassignedClients++
				result.UnassignedUp += item.up
				result.UnassignedDown += item.down
				continue
			}
			sampleCycle := cur.Cycle
			if opts.CyclesKnown {
				sampleCycle = 0
				if cycle, ok := opts.SampleCycles[uint64(item.id)]; ok {
					sampleCycle = cycle
				}
			}
			if opts.CyclesKnown && sampleCycle > cur.Cycle {
				return result, &UsageBatchValidationError{
					Reason:   fmt.Sprintf("sample cycle %d is ahead of stored cycle %d", sampleCycle, cur.Cycle),
					ClientID: uint64(item.id),
				}
			}
			oldCycle := opts.CyclesKnown && sampleCycle < cur.Cycle
			bumpUp, bumpDown := int64(0), int64(0)
			if oldCycle {
				bumpUp, bumpDown = item.up, item.down
			}
			if item.up > math.MaxInt64-cur.TotalUp {
				return result, &UsageBatchValidationError{Reason: "total_up addition overflows int64", ClientID: uint64(item.id)}
			}
			if item.down > math.MaxInt64-cur.TotalDown {
				return result, &UsageBatchValidationError{Reason: "total_down addition overflows int64", ClientID: uint64(item.id)}
			}
			if bumpUp > math.MaxInt64-cur.BaseUp {
				return result, &UsageBatchValidationError{Reason: "base_up addition overflows int64", ClientID: uint64(item.id)}
			}
			if bumpDown > math.MaxInt64-cur.BaseDown {
				return result, &UsageBatchValidationError{Reason: "base_down addition overflows int64", ClientID: uint64(item.id)}
			}
			onlineAdvance := sampledSec > cur.OnlineAt
			changed := item.up > 0 || item.down > 0 || onlineAdvance
			if !changed {
				result.UnchangedClients++
				continue
			}
			updates = append(updates, usageBatchRow{
				id:       item.id,
				up:       item.up,
				down:     item.down,
				baseUp:   bumpUp,
				baseDown: bumpDown,
			})
			result.AssignedUp += item.up
			result.AssignedDown += item.down
			if oldCycle {
				result.OldCycleClients++
				result.OldCycleUp += item.up
				result.OldCycleDown += item.down
			}
		}
		if len(updates) == 0 {
			continue
		}
		sqlText, args := buildUsageBatchUpdateSQL(updates, sampledSec)
		res := tx.Exec(sqlText, args...)
		if res.Error != nil {
			return result, res.Error
		}
		if res.RowsAffected != int64(len(updates)) {
			return result, fmt.Errorf("usage batch update affected %d rows, want %d", res.RowsAffected, len(updates))
		}
		result.ChangedClients += len(updates)
	}
	return result, nil
}

func validateUsageBatchInput(deltas []UsageBatchDelta) error {
	for _, delta := range deltas {
		if delta.ClientID == 0 {
			return &UsageBatchValidationError{Reason: "stable client id 0 is not billable"}
		}
		if delta.ClientID > MaxStableClientID {
			return &UsageBatchValidationError{Reason: "client id exceeds 32-bit Linux target range", ClientID: delta.ClientID}
		}
		if delta.Up < 0 {
			return &UsageBatchValidationError{Reason: "negative upload delta", ClientID: delta.ClientID}
		}
		if delta.Down < 0 {
			return &UsageBatchValidationError{Reason: "negative download delta", ClientID: delta.ClientID}
		}
	}
	return nil
}

func loadUsageRowsForBatch(tx *gorm.DB, ids []uint, isPG bool) (map[uint32]model.ClientUsage, error) {
	out := make(map[uint32]model.ClientUsage, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	q := tx.Model(&model.ClientUsage{})
	if isPG {
		// Row locks make cycle/base checks and the following set UPDATE atomic
		// against a concurrent reset on PostgreSQL. SQLite serializes writers
		// through _txlock=immediate.
		q = q.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	var rows []model.ClientUsage
	if err := q.Where("client_id IN ?", ids).Order("client_id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.ClientId > math.MaxUint32 {
			return nil, errors.New("stored client_usage id exceeds 32-bit range")
		}
		out[uint32(row.ClientId)] = row
	}
	return out, nil
}

func buildUsageBatchUpdateSQL(rows []usageBatchRow, sampledSec int64) (string, []any) {
	var totalUp, totalDown, baseUp, baseDown, where string
	args := make([]any, 0, len(rows)*9+2)
	for i := range rows {
		if i > 0 {
			totalUp += " "
			totalDown += " "
			baseUp += " "
			baseDown += " "
			where += ","
		}
		totalUp += "WHEN ? THEN ?"
		totalDown += "WHEN ? THEN ?"
		baseUp += "WHEN ? THEN ?"
		baseDown += "WHEN ? THEN ?"
		where += "?"
	}
	for _, row := range rows {
		args = append(args, row.id, row.up)
	}
	for _, row := range rows {
		args = append(args, row.id, row.down)
	}
	for _, row := range rows {
		args = append(args, row.id, row.baseUp)
	}
	for _, row := range rows {
		args = append(args, row.id, row.baseDown)
	}
	args = append(args, sampledSec, sampledSec)
	for _, row := range rows {
		args = append(args, row.id)
	}
	sqlText := "UPDATE client_usage SET " +
		"total_up = total_up + CASE client_id " + totalUp + " ELSE 0 END, " +
		"total_down = total_down + CASE client_id " + totalDown + " ELSE 0 END, " +
		"base_up = base_up + CASE client_id " + baseUp + " ELSE 0 END, " +
		"base_down = base_down + CASE client_id " + baseDown + " ELSE 0 END, " +
		"online_at = CASE WHEN ? > online_at THEN ? ELSE online_at END " +
		"WHERE client_id IN (" + where + ")"
	return sqlText, args
}
