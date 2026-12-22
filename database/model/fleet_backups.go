package model

const (
	NodeRolePrimary   = "primary"
	NodeRoleSecondary = "secondary"
	NodeRoleExternal  = "external"

	FleetTargetLocal      = "local"
	FleetTargetExternal   = "external"
	FleetTargetAll        = "*"
	FleetTriggerManual    = "manual"
	FleetTriggerScheduled = "scheduled"
	FleetTriggerUpload    = "upload"

	FleetActionBackup  = "backup"
	FleetActionRestore = "restore"

	FleetStatusRunning = "running"
	FleetStatusSuccess = "success"
	FleetStatusPartial = "partial"
	FleetStatusFailed  = "failed"
	FleetStatusSkipped = "skipped"

	FleetScheduleDaily    = "daily"
	FleetScheduleWeekly   = "weekly"
	FleetScheduleInterval = "interval"
)

// FleetBackupPlan defines a centralized scheduled backup job stored on the primary hub.
// Column types are limited to uint/int/int64/string/bool for .suibak & dual-DB compatibility.
type FleetBackupPlan struct {
	Id             uint   `json:"id" gorm:"primaryKey;autoIncrement"`
	Name           string `json:"name" gorm:"uniqueIndex;size:128;not null"`
	Enabled        bool   `json:"enabled" gorm:"default:true"`
	TargetsJson    string `json:"targetsJson" gorm:"type:text;not null"` // JSON array e.g. ["local","node:1"]
	ScheduleType   string `json:"scheduleType" gorm:"size:16;not null"`  // daily | weekly | interval
	TimeOfDay      string `json:"timeOfDay" gorm:"size:8"`               // HH:MM (daily/weekly)
	Weekday        int    `json:"weekday"`                               // 0(Sun)..6(Sat) (weekly)
	IntervalHours  int    `json:"intervalHours"`                         // 1..168 (interval)
	Timezone       string `json:"timezone" gorm:"size:64"`               // IANA tz
	Retention      int    `json:"retention" gorm:"default:7"`            // per-target scheduled copies (1..100)
	IncludeHistory bool   `json:"includeHistory" gorm:"default:false"`
	LastRunAt      int64  `json:"lastRunAt"`
	LastStatus     string `json:"lastStatus" gorm:"size:16"` // "" | success | partial | failed
	LastError      string `json:"lastError" gorm:"size:512"`
	NextRunAt      int64  `json:"nextRunAt"`
	CreatedAt      int64  `json:"createdAt"`
	UpdatedAt      int64  `json:"updatedAt"`
}

// FleetBackup records metadata for a verified .suibak archive stored on the primary hub.
type FleetBackup struct {
	Id             uint   `json:"id" gorm:"primaryKey;autoIncrement"`
	BackupUid      string `json:"backupUid" gorm:"uniqueIndex;size:64;not null"`
	TargetKey      string `json:"targetKey" gorm:"index;size:64;not null"` // "local" | "node:<id>"
	TargetRole     string `json:"targetRole" gorm:"size:16;not null"`      // "primary" | "secondary"
	TargetName     string `json:"targetName" gorm:"size:128;not null"`
	NodeId         uint   `json:"nodeId" gorm:"index"`                   // primary=0, secondary=managed_nodes.id
	PlanId         uint   `json:"planId" gorm:"index"`                   // manual=0
	Trigger        string `json:"trigger" gorm:"index;size:16;not null"` // manual | scheduled
	FileName       string `json:"fileName" gorm:"size:256;not null"`     // safe relative name under fleet-backups
	SizeBytes      int64  `json:"sizeBytes"`
	PayloadSha256  string `json:"payloadSha256" gorm:"size:128"`
	DbType         string `json:"dbType" gorm:"size:32"`
	SchemaVersion  string `json:"schemaVersion" gorm:"size:64"`
	SchemaLayout   string `json:"schemaLayout" gorm:"size:64"`
	IncludeHistory bool   `json:"includeHistory"`
	TablesSummary  string `json:"tablesSummary" gorm:"type:text"` // JSON: [{name,rows}]
	Remark         string `json:"remark" gorm:"size:512"`
	Locked         bool   `json:"locked" gorm:"default:false;index"` // protected from delete & rotation
	CreatedAt      int64  `json:"createdAt" gorm:"index"`
}

// FleetBackupLog stores execution logs for centralized backups and restores.
type FleetBackupLog struct {
	Id          uint   `json:"id" gorm:"primaryKey;autoIncrement"`
	RunId       string `json:"runId" gorm:"index;size:64;not null"`
	Action      string `json:"action" gorm:"index;size:16;not null"`  // backup | restore
	Trigger     string `json:"trigger" gorm:"index;size:16;not null"` // manual | scheduled
	PlanId      uint   `json:"planId" gorm:"index"`
	PlanName    string `json:"planName" gorm:"size:128"`
	TargetKey   string `json:"targetKey" gorm:"index;size:64;not null"`
	TargetRole  string `json:"targetRole" gorm:"size:16;not null"`
	TargetName  string `json:"targetName" gorm:"size:128;not null"`
	NodeId      uint   `json:"nodeId" gorm:"index"`
	BackupId    uint   `json:"backupId"`
	Status      string `json:"status" gorm:"index;size:16;not null"` // running | success | failed | skipped
	SizeBytes   int64  `json:"sizeBytes"`
	DurationMs  int64  `json:"durationMs"`
	Message     string `json:"message" gorm:"size:512"`
	ErrorDetail string `json:"errorDetail" gorm:"size:1024"`
	Actor       string `json:"actor" gorm:"size:128"`
	StartedAt   int64  `json:"startedAt" gorm:"index"`
	FinishedAt  int64  `json:"finishedAt"`
}
