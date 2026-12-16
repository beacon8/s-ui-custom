package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

const (
	clientSessionDefaultLimit = 50
	clientSessionMaxLimit     = 100
	clientSessionCursorVer    = 1
	clientSessionCursorMaxLen = 512
	clientSessionCursorRawMax = 384
)

// ClientSessionItem is the safe read-only SessionInfo display shape for the
// stable-id session page. Raw route rule text, config, credentials, tokens,
// auth generations and internal pointers are deliberately absent.
type ClientSessionItem struct {
	ID          string `json:"id"`
	ClientID    uint64 `json:"clientId"`
	SessionRef  string `json:"sessionRef"`
	Inbound     string `json:"inbound,omitempty"`
	User        string `json:"user,omitempty"`
	Outbound    string `json:"outbound,omitempty"`
	Network     string `json:"network,omitempty"`
	Source      string `json:"source,omitempty"`
	Client      string `json:"client,omitempty"`
	Destination string `json:"destination,omitempty"`
	Domain      string `json:"domain,omitempty"`
	CreatedAt   int64  `json:"createdAt"`
	Upload      int64  `json:"up"`
	Download    int64  `json:"down"`
}

type ClientSessionPageResponse struct {
	ClientID   uint64              `json:"clientId"`
	Items      []ClientSessionItem `json:"items"`
	Total      int                 `json:"total"`
	NextCursor string              `json:"nextCursor"`
	SampledAt  int64               `json:"sampledAt"`
}

type clientSessionCursorPayload struct {
	Version  int    `json:"v"`
	ClientID uint64 `json:"c"`
	Instance string `json:"i"`
	Anchor   uint64 `json:"a"`
}

func encodeClientSessionCursor(clientID uint64, instance string, anchor uint64) string {
	raw, err := json.Marshal(clientSessionCursorPayload{
		Version:  clientSessionCursorVer,
		ClientID: clientID,
		Instance: instance,
		Anchor:   anchor,
	})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeClientSessionCursor(cursor string, wantClientID uint64) (string, uint64, *ClientResourceError) {
	invalid := func() (string, uint64, *ClientResourceError) {
		return "", 0, clientFieldErr("INVALID_CURSOR", "cursor", "cursor is not valid; restart from the first page")
	}
	if cursor == "" {
		return "", 0, nil
	}
	if len(cursor) > clientSessionCursorMaxLen {
		return invalid()
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || len(raw) == 0 || len(raw) > clientSessionCursorRawMax {
		return invalid()
	}
	if base64.RawURLEncoding.EncodeToString(raw) != cursor {
		return invalid()
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var payload clientSessionCursorPayload
	if err := dec.Decode(&payload); err != nil {
		return invalid()
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return invalid()
	}
	if payload.Version != clientSessionCursorVer || payload.ClientID != wantClientID || payload.Instance == "" || payload.Anchor == 0 {
		return invalid()
	}
	return payload.Instance, payload.Anchor, nil
}

// ClientSessionPage returns one bounded read-only page of one stable client
// id's live routed sessions. It re-authorizes against the current DB row and
// immutable authorization snapshot, verifies the same Core/Box/tracker before
// and after the single tracker lock read, rejects unmanaged same-name
// ambiguity, and binds continuation cursors to clientId + tracker instance +
// last anchor session id.
func (s *ClientResourceService) ClientSessionPage(clientID uint, cursor string, limit int) (*ClientSessionPageResponse, *ClientResourceError) {
	if clientID == 0 {
		return nil, clientErr("INVALID_ID", "id must be a positive integer")
	}
	if limit == 0 {
		limit = clientSessionDefaultLimit
	}
	if limit < 1 || limit > clientSessionMaxLimit {
		return nil, clientFieldErr("INVALID_PAGINATION", "limit", "limit must be between 1 and 100")
	}
	expectedInstance, beforeID, ce := decodeClientSessionCursor(cursor, uint64(clientID))
	if ce != nil {
		return nil, ce
	}
	db := database.GetDB()
	var current struct {
		Id   uint
		Name string
	}
	if err := db.Model(&model.Client{}).Select("id", "name").Where("id = ?", clientID).Take(&current).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, clientErr("CLIENT_NOT_FOUND", "client does not exist")
		}
		return nil, clientDBError("session client", err)
	}
	unavailable := func() (*ClientSessionPageResponse, *ClientResourceError) {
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
	page := view.tracker.ClientSessionsStrict(uint64(clientID), beforeID, expectedInstance, limit, current.Name)
	if !view.stillValid() || page.ClientID != uint64(clientID) || page.Instance == "" {
		return unavailable()
	}
	if !page.InstanceMatched || !page.AnchorValid {
		return nil, clientFieldErr("INVALID_CURSOR", "cursor", "cursor is not valid or expired; restart from the first page")
	}
	if page.Ambiguous {
		return unavailable()
	}
	items := make([]ClientSessionItem, 0, len(page.Sessions))
	for _, info := range page.Sessions {
		if info.ClientID != uint64(clientID) {
			return unavailable()
		}
		sessionID, err := strconv.ParseUint(info.ID, 10, 64)
		if err != nil || sessionID == 0 || strconv.FormatUint(sessionID, 10) != info.ID {
			return unavailable()
		}
		sessionRef := encodeClientSessionRef(page.Instance, uint64(clientID), sessionID)
		if len(sessionRef) < 1 || len(sessionRef) > clientSessionRefMaxLen {
			return unavailable()
		}
		items = append(items, ClientSessionItem{
			ID:          info.ID,
			ClientID:    uint64(clientID),
			SessionRef:  sessionRef,
			Inbound:     safeClientSessionString(info.Inbound, 256),
			User:        safeClientSessionString(info.User, 256),
			Outbound:    safeClientSessionString(info.Outbound, 256),
			Network:     safeClientSessionString(info.Network, 32),
			Source:      safeClientSessionString(info.Source, 256),
			Client:      safeClientSessionString(info.Client, 256),
			Destination: safeClientSessionString(info.Destination, 512),
			Domain:      safeClientSessionString(info.Domain, 512),
			CreatedAt:   info.CreatedAt,
			Upload:      info.Upload,
			Download:    info.Download,
		})
	}
	nextCursor := ""
	if page.NextAnchor != 0 {
		nextCursor = encodeClientSessionCursor(uint64(clientID), page.Instance, page.NextAnchor)
		if nextCursor == "" {
			return unavailable()
		}
	}
	return &ClientSessionPageResponse{
		ClientID:   uint64(clientID),
		Items:      items,
		Total:      page.Total,
		NextCursor: nextCursor,
		SampledAt:  page.SampledAt,
	}, nil
}

// safeClientSessionString keeps display fields bounded strings; core fields
// are already typed strings, this guard rejects control bytes and absurd
// lengths without ever turning arbitrary objects/config into response data.
func safeClientSessionString(v string, max int) string {
	if len(v) > max {
		v = v[:max]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, v)
}
