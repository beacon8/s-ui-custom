package service

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/util/common"
)

// Outbound address statuses:
//   - ok: the outbound has a configured server address
//   - direct: the outbound is direct, so there is no proxy server address
//   - multi: selector/urltest groups have no single configured address
//   - none: the outbound type has no server field
//   - split: current route rules can send this user through more than one
//     outbound
//   - unbound: no outbound (or only reject) applies to this user
const (
	OutboundAddressStatusOK      = "ok"
	OutboundAddressStatusDirect  = "direct"
	OutboundAddressStatusMulti   = "multi"
	OutboundAddressStatusNone    = "none"
	OutboundAddressStatusSplit   = "split"
	OutboundAddressStatusUnbound = "unbound"
)

// OutboundAddress is the configured server address of the outbound a client is
// bound to. It is read from the current effective config; it is not a measured
// public egress address and never causes a network request.
type OutboundAddress struct {
	Status   string `json:"status"`
	Outbound string `json:"outbound,omitempty"`
	Address  string `json:"address,omitempty"`
	Port     uint16 `json:"port,omitempty"`
	Type     string `json:"type,omitempty"`
	// Reason is one of rule/final/direct/selector/urltest/split/reject/
	// missing-outbound/no-address/unbound; it says what the resolver could
	// actually prove, not what the traffic was measured to do.
	Reason     string              `json:"reason,omitempty"`
	RuleIndex  int                 `json:"ruleIndex"` // -1 when no single rule applies
	Final      bool                `json:"final,omitempty"`
	Rule       json.RawMessage     `json:"rule,omitempty"`
	Candidates []OutboundCandidate `json:"candidates,omitempty"`
}

// OutboundCandidate is one possible exit for a split user, with the rule that
// introduces it.
type OutboundCandidate struct {
	Outbound  string          `json:"outbound,omitempty"`
	RuleIndex int             `json:"ruleIndex"`
	Final     bool            `json:"final,omitempty"`
	Reject    bool            `json:"reject,omitempty"`
	Rule      json.RawMessage `json:"rule,omitempty"`
}

type OutboundAddressResponse struct {
	Users map[string]OutboundAddress `json:"users"`
}

// OutboundAddressService maps the visible clients to the server address of the
// outbound their route selects. It only reads the current config.
type OutboundAddressService struct{}

func (s *OutboundAddressService) GetOutboundAddresses(users []string) (*OutboundAddressResponse, error) {
	response := &OutboundAddressResponse{Users: make(map[string]OutboundAddress)}
	users = uniqueUsers(users)
	if len(users) == 0 {
		return response, nil
	}

	// Bound users resolve straight from (client_egress_bindings, outbounds)
	// in two bounded queries: no full core config build and no route scan.
	addresses, err := loadBindingAddresses(database.GetDB(), users)
	if err != nil {
		return nil, common.NewError("cannot read exclusive bindings: ", err)
	}
	remaining := make([]string, 0)
	for _, user := range users {
		if _, ok := addresses[user]; !ok {
			remaining = append(remaining, user)
		}
	}
	if len(remaining) > 0 {
		raw, err := (&ConfigService{}).GetConfig("")
		if err != nil {
			return nil, common.NewError("cannot read the effective config: ", err)
		}
		var parsed egressRouteConfig
		if err := json.Unmarshal(*raw, &parsed); err != nil {
			return nil, common.NewError("cannot parse the effective config: ", err)
		}
		resolved := resolveOutboundAddresses(parsed, remaining)
		for _, user := range remaining {
			addresses[user] = resolved[user]
		}
	}
	response.Users = addresses
	return response, nil
}

// resolveOutboundAddresses is the pure part of the lookup: it maps route rules
// to outbound tags and reads each outbound's configured server. It never dials.
func resolveOutboundAddresses(parsed egressRouteConfig, users []string) map[string]OutboundAddress {
	addresses := make(map[string]OutboundAddress, len(users))
	targets := resolveTargetsFromParsed(parsed, users)

	outbounds := make(map[string]egressOutbound, len(parsed.Outbounds))
	for _, outbound := range parsed.Outbounds {
		if outbound.Tag != "" {
			outbounds[outbound.Tag] = outbound
		}
	}

	for _, user := range users {
		target := targets[user]
		switch target.kind {
		case egressTargetSplit:
			entry := OutboundAddress{Status: OutboundAddressStatusSplit, Reason: "split", RuleIndex: -1}
			entry.Candidates = outboundCandidates(target.candidates)
			addresses[user] = entry
		case egressTargetUnbound:
			entry := OutboundAddress{Status: OutboundAddressStatusUnbound, Reason: "unbound", RuleIndex: -1}
			if target.missing {
				entry.Reason = "missing-outbound"
				entry.RuleIndex = target.ruleIndex
				entry.Rule = targetRule(target)
			}
			if target.reject {
				entry.Reason = "reject"
				entry.RuleIndex = target.ruleIndex
				entry.Rule = targetRule(target)
			}
			addresses[user] = entry
		case egressTargetOutbound:
			outbound, ok := outbounds[target.tag]
			if !ok {
				addresses[user] = OutboundAddress{
					Status: OutboundAddressStatusUnbound, Reason: "missing-outbound", RuleIndex: -1,
				}
				continue
			}
			entry := OutboundAddress{
				Outbound: outbound.Tag, Type: outbound.Type,
				RuleIndex: target.ruleIndex, Final: target.final, Rule: targetRule(target),
			}
			switch {
			case outbound.Type == "direct":
				entry.Status = OutboundAddressStatusDirect
				entry.Reason = "direct"
			case outbound.Type == "selector" || outbound.Type == "urltest":
				entry.Status = OutboundAddressStatusMulti
				entry.Reason = outbound.Type
			case outbound.Type == "block":
				entry = OutboundAddress{Status: OutboundAddressStatusUnbound, Reason: "reject", RuleIndex: target.ruleIndex, Rule: targetRule(target)}
			case strings.TrimSpace(outbound.Server) != "":
				entry.Status = OutboundAddressStatusOK
				entry.Address = strings.TrimSpace(outbound.Server)
				entry.Port = outbound.ServerPort
				entry.Reason = "rule"
				if target.final || target.ruleIndex < 0 {
					entry.Reason = "final"
				}
			default:
				entry.Status = OutboundAddressStatusNone
				entry.Reason = "no-address"
			}
			addresses[user] = entry
		default:
			addresses[user] = OutboundAddress{Status: OutboundAddressStatusUnbound, Reason: "unbound", RuleIndex: -1}
		}
	}
	return addresses
}

func uniqueUsers(users []string) []string {
	seen := make(map[string]bool, len(users))
	result := make([]string, 0, len(users))
	for _, user := range users {
		if user == "" || seen[user] {
			continue
		}
		seen[user] = true
		result = append(result, user)
	}
	sort.Strings(result)
	return result
}

// ---- route mapping -------------------------------------------------------

type egressTargetKind int

const (
	egressTargetUnbound egressTargetKind = iota
	egressTargetOutbound
	egressTargetSplit
)

type egressCandidate struct {
	tag       string
	ruleIndex int // 0-based config.route.rules index, -1 for route.final
	final     bool
	reject    bool
	missing   bool
	rule      json.RawMessage
}

type egressTarget struct {
	kind       egressTargetKind
	tag        string
	ruleIndex  int
	final      bool
	reject     bool
	missing    bool
	candidates []egressCandidate
}

type egressOutbound struct {
	Tag        string `json:"tag"`
	Type       string `json:"type"`
	Server     string `json:"server"`
	ServerPort uint16 `json:"server_port"`
}

type egressRouteConfig struct {
	Route struct {
		Rules []json.RawMessage `json:"rules"`
		Final string            `json:"final"`
	} `json:"route"`
	Outbounds []egressOutbound `json:"outbounds"`
}

func resolveEgressTargets(config json.RawMessage, users []string) (map[string]egressTarget, error) {
	var parsed egressRouteConfig
	if err := json.Unmarshal(config, &parsed); err != nil {
		return nil, common.NewError("cannot parse the effective config: ", err)
	}
	return resolveTargetsFromParsed(parsed, users), nil
}

func resolveTargetsFromParsed(parsed egressRouteConfig, users []string) map[string]egressTarget {
	outboundTags := make(map[string]bool, len(parsed.Outbounds))
	firstOutbound := ""
	for _, outbound := range parsed.Outbounds {
		if outbound.Tag == "" || outboundTags[outbound.Tag] {
			continue
		}
		outboundTags[outbound.Tag] = true
		if firstOutbound == "" {
			firstOutbound = outbound.Tag
		}
	}
	def := parsed.Route.Final
	if def == "" {
		// sing-box falls back to the first declared outbound when route.final is
		// absent. Repeating that rule here keeps the table honest for old configs.
		def = firstOutbound
	}
	if def != "" && !outboundTags[def] {
		def = ""
	}

	targets := make(map[string]egressTarget, len(users))
	for _, user := range users {
		targets[user] = resolveUserEgress(parsed.Route.Rules, def, outboundTags, user)
	}
	return targets
}

type egressDestinationKind int

const (
	egressDestinationNone egressDestinationKind = iota
	egressDestinationRoute
	egressDestinationReject
	egressDestinationMissing
)

type egressDestination struct {
	kind egressDestinationKind
	tag  string
}

// resolveUserEgress walks the rules in order. It is deliberately conservative:
// a rule that might apply but has any condition other than auth_user makes the
// answer "split", because destination, protocol, inbound or an earlier rule can
// send the same user through another outbound.
func resolveUserEgress(rules []json.RawMessage, final string, outboundTags map[string]bool, user string) egressTarget {
	var outcomes []egressCandidate
	seen := map[string]bool{}
	add := func(candidate egressCandidate) {
		key := candidate.tag
		if candidate.reject {
			key = "reject"
		}
		if key == "" {
			key = "unbound"
		}
		if seen[key] {
			return
		}
		seen[key] = true
		outcomes = append(outcomes, candidate)
	}

	decided := false
	for i, raw := range rules {
		verdict, destination := evaluateEgressRule(raw, outboundTags, user)
		if verdict == verdictNo {
			continue
		}
		switch destination.kind {
		case egressDestinationRoute:
			add(egressCandidate{tag: destination.tag, ruleIndex: i, rule: raw})
		case egressDestinationReject:
			add(egressCandidate{ruleIndex: i, reject: true, rule: raw})
		case egressDestinationMissing:
			add(egressCandidate{tag: destination.tag, ruleIndex: i, missing: true, rule: raw})
		case egressDestinationNone:
			// sniff/hijack-dns/resolve and route rules without a target do not
			// pick an egress; keep walking.
			continue
		}
		if verdict == verdictYes {
			// A rule that matches every packet of this user is final: later
			// rules never get a chance.
			decided = true
			break
		}
	}
	if !decided {
		// Traffic that does not match any of the conditional rules above falls
		// through to the default outbound, so it is another possible exit.
		if final != "" {
			add(egressCandidate{tag: final, ruleIndex: -1, final: true})
		} else {
			add(egressCandidate{ruleIndex: -1, final: true})
		}
	}
	if len(outcomes) > 1 {
		return egressTarget{kind: egressTargetSplit, ruleIndex: -1, candidates: outcomes}
	}
	if len(outcomes) == 0 {
		return egressTarget{kind: egressTargetUnbound, ruleIndex: -1}
	}
	only := outcomes[0]
	if only.missing {
		return egressTarget{kind: egressTargetUnbound, ruleIndex: only.ruleIndex, missing: true, candidates: []egressCandidate{only}}
	}
	if only.reject || only.tag == "" {
		return egressTarget{kind: egressTargetUnbound, ruleIndex: only.ruleIndex, reject: only.reject, candidates: []egressCandidate{only}}
	}
	return egressTarget{
		kind: egressTargetOutbound, tag: only.tag, ruleIndex: only.ruleIndex,
		final: only.final, reject: only.reject,
		candidates: []egressCandidate{only},
	}
}

type ruleVerdict int

const (
	verdictNo ruleVerdict = iota
	verdictMaybe
	verdictYes
)

func andVerdict(a, b ruleVerdict) ruleVerdict {
	if a == verdictNo || b == verdictNo {
		return verdictNo
	}
	if a == verdictYes && b == verdictYes {
		return verdictYes
	}
	return verdictMaybe
}

func orVerdict(a, b ruleVerdict) ruleVerdict {
	if a == verdictYes || b == verdictYes {
		return verdictYes
	}
	if a == verdictNo && b == verdictNo {
		return verdictNo
	}
	return verdictMaybe
}

func notVerdict(v ruleVerdict) ruleVerdict {
	switch v {
	case verdictYes:
		return verdictNo
	case verdictNo:
		return verdictYes
	default:
		return verdictMaybe
	}
}

// Keys that describe the action rather than a match condition. Anything else
// in a rule is treated as a condition that may not hold for this user.
var egressRuleActionKeys = map[string]bool{
	"action":                       true,
	"outbound":                     true,
	"override_address":             true,
	"override_port":                true,
	"network_strategy":             true,
	"fallback_delay":               true,
	"udp_disable_domain_unmapping": true,
	"udp_connect":                  true,
	"udp_timeout":                  true,
	"tls_fragment":                 true,
	"tls_fragment_fallback_delay":  true,
	"tls_record_fragment":          true,
	"tls_spoof":                    true,
	"tls_spoof_method":             true,
	"method":                       true,
	"sniffer":                      true,
	"timeout":                      true,
	"server":                       true,
	"strategy":                     true,
	"disable_cache":                true,
	"disable_optimistic_cache":     true,
	"rewrite_ttl":                  true,
	"client_subnet":                true,
}

func evaluateEgressRule(raw json.RawMessage, outboundTags map[string]bool, user string) (ruleVerdict, egressDestination) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return verdictMaybe, egressDestination{}
	}
	verdict := egressRuleVerdict(object, user)
	return verdict, egressRuleDestination(object, outboundTags)
}

func egressRuleVerdict(object map[string]json.RawMessage, user string) ruleVerdict {
	var ruleType string
	_ = json.Unmarshal(object["type"], &ruleType)

	verdict := verdictYes
	if ruleType == "logical" {
		verdict = egressLogicalVerdict(object, user)
	} else {
		for key, raw := range object {
			if key == "type" || key == "invert" || egressRuleActionKeys[key] {
				continue
			}
			if key == "auth_user" {
				verdict = andVerdict(verdict, egressAuthUserVerdict(raw, user))
				continue
			}
			// Any other match condition (domain, inbound, protocol, port,
			// rule_set, process, ...) can make this rule apply to some traffic
			// and not the rest.
			verdict = andVerdict(verdict, verdictMaybe)
		}
	}

	var invert bool
	if err := json.Unmarshal(object["invert"], &invert); err == nil && invert {
		verdict = notVerdict(verdict)
	}
	return verdict
}

func egressLogicalVerdict(object map[string]json.RawMessage, user string) ruleVerdict {
	var mode string
	_ = json.Unmarshal(object["mode"], &mode)
	var nested []json.RawMessage
	if err := json.Unmarshal(object["rules"], &nested); err != nil {
		return verdictMaybe
	}
	if len(nested) == 0 {
		return verdictMaybe
	}

	if mode == "or" {
		verdict := verdictNo
		for _, raw := range nested {
			var child map[string]json.RawMessage
			if err := json.Unmarshal(raw, &child); err != nil {
				return verdictMaybe
			}
			verdict = orVerdict(verdict, egressRuleVerdict(child, user))
		}
		return verdict
	}

	verdict := verdictYes
	for _, raw := range nested {
		var child map[string]json.RawMessage
		if err := json.Unmarshal(raw, &child); err != nil {
			return verdictMaybe
		}
		verdict = andVerdict(verdict, egressRuleVerdict(child, user))
	}
	return verdict
}

func egressAuthUserVerdict(raw json.RawMessage, user string) ruleVerdict {
	users, ok := jsonStringList(raw)
	if !ok {
		return verdictMaybe
	}
	if len(users) == 0 {
		return verdictYes
	}
	for _, name := range users {
		if name == user {
			return verdictYes
		}
	}
	return verdictNo
}

func egressRuleDestination(object map[string]json.RawMessage, outboundTags map[string]bool) egressDestination {
	var action string
	if raw, ok := object["action"]; ok {
		_ = json.Unmarshal(raw, &action)
	}
	switch strings.TrimSpace(action) {
	case "", "route":
		var outbound string
		if err := json.Unmarshal(object["outbound"], &outbound); err != nil || strings.TrimSpace(outbound) == "" {
			// A route action without an explicit outbound uses the default
			// outbound. The caller's final/default path handles it only when no
			// later rule exists, so treat it as no destination here.
			return egressDestination{}
		}
		outbound = strings.TrimSpace(outbound)
		if !outboundTags[outbound] {
			// The rule points at a tag that no longer exists. Keep it distinct
			// from an explicit reject so the detail can say "missing outbound".
			return egressDestination{kind: egressDestinationMissing, tag: outbound}
		}
		return egressDestination{kind: egressDestinationRoute, tag: outbound}
	case "reject":
		return egressDestination{kind: egressDestinationReject}
	default:
		return egressDestination{}
	}
}

func jsonStringList(raw json.RawMessage) ([]string, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return list, true
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return []string{single}, true
	}
	return nil, false
}

func targetRule(target egressTarget) json.RawMessage {
	if len(target.candidates) == 0 {
		return nil
	}
	return target.candidates[0].rule
}

func outboundCandidates(candidates []egressCandidate) []OutboundCandidate {
	out := make([]OutboundCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		out = append(out, OutboundCandidate{
			Outbound: candidate.tag, RuleIndex: candidate.ruleIndex,
			Final: candidate.final, Reject: candidate.reject, Rule: candidate.rule,
		})
	}
	return out
}
