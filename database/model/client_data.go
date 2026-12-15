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
