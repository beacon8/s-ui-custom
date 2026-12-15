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
