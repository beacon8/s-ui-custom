package model

// Traffic checkpoint statuses. A retired instance keeps its row and confirmed
// high watermark so late/replayed batches from that instance remain provably
// stale and are refused instead of resurrecting into a new installation.
const (
	TrafficCheckpointActive  = "active"
	TrafficCheckpointRetired = "retired"
)

// TrafficCheckpoint is the per-instance settlement high watermark. There is at
// most one row per stable tracker instance and it is updated in place after
// each confirmed contiguous batch, so a 10-second settlement cadence never
// appends a new row.
//
// LastBatchID/LastDigest identify the last batch that committed atomically
// together with the user usage and history rows. They let a retry prove that a
// batch with the same (Instance, ID, payload digest) already committed even
// after a lost acknowledgement, while a same-ID/different-digest replay or a
// skipped ID is rejected.
//
// This model is intentionally NOT registered in database/schema.go yet: the
// data branch owns adding it to the production schema, backup layout and
// upgrade path. Tests may AutoMigrate this single table in isolated temporary
// databases only; business transactions must never create it implicitly.
type TrafficCheckpoint struct {
	Id          uint   `json:"id" gorm:"primaryKey;autoIncrement"`
	Instance    string `json:"instance" gorm:"type:varchar(128);not null;uniqueIndex:idx_traffic_checkpoints_instance"`
	LastBatchID uint64 `json:"lastBatchId" gorm:"column:last_batch_id;not null;default:0"`
	LastDigest  string `json:"lastDigest" gorm:"column:last_digest;type:varchar(64);not null;default:''"`
	Status      string `json:"status" gorm:"type:varchar(16);not null;default:'active';check:chk_traffic_checkpoint_status,status = 'active' OR status = 'retired'"`
	UpdatedAt   int64  `json:"updatedAt" gorm:"column:updated_at;not null;default:0;check:chk_traffic_checkpoint_watermark,(last_batch_id = 0 AND last_digest = '') OR (last_batch_id > 0 AND length(last_digest) = 64)"`
}

func (TrafficCheckpoint) TableName() string { return "traffic_checkpoints" }
