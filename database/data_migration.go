package database

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Data schema markers live in settings, independently from the application
// version. The application version did not change between phase 01 and phase
// 02, and a restart must not replay a backfill just because the version matches.
const (
	dataMarker02A = "migration_02a_client_inbounds"
	dataMarker02B = "migration_02b_client_egress_bindings"
	dataMarker02C = "migration_02c_client_usage"
)

// DataConflict is one lossless-migration problem reported by preflight. Object
// and Related ids are stable database ids, never names or secrets.
type DataConflict struct {
	Severity  string `json:"severity"` // error or warning
	Kind      string `json:"kind"`
	Table     string `json:"table"`
	ObjectID  uint   `json:"objectId,omitempty"`
	RelatedID uint   `json:"relatedId,omitempty"`
	Field     string `json:"field,omitempty"`
	Count     int    `json:"count,omitempty"`
	Message   string `json:"message"`
}

// DataMigrationReport describes what a phase-02 backfill inspected and found.
type DataMigrationReport struct {
	Step      string           `json:"step"`
	Valid     bool             `json:"valid"`
	Conflicts []DataConflict   `json:"conflicts"`
	Counts    map[string]int64 `json:"counts"`
}

// DataMigrationError carries the preflight report when a migration is refused.
type DataMigrationError struct {
	Report *DataMigrationReport
}

func (e *DataMigrationError) Error() string {
	if e == nil || e.Report == nil {
		return "data migration preflight failed"
	}
	var parts []string
	for _, c := range e.Report.Conflicts {
		if c.Severity == "error" {
			parts = append(parts, fmt.Sprintf("%s(table=%s object=%d related=%d count=%d)", c.Kind, c.Table, c.ObjectID, c.RelatedID, c.Count))
		}
	}
	if len(parts) > 8 {
		parts = append(parts[:8], fmt.Sprintf("... %d more", len(parts)-8))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("%s preflight failed", e.Report.Step)
	}
	return fmt.Sprintf("%s preflight failed: %s", e.Report.Step, strings.Join(parts, ", "))
}

func hasDataMarker(db *gorm.DB, key string) (bool, error) {
	var row model.Setting
	err := db.Model(&model.Setting{}).Where("key = ?", key).Limit(1).Find(&row).Error
	if err != nil {
		return false, err
	}
	return row.Id != 0 && strings.TrimSpace(row.Value) != "", nil
}

func setDataMarker(tx *gorm.DB, key, value string) error {
	res := tx.Model(&model.Setting{}).Where("key = ?", key).Update("value", value)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		return nil
	}
	return tx.Create(&model.Setting{Key: key, Value: value}).Error
}

// authoritativeLayoutMarkerValue is the minimal state written for a verified
// authoritative layout package whose historical phase-02 migration marker is
// missing. It intentionally records only the layout that already carries the
// authoritative tables, never fabricated business counts.
func authoritativeLayoutMarkerValue(layoutKey string) string {
	return "authoritative_layout=s-ui-" + layoutKey
}

// ensureAuthoritativeLayoutMarkers marks a verified layout-20/21 restore as
// already containing authoritative relation/binding/usage tables. It runs
// only inside the restore transaction after manifest/layout validation and
// row-count verification and preserves every existing non-empty marker value.
// Direct restore clears excluded tables (settingsCleared=true), so markers are
// still recorded even when settings was excluded; controlled migration keeps
// its explicit preserve semantics and leaves target settings untouched.
func ensureAuthoritativeLayoutMarkers(tx *gorm.DB, layoutKey string, excludedNames []string, settingsCleared bool) error {
	if layoutKey != "20" && layoutKey != "21" && layoutKey != "22" && layoutKey != "23" {
		return nil
	}
	if !settingsCleared {
		for _, name := range excludedNames {
			if name == "settings" {
				return nil
			}
		}
	}
	value := authoritativeLayoutMarkerValue(layoutKey)
	for _, key := range []string{dataMarker02A, dataMarker02B, dataMarker02C} {
		done, err := hasDataMarker(tx, key)
		if err != nil {
			return err
		}
		if done {
			continue
		}
		if err := setDataMarker(tx, key, value); err != nil {
			return fmt.Errorf("recording authoritative layout %s for %s: %w", layoutKey, key, err)
		}
	}
	return nil
}

// ensureDataSchema adds the constraints GORM migrations do not create for new
// phase-02 tables. PostgreSQL has foreign-key generation disabled globally, so
// the constraints are added explicitly. SQLite keeps foreign_keys off for the
// legacy schema (tls_id=0 rows exist), so equivalent triggers keep membership
// valid and delete associations when a parent row disappears.
func ensureDataSchema(db *gorm.DB) error {
	if db == nil {
		return errors.New("database is not open")
	}
	isPG := db.Dialector.Name() == "postgres"
	if isPG {
		stmts := []string{
			`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'fk_client_inbounds_client') THEN ALTER TABLE client_inbounds ADD CONSTRAINT fk_client_inbounds_client FOREIGN KEY (client_id) REFERENCES clients(id) ON DELETE CASCADE; END IF; END $$;`,
			`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'fk_client_inbounds_inbound') THEN ALTER TABLE client_inbounds ADD CONSTRAINT fk_client_inbounds_inbound FOREIGN KEY (inbound_id) REFERENCES inbounds(id) ON DELETE CASCADE; END IF; END $$;`,
			`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'fk_client_egress_bindings_client') THEN ALTER TABLE client_egress_bindings ADD CONSTRAINT fk_client_egress_bindings_client FOREIGN KEY (client_id) REFERENCES clients(id) ON DELETE CASCADE; END IF; END $$;`,
			`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'fk_client_egress_bindings_outbound') THEN ALTER TABLE client_egress_bindings ADD CONSTRAINT fk_client_egress_bindings_outbound FOREIGN KEY (outbound_id) REFERENCES outbounds(id) ON DELETE CASCADE; END IF; END $$;`,
			`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'fk_client_usage_client') THEN ALTER TABLE client_usage ADD CONSTRAINT fk_client_usage_client FOREIGN KEY (client_id) REFERENCES clients(id) ON DELETE CASCADE; END IF; END $$;`,
		}
		for _, stmt := range stmts {
			if err := db.Exec(stmt).Error; err != nil {
				return err
			}
		}
	} else {
		stmts := []string{
			`CREATE INDEX IF NOT EXISTS idx_client_inbounds_inbound_client ON client_inbounds(inbound_id, client_id)`,
			`CREATE TRIGGER IF NOT EXISTS trg_client_inbounds_client_insert BEFORE INSERT ON client_inbounds WHEN NOT EXISTS (SELECT 1 FROM clients WHERE id = NEW.client_id) BEGIN SELECT RAISE(ABORT, 'client_inbounds: client_id does not exist'); END`,
			`CREATE TRIGGER IF NOT EXISTS trg_client_inbounds_inbound_insert BEFORE INSERT ON client_inbounds WHEN NOT EXISTS (SELECT 1 FROM inbounds WHERE id = NEW.inbound_id) BEGIN SELECT RAISE(ABORT, 'client_inbounds: inbound_id does not exist'); END`,
			`CREATE TRIGGER IF NOT EXISTS trg_client_inbounds_client_update BEFORE UPDATE OF client_id ON client_inbounds WHEN NOT EXISTS (SELECT 1 FROM clients WHERE id = NEW.client_id) BEGIN SELECT RAISE(ABORT, 'client_inbounds: client_id does not exist'); END`,
			`CREATE TRIGGER IF NOT EXISTS trg_client_inbounds_inbound_update BEFORE UPDATE OF inbound_id ON client_inbounds WHEN NOT EXISTS (SELECT 1 FROM inbounds WHERE id = NEW.inbound_id) BEGIN SELECT RAISE(ABORT, 'client_inbounds: inbound_id does not exist'); END`,
			`CREATE TRIGGER IF NOT EXISTS trg_clients_delete_client_inbounds AFTER DELETE ON clients BEGIN DELETE FROM client_inbounds WHERE client_id = OLD.id; END`,
			`CREATE TRIGGER IF NOT EXISTS trg_inbounds_delete_client_inbounds AFTER DELETE ON inbounds BEGIN DELETE FROM client_inbounds WHERE inbound_id = OLD.id; END`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_client_egress_bindings_outbound ON client_egress_bindings(outbound_id)`,
			`CREATE TRIGGER IF NOT EXISTS trg_client_egress_bindings_client_insert BEFORE INSERT ON client_egress_bindings WHEN NOT EXISTS (SELECT 1 FROM clients WHERE id = NEW.client_id) BEGIN SELECT RAISE(ABORT, 'client_egress_bindings: client_id does not exist'); END`,
			`CREATE TRIGGER IF NOT EXISTS trg_client_egress_bindings_outbound_insert BEFORE INSERT ON client_egress_bindings WHEN NOT EXISTS (SELECT 1 FROM outbounds WHERE id = NEW.outbound_id) BEGIN SELECT RAISE(ABORT, 'client_egress_bindings: outbound_id does not exist'); END`,
			`CREATE TRIGGER IF NOT EXISTS trg_client_egress_bindings_client_update BEFORE UPDATE ON client_egress_bindings WHEN OLD.client_id IS NOT NEW.client_id AND NOT EXISTS (SELECT 1 FROM clients WHERE id = NEW.client_id) BEGIN SELECT RAISE(ABORT, 'client_egress_bindings: client_id does not exist'); END`,
			`CREATE TRIGGER IF NOT EXISTS trg_client_egress_bindings_outbound_update BEFORE UPDATE ON client_egress_bindings WHEN OLD.outbound_id IS NOT NEW.outbound_id AND NOT EXISTS (SELECT 1 FROM outbounds WHERE id = NEW.outbound_id) BEGIN SELECT RAISE(ABORT, 'client_egress_bindings: outbound_id does not exist'); END`,
			`CREATE TRIGGER IF NOT EXISTS trg_clients_delete_client_egress_bindings AFTER DELETE ON clients BEGIN DELETE FROM client_egress_bindings WHERE client_id = OLD.id; END`,
			`CREATE TRIGGER IF NOT EXISTS trg_outbounds_delete_client_egress_bindings AFTER DELETE ON outbounds BEGIN DELETE FROM client_egress_bindings WHERE outbound_id = OLD.id; END`,
			`CREATE TRIGGER IF NOT EXISTS trg_clients_update_client_egress_bindings BEFORE UPDATE ON clients WHEN OLD.id IS NOT NEW.id AND EXISTS (SELECT 1 FROM client_egress_bindings WHERE client_id = OLD.id) BEGIN SELECT RAISE(ABORT, 'clients: id is referenced by client_egress_bindings'); END`,
			`CREATE TRIGGER IF NOT EXISTS trg_outbounds_update_client_egress_bindings BEFORE UPDATE ON outbounds WHEN OLD.id IS NOT NEW.id AND EXISTS (SELECT 1 FROM client_egress_bindings WHERE outbound_id = OLD.id) BEGIN SELECT RAISE(ABORT, 'outbounds: id is referenced by client_egress_bindings'); END`,
			`CREATE TRIGGER IF NOT EXISTS trg_client_usage_client_insert BEFORE INSERT ON client_usage WHEN NOT EXISTS (SELECT 1 FROM clients WHERE id = NEW.client_id) BEGIN SELECT RAISE(ABORT, 'client_usage: client_id does not exist'); END`,
			`CREATE TRIGGER IF NOT EXISTS trg_clients_delete_client_usage AFTER DELETE ON clients BEGIN DELETE FROM client_usage WHERE client_id = OLD.id; END`,
		}
		for _, stmt := range stmts {
			if err := db.Exec(stmt).Error; err != nil {
				return err
			}
		}
	}
	if isPG {
		if err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_client_inbounds_inbound_client ON client_inbounds(inbound_id, client_id)`).Error; err != nil {
			return err
		}
	}
	return nil
}

// LegacyClientInboundPlan is the parsed legacy membership for every client.
type LegacyClientInboundPlan struct {
	Report map[uint][]uint
}

// InspectClientInbounds reads clients.inbounds without changing the database.
// Order in the array is preserved; duplicate ids are reported and collapsed to
// the first occurrence. Invalid JSON and references to missing inbounds are
// hard errors rather than silently dropped memberships.
func InspectClientInbounds(db *gorm.DB) (*DataMigrationReport, map[uint][]uint, error) {
	report := &DataMigrationReport{
		Step:      "client_inbounds",
		Valid:     true,
		Conflicts: []DataConflict{},
		Counts:    map[string]int64{},
	}
	plan := make(map[uint][]uint)

	var inboundIDs []uint
	if err := db.Model(&model.Inbound{}).Pluck("id", &inboundIDs).Error; err != nil {
		return nil, nil, err
	}
	inbounds := make(map[uint]bool, len(inboundIDs))
	for _, id := range inboundIDs {
		inbounds[id] = true
	}

	var lastID uint
	for {
		var rows []struct {
			Id       uint
			Inbounds []byte
		}
		if err := db.Model(&model.Client{}).Select("id, inbounds").
			Where("id > ?", lastID).Order("id ASC").Limit(copyBatchSize).Scan(&rows).Error; err != nil {
			return nil, nil, err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			lastID = row.Id
			report.Counts["clients_scanned"]++
			raw := bytes.TrimSpace(row.Inbounds)
			if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
				continue
			}
			var ids []uint
			if err := json.Unmarshal(raw, &ids); err != nil {
				report.Valid = false
				report.Conflicts = append(report.Conflicts, DataConflict{
					Severity: "error", Kind: "invalid_json", Table: "clients",
					ObjectID: row.Id, Field: "inbounds", Count: 1,
					Message: "clients.inbounds is not a JSON array of inbound ids",
				})
				continue
			}
			seen := make(map[uint]bool, len(ids))
			clean := make([]uint, 0, len(ids))
			for _, inboundID := range ids {
				if seen[inboundID] {
					report.Conflicts = append(report.Conflicts, DataConflict{
						Severity: "warning", Kind: "duplicate_association", Table: "clients",
						ObjectID: row.Id, RelatedID: inboundID, Field: "inbounds", Count: 1,
						Message: "duplicate inbound membership collapsed to first position",
					})
					report.Counts["duplicate_associations"]++
					continue
				}
				seen[inboundID] = true
				if !inbounds[inboundID] {
					report.Valid = false
					report.Conflicts = append(report.Conflicts, DataConflict{
						Severity: "error", Kind: "orphan_inbound", Table: "client_inbounds",
						ObjectID: row.Id, RelatedID: inboundID, Field: "inbounds", Count: 1,
						Message: "clients.inbounds references an inbound that does not exist",
					})
					report.Counts["orphan_references"]++
					continue
				}
				clean = append(clean, inboundID)
			}
			if len(clean) > 0 {
				plan[row.Id] = clean
				report.Counts["clients_with_inbounds"]++
				report.Counts["relations_planned"] += int64(len(clean))
			}
		}
		if len(rows) < copyBatchSize {
			break
		}
	}
	return report, plan, nil
}

func preflightClientInbounds(db *gorm.DB) (*DataMigrationReport, map[uint][]uint, error) {
	return InspectClientInbounds(db)
}

func backfillClientInbounds(tx *gorm.DB) error {
	report, plan, err := preflightClientInbounds(tx)
	if err != nil {
		return err
	}
	if !report.Valid {
		return &DataMigrationError{Report: report}
	}
	// Iterate clients in id order so the backfill itself is deterministic.
	var batches [][]model.ClientInbound
	current := make([]model.ClientInbound, 0, copyBatchSize)
	flush := func() error {
		if len(current) == 0 {
			return nil
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&current, copyBatchSize).Error; err != nil {
			return err
		}
		batches = append(batches, current)
		current = make([]model.ClientInbound, 0, copyBatchSize)
		return nil
	}
	// plan was built in client-id order, but map iteration is random; iterate
	// clients again to preserve a stable order for deterministic writes.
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
			inboundIDs, ok := plan[id]
			if !ok {
				continue
			}
			for pos, inboundID := range inboundIDs {
				current = append(current, model.ClientInbound{ClientId: id, InboundId: inboundID, Position: pos})
				if len(current) == copyBatchSize {
					if err := flush(); err != nil {
						return err
					}
				}
			}
		}
		if len(ids) < copyBatchSize {
			break
		}
	}
	if err := flush(); err != nil {
		return err
	}
	for _, c := range report.Conflicts {
		if c.Severity == "warning" {
			log.Printf("data migration client_inbounds warning: %s client=%d inbound=%d", c.Kind, c.ObjectID, c.RelatedID)
		}
	}
	marker := fmt.Sprintf("clients=%d;relations=%d;duplicates=%d",
		report.Counts["clients_scanned"], report.Counts["relations_planned"], report.Counts["duplicate_associations"])
	return setDataMarker(tx, dataMarker02A, marker)
}

// runDataMigration applies every phase-02 backfill whose marker is absent.
// Each step updates its marker in the same transaction as its data, so a crash
// or validation failure leaves the marker unset and a normal restart skips the
// scan once it is set.
func runDataMigration(db *gorm.DB, dbType string) error {
	run := func(marker string, backfill func(tx *gorm.DB) error) error {
		done, err := hasDataMarker(db, marker)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		return db.Transaction(func(tx *gorm.DB) error {
			// Re-check inside the transaction in case another process raced.
			done, err := hasDataMarker(tx, marker)
			if err != nil {
				return err
			}
			if done {
				return nil
			}
			return backfill(tx)
		})
	}
	if err := run(dataMarker02A, backfillClientInbounds); err != nil {
		return err
	}
	if err := run(dataMarker02B, backfillEgressBindings); err != nil {
		return err
	}
	if err := run(dataMarker02C, backfillClientUsage); err != nil {
		return err
	}
	return nil
}

// PreflightDataMigration reports data conflicts for all phase-02 steps without
// modifying anything. dbadmin uses the per-step reports before confirming a
// migration or an upgrade.
func PreflightDataMigration(db *gorm.DB) ([]*DataMigrationReport, error) {
	if db == nil {
		db = GetDB()
	}
	reports := make([]*DataMigrationReport, 0, 3)
	report, _, err := InspectClientInbounds(db)
	if err != nil {
		return nil, err
	}
	reports = append(reports, report)
	bindingReport, _, err := PreflightEgressBindings(db)
	if err != nil {
		return nil, err
	}
	reports = append(reports, bindingReport)
	usageReport, _, err := InspectClientUsage(db)
	if err != nil {
		return nil, err
	}
	reports = append(reports, usageReport)
	return reports, nil
}

// LogDataMigrationSummary prints warnings from a completed backfill without
// exposing row contents.
func LogDataMigrationSummary(report *DataMigrationReport) {
	if report == nil {
		return
	}
	for _, c := range report.Conflicts {
		logger.Warning("data migration ", report.Step, ": ", c.Kind, " ", c.Message)
	}
}
