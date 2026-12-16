package service

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Stable-client hourly/daily aggregates live in the existing stats table under
// distinct resources. Raw detail remains on resource "client"; legacy name
// history ("user"), inbound and outbound are never read or folded here.
const (
	statsClientHourResource = "client_hour"
	statsClientDayResource  = "client_day"

	statsHistoryHourSeconds int64 = 3600
	statsHistoryDaySeconds  int64 = 86400

	statsRetentionDefaultBatch = 200
	statsRetentionMaxBatch     = 1000
	statsRetentionQueryChunk   = 100
)

// ClientHistoryTier selects one stable-client aggregate tier for reads.
type ClientHistoryTier string

const (
	ClientHistoryTierHour ClientHistoryTier = "hour"
	ClientHistoryTierDay  ClientHistoryTier = "day"
)

func (t ClientHistoryTier) resource() (string, error) {
	switch t {
	case ClientHistoryTierHour:
		return statsClientHourResource, nil
	case ClientHistoryTierDay:
		return statsClientDayResource, nil
	default:
		return "", fmt.Errorf("unknown client history tier %q", t)
	}
}

func isStatsClientHistoryResource(resource string) bool {
	return resource == statsClientResource || resource == statsClientHourResource || resource == statsClientDayResource
}

// canonicalStatsHistoryTag validates stable-client tags for raw and tier
// resources using the same canonical decimal encoding. All other resources
// keep their existing tag rules.
func canonicalStatsHistoryTag(resource, tag string) (string, error) {
	if !isStatsClientHistoryResource(resource) {
		return tag, nil
	}
	id, err := ParseStatsClientTag(tag)
	if err != nil {
		return "", err
	}
	return statsClientTag(id), nil
}

// ClientHistoryTierStats reads one stable-client aggregate tier through the
// existing bounded GetStats window. It adds no HTTP entry point: api/stats
// already forwards GetStats resource/tag under the existing auth middleware.
func (s *StatsService) ClientHistoryTierStats(clientID uint64, tier ClientHistoryTier, limit int, start, end int64) (any, error) {
	if clientID == 0 || clientID > database.MaxStableClientID {
		return nil, fmt.Errorf("client history id %d out of range 1..%d", clientID, database.MaxStableClientID)
	}
	resource, err := tier.resource()
	if err != nil {
		return nil, err
	}
	return s.GetStats(resource, statsClientTag(clientID), limit, start, end)
}

// ClientHistoryRetentionPolicy configures one explicitly invoked retention
// pass. Cutoffs are Unix seconds in UTC; a row is eligible when its date_time
// is strictly older than the matching cutoff. DailyBefore <= HourlyBefore <=
// RawBefore prevents deleting a tier before the coarser one can cover it.
type ClientHistoryRetentionPolicy struct {
	RawBefore    int64
	HourlyBefore int64
	DailyBefore  int64
	BatchSize    int
}

// ClientHistoryRetentionResult reports work committed by one retention call.
type ClientHistoryRetentionResult struct {
	RawRowsFolded     int
	RawUpFolded       int64
	RawDownFolded     int64
	HourlyRowsPruned  int
	DailyRowsPruned   int
	HourlyRowsWritten int
	DailyRowsWritten  int
}

// statsRetentionBatchHook is a test seam used to force a failure after a batch
// has written aggregates and deleted its raw rows but before transaction commit.
var statsRetentionBatchHook func(*gorm.DB) error

func statsRetentionBatchSize(n int) int {
	if n <= 0 {
		return statsRetentionDefaultBatch
	}
	if n > statsRetentionMaxBatch {
		return statsRetentionMaxBatch
	}
	return n
}

func statsRetentionCheckedAdd(a, b int64) (int64, error) {
	if b > 0 && a > math.MaxInt64-b {
		return 0, fmt.Errorf("client history traffic overflow")
	}
	if b < 0 && a < math.MinInt64-b {
		return 0, fmt.Errorf("client history traffic overflow")
	}
	return a + b, nil
}

func statsHistoryFloor(t, span int64) int64 {
	q := t / span
	if t < 0 && t%span != 0 {
		q--
	}
	return q * span
}

func validateClientHistoryRetentionPolicy(policy ClientHistoryRetentionPolicy) (int, error) {
	if policy.RawBefore <= 0 || policy.HourlyBefore <= 0 || policy.DailyBefore <= 0 {
		return 0, fmt.Errorf("client history retention cutoffs must be positive unix seconds")
	}
	now := time.Now().Unix()
	if policy.RawBefore > now || policy.HourlyBefore > now || policy.DailyBefore > now {
		return 0, fmt.Errorf("client history retention cutoffs must not be in the future")
	}
	if policy.DailyBefore > policy.HourlyBefore || policy.HourlyBefore > policy.RawBefore {
		return 0, fmt.Errorf("client history retention cutoffs must satisfy daily <= hourly <= raw")
	}
	return statsRetentionBatchSize(policy.BatchSize), nil
}

// RetainClientHistory is an explicit internal retention pass for managed
// stable-client history. It folds raw "client" rows older than RawBefore into
// UTC hour and day aggregate rows in the same transaction that deletes those
// raw rows, then prunes old hourly rows (verified against daily coverage) and
// old daily rows. Each batch is bounded and atomic; a failure leaves later
// batches untouched for a safe rerun, while late raw rows are folded
// additively on a later pass. It is intentionally not called by cron or any
// HTTP handler, so existing trafficAge/DelOldStats behavior stays unchanged.
func (s *StatsService) RetainClientHistory(policy ClientHistoryRetentionPolicy) (ClientHistoryRetentionResult, error) {
	var result ClientHistoryRetentionResult
	batch, err := validateClientHistoryRetentionPolicy(policy)
	if err != nil {
		return result, err
	}
	db := database.GetDB()

	for {
		folded, err := foldStatsClientRawBatch(db, policy.RawBefore, batch, result.RawUpFolded, result.RawDownFolded)
		if err != nil {
			return result, err
		}
		if folded.rows == 0 {
			break
		}
		result.RawRowsFolded += folded.rows
		result.HourlyRowsWritten += folded.hourlyRows
		result.DailyRowsWritten += folded.dailyRows
		result.RawUpFolded = folded.totalUp
		result.RawDownFolded = folded.totalDown
		if folded.rows < batch {
			break
		}
	}

	pruned, err := pruneStatsClientTier(db, statsClientHourResource, policy.HourlyBefore, batch, true)
	result.HourlyRowsPruned += pruned
	if err != nil {
		return result, err
	}

	pruned, err = pruneStatsClientTier(db, statsClientDayResource, policy.DailyBefore, batch, false)
	result.DailyRowsPruned += pruned
	if err != nil {
		return result, err
	}
	return result, nil
}

type statsClientFoldBatch struct {
	rows       int
	totalUp    int64
	totalDown  int64
	hourlyRows int
	dailyRows  int
}

func isPostgresDB(db *gorm.DB) bool {
	return db.Dialector != nil && db.Dialector.Name() == "postgres"
}

func foldStatsClientRawBatch(db *gorm.DB, rawBefore int64, batch int, usedUp, usedDown int64) (statsClientFoldBatch, error) {
	var raw []model.Stats
	var nextTotalUp, nextTotalDown int64
	hourlyRows, dailyRows := 0, 0
	err := db.Transaction(func(tx *gorm.DB) error {
		q := tx.Where("resource = ? AND date_time < ?", statsClientResource, rawBefore).
			Order("date_time ASC, id ASC").Limit(batch)
		if isPostgresDB(tx) {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.Find(&raw).Error; err != nil {
			return err
		}
		if len(raw) == 0 {
			return nil
		}

		type aggKey struct {
			resource  string
			tag       string
			bucket    int64
			direction bool
		}
		var batchUp, batchDown int64
		deltas := make(map[aggKey]int64, len(raw)*2)
		for _, row := range raw {
			if row.Resource != statsClientResource {
				return fmt.Errorf("client history retention: unexpected raw resource %q", row.Resource)
			}
			if _, err := ParseStatsClientTag(row.Tag); err != nil {
				return fmt.Errorf("client history retention: raw row %d: %w", row.Id, err)
			}
			if row.DateTime < 0 {
				return fmt.Errorf("client history retention: raw row %d has negative date_time %d", row.Id, row.DateTime)
			}
			if row.Traffic < 0 {
				return fmt.Errorf("client history retention: raw row %d has negative traffic %d", row.Id, row.Traffic)
			}
			if row.Direction {
				next, err := statsRetentionCheckedAdd(batchUp, row.Traffic)
				if err != nil {
					return fmt.Errorf("client history retention: batch up traffic overflow: %w", err)
				}
				batchUp = next
			} else {
				next, err := statsRetentionCheckedAdd(batchDown, row.Traffic)
				if err != nil {
					return fmt.Errorf("client history retention: batch down traffic overflow: %w", err)
				}
				batchDown = next
			}
			hour := statsHistoryFloor(row.DateTime, statsHistoryHourSeconds)
			day := statsHistoryFloor(row.DateTime, statsHistoryDaySeconds)
			for _, key := range []aggKey{
				{resource: statsClientHourResource, tag: row.Tag, bucket: hour, direction: row.Direction},
				{resource: statsClientDayResource, tag: row.Tag, bucket: day, direction: row.Direction},
			} {
				next, err := statsRetentionCheckedAdd(deltas[key], row.Traffic)
				if err != nil {
					return err
				}
				deltas[key] = next
			}
		}

		var err error
		nextTotalUp, err = statsRetentionCheckedAdd(usedUp, batchUp)
		if err != nil {
			return fmt.Errorf("client history retention: cumulative up traffic overflow: %w", err)
		}
		nextTotalDown, err = statsRetentionCheckedAdd(usedDown, batchDown)
		if err != nil {
			return fmt.Errorf("client history retention: cumulative down traffic overflow: %w", err)
		}

		keys := make([]aggKey, 0, len(deltas))
		for k := range deltas {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].resource != keys[j].resource {
				return keys[i].resource < keys[j].resource
			}
			if keys[i].tag != keys[j].tag {
				return keys[i].tag < keys[j].tag
			}
			if keys[i].bucket != keys[j].bucket {
				return keys[i].bucket < keys[j].bucket
			}
			return !keys[i].direction && keys[j].direction
		})
		for _, key := range keys {
			if key.resource == statsClientHourResource {
				hourlyRows++
			} else {
				dailyRows++
			}
			var existing []model.Stats
			q := tx.Where("resource = ? AND tag = ? AND date_time = ? AND direction = ?",
				key.resource, key.tag, key.bucket, key.direction)
			if isPostgresDB(tx) {
				q = q.Clauses(clause.Locking{Strength: "UPDATE"})
			}
			if err := q.Limit(1).Find(&existing).Error; err != nil {
				return err
			}
			var current int64
			if len(existing) > 0 {
				if existing[0].Traffic < 0 {
					return fmt.Errorf("client history retention: aggregate row has negative traffic")
				}
				current = existing[0].Traffic
			}
			next, err := statsRetentionCheckedAdd(current, deltas[key])
			if err != nil {
				return err
			}
			agg := model.Stats{
				Resource: key.resource, Tag: key.tag, DateTime: key.bucket,
				Direction: key.direction, Traffic: next,
			}
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "resource"}, {Name: "tag"}, {Name: "date_time"}, {Name: "direction"}},
				DoUpdates: clause.Assignments(map[string]any{"traffic": next}),
			}).Create(&agg).Error; err != nil {
				return err
			}
			var stored []model.Stats
			if err := tx.Where("resource = ? AND tag = ? AND date_time = ? AND direction = ?",
				key.resource, key.tag, key.bucket, key.direction).Limit(1).Find(&stored).Error; err != nil {
				return err
			}
			if len(stored) != 1 || stored[0].Traffic != next {
				return fmt.Errorf("client history retention: aggregate verification failed for %s/%s/%d", key.resource, key.tag, key.bucket)
			}
		}

		if err := deleteStatsRowsExact(tx, raw); err != nil {
			return err
		}
		if statsRetentionBatchHook != nil {
			if err := statsRetentionBatchHook(tx); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return statsClientFoldBatch{}, err
	}
	return statsClientFoldBatch{
		rows: len(raw), totalUp: nextTotalUp, totalDown: nextTotalDown,
		hourlyRows: hourlyRows, dailyRows: dailyRows,
	}, nil
}

func deleteStatsRowsExact(tx *gorm.DB, rows []model.Stats) error {
	// Split the OR predicate into bounded chunks so SQLite expression depth and
	// bind-variable limits stay well below both engines' ceilings. All chunks
	// run in the caller's transaction, so a late chunk failure rolls back the
	// earlier chunk deletes together with the rest of the batch.
	for start := 0; start < len(rows); start += statsRetentionQueryChunk {
		end := start + statsRetentionQueryChunk
		if end > len(rows) {
			end = len(rows)
		}
		chunk := rows[start:end]
		conds := make([]string, 0, len(chunk))
		args := make([]any, 0, len(chunk)*6)
		for _, row := range chunk {
			conds = append(conds, "(id = ? AND resource = ? AND tag = ? AND date_time = ? AND direction = ? AND traffic = ?)")
			args = append(args, row.Id, row.Resource, row.Tag, row.DateTime, row.Direction, row.Traffic)
		}
		res := tx.Where(strings.Join(conds, " OR "), args...).Delete(&model.Stats{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != int64(len(chunk)) {
			return fmt.Errorf("client history retention: stats batch changed concurrently (deleted %d of %d)", res.RowsAffected, len(chunk))
		}
	}
	return nil
}

func validateStatsClientTierRow(row model.Stats, resource string) error {
	if row.Resource != resource {
		return fmt.Errorf("client history retention: unexpected %s row resource %q", resource, row.Resource)
	}
	if _, err := ParseStatsClientTag(row.Tag); err != nil {
		return fmt.Errorf("client history retention: %s row %d: %w", resource, row.Id, err)
	}
	if row.DateTime < 0 {
		return fmt.Errorf("client history retention: %s row %d has negative date_time %d", resource, row.Id, row.DateTime)
	}
	if row.Traffic < 0 {
		return fmt.Errorf("client history retention: %s row %d has negative traffic %d", resource, row.Id, row.Traffic)
	}
	span := statsHistoryHourSeconds
	if resource == statsClientDayResource {
		span = statsHistoryDaySeconds
	}
	if statsHistoryFloor(row.DateTime, span) != row.DateTime {
		return fmt.Errorf("client history retention: %s row %d is not aligned to its UTC bucket", resource, row.Id)
	}
	return nil
}

func statsHistoryCompleteBucketLimit(before, span int64) (int64, bool) {
	if before < span {
		return 0, false
	}
	return before - span, true
}

type statsTierCoverKey struct {
	tag       string
	day       int64
	direction bool
}

type statsTierPair struct {
	tag string
	day int64
}

func pruneStatsClientTier(db *gorm.DB, resource string, before int64, batch int, needDailyCoverage bool) (int, error) {
	span := statsHistoryHourSeconds
	if resource == statsClientDayResource {
		span = statsHistoryDaySeconds
	}
	// Only delete a bucket whose entire UTC interval ends at or before the
	// cutoff; a cutoff inside an hour/day conservatively retains the crossing
	// bucket instead of removing bytes that are still inside the retention
	// window.
	limit, ok := statsHistoryCompleteBucketLimit(before, span)
	if !ok {
		return 0, nil
	}
	total := 0
	for {
		pruned := 0
		err := db.Transaction(func(tx *gorm.DB) error {
			var rows []model.Stats
			q := tx.Where("resource = ? AND date_time <= ?", resource, limit).
				Order("date_time ASC, id ASC").Limit(batch)
			if isPostgresDB(tx) {
				q = q.Clauses(clause.Locking{Strength: "UPDATE"})
			}
			if err := q.Find(&rows).Error; err != nil {
				return err
			}
			if len(rows) == 0 {
				return nil
			}
			for _, row := range rows {
				if err := validateStatsClientTierRow(row, resource); err != nil {
					return err
				}
			}
			if needDailyCoverage {
				needed := make(map[statsTierCoverKey]struct{})
				pairs := make(map[statsTierPair]struct{})
				for _, row := range rows {
					day := statsHistoryFloor(row.DateTime, statsHistoryDaySeconds)
					pairs[statsTierPair{tag: row.Tag, day: day}] = struct{}{}
					needed[statsTierCoverKey{tag: row.Tag, day: day, direction: row.Direction}] = struct{}{}
				}
				pairList := make([]statsTierPair, 0, len(pairs))
				for pair := range pairs {
					pairList = append(pairList, pair)
				}
				sort.Slice(pairList, func(i, j int) bool {
					if pairList[i].tag != pairList[j].tag {
						return pairList[i].tag < pairList[j].tag
					}
					return pairList[i].day < pairList[j].day
				})

				// Verify the daily aggregate against every hourly row for the
				// affected tag/day/direction, not just the current batch, so
				// batch=1 cannot delete hours whose combined bytes exceed the
				// daily row. Pair queries are chunked to bound expression depth
				// and bind parameters on both engines.
				hourlyTotals := make(map[statsTierCoverKey]int64)
				for start := 0; start < len(pairList); start += statsRetentionQueryChunk {
					end := start + statsRetentionQueryChunk
					if end > len(pairList) {
						end = len(pairList)
					}
					chunk := pairList[start:end]
					conds := make([]string, 0, len(chunk))
					args := make([]any, 0, len(chunk)*3+1)
					args = append(args, statsClientHourResource)
					for _, pair := range chunk {
						conds = append(conds, "(tag = ? AND date_time >= ? AND date_time < ?)")
						args = append(args, pair.tag, pair.day, pair.day+statsHistoryDaySeconds)
					}
					var hourlyRows []model.Stats
					if err := tx.Where("resource = ? AND ("+strings.Join(conds, " OR ")+")", args...).
						Find(&hourlyRows).Error; err != nil {
						return err
					}
					for _, row := range hourlyRows {
						if err := validateStatsClientTierRow(row, statsClientHourResource); err != nil {
							return err
						}
						key := statsTierCoverKey{
							tag: row.Tag, day: statsHistoryFloor(row.DateTime, statsHistoryDaySeconds),
							direction: row.Direction,
						}
						next, err := statsRetentionCheckedAdd(hourlyTotals[key], row.Traffic)
						if err != nil {
							return fmt.Errorf("client history retention: hourly row %s day %d total overflow: %w", key.tag, key.day, err)
						}
						hourlyTotals[key] = next
					}
				}

				dailyTotals := make(map[statsTierCoverKey]int64)
				for start := 0; start < len(pairList); start += statsRetentionQueryChunk {
					end := start + statsRetentionQueryChunk
					if end > len(pairList) {
						end = len(pairList)
					}
					chunk := pairList[start:end]
					conds := make([]string, 0, len(chunk))
					args := make([]any, 0, len(chunk)*2+1)
					args = append(args, statsClientDayResource)
					for _, pair := range chunk {
						conds = append(conds, "(tag = ? AND date_time = ?)")
						args = append(args, pair.tag, pair.day)
					}
					var dailyRows []model.Stats
					if err := tx.Where("resource = ? AND ("+strings.Join(conds, " OR ")+")", args...).
						Find(&dailyRows).Error; err != nil {
						return err
					}
					for _, row := range dailyRows {
						if err := validateStatsClientTierRow(row, statsClientDayResource); err != nil {
							return err
						}
						key := statsTierCoverKey{tag: row.Tag, day: row.DateTime, direction: row.Direction}
						if _, exists := dailyTotals[key]; exists {
							return fmt.Errorf("client history retention: duplicate daily aggregate for %s day %d", key.tag, key.day)
						}
						dailyTotals[key] = row.Traffic
					}
				}

				for key := range needed {
					totalHourly, ok := hourlyTotals[key]
					if !ok {
						return fmt.Errorf("client history retention: hourly row %s day %d missing from coverage query", key.tag, key.day)
					}
					got, ok := dailyTotals[key]
					if !ok {
						return fmt.Errorf("client history retention: hourly row %s day %d lacks daily aggregate", key.tag, key.day)
					}
					if got < totalHourly {
						return fmt.Errorf("client history retention: hourly row %s day %d exceeds daily aggregate %d < %d", key.tag, key.day, got, totalHourly)
					}
				}
			}
			if err := deleteStatsRowsExact(tx, rows); err != nil {
				return err
			}
			if statsRetentionBatchHook != nil {
				if err := statsRetentionBatchHook(tx); err != nil {
					return err
				}
			}
			pruned = len(rows)
			return nil
		})
		if err != nil {
			return total, err
		}
		if pruned == 0 {
			return total, nil
		}
		total += pruned
		if pruned < batch {
			return total, nil
		}
	}
}
