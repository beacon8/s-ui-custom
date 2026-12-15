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

// renderClientLinks builds one client's link list from the batch projection,
// using the shared disabled-inbound tag set, relay resolver and external fetch
// memo instead of issuing per-client queries.
func (s *SubService) renderClientLinks(client *model.Client, rawLinks json.RawMessage, inbounds []*model.Inbound, resolver *relayResolver, disabled map[string]struct{}, showInfo bool, memo *externalMemo) ([]string, error) {
	clientInfo := ""
	if showInfo {
		clientInfo = s.getClientInfo(client)
	}
	links := dropDisabledLinksWithSet(rawLinks, disabled)
	if resolver != nil && resolver.hasAssignments() {
		replacements, err := resolver.localReplacementsForInbounds(client, inbounds, clientInfo)
		if err != nil {
			return nil, err
		}
		return s.LinkService.getLinksWithLocalReplacementMemo(&links, "all", clientInfo, replacements, memo), nil
	}
	return s.LinkService.getLinksMemo(&links, "all", clientInfo, memo), nil
}

// linksByClient renders the link list for every client in a batch, sharing one
// resolver, disabled-tag set and external memo.
func (s *GroupSubService) linksByClient(batch *service.SubscriptionBatchData, env *subscriptionRenderEnv, resolver *relayResolver) (map[uint][]string, error) {
	out := make(map[uint][]string, len(batch.Clients))
	if env == nil {
		env = newSubscriptionRenderEnv(batch.Settings)
	}
	for _, client := range batch.Clients {
		links, err := s.SubService.renderClientLinks(
			client,
			batch.LinksByClient[client.Id],
			batch.InboundsByClient[client.Id],
			resolver,
			batch.DisabledInboundTags,
			env.settings.ShowInfo,
			env.memo,
		)
		if err != nil {
			return nil, err
		}
		out[client.Id] = links
	}
	return out, nil
}

// subscriptionRenderKey hashes the authorization scope, format/client variant
// and the entire fresh dependency snapshot. Anything that can change the
// rendered body is part of the key, so no cross-module version hook is needed
// for the cache to be correct. The day bucket guards the expiry-days suffix
// when subShowInfo is enabled; usage counters are included defensively so a
// future body that embeds usage can never be served from an old entry.
func subscriptionRenderKey(scope, format string, batch *service.SubscriptionBatchData) string {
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
	writeString("cache-version", "subs-render-v1")
	writeString("scope", scope)
	writeString("format", format)
	writeString("day", strconv.FormatInt(time.Now().Unix()/86400, 10))
	if batch == nil {
		return hex.EncodeToString(hash.Sum(nil))
	}
	if batch.Group != nil {
		writeString("group", fmt.Sprintf("%d:%s", batch.Group.Id, batch.Group.Name))
	}
	if batch.Settings != nil {
		settingsJSON, _ := json.Marshal(batch.Settings)
		writePart("settings", settingsJSON)
	}
	for _, client := range batch.Clients {
		clientJSON, _ := json.Marshal(client)
		writePart("client", clientJSON)
		writePart("links", batch.LinksByClient[client.Id])
		for _, inbound := range batch.InboundsByClient[client.Id] {
			writeInboundDigest(writeString, writePart, inbound)
		}
	}
	disabled := make([]string, 0, len(batch.DisabledInboundTags))
	for tag := range batch.DisabledInboundTags {
		disabled = append(disabled, tag)
	}
	sort.Strings(disabled)
	for _, tag := range disabled {
		writeString("disabled", tag)
	}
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
	return service.LoadSubscriptionGroupBatch(database.GetDB(), group, false)
}

func loadMemberViewBatch(subID, token string) (*service.SubscriptionBatchData, error) {
	member, err := service.LoadSubscriptionMemberForAccess(nil, subID, token)
	if err != nil || member.Revoked {
		return nil, fmt.Errorf("subscription not found")
	}
	return service.LoadSubscriptionMemberBatch(database.GetDB(), member, false)
}
