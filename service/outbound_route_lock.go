package service

import (
	"errors"
	"sort"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// lockOutboundRowsByIDsTx locks the requested outbound rows in globally
// ascending stable-ID order. IDs are deduplicated and sorted before chunking,
// and each chunk uses ORDER BY id ASC ... FOR UPDATE on PostgreSQL so
// concurrent writers always acquire row locks in the same order. SQLite
// serialises writers at transaction start, so no row-lock clause is added.
func lockOutboundRowsByIDsTx(tx *gorm.DB, ids []uint) (map[uint]model.Outbound, error) {
	locked := make(map[uint]model.Outbound)
	unique := normalizeUintList(ids)
	if len(unique) == 0 {
		return locked, nil
	}
	for _, chunk := range chunkUintIDs(unique) {
		var rows []model.Outbound
		query := tx.Where("id IN ?", chunk).Order("id ASC")
		if tx.Dialector.Name() == "postgres" {
			query = query.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := query.Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			locked[row.Id] = row
		}
	}
	return locked, nil
}

func lockOutboundByIDTx(tx *gorm.DB, id uint) (model.Outbound, error) {
	var row model.Outbound
	query := tx.Where("id = ?", id).Order("id ASC")
	if tx.Dialector.Name() == "postgres" {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	err := query.First(&row).Error
	return row, err
}

func lockOutboundByTagTx(tx *gorm.DB, tag string) (model.Outbound, bool, error) {
	var row model.Outbound
	query := tx.Where("tag = ?", tag).Order("id ASC")
	if tx.Dialector.Name() == "postgres" {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	err := query.First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return model.Outbound{}, false, nil
	}
	if err != nil {
		return model.Outbound{}, false, err
	}
	return row, true, nil
}

func uniqueExactStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func loadOutboundsByTagsTx(tx *gorm.DB, tags []string) (map[string]model.Outbound, error) {
	byTag := make(map[string]model.Outbound)
	unique := uniqueExactStrings(tags)
	for _, chunk := range chunkStringIDs(unique) {
		var rows []model.Outbound
		if err := tx.Where("tag IN ?", chunk).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			byTag[row.Tag] = row
		}
	}
	return byTag, nil
}

func chunkStringIDs(values []string) [][]string {
	if len(values) == 0 {
		return nil
	}
	chunks := make([][]string, 0, (len(values)+dataQueryChunk-1)/dataQueryChunk)
	for start := 0; start < len(values); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(values) {
			end = len(values)
		}
		chunks = append(chunks, values[start:end])
	}
	return chunks
}
