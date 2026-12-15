package model

// ClientIdempotency records one committed client-resource write for a stable
// administrator id and an Idempotency-Key. It is written in the same
// transaction as the business change and its audit row, so a retry after a
// lost response can only ever refer to data that actually committed.
//
// Result holds a redacted, minimal JSON response body: no credentials, no
// full client config and no subscription links. RequestHash covers the
// action, object, original target and parameters so reusing the same key with
// a different request is rejected.
type ClientIdempotency struct {
	Id          uint   `json:"id" gorm:"primaryKey;autoIncrement"`
	ActorId     uint   `json:"actorId" gorm:"not null;uniqueIndex:idx_client_idempotency_actor_key,priority:1"`
	IdemKey     string `json:"idemKey" gorm:"not null;uniqueIndex:idx_client_idempotency_actor_key,priority:2"`
	RequestHash string `json:"requestHash" gorm:"not null"`
	Kind        string `json:"kind" gorm:"not null"`
	Result      string `json:"result" gorm:"type:text;not null"`
	CreatedAt   int64  `json:"createdAt" gorm:"not null;default:0"`
}

func (ClientIdempotency) TableName() string { return "client_idempotencies" }
