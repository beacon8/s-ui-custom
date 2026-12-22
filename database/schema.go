package database

import (
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

// table ties a model to the code that copies its rows. The list used to be
// written out twice, in InitDB and in GetDb, and drifted: Service and Tokens
// were migrated but never backed up.
type table struct {
	// name is what the backup endpoint's exclude parameter matches on.
	name  string
	model any
	// copyRows moves every row of this table from src to dst.
	copyRows func(src, dst *gorm.DB) error
}

// schema is the whole database: adding a model here migrates it and backs it up.
func schema() []table {
	return []table{
		{"settings", &model.Setting{}, copyRows[model.Setting]},
		{"tls", &model.Tls{}, copyRows[model.Tls]},
		{"inbounds", &model.Inbound{}, copyRows[model.Inbound]},
		{"outbounds", &model.Outbound{}, copyRows[model.Outbound]},
		{"services", &model.Service{}, copyRows[model.Service]},
		{"endpoints", &model.Endpoint{}, copyRows[model.Endpoint]},
		{"users", &model.User{}, copyRows[model.User]},
		{"tokens", &model.Tokens{}, copyRows[model.Tokens]},
		{"stats", &model.Stats{}, copyRows[model.Stats]},
		{"clients", &model.Client{}, copyRows[model.Client]},
		{"changes", &model.Changes{}, copyRows[model.Changes]},
		{"import_batches", &model.ImportBatch{}, copyRows[model.ImportBatch]},
		{"client_idempotencies", &model.ClientIdempotency{}, copyRows[model.ClientIdempotency]},
		{"subscription_groups", &model.SubscriptionGroup{}, copyRows[model.SubscriptionGroup]},
		{"subscription_members", &model.SubscriptionMember{}, copyRows[model.SubscriptionMember]},
		{"relay_plans", &model.RelayPlan{}, copyRows[model.RelayPlan]},
		{"subscription_relay_bindings", &model.SubscriptionRelayBinding{}, copyRows[model.SubscriptionRelayBinding]},
		{"client_inbounds", &model.ClientInbound{}, copyClientInbounds},
		{"client_egress_bindings", &model.ClientEgressBinding{}, copyClientEgressBindings},
		{"client_usage", &model.ClientUsage{}, copyClientUsage},
		{"traffic_checkpoints", &model.TrafficCheckpoint{}, copyRows[model.TrafficCheckpoint]},
		{"managed_nodes", &model.ManagedNode{}, copyRows[model.ManagedNode]},
		{"fleet_backup_plans", &model.FleetBackupPlan{}, copyRows[model.FleetBackupPlan]},
		{"fleet_backups", &model.FleetBackup{}, copyRows[model.FleetBackup]},
		{"fleet_backup_logs", &model.FleetBackupLog{}, copyRows[model.FleetBackupLog]},
	}
}

// schemaModels returns the models in schema order, for AutoMigrate.
func schemaModels() []any {
	tables := schema()
	models := make([]any, 0, len(tables))
	for _, t := range tables {
		models = append(models, t.model)
	}
	return models
}

// copyBatchSize bounds both sides of a table copy: one SELECT page and one
// INSERT. The old code read a whole table into memory and wrote it with a
// single INSERT; past ~1300 clients that exceeded SQLite's
// SQLITE_MAX_VARIABLE_NUMBER (25 bound columns per row) and every backup of a
// larger panel failed with "too many SQL variables". Paging keeps each
// statement far below the limit and peak memory flat instead of one slice per
// table.
const copyBatchSize = 500

func copyRows[T any](src, dst *gorm.DB) error {
	var rows []T
	return src.Model(new(T)).FindInBatches(&rows, copyBatchSize, func(_ *gorm.DB, _ int) error {
		return dst.CreateInBatches(rows, copyBatchSize).Error
	}).Error
}

// copyClientInbounds pages by the whole composite key (client_id, inbound_id).
// FindInBatches only advances one primary-key column, which would loop or skip
// rows for a client with more than copyBatchSize inbound associations.
func copyClientEgressBindings(src, dst *gorm.DB) error {
	var lastClient uint
	hasLast := false
	for {
		q := src.Model(&model.ClientEgressBinding{}).Order("client_id ASC").Limit(copyBatchSize)
		if hasLast {
			q = q.Where("client_id > ?", lastClient)
		}
		var rows []model.ClientEgressBinding
		if err := q.Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		if err := dst.CreateInBatches(&rows, len(rows)).Error; err != nil {
			return err
		}
		last := rows[len(rows)-1]
		lastClient = last.ClientId
		hasLast = true
		if len(rows) < copyBatchSize {
			return nil
		}
	}
}

func copyClientUsage(src, dst *gorm.DB) error {
	var lastClient uint
	hasLast := false
	for {
		q := src.Model(&model.ClientUsage{}).Order("client_id ASC").Limit(copyBatchSize)
		if hasLast {
			q = q.Where("client_id > ?", lastClient)
		}
		var rows []model.ClientUsage
		if err := q.Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		if err := dst.CreateInBatches(&rows, len(rows)).Error; err != nil {
			return err
		}
		last := rows[len(rows)-1]
		lastClient = last.ClientId
		hasLast = true
		if len(rows) < copyBatchSize {
			return nil
		}
	}
}

func copyClientInbounds(src, dst *gorm.DB) error {
	var lastClient, lastInbound uint
	hasLast := false
	for {
		q := src.Model(&model.ClientInbound{}).Order("client_id ASC, inbound_id ASC").Limit(copyBatchSize)
		if hasLast {
			q = q.Where("(client_id > ?) OR (client_id = ? AND inbound_id > ?)", lastClient, lastClient, lastInbound)
		}
		var rows []model.ClientInbound
		if err := q.Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		if err := dst.CreateInBatches(&rows, len(rows)).Error; err != nil {
			return err
		}
		last := rows[len(rows)-1]
		lastClient, lastInbound = last.ClientId, last.InboundId
		hasLast = true
		if len(rows) < copyBatchSize {
			return nil
		}
	}
}
