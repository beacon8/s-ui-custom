package model

import "encoding/json"

type Setting struct {
	Id    uint   `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Key   string `json:"key" form:"key"`
	Value string `json:"value" form:"value"`
}

type Tls struct {
	Id     uint            `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Name   string          `json:"name" form:"name"`
	Server json.RawMessage `json:"server" form:"server"`
	Client json.RawMessage `json:"client" form:"client"`
}

type User struct {
	Id         uint   `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Username   string `json:"username" form:"username"`
	Password   string `json:"password" form:"password"`
	LastLogins string `json:"lastLogin"`
}

type Client struct {
	Id     uint `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Enable bool `json:"enable" form:"enable"`
	// Name is the join key on every hot path: the stats job and every
	// subscription fetch resolve a client by it. Uniqueness stays in
	// ClientService.validateClientName -- a unique index would need existing
	// duplicates renamed, and a name is the subscription ID, so renaming one
	// breaks that user's link.
	Name     string          `json:"name" form:"name" gorm:"index"`
	Config   json.RawMessage `json:"config,omitempty" form:"config"`
	Inbounds json.RawMessage `json:"inbounds" form:"inbounds"`
	Links    json.RawMessage `json:"links,omitempty" form:"links"`
	Volume   int64           `json:"volume" form:"volume"`
	Expiry   int64           `json:"expiry" form:"expiry"`
	Down     int64           `json:"down" form:"down"`
	Up       int64           `json:"up" form:"up"`
	Desc     string          `json:"desc" form:"desc"`
	Group    string          `json:"group" form:"group"`
	Remark   string          `json:"remark" form:"remark"`

	// Timestamps (unix seconds): creation time and last time the client had traffic
	CreatedAt int64 `json:"createdAt" form:"createdAt" gorm:"default:0;not null"`
	OnlineAt  int64 `json:"onlineAt" form:"onlineAt" gorm:"default:0;not null"`

	// Delay start and periodic reset
	DelayStart bool  `json:"delayStart" form:"delayStart" gorm:"default:false;not null"`
	AutoReset  bool  `json:"autoReset" form:"autoReset" gorm:"default:false;not null"`
	ResetDays  int   `json:"resetDays" form:"resetDays" gorm:"default:0;not null"`
	NextReset  int64 `json:"nextReset" form:"nextReset" gorm:"default:0;not null"`
	TotalUp    int64 `json:"totalUp" form:"totalUp" gorm:"default:0;not null"`
	TotalDown  int64 `json:"totalDown" form:"totalDown" gorm:"default:0;not null"`

	// Connection limit (0 = unlimited)
	MaxConns int `json:"maxConns" form:"maxConns" gorm:"default:0;not null"`

	// IP limit: number of distinct client IPs this user may use at once
	// (0 = unlimited). IPv6 addresses are grouped by prefix, not per address.
	IPLimit int `json:"ipLimit" form:"ipLimit" gorm:"default:0;not null"`

	// Per-client bandwidth limits in Mbps (0 = unlimited)
	UpMbps   int `json:"upMbps" form:"upMbps" gorm:"default:0;not null"`
	DownMbps int `json:"downMbps" form:"downMbps" gorm:"default:0;not null"`

	// UUID is the common credential shared by the eight protocols listed in
	// util.SharedCredentialProtocols. Empty means the client predates the
	// unified credential and keeps its per-protocol values untouched.
	UUID string `json:"uuid" form:"uuid" gorm:"default:'';not null"`

	// Dynamic download limit: when the account's aggregate download speed
	// stays above the trigger threshold for the trigger window, the download
	// cap is temporarily lowered to DynamicDownLimitMbps. All four parameters
	// are stored with the client; only the enabled flag and the trigger state
	// decide whether they apply.
	DynamicDownEnabled        bool `json:"dynamicDownEnabled" form:"dynamicDownEnabled" gorm:"default:false;not null"`
	DynamicDownThresholdMbps  int  `json:"dynamicDownThresholdMbps" form:"dynamicDownThresholdMbps" gorm:"default:0;not null"`
	DynamicDownTriggerSeconds int  `json:"dynamicDownTriggerSeconds" form:"dynamicDownTriggerSeconds" gorm:"default:0;not null"`
	DynamicDownLimitMbps      int  `json:"dynamicDownLimitMbps" form:"dynamicDownLimitMbps" gorm:"default:0;not null"`
	DynamicDownLimitSeconds   int  `json:"dynamicDownLimitSeconds" form:"dynamicDownLimitSeconds" gorm:"default:0;not null"`

	// Runtime-only view for the client list. It is never persisted: the
	// temporary cap and its deadline live in the panel process and are
	// recomputed on every request.
	DynamicDownActive    bool  `json:"dynamicDownActive" gorm:"-"`
	DynamicDownRemaining int64 `json:"dynamicDownRemaining" gorm:"-"`
	EffectiveDownMbps    int   `json:"effectiveDownMbps" gorm:"-"`
}

type Stats struct {
	Id uint64 `json:"id" gorm:"primaryKey;autoIncrement"`
	// date_time sits third in idx_stats_bucket, so that index cannot serve the
	// retention purge, which filters on date_time alone.
	DateTime  int64  `json:"dateTime" gorm:"uniqueIndex:idx_stats_bucket,priority:3;index:idx_stats_date_time"`
	Resource  string `json:"resource" gorm:"uniqueIndex:idx_stats_bucket,priority:1"`
	Tag       string `json:"tag" gorm:"uniqueIndex:idx_stats_bucket,priority:2"`
	Direction bool   `json:"direction" gorm:"uniqueIndex:idx_stats_bucket,priority:4"`
	Traffic   int64  `json:"traffic"`
}

type Changes struct {
	Id       uint64          `json:"id" gorm:"primaryKey;autoIncrement"`
	DateTime int64           `json:"dateTime"`
	Actor    string          `json:"actor"`
	Key      string          `json:"key"`
	Action   string          `json:"action"`
	Obj      json.RawMessage `json:"obj"`
}

type Tokens struct {
	Id     uint   `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Desc   string `json:"desc" form:"desc"`
	Token  string `json:"token" form:"token"`
	Expiry int64  `json:"expiry" form:"expiry"`
	UserId uint   `json:"userId" form:"userId"`
	User   *User  `json:"user" gorm:"foreignKey:UserId;references:Id"`
}
