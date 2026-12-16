package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"time"
)

// TagSessionItem is the display projection shared by the three exact-tag pages.
// Session references, authorization metadata, and route rule text are omitted.
type TagSessionItem struct {
	ID          string `json:"id"`
	Inbound     string `json:"inbound"`
	Outbound    string `json:"outbound"`
	User        string `json:"user"`
	Network     string `json:"network"`
	Source      string `json:"source"`
	Client      string `json:"client"`
	Destination string `json:"destination"`
	Domain      string `json:"domain"`
	CreatedAt   int64  `json:"createdAt"`
	Upload      int64  `json:"up"`
	Download    int64  `json:"down"`
}

type TagSessionPage struct {
	Items      []TagSessionItem `json:"items"`
	Total      int              `json:"total"`
	NextCursor string           `json:"nextCursor"`
	SampledAt  int64            `json:"sampledAt"`
}

const tagSessionCursorVersion = 1

type tagSessionCursor struct {
	Version  int    `json:"v"`
	Resource string `json:"r"`
	Tag      string `json:"t"`
	Instance string `json:"i"`
	Anchor   uint64 `json:"a"`
}

func invalidTagSessionCursor() *ClientResourceError {
	return clientFieldErr("INVALID_CURSOR", "cursor", "cursor is not valid or expired; restart from the first page")
}

func decodeTagSessionCursor(raw string, scope tagSessionCursor) (tagSessionCursor, *ClientResourceError) {
	if raw == "" {
		return scope, nil
	}
	if len(raw) > clientSessionCursorMaxLen {
		return scope, invalidTagSessionCursor()
	}
	body, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil || base64.RawURLEncoding.EncodeToString(body) != raw {
		return scope, invalidTagSessionCursor()
	}
	var decoded tagSessionCursor
	if json.Unmarshal(body, &decoded) != nil || decoded.Version != scope.Version ||
		decoded.Resource != scope.Resource || decoded.Tag != scope.Tag || decoded.Instance == "" || decoded.Anchor == 0 {
		return scope, invalidTagSessionCursor()
	}
	canonical, err := json.Marshal(decoded)
	if err != nil || !bytes.Equal(canonical, body) {
		return scope, invalidTagSessionCursor()
	}
	return decoded, nil
}

// TagSessionsPage reads a bounded snapshot under the active tracker's index.
// The cursor is a live continuation, so a removed anchor or replaced tracker
// invalidates it. Total refers to the current page's live snapshot.
func (s *StatsService) TagSessionsPage(resource, tag, cursor string, limit int) (*TagSessionPage, *ClientResourceError) {
	switch resource {
	case "inbound", "outbound", "endpoint":
	default:
		return nil, clientFieldErr("INVALID_RESOURCE", "resource", "resource must be inbound, outbound or endpoint")
	}
	if tag == "" {
		return nil, clientFieldErr("INVALID_TAG", "tag", "tag is required")
	}
	if limit == 0 {
		limit = clientSessionDefaultLimit
	}
	if limit < 1 || limit > clientSessionMaxLimit {
		return nil, clientFieldErr("INVALID_PAGINATION", "limit", "limit must be between 1 and 100")
	}
	// Hash the unmodified tag to keep cursors bounded independently of tag size.
	tagHash := sha256.Sum256([]byte(tag))
	pageCursor, ce := decodeTagSessionCursor(cursor, tagSessionCursor{
		Version: tagSessionCursorVersion, Resource: resource, Tag: base64.RawURLEncoding.EncodeToString(tagHash[:]),
	})
	if ce != nil {
		return nil, ce
	}
	empty := func() (*TagSessionPage, *ClientResourceError) {
		if cursor != "" {
			return nil, invalidTagSessionCursor()
		}
		return &TagSessionPage{Items: []TagSessionItem{}, SampledAt: time.Now().UnixMilli()}, nil
	}
	c := corePtr
	if c == nil || !c.IsRunning() {
		return empty()
	}
	box := c.GetInstance()
	if box == nil {
		return empty()
	}
	tracker := box.SessionTracker()
	if tracker == nil {
		return empty()
	}
	page := tracker.TagSessionsStrict(resource, tag, pageCursor.Anchor, pageCursor.Instance, limit)
	current := corePtr
	if current == nil || !current.IsRunning() {
		return empty()
	}
	if current != c || current.GetInstance() != box || box.SessionTracker() != tracker || page.Instance == "" {
		if cursor != "" {
			return nil, invalidTagSessionCursor()
		}
		return nil, clientErr("DEPENDENCY_UNAVAILABLE", "session tracker changed; retry the first page")
	}
	if !page.InstanceMatched || !page.AnchorValid {
		return nil, invalidTagSessionCursor()
	}
	items := make([]TagSessionItem, 0, len(page.Sessions))
	for _, info := range page.Sessions {
		items = append(items, TagSessionItem{
			ID:          info.ID,
			Inbound:     safeClientSessionString(info.Inbound, 256),
			Outbound:    safeClientSessionString(info.Outbound, 256),
			User:        safeClientSessionString(info.User, 256),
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
	next := ""
	if page.NextAnchor != 0 {
		pageCursor.Instance, pageCursor.Anchor = page.Instance, page.NextAnchor
		raw, err := json.Marshal(pageCursor)
		if err != nil || base64.RawURLEncoding.EncodedLen(len(raw)) > clientSessionCursorMaxLen {
			return nil, clientErr("DEPENDENCY_UNAVAILABLE", "session continuation is unavailable")
		}
		next = base64.RawURLEncoding.EncodeToString(raw)
	}
	return &TagSessionPage{Items: items, Total: page.Total, NextCursor: next, SampledAt: time.Now().UnixMilli()}, nil
}
