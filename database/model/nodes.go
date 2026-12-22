package model

const (
	NodeConnectAgent = "agent"
	NodeConnectPull  = "pull"

	NodeCapabilityPanel   = "panel"
	NodeCapabilityMonitor = "monitor"
	NodeCapabilityRelay   = "relay"
)

// ManagedNode represents a remote server registered with the hub panel.
// All column types are intentionally limited to uint/int/int64/string/bool so
// the table stays compatible with SQLite, PostgreSQL, and .suibak restore.
type ManagedNode struct {
	Id              uint   `json:"id" gorm:"primaryKey;autoIncrement"`
	NodeKey         string `json:"nodeKey" gorm:"uniqueIndex;size:64;not null"`
	Name            string `json:"name" gorm:"uniqueIndex;size:128;not null"`
	GroupName       string `json:"groupName" gorm:"index;size:64"`
	Region          string `json:"region" gorm:"size:64"`
	ConnectMode     string `json:"connectMode" gorm:"size:16;not null"` // "agent" | "pull"
	Capability      string `json:"capability" gorm:"size:16;not null"`  // "panel" | "monitor" | "relay"
	SecretHash      string `json:"-" gorm:"size:128"`                   // agent mode: hex(sha256(rawSecret))
	ApiUrl          string `json:"apiUrl" gorm:"size:512"`              // pull mode: e.g. https://1.2.3.4:2095/app/apiv2
	ApiToken        string `json:"-" gorm:"size:256"`                   // pull mode: child panel API token (never exposed)
	SkipTlsVerify   bool   `json:"skipTlsVerify"`                       // pull mode: skip TLS cert verification
	DisplayEgressIp string `json:"displayEgressIp" gorm:"size:128"`     // optional manual egress IP override
	Remark          string `json:"remark" gorm:"size:512"`
	SortOrder       int    `json:"sortOrder" gorm:"default:0"`
	Enabled         bool   `json:"enabled" gorm:"default:true"`
	CreatedAt       int64  `json:"createdAt"`
	UpdatedAt       int64  `json:"updatedAt"`
	LastSeenAt      int64  `json:"lastSeenAt"`
}
