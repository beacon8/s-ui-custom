package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type onlines struct {
	Inbound  []string `json:"inbound,omitempty"`
	User     []string `json:"user,omitempty"`
	Outbound []string `json:"outbound,omitempty"`

	// outboundIndex is an immutable set built before publication and carried
	// with the snapshot so bounded page lookups never scan Outbound. It is
	// unexported so JSON payloads stay unchanged.
	outboundIndex map[string]struct{}
	// summary is the immutable, precomputed bounded preview used by the home
	// online summary endpoint; it is built before publication so readers never
	// copy or scan the full tag lists.
	summary *onlineSummarySnapshot
}

// afterStatsDrainHook is a test seam for the interval between draining the
// core and persisting the batch (rename/delete+recreate races).
var afterStatsDrainHook func()

// statsCommit is a test seam for commit-error propagation and retry.
var statsCommit = func(tx *gorm.DB) error { return tx.Commit().Error }

// pendingUserDelta is drained usage retained with the stable client id resolved
// at collection time. It is merged by id, never by name, so a rename keeps the
// amount on the same id and a deleted client recreated under the same name
// never receives the old amount.
type pendingUserDelta struct {
	ClientId uint
	Up       int64
	Down     int64
	OnlineAt int64
}

var (
	errUnrepresentableLegacyStats = errors.New("sampled traffic cannot be represented")
	errUnconfirmedLegacyStats     = errors.New("unconfirmed legacy traffic requires reconciliation")
)

var (
	// Guards both values below: SaveStats runs on the ten-second cron while
	// GetOnlines is read from a gin handler.
	statsMu         sync.Mutex
	onlineResources = &onlines{}

	// Traffic drained from the core that has not reached the database yet.
	// GetStats is destructive (it Swap(0)s every counter), so without this a
	// single SQLITE_BUSY loses the whole ten-second window for every user.
	pendingStats []model.Stats
	pendingUsage map[uint]*pendingUserDelta

	// A single cut may await durable retention after a write failure.
	unwrittenRejectedLegacyStats *rejectedLegacyStatsSample
)

type StatsService struct {
}

// Legacy sampling and resets that take a sample use the write side. Resets
// without a live tracker and non-reset transactions can keep the read side.
// Acquire this before any transaction and before statsMu.
var legacyStatsSettlementMu sync.RWMutex

func lockLegacyStatsReset() func() {
	legacyStatsSettlementMu.RLock()
	return sync.OnceFunc(legacyStatsSettlementMu.RUnlock)
}

func uncertainLegacyStatsResetError() *ClientResourceError {
	return clientErr("COMMIT_UNCERTAIN", "traffic settlement outcome is unknown; reset is blocked")
}

// checkLegacyStatsReset requires the caller to hold the legacy settlement
// lock until its transaction has completed.
func checkLegacyStatsReset() *ClientResourceError {
	if statsCommitBarrier() != nil {
		return uncertainLegacyStatsResetError()
	}
	if block := trafficCycleStopBlockedForCurrentCore(); block != nil && block.defaultOwner != nil {
		return clientErr("DB_BUSY", "default traffic stop settlement is pending; retry the reset after settlement succeeds")
	}
	statsMu.Lock()
	hasPending := len(pendingStats) != 0 || len(pendingUsage) != 0
	statsMu.Unlock()
	if hasPending {
		return clientErr("DB_BUSY", "traffic settlement is pending; retry the reset after settlement succeeds")
	}
	return nil
}

func (s *StatsService) SaveStats(enableTraffic bool, bucketSeconds int64) error {
	legacyStatsSettlementMu.Lock()
	defer legacyStatsSettlementMu.Unlock()
	if statsCommitBarrier() != nil {
		// Reconciliation records are never replayed into SQL. Their write can
		// be retried while the unknown commit still blocks any new accounting.
		if err := retryRejectedLegacyStats(database.GetDB(), nil); err != nil {
			return errors.Join(errStatsCommitUnknown, err)
		}
		return errStatsCommitUnknown
	}
	if block := trafficCycleStopBlockedForCurrentCore(); block != nil && block.defaultOwner != nil {
		return trafficCycleStartBlockedError()
	}
	tracker, _ := legacyStatsTracker()
	if tracker == nil {
		return nil
	}
	return s.saveStatsWindowLocked(database.GetDB(), tracker, enableTraffic, bucketSeconds, nil)
}

func legacyStatsTracker() (*core.SessionTracker, bool) {
	if corePtr == nil || !corePtr.IsRunning() {
		return nil, false
	}
	if box := corePtr.GetInstance(); box != nil {
		return box.SessionTracker(), true
	}
	return nil, true
}

// saveStatsWindowLocked advances exactly one default tracker window. It is
// shared by the ordinary tick and the exclusive pre-reset and stop cuts.
// db is the canonical handle. Only SQL execution uses the caller's context.
func (s *StatsService) saveStatsWindowLocked(db *gorm.DB, tracker *core.SessionTracker, enableTraffic bool, bucketSeconds int64, ctx context.Context) error {
	if err := retryRejectedLegacyStats(db, ctx); err != nil {
		return err
	}
	sample := tracker.DrainLegacyStats()
	if afterStatsDrainHook != nil {
		afterStatsDrainHook()
	}
	return s.persistLegacyStatsCut(db, sample, enableTraffic, bucketSeconds, ctx)
}

// legacyStatsReconciliationSample extracts unverified ID claims and no-ID
// shares that may belong to a customer. Other shares stay in history only.
func legacyStatsReconciliationSample(sample core.LegacyStatsSample) (core.LegacyStatsSample, bool) {
	var retained core.LegacyStatsSample
	unverified := sample.UnverifiedUsers
	if len(unverified) == 0 && len(sample.ConfirmedUsers) == 0 {
		unverified = sample.Users
	}
	retained.Users = unverified
	retained.UnverifiedUsers = unverified
	for _, source := range sample.UnmanagedSources {
		if source.Origin == core.TrafficOriginStatic || (source.Origin != core.TrafficOriginPanel && !source.HasPrincipal) {
			continue
		}
		retained.UnmanagedSources = append(retained.UnmanagedSources, source)
		if source.Tag != "" {
			retained.Unmanaged = append(retained.Unmanaged, source.TagTraffic)
		}
	}
	return retained, len(retained.Users) != 0 || len(retained.UnmanagedSources) != 0
}

func (s *StatsService) persistLegacyStatsCut(db *gorm.DB, sample core.LegacyStatsSample, enableTraffic bool, bucketSeconds int64, ctx context.Context) error {
	var err error
	if sample.HistoryOverflow {
		err = fmt.Errorf("%w: user history overflow", errUnrepresentableLegacyStats)
	} else {
		execDB := db
		if ctx != nil {
			execDB = db.WithContext(ctx)
		}
		err = s.settleStatsSample(execDB, sample.Stats, sample.ConfirmedUsers, enableTraffic, bucketSeconds)
	}
	if errors.Is(err, errUnrepresentableLegacyStats) {
		return holdRejectedLegacyStats(db, sample, err, enableTraffic, bucketSeconds, ctx)
	}
	if errors.Is(err, errStatsCommitUnknown) {
		err = errStatsCommitUnknown
	}
	if retained, needed := legacyStatsReconciliationSample(sample); needed {
		retainErr := holdRejectedLegacyStats(db, retained, errUnconfirmedLegacyStats, enableTraffic, bucketSeconds, ctx)
		if errors.Is(retainErr, errLegacyStatsRetentionUnconfirmed) {
			if err != nil {
				return errors.Join(err, retainErr)
			}
			return retainErr
		}
	}
	return err
}

// saveStatsDrained adapts the old pre-resolved rows used by settlement callers
// and fixtures. The live tracker path supplies ownership in the same cut.
func (s *StatsService) saveStatsDrained(db *gorm.DB, identity map[string]uint, drained []model.Stats, enableTraffic bool, bucketSeconds int64) error {
	var usage []core.UserTrafficDelta
	for _, stat := range drained {
		id := identity[stat.Tag]
		if stat.Resource != "user" || id == 0 {
			continue
		}
		delta := core.UserTrafficDelta{ClientID: uint64(id)}
		if stat.Direction {
			delta.Up = stat.Traffic
		} else {
			delta.Down = stat.Traffic
		}
		usage = append(usage, delta)
	}
	return s.settleStatsSample(db, drained, usage, enableTraffic, bucketSeconds)
}

// settleStatsSample merges previously failed usage by its original ID. The
// history projection is independent and never used to assign customer usage.
func (s *StatsService) settleStatsSample(db *gorm.DB, drained []model.Stats, usage []core.UserTrafficDelta, enableTraffic bool, bucketSeconds int64) (err error) {
	now := time.Now().Unix()
	statsMu.Lock()
	mergedUsage := make(map[uint]*pendingUserDelta, len(pendingUsage))
	for id, delta := range pendingUsage {
		if delta == nil {
			continue
		}
		copied := *delta
		mergedUsage[id] = &copied
	}
	for _, fragment := range usage {
		id := uint(fragment.ClientID)
		if id == 0 || uint64(id) != fragment.ClientID || fragment.ClientID > math.MaxInt64 || fragment.Up < 0 || fragment.Down < 0 {
			statsMu.Unlock()
			return fmt.Errorf("%w: invalid client usage fragment", errUnrepresentableLegacyStats)
		}
		delta := mergedUsage[id]
		if delta == nil {
			delta = &pendingUserDelta{ClientId: id}
			mergedUsage[id] = delta
		}
		if delta.Up > math.MaxInt64-fragment.Up || delta.Down > math.MaxInt64-fragment.Down {
			statsMu.Unlock()
			return fmt.Errorf("%w: usage exceeds int64 for client %d", errUnrepresentableLegacyStats, id)
		}
		delta.Up += fragment.Up
		delta.Down += fragment.Down
		if now > delta.OnlineAt {
			delta.OnlineAt = now
		}
	}
	batch := mergeStats(append(pendingStats, drained...))
	pendingStats = nil
	pendingUsage = nil
	statsMu.Unlock()

	online := &onlines{}
	restorePending := func() {
		for i := range batch {
			// GORM may fill generated history IDs before the outer transaction rolls back.
			batch[i].Id = 0
		}
		statsMu.Lock()
		pendingStats = batch
		pendingUsage = mergedUsage
		statsMu.Unlock()
	}
	if len(batch) == 0 && len(mergedUsage) == 0 {
		publishOnlineResources(online)
		return nil
	}

	tx := db.Begin()
	if tx.Error != nil {
		restorePending()
		return tx.Error
	}
	settlement := statsCommitBatch{db: db, stats: batch, usage: mergedUsage, writeHistory: enableTraffic}
	commitStarted := false
	defer func() {
		if commitStarted {
			return
		}
		if original := recover(); original != nil {
			defer func() { panic(original) }()
		}
		if err == nil {
			err = errors.New("stats write did not complete before commit")
		}
		err = rollbackStatsBatch(func() error {
			// Read the transaction's actual rollback result instead of GORM's
			// accumulated error, which may include the original write error.
			if committer, ok := tx.Statement.ConnPool.(gorm.TxCommitter); ok {
				return committer.Rollback()
			}
			return gorm.ErrInvalidTransaction
		}, settlement, restorePending, err)
	}()

	// Record online tags from the merged stats batch in first-appearance order
	// with O(n) seen maps, then persist usage by stable id in bounded set SQL.
	online = aggregateOnlineFromStats(batch)
	usageDeltas := make([]database.ClientUsageDelta, 0, len(mergedUsage))
	for _, delta := range mergedUsage {
		usageDeltas = append(usageDeltas, database.ClientUsageDelta{
			ClientId: delta.ClientId, Up: delta.Up, Down: delta.Down, OnlineAt: delta.OnlineAt,
		})
	}
	if err := database.ApplyClientUsageDeltas(tx, usageDeltas); err != nil {
		return err
	}
	if enableTraffic {
		if bucketSeconds < 1 {
			bucketSeconds = 1
		}
		settlement.historyBucket = now - (now % bucketSeconds)
		if err := upsertStats(tx, batch, settlement.historyBucket); err != nil {
			return err
		}
	}
	commitStarted = true
	return finishStatsCommit(tx, settlement, online, restorePending)
}

// aggregateOnlineFromStats collects each resource tag once in first-appearance
// order. One seen map per resource keeps this linear even at 100k users and
// outbounds with both directions present.
func aggregateOnlineFromStats(batch []model.Stats) *onlines {
	online := &onlines{}
	seenInbound := make(map[string]bool)
	seenOutbound := make(map[string]bool)
	seenUser := make(map[string]bool)
	for _, stat := range batch {
		switch stat.Resource {
		case "inbound":
			if !seenInbound[stat.Tag] {
				seenInbound[stat.Tag] = true
				online.Inbound = append(online.Inbound, stat.Tag)
			}
		case "outbound":
			if !seenOutbound[stat.Tag] {
				seenOutbound[stat.Tag] = true
				online.Outbound = append(online.Outbound, stat.Tag)
			}
		case "user":
			if !seenUser[stat.Tag] {
				seenUser[stat.Tag] = true
				online.User = append(online.User, stat.Tag)
			}
		}
	}
	return online
}

// newOnlineOutboundIndex builds the immutable tag set for page online lookups.
// It runs before publication, never while a reader holds statsMu.
func newOnlineOutboundIndex(online *onlines) map[string]struct{} {
	index := make(map[string]struct{})
	if online == nil {
		return index
	}
	for _, tag := range online.Outbound {
		if tag == "" {
			continue
		}
		index[tag] = struct{}{}
	}
	return index
}

// publishOnlineResources replaces the legacy GetOnlines traffic tags atomically.
// The 06B billing cycle calls it only after the current active tracker's cycle
// has settled and verified; old-instance replays and startup reconciliation do
// not mutate it. GetOnlines still merges live idle-session users on read.
// The snapshot and its prebuilt outbound index are swapped under one lock, so
// readers see a coherent projection without doing table-sized work in the lock.
func publishOnlineResources(online *onlines) {
	if online == nil {
		online = &onlines{}
	}
	snapshot := &onlines{
		Inbound:       online.Inbound,
		User:          online.User,
		Outbound:      online.Outbound,
		outboundIndex: newOnlineOutboundIndex(online),
		summary:       buildOnlineSummarySnapshot(online),
	}
	statsMu.Lock()
	onlineResources = snapshot
	statsMu.Unlock()
}

// upsertStats accumulates one cycle's traffic into the row for its bucket. The
// ON CONFLICT column list and excluded.traffic expression are valid in both
// SQLite and PostgreSQL.
func upsertStats(tx *gorm.DB, batch []model.Stats, bucket int64) error {
	for i := range batch {
		batch[i].DateTime = bucket
	}
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "resource"}, {Name: "tag"}, {Name: "date_time"}, {Name: "direction"}},
		DoUpdates: clause.Assignments(map[string]interface{}{"traffic": gorm.Expr("stats.traffic + excluded.traffic")}),
	}).CreateInBatches(&batch, statsInsertBatch).Error
}

// Rows per INSERT, well under SQLite's 32766 bound variables at 5 per row, so
// a server with thousands of active users still saves in one cycle.
const statsInsertBatch = 1000

// mergeStats folds rows of the same (resource, tag, direction) into one. Every
// row is stamped with the current bucket before the insert, so nothing is lost.
func mergeStats(rows []model.Stats) []model.Stats {
	type key struct {
		resource  string
		tag       string
		direction bool
	}
	index := make(map[key]int, len(rows))
	merged := make([]model.Stats, 0, len(rows))
	for _, row := range rows {
		k := key{row.Resource, row.Tag, row.Direction}
		if i, ok := index[k]; ok {
			merged[i].Traffic += row.Traffic
			continue
		}
		index[k] = len(merged)
		merged = append(merged, row)
	}
	return merged
}

const statsWindowMaxBuckets = int64(360)

var (
	errStatsWindowOverflow     = errors.New("traffic stats range overflow")
	errStatsInvalidAggregation = errors.New("invalid traffic stats aggregate result")
	errStatsAggregateType      = errors.New("unexpected traffic stats aggregate integer type")
)

type statsWindowReadError struct {
	msg   string
	cause error
}

func (e *statsWindowReadError) Error() string { return e.msg }
func (e *statsWindowReadError) Unwrap() error { return e.cause }

type statsWindowExactInt int64

func (v *statsWindowExactInt) Scan(src any) error {
	switch x := src.(type) {
	case int64:
		*v = statsWindowExactInt(x)
		return nil
	case []byte:
		return v.parse(string(x))
	case string:
		return v.parse(x)
	default:
		return fmt.Errorf("%w: %T", errStatsAggregateType, src)
	}
}

func (v *statsWindowExactInt) parse(raw string) error {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return err
	}
	*v = statsWindowExactInt(n)
	return nil
}

type statsWindowBucketRow struct {
	Bucket  *statsWindowExactInt `gorm:"column:bucket"`
	Up      *statsWindowExactInt `gorm:"column:up_traffic"`
	Down    *statsWindowExactInt `gorm:"column:down_traffic"`
	Invalid *statsWindowExactInt `gorm:"column:invalid_rows"`
}

func statsWindowCheckedMul(a, b int64) (int64, error) {
	if a == 0 || b == 0 {
		return 0, nil
	}
	if (a == math.MinInt64 && b == -1) || (b == math.MinInt64 && a == -1) {
		return 0, errStatsWindowOverflow
	}
	p := a * b
	if p/b != a {
		return 0, errStatsWindowOverflow
	}
	return p, nil
}

func statsWindowCheckedSub(a, b int64) (int64, error) {
	if b > 0 && a < math.MinInt64+b {
		return 0, errStatsWindowOverflow
	}
	if b < 0 && a > math.MaxInt64+b {
		return 0, errStatsWindowOverflow
	}
	return a - b, nil
}

func statsWindowAggregateError(err error) error {
	var numErr *strconv.NumError
	if errors.As(err, &numErr) {
		if errors.Is(numErr.Err, strconv.ErrRange) {
			return &statsWindowReadError{msg: "traffic stats aggregate overflow", cause: err}
		}
		if errors.Is(numErr.Err, strconv.ErrSyntax) {
			return &statsWindowReadError{msg: "invalid traffic stats aggregate result", cause: err}
		}
	}
	if errors.Is(err, strconv.ErrRange) {
		return &statsWindowReadError{msg: "traffic stats aggregate overflow", cause: err}
	}
	if errors.Is(err, strconv.ErrSyntax) || errors.Is(err, errStatsAggregateType) {
		return &statsWindowReadError{msg: "invalid traffic stats aggregate result", cause: err}
	}
	return &statsWindowReadError{msg: "traffic stats query failed", cause: err}
}

const statsWindowAggregateSQLSQLite = `SELECT bucket,
       SUM(CASE WHEN invalid_flag = 0 AND direction = 1 THEN traffic ELSE 0 END) AS up_traffic,
       SUM(CASE WHEN invalid_flag = 0 AND direction = 0 THEN traffic ELSE 0 END) AS down_traffic,
       SUM(CASE WHEN invalid_flag = 1 THEN 1 ELSE 0 END) AS invalid_rows
FROM (
    SELECT CASE
             WHEN typeof(date_time) <> 'integer' THEN 0
             WHEN date_time - ? >= ? THEN ?
             ELSE (date_time - ?) / ?
           END AS bucket,
           CASE
             WHEN typeof(date_time) <> 'integer'
               OR typeof(direction) <> 'integer'
               OR direction NOT IN (0, 1)
               OR typeof(traffic) <> 'integer'
             THEN 1 ELSE 0
           END AS invalid_flag,
           direction,
           traffic
    FROM stats
    WHERE resource IN ? AND tag = ? AND date_time > ? AND date_time <= ?
) AS stats_bucket_rows
GROUP BY bucket
ORDER BY bucket`

const statsWindowAggregateSQLPostgres = `SELECT bucket,
       SUM(CASE WHEN invalid_flag = 0 AND direction THEN traffic ELSE 0 END) AS up_traffic,
       SUM(CASE WHEN invalid_flag = 0 AND NOT direction THEN traffic ELSE 0 END) AS down_traffic,
       SUM(CASE WHEN invalid_flag = 1 THEN 1 ELSE 0 END) AS invalid_rows
FROM (
    SELECT CASE
             WHEN date_time - ? >= ? THEN ?
             ELSE (date_time - ?) / ?
           END AS bucket,
           CASE WHEN direction IS NULL OR traffic IS NULL THEN 1 ELSE 0 END AS invalid_flag,
           direction,
           traffic
    FROM stats
    WHERE resource IN ? AND tag = ? AND date_time > ? AND date_time <= ?
) AS stats_bucket_rows
GROUP BY bucket
ORDER BY bucket`

func statsWindowAggregateSQL(sqliteGuard bool) string {
	if sqliteGuard {
		return statsWindowAggregateSQLSQLite
	}
	return statsWindowAggregateSQLPostgres
}

func (s *StatsService) GetStats(resource string, tag string, limit int, start int64, end int64) (any, error) {
	canonicalTag, err := canonicalStatsHistoryTag(resource, tag)
	if err != nil {
		return nil, err
	}
	tag = canonicalTag
	// Custom range when both start and end are provided, otherwise the last
	// `limit` hours up to now.
	var startTime, endTime int64
	if start > 0 && end > start {
		startTime, endTime = start, end
	} else {
		endTime = time.Now().Unix()
		limitSpan, err := statsWindowCheckedMul(int64(limit), 3600)
		if err != nil {
			return nil, errStatsWindowOverflow
		}
		startTime, err = statsWindowCheckedSub(endTime, limitSpan)
		if err != nil {
			return nil, errStatsWindowOverflow
		}
	}
	window, err := statsWindowCheckedSub(endTime, startTime)
	if err != nil {
		return nil, errStatsWindowOverflow
	}

	bucketSeconds, err := (&SettingService{}).GetStatsBucketSeconds()
	if err != nil {
		return nil, &statsWindowReadError{msg: "unable to read traffic stats bucket setting", cause: err}
	}
	if bucketSeconds < 1 {
		bucketSeconds = 1
	}
	numBuckets := statsWindowMaxBuckets
	if maxBuckets := window / bucketSeconds; maxBuckets < numBuckets {
		numBuckets = maxBuckets
	}
	if numBuckets < 1 {
		numBuckets = 1
	}
	bucketSpan := window / numBuckets
	if bucketSpan == 0 {
		bucketSpan = 1
	}
	threshold, err := statsWindowCheckedMul(numBuckets, bucketSpan)
	if err != nil {
		return nil, errStatsWindowOverflow
	}

	resources := []string{resource}
	if resource == "endpoint" {
		resources = []string{"inbound", "outbound"}
	}
	args := []any{startTime, threshold, numBuckets - 1, startTime, bucketSpan, resources, tag, startTime, endTime}
	db := database.GetDB()
	query := statsWindowAggregateSQL(db.Dialector != nil && db.Dialector.Name() == "sqlite")
	var rows []statsWindowBucketRow
	if err := db.Raw(query, args...).Scan(&rows).Error; err != nil {
		return nil, statsWindowAggregateError(err)
	}
	if len(rows) > int(numBuckets) {
		return nil, errStatsInvalidAggregation
	}
	result := make(map[int64][]int64, len(rows))
	for _, row := range rows {
		if row.Bucket == nil || row.Up == nil || row.Down == nil || row.Invalid == nil {
			return nil, errStatsInvalidAggregation
		}
		if *row.Invalid != 0 {
			return nil, errStatsInvalidAggregation
		}
		bucket := int64(*row.Bucket)
		if bucket < 0 || bucket >= numBuckets {
			return nil, errStatsInvalidAggregation
		}
		if _, exists := result[bucket]; exists {
			return nil, errStatsInvalidAggregation
		}
		result[bucket] = []int64{int64(*row.Up), int64(*row.Down)}
	}
	return map[string]any{
		"stats":      result,
		"startTime":  startTime,
		"bucketSpan": bucketSpan,
		"numBuckets": int(numBuckets),
	}, nil
}

func (s *StatsService) GetOnlines() (onlines, error) {
	statsMu.Lock()
	// Copied: the caller must not hold slices the next cron tick replaces.
	result := onlines{
		Inbound:  append([]string(nil), onlineResources.Inbound...),
		User:     append([]string(nil), onlineResources.User...),
		Outbound: append([]string(nil), onlineResources.Outbound...),
	}
	statsMu.Unlock()

	// Traffic-based lists miss a client that holds an idle connection. Merge
	// the live session users so the online tag agrees with the connection count.
	seen := make(map[string]struct{}, len(result.User))
	for _, user := range result.User {
		seen[user] = struct{}{}
	}
	var idle []string
	for user := range s.GetConnections() {
		if user == "" {
			continue
		}
		if _, ok := seen[user]; ok {
			continue
		}
		seen[user] = struct{}{}
		idle = append(idle, user)
	}
	if len(idle) > 0 {
		sort.Strings(idle)
		result.User = append(result.User, idle...)
	}
	return result, nil
}

// GetConnections returns the live routed connection count per client name. It is
// independent of traffic: an idle but connected client still counts.
func (s *StatsService) GetConnections() map[string]int {
	if corePtr == nil || !corePtr.IsRunning() {
		return map[string]int{}
	}
	box := corePtr.GetInstance()
	if box == nil {
		return map[string]int{}
	}
	tracker := box.SessionTracker()
	if tracker == nil {
		return map[string]int{}
	}
	return tracker.ActiveConnections()
}

// GetActiveIPCounts returns the number of distinct client IPs each user is
// using right now. It rides the same /api/load payload as connections.
func (s *StatsService) GetActiveIPCounts() map[string]int {
	if corePtr == nil || !corePtr.IsRunning() {
		return map[string]int{}
	}
	box := corePtr.GetInstance()
	if box == nil {
		return map[string]int{}
	}
	tracker := box.SessionTracker()
	if tracker == nil {
		return map[string]int{}
	}
	return tracker.ActiveIPCounts()
}

// GetUserIPs lists one user's distinct client IPs with their live session
// counts and limits.
func (s *StatsService) GetUserIPs(user string) (core.UserIPSummary, error) {
	summary := core.UserIPSummary{IPs: []core.UserIPInfo{}}
	if user == "" {
		return summary, nil
	}
	if corePtr == nil || !corePtr.IsRunning() {
		return summary, nil
	}
	box := corePtr.GetInstance()
	if box == nil {
		return summary, nil
	}
	tracker := box.SessionTracker()
	if tracker == nil {
		return summary, nil
	}
	return tracker.UserIPs(user), nil
}

// GetUserRates returns a read-only cumulative byte snapshot for the requested
// users. It never drains counters, so it is safe to poll while SaveStats runs.
// Running is false when the core is stopped; the panel then shows "—" and
// resets its baseline.
func (s *StatsService) GetUserRates(users []string) core.UserSpeedSnapshot {
	snapshot := core.UserSpeedSnapshot{
		Running: false,
		Users:   map[string]core.UserTraffic{},
	}
	if corePtr == nil || !corePtr.IsRunning() {
		return snapshot
	}
	box := corePtr.GetInstance()
	if box == nil {
		return snapshot
	}
	tracker := box.SessionTracker()
	if tracker == nil {
		return snapshot
	}
	snapshot = tracker.UserSpeedSnapshot(users)
	snapshot.Running = true
	return snapshot
}

// GetSessions lists the live routed connections, narrowed to one user, inbound
// or outbound. Sorted newest first so the panel shows fresh connections on top.
func (s *StatsService) GetSessions(resource string, tag string) ([]core.SessionInfo, error) {
	if corePtr == nil || !corePtr.IsRunning() {
		return []core.SessionInfo{}, nil
	}
	box := corePtr.GetInstance()
	if box == nil {
		return []core.SessionInfo{}, nil
	}
	sessions := box.SessionTracker().Sessions()
	if tag != "" {
		var match func(core.SessionInfo) bool
		switch resource {
		case "user":
			match = func(session core.SessionInfo) bool { return session.User == tag }
		case "inbound":
			match = func(session core.SessionInfo) bool { return session.Inbound == tag }
		case "outbound":
			match = func(session core.SessionInfo) bool { return session.Outbound == tag }
		case "endpoint":
			// An endpoint can serve either side, so it is matched on both.
			match = func(session core.SessionInfo) bool {
				return session.Inbound == tag || session.Outbound == tag
			}
		default:
			return nil, common.NewError("unknown resource: ", resource)
		}
		filtered := sessions[:0]
		for _, session := range sessions {
			if match(session) {
				filtered = append(filtered, session)
			}
		}
		sessions = filtered
	}
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].CreatedAt > sessions[j].CreatedAt
	})
	return sessions, nil
}

// CloseUserSessions disconnects a user: every routed connection of theirs is
// closed, and so is every protocol-level session that has one of its own, which
// is what a multiplex or QUIC client would otherwise keep using. The user stays
// enabled, so nothing stops them from connecting again.
func (s *StatsService) CloseUserSessions(user string) error {
	if user == "" {
		return common.NewError("empty user name")
	}
	if corePtr == nil || !corePtr.IsRunning() {
		return common.NewError("core is not running")
	}
	box := corePtr.GetInstance()
	if box == nil {
		return common.NewError("core is not running")
	}
	box.SessionTracker().CloseByUser(user)
	corePtr.KickUserSessions(user)
	return nil
}

// delOldStatsChunk caps how many rows one DELETE removes, so the write lock is
// released between chunks.
const delOldStatsChunk = 5000

// DelOldStats drops stats older than the retention window, in bounded chunks.
// One unbounded DELETE held the write lock past the busy timeout, which made
// the daily cleanup itself a cause of lost traffic accounting.
func (s *StatsService) DelOldStats(days int) error {
	oldTime := time.Now().AddDate(0, 0, -(days)).Unix()
	db := database.GetDB()
	for {
		res := db.Where("id IN (?)",
			db.Model(model.Stats{}).Select("id").Where("date_time < ?", oldTime).Limit(delOldStatsChunk),
		).Delete(model.Stats{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected < delOldStatsChunk {
			return nil
		}
	}
}
