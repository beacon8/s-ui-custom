package model

import "encoding/json"

// RelayPlan is an administrator-defined, reusable list of relay entries. It is
// deliberately independent from an inbound: one plan can be assigned to any
// number of subscription groups and any number of inbounds.
type RelayPlan struct {
	Id        uint            `json:"id" gorm:"primaryKey;autoIncrement"`
	Name      string          `json:"name" gorm:"uniqueIndex;not null"`
	Entries   json.RawMessage `json:"entries" form:"entries"`
	CreatedAt int64           `json:"createdAt" gorm:"default:0;not null"`
	UpdatedAt int64           `json:"updatedAt" gorm:"default:0;not null"`
}

// SubscriptionRelayBinding overrides one inbound's default relay entries for
// one subscription group. The pair is unique; removing the row restores the
// inbound default (inherit).
type SubscriptionRelayBinding struct {
	Id        uint  `json:"id" gorm:"primaryKey;autoIncrement"`
	GroupId   uint  `json:"groupId" gorm:"uniqueIndex:idx_subscription_relay_group_inbound;not null"`
	InboundId uint  `json:"inboundId" gorm:"uniqueIndex:idx_subscription_relay_group_inbound;not null;index"`
	PlanId    uint  `json:"planId" gorm:"not null;index"`
	CreatedAt int64 `json:"createdAt" gorm:"default:0;not null"`
	UpdatedAt int64 `json:"updatedAt" gorm:"default:0;not null"`
}
