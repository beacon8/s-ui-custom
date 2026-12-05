package sub

import (
	"encoding/json"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util"
)

// relayResolver is the single place that turns group assignments into the
// effective inbound address list. View pages, line counts, link lists and the
// JSON/Clash builders all go through it.
type relayResolver struct {
	groupID   uint
	byInbound map[uint][]service.RelayEntry
}

func newRelayResolver(groupID uint) (*relayResolver, error) {
	r := &relayResolver{groupID: groupID, byInbound: map[uint][]service.RelayEntry{}}
	if groupID == 0 {
		return r, nil
	}
	var bindings []model.SubscriptionRelayBinding
	if err := database.GetDB().Where("group_id = ?", groupID).Find(&bindings).Error; err != nil {
		return nil, err
	}
	for _, binding := range bindings {
		var plan model.RelayPlan
		if err := database.GetDB().First(&plan, binding.PlanId).Error; err != nil {
			logger.Warning("relay plan ", binding.PlanId, " is missing: ", err)
			continue
		}
		var entries []service.RelayEntry
		if err := json.Unmarshal(plan.Entries, &entries); err != nil {
			logger.Warning("relay plan ", plan.Id, " has invalid entries: ", err)
			continue
		}
		normalized, err := service.NormalizeRelayEntries(entries)
		if err != nil || len(normalized) == 0 {
			logger.Warning("relay plan ", plan.Id, " has no usable entries: ", err)
			continue
		}
		r.byInbound[binding.InboundId] = normalized
	}
	return r, nil
}

func (r *relayResolver) hasAssignments() bool {
	return r != nil && len(r.byInbound) > 0
}

func (r *relayResolver) assigned(inboundID uint) bool {
	if r == nil {
		return false
	}
	_, ok := r.byInbound[inboundID]
	return ok
}

func (r *relayResolver) apply(inbound *model.Inbound) *model.Inbound {
	if r == nil || inbound == nil || !r.assigned(inbound.Id) {
		return inbound
	}
	addrs, err := service.RelayAddrsJSON(r.byInbound[inbound.Id])
	if err != nil {
		return inbound
	}
	copied := *inbound
	copied.Addrs = addrs
	return &copied
}

func (r *relayResolver) applyAll(inbounds []*model.Inbound) []*model.Inbound {
	if r == nil || !r.hasAssignments() {
		return inbounds
	}
	out := make([]*model.Inbound, len(inbounds))
	for i, inbound := range inbounds {
		out[i] = r.apply(inbound)
	}
	return out
}

// localReplacements regenerates only the assigned inbounds' share links. Every
// other stored link stays byte-for-byte unchanged, so unassigned inbounds keep
// their previous (possibly custom) behaviour.
func (r *relayResolver) localReplacements(client *model.Client, clientInfo string) (map[string][]string, error) {
	if r == nil || !r.hasAssignments() {
		return nil, nil
	}
	inbounds, err := GetClientInbounds(client)
	if err != nil {
		return nil, err
	}
	replacements := make(map[string][]string)
	for _, inbound := range inbounds {
		if !r.assigned(inbound.Id) {
			continue
		}
		effective := r.apply(inbound)
		links := util.LinkGenerator(client.Config, effective, "", clientInfo)
		replacements[inbound.Tag] = links
	}
	return replacements, nil
}
