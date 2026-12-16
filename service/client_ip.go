package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/netip"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

const (
	clientIPDefaultLimit = 50
	clientIPMaxLimit     = 100
	clientIPCursorVer    = 1
	clientIPCursorMaxLen = 512
	clientIPCursorRawMax = 384
)

type ClientIPItem struct {
	IP       string `json:"ip"`
	Sessions int    `json:"sessions"`
	Since    int64  `json:"since"`
}

type ClientIPPageResponse struct {
	ClientID   uint64         `json:"clientId"`
	Count      int            `json:"count"`
	Limit      int            `json:"limit"`
	IPs        []ClientIPItem `json:"ips"`
	NextCursor string         `json:"nextCursor"`
	SampledAt  int64          `json:"sampledAt"`
}

type clientIPCursorPayload struct {
	Version  int    `json:"v"`
	ClientID uint64 `json:"c"`
	Instance string `json:"i"`
	Anchor   string `json:"a"`
	Order    uint64 `json:"o"`
}

func encodeClientIPCursor(clientID uint64, instance, anchor string, anchorOrder uint64) string {
	raw, err := json.Marshal(clientIPCursorPayload{
		Version:  clientIPCursorVer,
		ClientID: clientID,
		Instance: instance,
		Anchor:   anchor,
		Order:    anchorOrder,
	})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeClientIPCursor(cursor string, wantClientID uint64) (string, string, uint64, *ClientResourceError) {
	invalid := func() (string, string, uint64, *ClientResourceError) {
		return "", "", 0, clientFieldErr("INVALID_CURSOR", "cursor", "cursor is not valid; restart from the first page")
	}
	if cursor == "" {
		return "", "", 0, nil
	}
	if len(cursor) > clientIPCursorMaxLen {
		return invalid()
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || len(raw) == 0 || len(raw) > clientIPCursorRawMax {
		return invalid()
	}
	if base64.RawURLEncoding.EncodeToString(raw) != cursor {
		return invalid()
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var payload clientIPCursorPayload
	if err := dec.Decode(&payload); err != nil {
		return invalid()
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return invalid()
	}
	if payload.Version != clientIPCursorVer || payload.ClientID != wantClientID || payload.Instance == "" || payload.Anchor == "" || payload.Order == 0 {
		return invalid()
	}
	prefix, err := netip.ParsePrefix(payload.Anchor)
	if err != nil || prefix.String() != payload.Anchor {
		return invalid()
	}
	return payload.Instance, payload.Anchor, payload.Order, nil
}

// ClientIPPage returns one bounded page of active distinct source prefixes for
// one stable client id from the tracker's clientIPs index. It re-authorizes the
// current DB row and immutable authorization snapshot, rejects same-name
// unmanaged ambiguity, binds continuation cursors to clientId + tracker
// instance + anchor IP incarnation, and never scans other clients or sessions
// or consumes accounting counters.
func (s *ClientResourceService) ClientIPPage(clientID uint, cursor string, limit int) (*ClientIPPageResponse, *ClientResourceError) {
	if clientID == 0 {
		return nil, clientErr("INVALID_ID", "id must be a positive integer")
	}
	if limit == 0 {
		limit = clientIPDefaultLimit
	}
	if limit < 1 || limit > clientIPMaxLimit {
		return nil, clientFieldErr("INVALID_PAGINATION", "limit", "limit must be between 1 and 100")
	}
	expectedInstance, anchorPrefix, anchorOrder, ce := decodeClientIPCursor(cursor, uint64(clientID))
	if ce != nil {
		return nil, ce
	}
	db := database.GetDB()
	var current struct {
		Id      uint
		Name    string
		IPLimit int
	}
	if err := db.Model(&model.Client{}).Select("id", "name", "ip_limit").Where("id = ?", clientID).Take(&current).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, clientErr("CLIENT_NOT_FOUND", "client does not exist")
		}
		return nil, clientDBError("client ip client", err)
	}
	unavailable := func() (*ClientIPPageResponse, *ClientResourceError) {
		return nil, clientErr("DEPENDENCY_UNAVAILABLE", "the stable client IP index is not available; retry after core and authorization are stable")
	}
	view, ok := acquireClientRuntimeIdentityView()
	if !ok || !view.stillValid() {
		return unavailable()
	}
	authorizedID, ok := view.snapshot.Lookup(current.Name)
	if !ok || authorizedID != uint64(clientID) {
		return unavailable()
	}
	page := view.tracker.ClientIPsStrict(uint64(clientID), limit, expectedInstance, anchorPrefix, anchorOrder, current.Name)
	if !view.stillValid() || page.ClientID != uint64(clientID) || page.Instance == "" {
		return unavailable()
	}
	if !page.InstanceMatched || !page.AnchorValid {
		return nil, clientFieldErr("INVALID_CURSOR", "cursor", "cursor is not valid or expired; restart from the first page")
	}
	if page.Ambiguous {
		return unavailable()
	}
	items := make([]ClientIPItem, 0, len(page.Entries))
	for _, entry := range page.Entries {
		items = append(items, ClientIPItem{
			IP:       entry.IP,
			Sessions: entry.Sessions,
			Since:    entry.Since,
		})
	}
	ipLimit := current.IPLimit
	if ipLimit < 0 {
		ipLimit = 0
	}
	nextCursor := ""
	if page.NextAnchor != "" {
		nextCursor = encodeClientIPCursor(uint64(clientID), page.Instance, page.NextAnchor, page.NextAnchorOrder)
		if nextCursor == "" || len(nextCursor) > clientIPCursorMaxLen {
			return unavailable()
		}
	}
	return &ClientIPPageResponse{
		ClientID:   uint64(clientID),
		Count:      page.Count,
		Limit:      ipLimit,
		IPs:        items,
		NextCursor: nextCursor,
		SampledAt:  page.SampledAt,
	}, nil
}
