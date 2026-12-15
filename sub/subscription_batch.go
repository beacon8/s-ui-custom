package sub

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util"
)

// subscriptionClock drives request-time expiry checks, expiry labels and the
// cache key's day bucket. Tests swap it to cross an expiry boundary without
// waiting, editing the DB row, or clearing the render cache. Cache TTL still
// uses wall-clock time.
type subscriptionClockState struct {
	mu sync.RWMutex
	fn func() time.Time
}

var subscriptionClock = subscriptionClockState{fn: time.Now}

func subscriptionNow() time.Time {
	subscriptionClock.mu.RLock()
	fn := subscriptionClock.fn
	subscriptionClock.mu.RUnlock()
	return fn()
}

func subscriptionNowUnix() int64 {
	return subscriptionNow().Unix()
}

func swapSubscriptionClock(fn func() time.Time) func() {
	subscriptionClock.mu.Lock()
	previous := subscriptionClock.fn
	if fn == nil {
		subscriptionClock.fn = time.Now
	} else {
		subscriptionClock.fn = fn
	}
	subscriptionClock.mu.Unlock()
	return func() {
		subscriptionClock.mu.Lock()
		subscriptionClock.fn = previous
		subscriptionClock.mu.Unlock()
	}
}

// subscriptionRenderEnv carries per-request state shared by one render:
// settings read once, external subscription fetches coalesced per URL, and the
// batch dependency snapshot. Exported service signatures stay unchanged by
// wrapping them.
type subscriptionRenderEnv struct {
	settings *service.SubscriptionSettingsSnapshot
	memo     *externalMemo
}

func newSubscriptionRenderEnv(settings *service.SubscriptionSettingsSnapshot) *subscriptionRenderEnv {
	if settings == nil {
		settings = service.DefaultSubscriptionSettingsSnapshot()
	}
	return &subscriptionRenderEnv{settings: settings, memo: newExternalMemo()}
}

// externalMemo coalesces identical external-subscription URL fetches within a
// single render (for example a shared provider URL referenced by 1,000 group
// members). Failures are memoized too, so one dead upstream is not retried
// 1,000 times in the same response. Cross-request freshness is bounded by the
// render cache TTL, which is the only version signal available for URLs owned
// outside this database.
type externalMemo struct {
	mu     sync.Mutex
	links  map[string]string
	parsed map[string]externalSubEntry
}

type externalSubEntry struct {
	outbounds []map[string]interface{}
	err       error
}

func newExternalMemo() *externalMemo {
	return &externalMemo{
		links:  map[string]string{},
		parsed: map[string]externalSubEntry{},
	}
}

func (m *externalMemo) link(url string) string {
	if m == nil {
		return util.GetExternalLink(url)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if data, ok := m.links[url]; ok {
		return data
	}
	data := util.GetExternalLink(url)
	m.links[url] = data
	return data
}

func (m *externalMemo) sub(url string, forClash bool) ([]map[string]interface{}, error) {
	fetch := util.GetExternalSub
	kind := "plain"
	if forClash {
		fetch = util.GetExternalSubForClash
		kind = "clash"
	}
	if m == nil {
		return fetch(url)
	}
	key := kind + "\x00" + url
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry, ok := m.parsed[key]; ok {
		if entry.err != nil {
			return nil, entry.err
		}
		return cloneOutboundList(entry.outbounds), nil
	}
	outbounds, err := fetch(url)
	if err != nil {
		m.parsed[key] = externalSubEntry{err: err}
		return nil, err
	}
	m.parsed[key] = externalSubEntry{outbounds: cloneOutboundList(outbounds)}
	return outbounds, nil
}

func cloneOutboundList(in []map[string]interface{}) []map[string]interface{} {
	if in == nil {
		return nil
	}
	out := make([]map[string]interface{}, len(in))
	for i, item := range in {
		cloned, _ := cloneJSONValue(item).(map[string]interface{})
		out[i] = cloned
	}
	return out
}

func cloneJSONValue(v interface{}) interface{} {
	switch value := v.(type) {
	case map[string]interface{}:
		copied := make(map[string]interface{}, len(value))
		for key, item := range value {
			copied[key] = cloneJSONValue(item)
		}
		return copied
	case []interface{}:
		copied := make([]interface{}, len(value))
		for i, item := range value {
			copied[i] = cloneJSONValue(item)
		}
		return copied
	case []string:
		return append([]string(nil), value...)
	default:
		return v
	}
}

func newRelayResolverFromEntries(entries map[uint][]service.RelayEntry) *relayResolver {
	resolver := &relayResolver{byInbound: map[uint][]service.RelayEntry{}}
	for inboundID, list := range entries {
		if len(list) > 0 {
			resolver.byInbound[inboundID] = list
		}
	}
	return resolver
}

// subscriptionSnapshotClient is one client's fully assembled projection for a
// render: relay-effective enabled inbounds plus the ordered link list (local
// links generated from those inbounds, then preserved external/sub links).
type subscriptionSnapshotClient struct {
	Client   *model.Client
	Inbounds []*model.Inbound
	Links    []Link
}

// subscriptionRenderSnapshot is assembled before the cache key is computed so
// local links, inbounds, TLS, configured domain and relay dependencies are all
// reflected in the key.
type subscriptionRenderSnapshot struct {
	batch    *service.SubscriptionBatchData
	clients  []subscriptionSnapshotClient
	settings *service.SubscriptionSettingsSnapshot
	resolver *relayResolver
}

// newSubscriptionRenderSnapshot transforms a service batch into effective
// per-client projections in memory (no database queries). When onlyClientID is
// non-zero just that client is assembled (member detail view).
func newSubscriptionRenderSnapshot(batch *service.SubscriptionBatchData, onlyClientID uint) *subscriptionRenderSnapshot {
	settings := batch.Settings
	if settings == nil {
		settings = service.DefaultSubscriptionSettingsSnapshot()
	}
	resolver := newRelayResolverFromEntries(batch.RelayByInbound)
	hostname := settings.ProjectionHostname()
	snapshot := &subscriptionRenderSnapshot{
		batch:    batch,
		settings: settings,
		resolver: resolver,
	}
	for _, client := range batch.Clients {
		if client == nil {
			continue
		}
		if onlyClientID != 0 && client.Id != onlyClientID {
			continue
		}
		effective := resolver.applyAll(batch.InboundsByClient[client.Id])
		projected := service.SubscriptionLinksForClient(client, effective, hostname, settings.RemarkPrefix)
		links := make([]Link, 0, len(projected))
		for _, item := range projected {
			links = append(links, Link{Type: item.Type, Remark: item.Remark, Uri: item.Uri})
		}
		snapshot.clients = append(snapshot.clients, subscriptionSnapshotClient{
			Client: client, Inbounds: effective, Links: links,
		})
	}
	return snapshot
}

// renderSnapshotLinks renders one client's ordered links through the existing
// LinkService (expiry suffix for subShowInfo and external sub expansion),
// without re-reading any legacy local entry.
func (s *SubService) renderSnapshotLinks(client *model.Client, links []Link, showInfo bool, memo *externalMemo) []string {
	clientInfo := ""
	if showInfo {
		clientInfo = s.getClientInfo(client)
	}
	encoded, err := json.Marshal(links)
	if err != nil {
		return nil
	}
	raw := json.RawMessage(encoded)
	return s.LinkService.getLinksMemo(&raw, "all", clientInfo, memo)
}

// linksByClient renders every client's link list in a snapshot with one shared
// external-fetch memo.
func (s *GroupSubService) linksByClient(snapshot *subscriptionRenderSnapshot, memo *externalMemo) map[uint][]string {
	out := make(map[uint][]string, len(snapshot.clients))
	for _, item := range snapshot.clients {
		out[item.Client.Id] = s.SubService.renderSnapshotLinks(item.Client, item.Links, snapshot.settings.ShowInfo, memo)
	}
	return out
}

// subscriptionCacheClient carries only the client fields that can affect a
// subscription body or its headers. Usage counters, online_at, quotas and
// connection/bandwidth limits are deliberately excluded: subscription
// responses never expose them (and views are not cached), so a client_usage
// update must not evict a still-correct rendered body. If a future subscription
// body embeds usage, include an explicit usage projection/version here instead
// of hashing the whole client row.
type subscriptionCacheClient struct {
	Id       uint            `json:"id"`
	Name     string          `json:"name"`
	Remark   string          `json:"remark"`
	Expiry   int64           `json:"expiry"`
	Config   json.RawMessage `json:"config"`
	Links    json.RawMessage `json:"links"`
	Inbounds json.RawMessage `json:"inbounds"`
	UUID     string          `json:"uuid"`
}

// subscriptionRenderKey hashes the authorization scope, format/client variant
// and the assembled render snapshot. Anything that can change the rendered
// body is part of the key: effective inbounds/TLS, relay-applied addresses,
// generated local links, preserved external links, configured domain and
// settings. The day bucket guards the expiry-days suffix when subShowInfo is
// enabled.
func subscriptionRenderKey(scope, format string, snapshot *subscriptionRenderSnapshot, now int64) string {
	hash := sha256.New()
	writePart := func(label string, data []byte) {
		var header [8]byte
		binary.BigEndian.PutUint64(header[:], uint64(len(data)))
		_, _ = hash.Write(header[:])
		_, _ = hash.Write(data)
	}
	writeString := func(label, value string) {
		writePart(label, []byte(value))
	}
	writeString("cache-version", "subs-render-v3")
	writeString("scope", scope)
	writeString("format", format)
	writeString("day", strconv.FormatInt(now/86400, 10))
	if snapshot == nil {
		return hex.EncodeToString(hash.Sum(nil))
	}
	batch := snapshot.batch
	if batch != nil && batch.Group != nil {
		writeString("group", fmt.Sprintf("%d:%s", batch.Group.Id, batch.Group.Name))
	}
	if snapshot.settings != nil {
		settingsJSON, _ := json.Marshal(snapshot.settings)
		writePart("settings", settingsJSON)
	}
	for _, item := range snapshot.clients {
		if item.Client != nil {
			cacheClient := subscriptionCacheClient{
				Id: item.Client.Id, Name: item.Client.Name, Remark: item.Client.Remark,
				Expiry: item.Client.Expiry, Config: item.Client.Config,
				Links: item.Client.Links, Inbounds: item.Client.Inbounds, UUID: item.Client.UUID,
			}
			clientJSON, _ := json.Marshal(cacheClient)
			writePart("client", clientJSON)
		}
		linksJSON, _ := json.Marshal(item.Links)
		writePart("links", linksJSON)
		for _, inbound := range item.Inbounds {
			writeInboundDigest(writeString, writePart, inbound)
		}
	}
	if batch != nil {
		relayIDs := make([]uint, 0, len(batch.RelayByInbound))
		for inboundID := range batch.RelayByInbound {
			relayIDs = append(relayIDs, inboundID)
		}
		sort.Slice(relayIDs, func(i, j int) bool { return relayIDs[i] < relayIDs[j] })
		for _, inboundID := range relayIDs {
			writeString("relay-inbound", strconv.FormatUint(uint64(inboundID), 10))
			entriesJSON, _ := json.Marshal(batch.RelayByInbound[inboundID])
			writePart("relay-entries", entriesJSON)
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func writeInboundDigest(writeString func(string, string), writePart func(string, []byte), inbound *model.Inbound) {
	if inbound == nil {
		return
	}
	writeString("inbound-id", strconv.FormatUint(uint64(inbound.Id), 10))
	writeString("inbound-type", inbound.Type)
	writeString("inbound-tag", inbound.Tag)
	writeString("inbound-enable", strconv.FormatBool(inbound.Enable))
	writeString("inbound-tls-id", strconv.FormatUint(uint64(inbound.TlsId), 10))
	writePart("inbound-addrs", inbound.Addrs)
	writePart("inbound-outjson", inbound.OutJson)
	writePart("inbound-options", inbound.Options)
	writePart("inbound-proxy", inbound.ProxyProtocol)
	if inbound.Tls != nil {
		writeString("tls-id", strconv.FormatUint(uint64(inbound.Tls.Id), 10))
		writeString("tls-name", inbound.Tls.Name)
		writePart("tls-server", inbound.Tls.Server)
		writePart("tls-client", inbound.Tls.Client)
	}
}

// loadGroupViewBatch authenticates group access and assembles the batch used
// by the browser view pages, so their member line counts and member detail no
// longer fan out per-member queries.
func (s *GroupSubService) loadGroupViewBatch(subID, token string) (*service.SubscriptionBatchData, error) {
	group, err := service.LoadSubscriptionGroupForAccess(nil, subID, token)
	if err != nil || group.Revoked {
		return nil, fmt.Errorf("subscription not found")
	}
	batch, err := service.LoadSubscriptionGroupBatchAt(database.GetDB(), group, subscriptionNowUnix())
	if err != nil {
		return nil, err
	}
	if len(batch.Clients) == 0 && batch.ExpiredClients > 0 {
		return nil, fmt.Errorf("subscription not found")
	}
	return batch, nil
}

func loadMemberViewBatch(subID, token string) (*service.SubscriptionBatchData, error) {
	member, err := service.LoadSubscriptionMemberForAccess(nil, subID, token)
	if err != nil || member.Revoked {
		return nil, fmt.Errorf("subscription not found")
	}
	return service.LoadSubscriptionMemberBatchAt(database.GetDB(), member, subscriptionNowUnix())
}
