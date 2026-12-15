package database

import (
	"encoding/json"
	"strings"
)

// RuleMatchVerdict is the conservative answer to "can this rule apply to this
// user's traffic": no, maybe (conditional), or yes (all traffic of the user).
type RuleMatchVerdict string

const (
	RuleVerdictNo    RuleMatchVerdict = "no"
	RuleVerdictMaybe RuleMatchVerdict = "maybe"
	RuleVerdictYes   RuleMatchVerdict = "yes"
)

var routeRuleActionKeys = map[string]bool{
	"action": true, "outbound": true, "override_address": true, "override_port": true,
	"network_strategy": true, "fallback_delay": true, "udp_disable_domain_unmapping": true,
	"udp_connect": true, "udp_timeout": true, "tls_fragment": true,
	"tls_fragment_fallback_delay": true, "tls_record_fragment": true, "tls_spoof": true,
	"tls_spoof_method": true, "method": true, "sniffer": true, "timeout": true,
	"server": true, "strategy": true, "disable_cache": true,
	"disable_optimistic_cache": true, "rewrite_ttl": true, "client_subnet": true,
}

func andVerdict(a, b RuleMatchVerdict) RuleMatchVerdict {
	if a == RuleVerdictNo || b == RuleVerdictNo {
		return RuleVerdictNo
	}
	if a == RuleVerdictYes && b == RuleVerdictYes {
		return RuleVerdictYes
	}
	return RuleVerdictMaybe
}

func orVerdict(a, b RuleMatchVerdict) RuleMatchVerdict {
	if a == RuleVerdictYes || b == RuleVerdictYes {
		return RuleVerdictYes
	}
	if a == RuleVerdictNo && b == RuleVerdictNo {
		return RuleVerdictNo
	}
	return RuleVerdictMaybe
}

func notVerdict(v RuleMatchVerdict) RuleMatchVerdict {
	switch v {
	case RuleVerdictYes:
		return RuleVerdictNo
	case RuleVerdictNo:
		return RuleVerdictYes
	default:
		return RuleVerdictMaybe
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

func authUserVerdict(raw json.RawMessage, user string) RuleMatchVerdict {
	users, ok := jsonStringList(raw)
	if !ok {
		return RuleVerdictMaybe
	}
	if len(users) == 0 {
		return RuleVerdictYes
	}
	for _, name := range users {
		if name == user {
			return RuleVerdictYes
		}
	}
	return RuleVerdictNo
}

// RouteRuleUserVerdict evaluates a sing-box rule's match conditions for one
// authenticated user without executing the core. Unknown conditions are
// treated as conditional ("maybe").
func RouteRuleUserVerdict(raw json.RawMessage, user string) RuleMatchVerdict {
	object, verdict, _ := decodeRouteRule(raw, user)
	_ = object
	return verdict
}

func decodeRouteRule(raw json.RawMessage, user string) (map[string]json.RawMessage, RuleMatchVerdict, bool) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, RuleVerdictMaybe, false
	}
	var ruleType string
	_ = json.Unmarshal(object["type"], &ruleType)
	verdict := RuleVerdictYes
	if ruleType == "logical" {
		var mode string
		_ = json.Unmarshal(object["mode"], &mode)
		var nested []json.RawMessage
		if err := json.Unmarshal(object["rules"], &nested); err != nil || len(nested) == 0 {
			verdict = RuleVerdictMaybe
		} else if mode == "or" {
			verdict = RuleVerdictNo
			for _, rawChild := range nested {
				var child map[string]json.RawMessage
				if json.Unmarshal(rawChild, &child) != nil {
					verdict = RuleVerdictMaybe
					break
				}
				childVerdict := topLevelRuleVerdict(child, user)
				verdict = orVerdict(verdict, childVerdict)
			}
		} else {
			for _, rawChild := range nested {
				var child map[string]json.RawMessage
				if json.Unmarshal(rawChild, &child) != nil {
					verdict = RuleVerdictMaybe
					break
				}
				verdict = andVerdict(verdict, topLevelRuleVerdict(child, user))
			}
		}
	} else {
		verdict = topLevelRuleVerdict(object, user)
	}
	var invert bool
	if json.Unmarshal(object["invert"], &invert) == nil && invert {
		verdict = notVerdict(verdict)
	}
	return object, verdict, true
}

func topLevelRuleVerdict(object map[string]json.RawMessage, user string) RuleMatchVerdict {
	verdict := RuleVerdictYes
	for key, raw := range object {
		if key == "type" || key == "invert" || key == "mode" || key == "rules" || routeRuleActionKeys[key] {
			continue
		}
		if key == "auth_user" {
			verdict = andVerdict(verdict, authUserVerdict(raw, user))
			continue
		}
		verdict = andVerdict(verdict, RuleVerdictMaybe)
	}
	return verdict
}

func ruleAction(object map[string]json.RawMessage) string {
	var action string
	if raw, ok := object["action"]; ok {
		_ = json.Unmarshal(raw, &action)
	}
	return strings.TrimSpace(action)
}

func ruleOutbound(object map[string]json.RawMessage) string {
	var outbound string
	if raw, ok := object["outbound"]; ok {
		_ = json.Unmarshal(raw, &outbound)
	}
	return strings.TrimSpace(outbound)
}

func ruleIsSimpleUserRoute(raw json.RawMessage, user, tag string) bool {
	object, verdict, ok := decodeRouteRule(raw, user)
	if !ok || verdict != RuleVerdictYes {
		return false
	}
	var ruleType string
	_ = json.Unmarshal(object["type"], &ruleType)
	if ruleType == "logical" {
		return false
	}
	var invert bool
	if json.Unmarshal(object["invert"], &invert) == nil && invert {
		return false
	}
	action := ruleAction(object)
	if action != "" && action != "route" {
		return false
	}
	if ruleOutbound(object) != tag {
		return false
	}
	allowedKeys := map[string]bool{"auth_user": true, "action": true, "outbound": true}
	for key := range object {
		if !allowedKeys[key] {
			return false
		}
	}
	users, ok := jsonStringList(object["auth_user"])
	if !ok || len(users) != 1 || users[0] != user {
		return false
	}
	return true
}

type routeRuleIndex struct {
	rules        []json.RawMessage
	final        string
	invalid      bool
	simpleByUID  map[string][]int
	simpleByTag  map[string]map[string]bool
	tagComplex   map[string]bool
	globalIdx    int
	globalInfo   int // index into rules; -1 none
	complexByUID map[string][]int
	complexAll   []int
	parsed       []parsedRuleLite
}

type parsedRuleLite struct {
	action   string
	outbound string
	ok       bool
}

func newRouteIndex(rules []json.RawMessage, final string) *routeRuleIndex {
	idx := &routeRuleIndex{
		rules: rules, final: final, globalInfo: -1,
		simpleByUID:  make(map[string][]int),
		simpleByTag:  make(map[string]map[string]bool),
		tagComplex:   make(map[string]bool),
		complexByUID: make(map[string][]int),
		parsed:       make([]parsedRuleLite, len(rules)),
	}
	for i, raw := range rules {
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) != nil {
			idx.invalid = true
			continue
		}
		action := ruleAction(object)
		outbound := ruleOutbound(object)
		idx.parsed[i] = parsedRuleLite{action: action, outbound: outbound, ok: true}
		if action != "" && action != "route" && action != "reject" {
			continue
		}
		if user, tag, ok := ExactManagedRulePair(raw); ok {
			idx.simpleByUID[user] = append(idx.simpleByUID[user], i)
			if idx.simpleByTag[tag] == nil {
				idx.simpleByTag[tag] = make(map[string]bool)
			}
			idx.simpleByTag[tag][user] = true
			continue
		}
		if outbound != "" {
			idx.tagComplex[outbound] = true
		}
		nameSet, hasAuth, logical, invert := collectRuleAuthInfo(raw)
		if !hasAuth {
			verdict := RouteRuleUserVerdict(raw, "")
			if verdict != RuleVerdictNo && idx.globalInfo < 0 {
				idx.globalInfo = i
			}
			continue
		}
		for name := range nameSet {
			idx.complexByUID[name] = append(idx.complexByUID[name], i)
		}
		if logical || invert {
			idx.complexAll = append(idx.complexAll, i)
		}
	}
	return idx
}

// collectRuleAuthInfo lists explicit auth_user names in a rule (including
// nested logical children) and whether the rule can also affect other users.
func collectRuleAuthInfo(raw json.RawMessage) (map[string]bool, bool, bool, bool) {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return map[string]bool{}, false, false, false
	}
	names := map[string]bool{}
	logical := false
	invert := false
	var walk func(any)
	walk = func(v any) {
		switch typed := v.(type) {
		case map[string]any:
			for k, child := range typed {
				if k == "auth_user" {
					switch users := child.(type) {
					case string:
						names[users] = true
					case []any:
						for _, item := range users {
							if name, ok := item.(string); ok {
								names[name] = true
							}
						}
					}
					continue
				}
				if k == "type" {
					if s, ok := child.(string); ok && s == "logical" {
						logical = true
					}
				}
				if k == "invert" {
					if b, ok := child.(bool); ok && b {
						invert = true
					}
				}
				walk(child)
			}
		case []any:
			for _, item := range typed {
				walk(item)
			}
		}
	}
	walk(value)
	return names, len(names) > 0, logical, invert
}

func conflictKindForVerdict(verdict RuleMatchVerdict, action, outbound, wantedTag string) string {
	if verdict == RuleVerdictYes && (action == "reject" || outbound != wantedTag) {
		return "route_override"
	}
	return "conditional_or_priority_conflict"
}

func (idx *routeRuleIndex) earliestApplicableConflict(user, wantedTag string, limit int) (int, string) {
	best := -1
	bestKind := ""
	consider := func(i int) {
		if i < 0 || i >= limit || (best >= 0 && i >= best) {
			return
		}
		verdict := RouteRuleUserVerdict(idx.rules[i], user)
		if verdict == RuleVerdictNo {
			return
		}
		info := idx.parsed[i]
		best = i
		bestKind = conflictKindForVerdict(verdict, info.action, info.outbound, wantedTag)
	}
	if idx.globalInfo >= 0 && idx.globalInfo < limit {
		consider(idx.globalInfo)
	}
	for _, i := range idx.complexByUID[user] {
		if i >= limit {
			break
		}
		consider(i)
	}
	for _, i := range idx.complexAll {
		if i >= limit {
			break
		}
		consider(i)
	}
	return best, bestKind
}

// Exclusive proves that the first rule that can route or reject any traffic
// of this user is the generated exclusive route for outboundTag.
func (idx *routeRuleIndex) Exclusive(user, outboundTag string) (int, string, bool) {
	if idx.invalid {
		return -1, "invalid_rule", false
	}
	if outboundTag != "" && idx.final == outboundTag {
		return -1, "outbound_shared", false
	}
	simple := idx.simpleByUID[user]
	if len(simple) == 0 {
		if i, kind := idx.earliestApplicableConflict(user, outboundTag, len(idx.rules)+1); i >= 0 {
			return -1, kind, false
		}
		return -1, "no_matching_rule", false
	}
	first := simple[0]
	if conflictIdx, kind := idx.earliestApplicableConflict(user, outboundTag, first); conflictIdx >= 0 {
		return -1, kind, false
	}
	info := idx.parsed[first]
	if info.outbound != outboundTag {
		return -1, "route_override", false
	}
	users := idx.simpleByTag[outboundTag]
	if idx.tagComplex[outboundTag] || len(users) != 1 || !users[user] {
		return -1, "outbound_shared", false
	}
	return first, "", true
}

// RemoveIndices returns every exact simple rule index for this pair.
func (idx *routeRuleIndex) RemoveIndices(user, tag string) []int {
	var out []int
	for _, i := range idx.simpleByUID[user] {
		if idx.parsed[i].outbound == tag {
			out = append(out, i)
		}
	}
	return out
}

// ExclusiveRouteRule is the single-rule helper used by callers/tests; the
// migration preflight builds routeRuleIndex once and reuses it.
func ExclusiveRouteRule(rules []json.RawMessage, final, user, outboundTag string) (int, string, bool) {
	return newRouteIndex(rules, final).Exclusive(user, outboundTag)
}

// NewRouteIndex is exported so the preflight can parse each stored rule once.
type RouteIndex = routeRuleIndex

func BuildRouteIndex(rules []json.RawMessage, final string) *RouteIndex {
	return newRouteIndex(rules, final)
}

// ManagedRuleIndices returns every exact simple auth_user rule for the pair
// that should be removed from stored config once a binding owns the route.
func ManagedRuleIndices(rules []json.RawMessage, user, outboundTag string) []int {
	var out []int
	for i, raw := range rules {
		if ruleIsSimpleUserRoute(raw, user, outboundTag) {
			out = append(out, i)
		}
	}
	return out
}

// IsExactManagedRule reports whether raw is the generated auth_user route for
// the pair (used to strip managed rules before regenerating at config build).
func IsExactManagedRule(raw json.RawMessage, user, outboundTag string) bool {
	return ruleIsSimpleUserRoute(raw, user, outboundTag)
}

// RouteRuleSummary returns a rule's routing action and outbound without
// exposing its condition details.
func RouteRuleSummary(raw json.RawMessage) (action string, outbound string, ok bool) {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return "", "", false
	}
	return ruleAction(object), ruleOutbound(object), true
}

// ExactManagedRulePair returns the single auth_user/outbound pair when raw is
// exactly the generated managed rule signature, and ok=false otherwise.
func ExactManagedRulePair(raw json.RawMessage) (user, outbound string, ok bool) {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return "", "", false
	}
	action := ruleAction(object)
	if action != "" && action != "route" {
		return "", "", false
	}
	var ruleType string
	_ = json.Unmarshal(object["type"], &ruleType)
	if ruleType == "logical" {
		return "", "", false
	}
	var invert bool
	if json.Unmarshal(object["invert"], &invert) == nil && invert {
		return "", "", false
	}
	for key := range object {
		if key != "auth_user" && key != "action" && key != "outbound" {
			return "", "", false
		}
	}
	users, okUsers := jsonStringList(object["auth_user"])
	if !okUsers || len(users) != 1 || users[0] == "" {
		return "", "", false
	}
	tag := ruleOutbound(object)
	if tag == "" {
		return "", "", false
	}
	return users[0], tag, true
}

// RouteRuleMentionsUser reports whether a rule (including nested logical
// rules) explicitly names the user in auth_user.
func RouteRuleMentionsUser(raw json.RawMessage, user string) bool {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	return valueMentionsUser(value, user)
}

func valueMentionsUser(value any, user string) bool {
	switch typed := value.(type) {
	case map[string]any:
		for k, v := range typed {
			if k == "auth_user" {
				switch users := v.(type) {
				case string:
					if users == user {
						return true
					}
				case []any:
					for _, item := range users {
						if name, ok := item.(string); ok && name == user {
							return true
						}
					}
				}
			}
			if valueMentionsUser(v, user) {
				return true
			}
		}
	case []any:
		for _, item := range typed {
			if valueMentionsUser(item, user) {
				return true
			}
		}
	}
	return false
}

// RouteRuleAuthUsers returns the explicit auth_user names mentioned by a rule
// (including nested logical rules) so callers can check bindings in O(1)
// instead of testing each binding against every rule.
func RouteRuleAuthUsers(raw json.RawMessage) []string {
	names, has, _, _ := collectRuleAuthInfo(raw)
	if !has {
		return nil
	}
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	return out
}
