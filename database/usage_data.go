package database

import (
	"fmt"
	"math"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const dataQueryChunk = 400

type LegacyClientUsage struct {
	ClientId  uint
	TotalUp   int64
	TotalDown int64
	BaseUp    int64
	BaseDown  int64
	OnlineAt  int64
}

// InspectClientUsage validates the legacy traffic columns and builds the
// initial client_usage projection: lifetime = historical + current, baseline =
// historical. It never mutates data.
func InspectClientUsage(db *gorm.DB) (*DataMigrationReport, map[uint]model.ClientUsage, error) {
	report := &DataMigrationReport{
		Step:      "client_usage",
		Valid:     true,
		Conflicts: []DataConflict{},
		Counts:    map[string]int64{},
	}
	plan := make(map[uint]model.ClientUsage)
	var lastID uint
	for {
		var rows []struct {
			Id        uint
			Up        int64
			Down      int64
			TotalUp   int64
			TotalDown int64
			OnlineAt  int64
		}
		if err := db.Model(&model.Client{}).
			Select("id, up, down, total_up, total_down, online_at").
			Where("id > ?", lastID).Order("id ASC").Limit(copyBatchSize).Scan(&rows).Error; err != nil {
			return nil, nil, err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			lastID = row.Id
			report.Counts["clients_scanned"]++
			if row.Up < 0 || row.Down < 0 || row.TotalUp < 0 || row.TotalDown < 0 {
				report.Valid = false
				report.Conflicts = append(report.Conflicts, DataConflict{
					Severity: "error", Kind: "negative_counter", Table: "clients",
					ObjectID: row.Id, Field: "up/down/total", Count: 1,
					Message: "legacy traffic counter is negative",
				})
				continue
			}
			if row.TotalUp > math.MaxInt64-row.Up || row.TotalDown > math.MaxInt64-row.Down {
				report.Valid = false
				report.Conflicts = append(report.Conflicts, DataConflict{
					Severity: "error", Kind: "counter_overflow", Table: "clients",
					ObjectID: row.Id, Field: "up/down/total", Count: 1,
					Message: "legacy lifetime total overflows int64",
				})
				continue
			}
			plan[row.Id] = model.ClientUsage{
				ClientId:  row.Id,
				TotalUp:   row.TotalUp + row.Up,
				TotalDown: row.TotalDown + row.Down,
				BaseUp:    row.TotalUp,
				BaseDown:  row.TotalDown,
				OnlineAt:  row.OnlineAt,
				Cycle:     0,
			}
			if row.Up+row.Down > 0 || row.TotalUp+row.TotalDown > 0 {
				report.Counts["clients_with_usage"]++
			}
		}
		if len(rows) < copyBatchSize {
			break
		}
	}
	report.Counts["usage_rows_planned"] = int64(len(plan))
	return report, plan, nil
}

func backfillClientUsage(tx *gorm.DB) error {
	report, plan, err := InspectClientUsage(tx)
	if err != nil {
		return err
	}
	if !report.Valid {
		return &DataMigrationError{Report: report}
	}
	rows := make([]model.ClientUsage, 0, len(plan))
	var lastID uint
	for {
		var ids []uint
		if err := tx.Model(&model.Client{}).Select("id").Where("id > ?", lastID).Order("id ASC").Limit(copyBatchSize).Pluck("id", &ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			break
		}
		for _, id := range ids {
			lastID = id
			if row, ok := plan[id]; ok {
				rows = append(rows, row)
				if len(rows) == copyBatchSize {
					if err := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&rows, copyBatchSize).Error; err != nil {
						return err
					}
					rows = rows[:0]
				}
			}
		}
		if len(ids) < copyBatchSize {
			break
		}
	}
	if len(rows) > 0 {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&rows, copyBatchSize).Error; err != nil {
			return err
		}
	}
	marker := fmt.Sprintf("clients=%d;usage=%d", report.Counts["clients_scanned"], report.Counts["usage_rows_planned"])
	return setDataMarker(tx, dataMarker02C, marker)
}

// EnsureClientUsageForClients inserts zero/legacy-initialized rows for the
// given existing clients. Already-present rows are never modified.
func EnsureClientUsageForClients(tx *gorm.DB, clientIDs []uint) error {
	if len(clientIDs) == 0 {
		return nil
	}
	for start := 0; start < len(clientIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(clientIDs) {
			end = len(clientIDs)
		}
		chunk := clientIDs[start:end]
		marks := ""
		args := make([]any, 0, len(chunk))
		for i, id := range chunk {
			if i > 0 {
				marks += ","
			}
			marks += "?"
			args = append(args, id)
		}
		sqlText := `INSERT INTO client_usage (client_id, total_up, total_down, base_up, base_down, online_at, cycle)
			SELECT id, COALESCE(total_up,0)+COALESCE(up,0), COALESCE(total_down,0)+COALESCE(down,0),
			       COALESCE(total_up,0), COALESCE(total_down,0), COALESCE(online_at,0), 0
			FROM clients WHERE id IN (` + marks + `)
			ON CONFLICT (client_id) DO NOTHING`
		if err := tx.Exec(sqlText, args...).Error; err != nil {
			return err
		}
	}
	return nil
}

// EnsureAllClientUsage initializes any missing usage rows from the legacy
// columns. Existing rows are untouched.
func EnsureAllClientUsage(tx *gorm.DB) error {
	return tx.Exec(`INSERT INTO client_usage (client_id, total_up, total_down, base_up, base_down, online_at, cycle)
		SELECT id, COALESCE(total_up,0)+COALESCE(up,0), COALESCE(total_down,0)+COALESCE(down,0),
		       COALESCE(total_up,0), COALESCE(total_down,0), COALESCE(online_at,0), 0
		FROM clients WHERE 1 = 1
		ON CONFLICT (client_id) DO NOTHING`).Error
}

// ApplyClientUsageDelta adds one traffic sample to the stable client id. The
// statement is atomic in both backends; a deleted client (whose usage row is
// gone) simply affects 0 rows instead of creating an orphan or charging a
// same-name replacement.
func ApplyClientUsageDelta(tx *gorm.DB, clientID uint, up, down, onlineAt int64) error {
	if up < 0 || down < 0 {
		return fmt.Errorf("negative traffic delta")
	}
	if up == 0 && down == 0 && onlineAt == 0 {
		return nil
	}
	sqlText := `INSERT INTO client_usage (client_id, total_up, total_down, base_up, base_down, online_at, cycle)
		SELECT id, COALESCE(total_up,0)+COALESCE(up,0)+?, COALESCE(total_down,0)+COALESCE(down,0)+?,
		       COALESCE(total_up,0), COALESCE(total_down,0), ?, 0
		FROM clients WHERE id = ?
		ON CONFLICT (client_id) DO UPDATE SET
			total_up = client_usage.total_up + ?,
			total_down = client_usage.total_down + ?,
			online_at = CASE WHEN ? > 0 THEN ? ELSE client_usage.online_at END`
	return tx.Exec(sqlText, up, down, onlineAt, clientID, up, down, onlineAt, onlineAt).Error
}

// LoadClientUsage loads usage rows for a batch of client ids.
func LoadClientUsage(db *gorm.DB, clientIDs []uint) (map[uint]model.ClientUsage, error) {
	result := make(map[uint]model.ClientUsage, len(clientIDs))
	if len(clientIDs) == 0 {
		return result, nil
	}
	for start := 0; start < len(clientIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(clientIDs) {
			end = len(clientIDs)
		}
		var rows []model.ClientUsage
		if err := db.Where("client_id IN ?", clientIDs[start:end]).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			result[row.ClientId] = row
		}
	}
	return result, nil
}

// ResetClientUsage advances the cycle baseline to the current lifetime total.
// The lifetime total is read by the database in the same UPDATE, so traffic
// committed before the reset is preserved as history and traffic committed
// after it lands in the new period.
func ResetClientUsage(tx *gorm.DB, clientIDs []uint) error {
	if len(clientIDs) == 0 {
		return nil
	}
	if err := EnsureClientUsageForClients(tx, clientIDs); err != nil {
		return err
	}
	const affectedMismatch = "client usage reset affected unexpected row count"
	for start := 0; start < len(clientIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(clientIDs) {
			end = len(clientIDs)
		}
		result := tx.Model(&model.ClientUsage{}).
			Where("client_id IN ?", clientIDs[start:end]).
			Updates(map[string]any{
				"base_up":   gorm.Expr("total_up"),
				"base_down": gorm.Expr("total_down"),
				"cycle":     gorm.Expr("cycle + 1"),
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != int64(end-start) {
			return fmt.Errorf(affectedMismatch)
		}
	}
	return nil
}

// ResetAllClientUsage advances every baseline in one statement.
func ResetAllClientUsage(tx *gorm.DB) error {
	if err := EnsureAllClientUsage(tx); err != nil {
		return err
	}
	return tx.Model(&model.ClientUsage{}).Where("1 = 1").Updates(map[string]any{
		"base_up":   gorm.Expr("total_up"),
		"base_down": gorm.Expr("total_down"),
		"cycle":     gorm.Expr("cycle + 1"),
	}).Error
}

func DeleteClientUsage(tx *gorm.DB, clientIDs []uint) error {
	for start := 0; start < len(clientIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(clientIDs) {
			end = len(clientIDs)
		}
		if err := tx.Where("client_id IN ?", clientIDs[start:end]).Delete(&model.ClientUsage{}).Error; err != nil {
			return err
		}
	}
	return nil
}
