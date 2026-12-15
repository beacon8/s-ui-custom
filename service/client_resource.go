package service

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

// ClientResourceError is the stable, redacted business error returned as
// obj alongside success=false. Internal SQL, credentials and full config never
// travel in Message.
type ClientResourceError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Field   string `json:"field,omitempty"`
	ID      uint   `json:"id,omitempty"`
	IDs     []uint `json:"ids,omitempty"`
	Details any    `json:"details,omitempty"`
}

func (e *ClientResourceError) Error() string { return e.Message }

func clientErr(code, msg string) *ClientResourceError {
	return &ClientResourceError{Code: code, Message: msg}
}

func clientFieldErr(code, field, msg string) *ClientResourceError {
	return &ClientResourceError{Code: code, Message: msg, Field: field}
}

// clientDBError logs the internal error without request secrets and returns a
// generic error to the caller.
func clientDBError(op string, err error) *ClientResourceError {
	if err != nil {
		logger.Error("client resource ", op, " failed: ", err)
	}
	return clientErr("DB_ERROR", "database operation failed; no changes were committed")
}

func asClientError(err error) *ClientResourceError {
	if err == nil {
		return nil
	}
	var ce *ClientResourceError
	if errors.As(err, &ce) {
		return ce
	}
	var cePtr *ClientResourceError
	if errors.As(err, &cePtr) && cePtr != nil {
		return cePtr
	}
	return nil
}

// clientResourceActor resolves the authenticated username to the stable user
// row id used for idempotency ownership and frozen selections. It never takes
// an actor from the request body.
func clientResourceActor(db *gorm.DB, username string) (uint, string, *ClientResourceError) {
	username = strings.TrimSpace(username)
	if username == "" {
		return 0, "", clientErr("UNAUTHORIZED", "authentication is required")
	}
	if db == nil {
		db = database.GetDB()
	}
	var user model.User
	if err := db.Select("id", "username").Where("username = ?", username).First(&user).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, "", clientErr("UNAUTHORIZED", "authenticated user no longer exists")
		}
		return 0, "", clientDBError("resolve actor", err)
	}
	return user.Id, username, nil
}

func parsePositiveUint(raw string) (uint, *ClientResourceError) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.HasPrefix(raw, "+") || strings.HasPrefix(raw, "-") {
		return 0, clientErr("INVALID_ID", "id must be a positive integer")
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return 0, clientErr("INVALID_ID", "id must be a positive integer")
		}
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || v == 0 || uint64(uint(v)) != v {
		return 0, clientErr("INVALID_ID", "id must be a positive integer")
	}
	return uint(v), nil
}

func encodeAuditObj(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return raw
}

func safeFieldName(field string) string {
	if len(field) > 64 {
		return field[:64]
	}
	return field
}

// Note: helper guards against accidentally returning a nil error as success.
func clientCommonError(msg string) error {
	return common.NewError(msg)
}
