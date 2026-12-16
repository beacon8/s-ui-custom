package service

import (
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

const tlsPageMaxLimit = 100

type TlsInboundRef struct {
	ID    uint   `json:"id"`
	TlsID uint   `json:"tls_id"`
	Tag   string `json:"tag"`
}

type TlsPageResponse struct {
	Items    []model.Tls     `json:"items"`
	Inbounds []TlsInboundRef `json:"inbounds"`
	Total    int64           `json:"total"`
}

func (*TlsService) TlsPage(page, limit int, search, name string) (*TlsPageResponse, *ClientResourceError) {
	if page < 1 || limit < 1 || limit > tlsPageMaxLimit {
		return nil, clientFieldErr("INVALID_PAGINATION", "page", "page must be positive and limit must be between 1 and 100")
	}
	if len(search) > 4096 || len(name) > 4096 {
		return nil, clientFieldErr("INVALID_FILTER", "q", "TLS filter is too long")
	}
	db := database.GetDB()
	result := &TlsPageResponse{Items: []model.Tls{}, Inbounds: []TlsInboundRef{}}
	if err := db.Transaction(func(tx *gorm.DB) error {
		query := tx.Model(&model.Tls{})
		if name != "" {
			query = query.Where("name = ?", name)
		}
		if search = strings.ToLower(strings.TrimSpace(search)); search != "" {
			server, client := tlsJSONText(tx, "server"), tlsJSONText(tx, "client")
			pattern := "%" + escapeClientLike(search) + "%"
			query = query.Where("LOWER(name) LIKE ? ESCAPE '!' OR CAST(id AS TEXT) LIKE ? ESCAPE '!' OR LOWER("+server+") LIKE ? ESCAPE '!' OR LOWER("+client+") LIKE ? ESCAPE '!'", pattern, pattern, pattern, pattern)
		}
		if err := query.Count(&result.Total).Error; err != nil {
			return err
		}
		if name != "" || result.Total == 0 || int64(page-1) > (result.Total-1)/int64(limit) {
			return nil
		}
		if err := query.Select("id", "name", "server", "client").Order("id ASC").Offset((page - 1) * limit).Limit(limit).Find(&result.Items).Error; err != nil {
			return err
		}
		ids := make([]uint, 0, len(result.Items))
		for _, item := range result.Items {
			ids = append(ids, item.Id)
		}
		if len(ids) == 0 {
			return nil
		}
		return tx.Model(&model.Inbound{}).Select("id", "tls_id", "tag").Where("tls_id IN ?", ids).Order("id ASC").Find(&result.Inbounds).Error
	}); err != nil {
		return nil, clientDBError("load TLS page", err)
	}
	return result, nil
}

func tlsJSONText(db *gorm.DB, col string) string {
	if db.Dialector.Name() == "postgres" {
		return "convert_from(" + col + ", 'UTF8')"
	}
	return "CAST(" + col + " AS TEXT)"
}

func (*TlsService) TlsProviderUsage(tags []string) (map[string]int64, *ClientResourceError) {
	if len(tags) < 1 || len(tags) > tlsPageMaxLimit {
		return nil, clientFieldErr("INVALID_FILTER", "tag", "between 1 and 100 provider tags are required")
	}
	db := database.GetDB()
	text := tlsJSONText(db, "server")
	expr := "CASE WHEN json_valid(" + text + ") THEN json_extract(" + text + ", '$.certificate_provider') END"
	if db.Dialector.Name() == "postgres" {
		expr = "NULLIF(" + text + ", '')::jsonb ->> 'certificate_provider'"
	}
	var rows []struct {
		Tag   string
		Count int64
	}
	if err := db.Model(&model.Tls{}).Select(expr+" AS tag, COUNT(*) AS count").Where("("+expr+") IN ?", tags).Group("tag").Scan(&rows).Error; err != nil {
		return nil, clientDBError("load TLS provider usage", err)
	}
	counts := make(map[string]int64, len(rows))
	for _, row := range rows {
		counts[row.Tag] = row.Count
	}
	return counts, nil
}
