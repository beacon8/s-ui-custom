package service

import (
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

// projectClientUsage fills the legacy API fields from client_usage:
//
//	up/down       = current period (lifetime - baseline)
//	total_up/down = history before the current period (baseline)
//	online_at     = last active time
//
// Missing rows (legacy direct test fixtures before a backfill) fall back to the
// legacy columns without writing them.
func projectClientUsagePtrs(db *gorm.DB, clients []*model.Client) error {
	if len(clients) == 0 {
		return nil
	}
	ids := make([]uint, 0, len(clients))
	for _, client := range clients {
		if client != nil {
			ids = append(ids, client.Id)
		}
	}
	usage, err := database.LoadClientUsage(db, ids)
	if err != nil {
		return err
	}
	for _, client := range clients {
		if client == nil {
			continue
		}
		row, ok := usage[client.Id]
		if !ok {
			row = model.ClientUsage{
				ClientId:  client.Id,
				TotalUp:   client.TotalUp + client.Up,
				TotalDown: client.TotalDown + client.Down,
				BaseUp:    client.TotalUp,
				BaseDown:  client.TotalDown,
				OnlineAt:  client.OnlineAt,
			}
		}
		client.Up = row.TotalUp - row.BaseUp
		client.Down = row.TotalDown - row.BaseDown
		client.TotalUp = row.BaseUp
		client.TotalDown = row.BaseDown
		client.OnlineAt = row.OnlineAt
	}
	return nil
}

func projectClientUsage(db *gorm.DB, clients []model.Client) error {
	if len(clients) == 0 {
		return nil
	}
	ptrs := make([]*model.Client, len(clients))
	for i := range clients {
		ptrs[i] = &clients[i]
	}
	return projectClientUsagePtrs(db, ptrs)
}

// legacyResetRequested recognises the existing frontend reset button: it
// posts up=0, down=0 and total_up/total_down raised by the displayed current
// period. A stale form that merely omits or zeroes counters keeps its traffic;
// concurrent traffic is captured by ResetClientUsage reading the live
// lifetime total atomically.
func legacyResetRequested(tx *gorm.DB, client *model.Client) (bool, error) {
	if client == nil || client.Id == 0 || client.Up != 0 || client.Down != 0 {
		return false, nil
	}
	var baseUp, baseDown int64
	usage, err := database.LoadClientUsage(tx, []uint{client.Id})
	if err != nil {
		return false, err
	}
	if row, ok := usage[client.Id]; ok {
		baseUp, baseDown = row.BaseUp, row.BaseDown
	} else {
		var existing model.Client
		if err := tx.Model(&model.Client{}).Select("total_up, total_down").First(&existing, client.Id).Error; err != nil {
			return false, err
		}
		baseUp, baseDown = existing.TotalUp, existing.TotalDown
	}
	return client.TotalUp > baseUp || client.TotalDown > baseDown, nil
}

// loadClientIdentitySnapshot maps current client names to stable ids before a
// stats drain. Accounting then writes by id, so a rename or delete+recreate
// between collection and persistence cannot move traffic to another account.
func loadClientIdentitySnapshot(db *gorm.DB) (map[string]uint, error) {
	identity := make(map[string]uint)
	var lastID uint
	for {
		var rows []struct {
			Id   uint
			Name string
		}
		if err := db.Model(&model.Client{}).Select("id, name").
			Where("id > ?", lastID).Order("id ASC").Limit(500).Scan(&rows).Error; err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			lastID = row.Id
			identity[row.Name] = row.Id
		}
		if len(rows) < 500 {
			break
		}
	}
	return identity, nil
}

// ClientUsageTotal returns the current lifetime totals from client_usage.
func ClientUsageTotal(db *gorm.DB, clientID uint) (model.ClientUsage, error) {
	if db == nil {
		db = database.GetDB()
	}
	var row model.ClientUsage
	err := db.Where("client_id = ?", clientID).First(&row).Error
	return row, err
}
