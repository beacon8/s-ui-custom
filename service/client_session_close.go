package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strconv"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

const (
	clientSessionRefVersion = 1
	clientSessionRefMaxLen  = 512
	clientSessionRefRawMax  = 384
)

// ClientSessionCloseResult is the stable response for one exact session close.
type ClientSessionCloseResult struct {
	ClientID uint64 `json:"clientId"`
	ID       string `json:"id"`
	Closed   bool   `json:"closed"`
}

type clientSessionRefPayload struct {
	Version  int    `json:"v"`
	ClientID uint64 `json:"c"`
	Instance string `json:"i"`
	Session  uint64 `json:"s"`
}

func encodeClientSessionRef(instance string, clientID, sessionID uint64) string {
	raw, err := json.Marshal(clientSessionRefPayload{
		Version:  clientSessionRefVersion,
		ClientID: clientID,
		Instance: instance,
		Session:  sessionID,
	})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeClientSessionRef(raw string, wantClientID, wantSessionID uint64) (string, *ClientResourceError) {
	stale := func() (string, *ClientResourceError) {
		return "", clientErr("SESSION_STALE", "session is stale; refresh the session list")
	}
	if raw == "" || len(raw) > clientSessionRefMaxLen {
		return stale()
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(decoded) == 0 || len(decoded) > clientSessionRefRawMax {
		return stale()
	}
	if base64.RawURLEncoding.EncodeToString(decoded) != raw {
		return stale()
	}
	dec := json.NewDecoder(bytes.NewReader(decoded))
	dec.DisallowUnknownFields()
	var payload clientSessionRefPayload
	if err := dec.Decode(&payload); err != nil {
		return stale()
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return stale()
	}
	if payload.Version != clientSessionRefVersion || payload.ClientID != wantClientID || payload.Instance == "" || payload.Session != wantSessionID {
		return stale()
	}
	return payload.Instance, nil
}

func parseCanonicalSessionID(raw string) (uint64, *ClientResourceError) {
	invalid := func() (uint64, *ClientResourceError) {
		return 0, clientFieldErr("INVALID_ID", "sessionId", "sessionId must be a canonical positive decimal integer")
	}
	if raw == "" || len(raw) > 20 || raw[0] == '0' {
		return invalid()
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return invalid()
		}
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || v == 0 || strconv.FormatUint(v, 10) != raw {
		return invalid()
	}
	return v, nil
}

// CloseClientSession closes one exact routed connection by stable client id,
// canonical session id and an opaque sessionRef bound to the same tracker
// instance/client/session. It never falls back to a name or global session id,
// re-authorizes the current DB row/identity snapshot and performs the
// check-and-remove atomically in the tracker lock; the slow closer runs
// outside that lock. Removed-but-close-failed is reported separately from a
// stale/missing target.
func (s *ClientResourceService) CloseClientSession(clientID uint, sessionIDRaw string, sessionRef string, actor string) (*ClientSessionCloseResult, *ClientResourceError) {
	if clientID == 0 {
		return nil, clientErr("INVALID_ID", "id must be a positive integer")
	}
	sessionID, ce := parseCanonicalSessionID(sessionIDRaw)
	if ce != nil {
		return nil, ce
	}
	db := database.GetDB()
	_, canonicalActor, ce := clientResourceActor(db, actor)
	if ce != nil {
		return nil, ce
	}
	var current struct {
		Id   uint
		Name string
	}
	if err := db.Model(&model.Client{}).Select("id", "name").Where("id = ?", clientID).Take(&current).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, clientErr("CLIENT_NOT_FOUND", "client does not exist")
		}
		return nil, clientDBError("session close client", err)
	}
	unavailable := func() (*ClientSessionCloseResult, *ClientResourceError) {
		return nil, clientErr("DEPENDENCY_UNAVAILABLE", "the stable client session index is not available; retry after core and authorization are stable")
	}
	view, ok := acquireClientRuntimeIdentityView()
	if !ok || !view.stillValid() {
		return unavailable()
	}
	authorizedID, ok := view.snapshot.Lookup(current.Name)
	if !ok || authorizedID != uint64(clientID) {
		return unavailable()
	}
	expectedInstance, ce := decodeClientSessionRef(sessionRef, uint64(clientID), sessionID)
	if ce != nil {
		return nil, ce
	}
	if !view.stillValid() {
		return unavailable()
	}
	outcome := view.tracker.CloseClientSessionStrict(uint64(clientID), sessionID, expectedInstance, current.Name)
	if outcome.Ambiguous {
		return unavailable()
	}
	if !outcome.InstanceMatched || !outcome.Removed {
		return nil, clientErr("SESSION_STALE", "session is stale; refresh the session list")
	}
	if outcome.CloseErr != nil {
		return nil, clientErr("INTERNAL", "session was removed from the active index but closing the connection failed; refresh the session list")
	}
	if err := insertClientAudit(db, canonicalActor, "closeSession", map[string]any{
		"id":        clientID,
		"name":      current.Name,
		"fields":    []string{"sessionId"},
		"sessionId": sessionIDRaw,
	}); err != nil {
		return nil, clientDBError("session close audit", err)
	}
	return &ClientSessionCloseResult{
		ClientID: uint64(clientID),
		ID:       sessionIDRaw,
		Closed:   true,
	}, nil
}
