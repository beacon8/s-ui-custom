package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type importSQLPhaseStat struct {
	Statements int64
	Rows       int64
}

type importPhaseSQLRecorder struct {
	mu     sync.Mutex
	phases map[string]importSQLPhaseStat
}

func (r *importPhaseSQLRecorder) LogMode(logger.LogLevel) logger.Interface { return r }
func (r *importPhaseSQLRecorder) Info(_ context.Context, _ string, _ ...interface{}) {
}
func (r *importPhaseSQLRecorder) Warn(_ context.Context, _ string, _ ...interface{}) {
}
func (r *importPhaseSQLRecorder) Error(_ context.Context, _ string, _ ...interface{}) {
}
func (r *importPhaseSQLRecorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, rows := fc()
	phase := importSQLPhase(sql)
	r.mu.Lock()
	if r.phases == nil {
		r.phases = map[string]importSQLPhaseStat{}
	}
	stat := r.phases[phase]
	stat.Statements++
	stat.Rows += rows
	r.phases[phase] = stat
	r.mu.Unlock()
}
func (r *importPhaseSQLRecorder) reset() {
	r.mu.Lock()
	r.phases = map[string]importSQLPhaseStat{}
	r.mu.Unlock()
}
func (r *importPhaseSQLRecorder) snapshot() map[string]importSQLPhaseStat {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]importSQLPhaseStat, len(r.phases))
	for k, v := range r.phases {
		out[k] = v
	}
	return out
}

func cleanImportSQLToken(tok string) string {
	return strings.Trim(tok, "`\"'[](),;")
}

// importSQLPhase derives a bounded phase label from the statement head only;
// parameter values are never retained or classified.
func importSQLPhase(sql string) string {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(sql)))
	if len(fields) == 0 {
		return "unknown.empty"
	}
	op := fields[0]
	switch op {
	case "insert":
		if len(fields) > 2 && fields[1] == "into" {
			return "insert." + cleanImportSQLToken(fields[2])
		}
	case "update":
		if len(fields) > 1 {
			return "update." + cleanImportSQLToken(fields[1])
		}
	case "delete":
		if len(fields) > 2 && fields[1] == "from" {
			return "delete." + cleanImportSQLToken(fields[2])
		}
	case "select":
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] == "from" {
				return "select." + cleanImportSQLToken(fields[i+1])
			}
		}
	case "begin", "commit", "rollback", "savepoint", "release":
		return op + ".transaction"
	}
	return op + ".other"
}

func importBatchScaleRequest(inboundID uint, prefix string, count int) *ImportRequest {
	lines := make([]string, count)
	for i := 0; i < count; i++ {
		ip := fmt.Sprintf("192.0.%d.%d", (i/250)%256, i%250+1)
		lines[i] = fmt.Sprintf("%s:1080:u%04d:p%04d", ip, i+1, i+1)
	}
	req := importTestRequest(inboundID, lines...)
	req.Prefix = prefix
	return req
}

func TestImportSQLPhaseCountsScaleBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		prevApply := applyImportCore
		applyImportCore = nil
		t.Cleanup(func() { applyImportCore = prevApply })
		inbound, db := setupBindingTest(t)

		rec := &importPhaseSQLRecorder{}
		previousLogger := db.Logger
		t.Cleanup(func() { db.Logger = previousLogger })
		var failures []string
		for _, count := range []int{1, 100, 1000} {
			prefix := fmt.Sprintf("SQL%d", count)
			req := importBatchScaleRequest(inbound.Id, prefix, count)

			var changesBefore int64
			db.Model(&model.Changes{}).Where("actor = ? AND key = ? AND action = ?", "admin", "clients", "import").Count(&changesBefore)
			rec.reset()
			db.Logger = rec
			res, ierr := (&ImportService{}).Import(req, "admin", "sql-scale-"+prefix, "panel.example")
			stats := rec.snapshot()
			db.Logger = previousLogger

			var totalStatements, totalRows int64
			keys := make([]string, 0, len(stats))
			for phase := range stats {
				keys = append(keys, phase)
			}
			sort.Strings(keys)
			for _, phase := range keys {
				stat := stats[phase]
				totalStatements += stat.Statements
				totalRows += stat.Rows
				t.Logf("import-sql backend=%s nodes=%d phase=%s statements=%d rows=%d", db.Dialector.Name(), count, phase, stat.Statements, stat.Rows)
			}
			t.Logf("import-sql backend=%s nodes=%d phase=total statements=%d rows=%d", db.Dialector.Name(), count, totalStatements, totalRows)

			if ierr != nil || res == nil || !res.Valid || res.Replayed || res.Count != count || len(res.Items) != count {
				failures = append(failures, fmt.Sprintf("backend=%s nodes=%d import rejected: %s / %s", db.Dialector.Name(), count, importSafetySafeResultSummary(res), importSafetySafeErrorSummary(ierr)))
				continue
			}
			expectedChunks := int64((count + copyDataBatch - 1) / copyDataBatch)
			insert := stats["insert.outbounds"]
			if insert.Statements != expectedChunks || insert.Rows != int64(count) {
				failures = append(failures, fmt.Sprintf("backend=%s nodes=%d outbound insert statements=%d rows=%d want bounded chunks=%d rows=%d",
					db.Dialector.Name(), count, insert.Statements, insert.Rows, expectedChunks, count))
			}
			if totalStatements == 0 || insert.Statements > int64(count) {
				failures = append(failures, fmt.Sprintf("backend=%s nodes=%d total=%d outboundInsert=%d invalid phase totals", db.Dialector.Name(), count, totalStatements, insert.Statements))
			}

			// Verify exact stable ID/tag mapping from the real database, not from
			// response order or assumptions about consecutive IDs.
			expectedTags := make([]string, count)
			expectedNames := make([]string, count)
			for i := 0; i < count; i++ {
				expectedNames[i] = fmt.Sprintf("%s-%03d", prefix, i+1)
				expectedTags[i] = "out-" + expectedNames[i]
				if res.Items[i].ClientName != expectedNames[i] || res.Items[i].OutboundTag != expectedTags[i] || res.Items[i].ClientID == 0 {
					failures = append(failures, fmt.Sprintf("backend=%s nodes=%d item=%d mapping mismatch clientIdPresent=%t", db.Dialector.Name(), count, i, res.Items[i].ClientID != 0))
					break
				}
			}
			expectedOutboundIDs := make(map[string]uint, count)
			var outbounds []model.Outbound
			if err := db.Model(&model.Outbound{}).Select("id, tag").Where("tag IN ?", expectedTags).Find(&outbounds).Error; err != nil {
				failures = append(failures, fmt.Sprintf("backend=%s nodes=%d outbound readback failed", db.Dialector.Name(), count))
			} else {
				byTag := make(map[string]uint, len(outbounds))
				byID := make(map[uint]string, len(outbounds))
				for _, outbound := range outbounds {
					if outbound.Id == 0 || outbound.Tag == "" {
						failures = append(failures, fmt.Sprintf("backend=%s nodes=%d empty outbound id/tag", db.Dialector.Name(), count))
						continue
					}
					if _, dup := byTag[outbound.Tag]; dup {
						failures = append(failures, fmt.Sprintf("backend=%s nodes=%d duplicate outbound tag", db.Dialector.Name(), count))
					}
					if _, dup := byID[outbound.Id]; dup {
						failures = append(failures, fmt.Sprintf("backend=%s nodes=%d duplicate outbound stable id", db.Dialector.Name(), count))
					}
					byTag[outbound.Tag] = outbound.Id
					byID[outbound.Id] = outbound.Tag
				}
				if len(outbounds) != count {
					failures = append(failures, fmt.Sprintf("backend=%s nodes=%d outbound rows=%d want=%d", db.Dialector.Name(), count, len(outbounds), count))
				}
				idsForTags := make([]uint, count)
				for i, tag := range expectedTags {
					id, ok := byTag[tag]
					if !ok || id == 0 || byID[id] != tag {
						failures = append(failures, fmt.Sprintf("backend=%s nodes=%d outbound tag=%d missing/mismatched stable id", db.Dialector.Name(), count, i))
						break
					}
					idsForTags[i] = id
					expectedOutboundIDs[tag] = id
				}
				var batchRow model.ImportBatch
				if err := db.Where("batch_id = ?", res.BatchID).Limit(1).Find(&batchRow).Error; err != nil || batchRow.Id == 0 || batchRow.Count != count {
					failures = append(failures, fmt.Sprintf("backend=%s nodes=%d batch row invalid", db.Dialector.Name(), count))
				} else {
					var request map[string]json.RawMessage
					var storedIDs []uint
					if err := json.Unmarshal([]byte(batchRow.Request), &request); err != nil {
						failures = append(failures, fmt.Sprintf("backend=%s nodes=%d stored request unreadable", db.Dialector.Name(), count))
					} else if raw, ok := request["outboundIds"]; !ok || json.Unmarshal(raw, &storedIDs) != nil || len(storedIDs) != count {
						failures = append(failures, fmt.Sprintf("backend=%s nodes=%d stored outboundIds invalid count=%d", db.Dialector.Name(), count, len(storedIDs)))
					} else {
						for i := range storedIDs {
							if storedIDs[i] != idsForTags[i] {
								failures = append(failures, fmt.Sprintf("backend=%s nodes=%d stored outboundIds order mismatch at=%d", db.Dialector.Name(), count, i))
								break
							}
						}
					}
				}
			}

			// Verify every imported client has exactly one binding to its exact
			// expected outbound ID; joining catches missing or swapped bindings.
			clientIDs := make([]uint, count)
			for i := range res.Items {
				clientIDs[i] = res.Items[i].ClientID
			}
			boundByClient := make(map[uint]struct {
				ClientName string
				OutboundID uint
				Tag        string
			}, count)
			for _, chunk := range chunkUintIDs(normalizeUintList(clientIDs)) {
				var rows []struct {
					ClientID   uint
					ClientName string
					OutboundID uint
					Tag        string
				}
				if err := db.Table("client_egress_bindings").
					Select("client_egress_bindings.client_id AS client_id, clients.name AS client_name, outbounds.id AS outbound_id, outbounds.tag AS tag").
					Joins("JOIN clients ON clients.id = client_egress_bindings.client_id").
					Joins("JOIN outbounds ON outbounds.id = client_egress_bindings.outbound_id").
					Where("client_egress_bindings.client_id IN ?", chunk).
					Scan(&rows).Error; err != nil {
					failures = append(failures, fmt.Sprintf("backend=%s nodes=%d binding readback failed", db.Dialector.Name(), count))
					break
				}
				for _, row := range rows {
					if _, dup := boundByClient[row.ClientID]; dup {
						failures = append(failures, fmt.Sprintf("backend=%s nodes=%d duplicate binding client", db.Dialector.Name(), count))
					}
					boundByClient[row.ClientID] = struct {
						ClientName string
						OutboundID uint
						Tag        string
					}{row.ClientName, row.OutboundID, row.Tag}
				}
			}
			if len(boundByClient) != count {
				failures = append(failures, fmt.Sprintf("backend=%s nodes=%d binding rows=%d want=%d", db.Dialector.Name(), count, len(boundByClient), count))
			}
			for i, item := range res.Items {
				bound, ok := boundByClient[item.ClientID]
				wantOutboundID := expectedOutboundIDs[expectedTags[i]]
				if !ok || bound.ClientName != expectedNames[i] || bound.Tag != expectedTags[i] || bound.OutboundID == 0 || bound.OutboundID != wantOutboundID {
					failures = append(failures, fmt.Sprintf("backend=%s nodes=%d binding mapping mismatch item=%d present=%t idMatched=%t", db.Dialector.Name(), count, i, ok, bound.OutboundID == wantOutboundID))
					break
				}
			}
			var clientsCount, bindingsCount, batchesCount, groupsCount, membersCount, changesCount int64
			db.Model(&model.Client{}).Where("id IN ?", clientIDs).Count(&clientsCount)
			db.Model(&model.ClientEgressBinding{}).Where("client_id IN ?", clientIDs).Count(&bindingsCount)
			db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).Count(&batchesCount)
			db.Model(&model.SubscriptionGroup{}).Where("batch_id = ?", res.BatchID).Count(&groupsCount)
			db.Model(&model.SubscriptionMember{}).Where("client_id IN ?", clientIDs).Count(&membersCount)
			db.Model(&model.Changes{}).Where("actor = ? AND key = ? AND action = ?", "admin", "clients", "import").Count(&changesCount)
			changesDelta := changesCount - changesBefore
			if clientsCount != int64(count) || bindingsCount != int64(count) || batchesCount != 1 || groupsCount != 1 || membersCount != int64(count) || changesDelta != 1 {
				failures = append(failures, fmt.Sprintf("backend=%s nodes=%d counts clients=%d/%d bindings=%d/%d batches=%d groups=%d members=%d/%d changesDelta=%d",
					db.Dialector.Name(), count, clientsCount, count, bindingsCount, count, batchesCount, groupsCount, membersCount, count, changesDelta))
			}
		}
		if len(failures) > 0 {
			t.Fatalf("import SQL phase/correctness violations: %s", strings.Join(failures, "; "))
		}
	})
}

func TestImportOutboundBatchInsertCrossChunkFailureBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		prevApply := applyImportCore
		applyImportCore = nil
		t.Cleanup(func() { applyImportCore = prevApply })
		inbound, db := setupBindingTest(t)
		req := importBatchScaleRequest(inbound.Id, "CHUNKFAIL", copyDataBatch+1)

		const callbackName = "test:import_outbound_chunk_failure"
		_ = db.Callback().Create().Remove(callbackName)
		var outboundCreateCalls atomic.Int32
		if err := db.Callback().Create().Before("gorm:create").Register(callbackName, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Schema != nil && tx.Statement.Schema.Table == "outbounds" {
				if outboundCreateCalls.Add(1) == 2 {
					_ = tx.AddError(errors.New("injected cross-chunk failure"))
				}
			}
		}); err != nil {
			t.Fatalf("register create callback: %v", err)
		}
		t.Cleanup(func() { _ = db.Callback().Create().Remove(callbackName) })

		before := importSafetySnapshotNow(t, db)
		res, ierr := (&ImportService{}).Import(req, "admin", "chunk-failure-key", "panel.example")
		if res != nil || ierr == nil || ierr.Code != "DB_ERROR" || strings.TrimSpace(ierr.Message) != "unable to save imported outbounds" ||
			strings.Contains(strings.ToLower(ierr.Message), "injected") || strings.Contains(strings.ToLower(ierr.Message), "sql") {
			t.Fatalf("cross-chunk failure import: %s / %s", importSafetySafeResultSummary(res), importSafetySafeErrorSummary(ierr))
		}
		if outboundCreateCalls.Load() != 2 {
			t.Fatalf("cross-chunk failure hit %d outbound create calls, want 2", outboundCreateCalls.Load())
		}
		cfAfter := importSafetySnapshotNow(t, db)
		importSafetyAssertUnchanged(t, "cross-chunk outbound failure", before, cfAfter)
		var outboundRows, clientRows int64
		db.Model(&model.Outbound{}).Where("tag LIKE ?", "out-CHUNKFAIL-%").Count(&outboundRows)
		db.Model(&model.Client{}).Where("name LIKE ?", "CHUNKFAIL-%").Count(&clientRows)
		if outboundRows != 0 || clientRows != 0 {
			t.Fatalf("cross-chunk failure left rows outbounds=%d clients=%d", outboundRows, clientRows)
		}
		importSafetyAssertGuardFree(t, "cross-chunk outbound failure")
	})
}
