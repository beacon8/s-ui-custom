package model

// ClientInbound is the ordered membership between a client and an inbound.
// The old clients.inbounds JSON array is kept only as a legacy import/upgrade
// source; online reads and writes use this table.
type ClientInbound struct {
	ClientId  uint `json:"clientId" gorm:"column:client_id;primaryKey;autoIncrement:false;index:idx_client_inbounds_inbound_client,priority:2"`
	InboundId uint `json:"inboundId" gorm:"column:inbound_id;primaryKey;autoIncrement:false;index:idx_client_inbounds_inbound_client,priority:1"`
	Position  int  `json:"position" gorm:"not null;default:0"`
}

func (ClientInbound) TableName() string { return "client_inbounds" }

// ClientEgressBinding binds a managed client to one exclusive managed
// outbound. Both sides are stable primary keys; tag/server strings are never
// used as the binding identity. Not every historical client has a binding.
type ClientEgressBinding struct {
	ClientId   uint  `json:"clientId" gorm:"column:client_id;primaryKey;autoIncrement:false"`
	OutboundId uint  `json:"outboundId" gorm:"column:outbound_id;not null;uniqueIndex:idx_client_egress_bindings_outbound"`
	CreatedAt  int64 `json:"createdAt" gorm:"default:0;not null"`
}

func (ClientEgressBinding) TableName() string { return "client_egress_bindings" }

// ClientUsage is the authoritative per-client traffic record, keyed by the
// stable client id. TotalUp/TotalDown are lifetime 64-bit counters; BaseUp/
// BaseDown are the baselines at the start of the current quota period, so the
// current-period usage is Total-Base. The legacy clients.up/down/total_up/
// total_down columns are never updated by online accounting.
type ClientUsage struct {
	ClientId  uint  `json:"clientId" gorm:"column:client_id;primaryKey;autoIncrement:false"`
	TotalUp   int64 `json:"totalUp" gorm:"column:total_up;not null;default:0"`
	TotalDown int64 `json:"totalDown" gorm:"column:total_down;not null;default:0"`
	BaseUp    int64 `json:"baseUp" gorm:"column:base_up;not null;default:0"`
	BaseDown  int64 `json:"baseDown" gorm:"column:base_down;not null;default:0"`
	OnlineAt  int64 `json:"onlineAt" gorm:"column:online_at;not null;default:0"`
	Cycle     int64 `json:"cycle" gorm:"column:cycle;not null;default:0"`
}

func (ClientUsage) TableName() string { return "client_usage" }
