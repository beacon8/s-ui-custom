package service

import (
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

// The clients.inbounds JSON array is the only place SQLite and PostgreSQL
// store the same value differently: TEXT in SQLite, bytea holding UTF-8 JSON
// in PostgreSQL (GORM maps json.RawMessage to bytea). These helpers keep the
// membership lookups out of the hot path's callers.

// clientIDsByInbound returns the ids of clients whose inbounds array contains inboundID.
func clientIDsByInbound(db *gorm.DB, inboundID uint) ([]uint, error) {
	var ids []uint
	var err error
	if db.Dialector.Name() == "postgres" {
		err = db.Raw("SELECT clients.id FROM clients, jsonb_array_elements(convert_from(clients.inbounds, 'UTF8')::jsonb) AS je WHERE je.value = to_jsonb(?::bigint)", inboundID).Scan(&ids).Error
	} else {
		err = db.Raw("SELECT clients.id FROM clients, json_each(CAST(clients.inbounds AS TEXT)) AS je WHERE je.value = ?", inboundID).Scan(&ids).Error
	}
	return ids, err
}

// clientNamesByInbound returns the names of clients bound to inboundID;
// enabledOnly restricts the result to clients with enable = true.
func clientNamesByInbound(db *gorm.DB, inboundID uint, enabledOnly bool) ([]string, error) {
	var names []string
	enableClause := ""
	if enabledOnly {
		enableClause = " AND clients.enable = true"
	}
	var err error
	if db.Dialector.Name() == "postgres" {
		err = db.Raw("SELECT clients.name FROM clients, jsonb_array_elements(convert_from(clients.inbounds, 'UTF8')::jsonb) AS je WHERE je.value = to_jsonb(?::bigint)"+enableClause, inboundID).Scan(&names).Error
	} else {
		err = db.Raw("SELECT clients.name FROM clients, json_each(CAST(clients.inbounds AS TEXT)) AS je WHERE je.value = ?"+enableClause, inboundID).Scan(&names).Error
	}
	return names, err
}

// endpointLicenseKey returns endpoints.ext.license_key for the warp license
// migration. SQLite reads it with json_extract; PostgreSQL stores json.RawMessage
// as bytea, so the bytes are decoded to jsonb first.
func endpointLicenseKey(db *gorm.DB, id uint) (string, error) {
	var license string
	var err error
	if db.Dialector.Name() == "postgres" {
		err = db.Model(model.Endpoint{}).Select("convert_from(ext, 'UTF8')::jsonb ->> 'license_key'").Where("id = ?", id).Find(&license).Error
	} else {
		err = db.Model(model.Endpoint{}).Select("json_extract(CAST(ext AS TEXT), '$.license_key')").Where("id = ?", id).Find(&license).Error
	}
	return license, err
}
