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

// ExclusiveRouteRule proves that rule index idx is the first rule that can
// route or reject any traffic of this user, and that it sends all of that
// user's traffic to outboundTag. Any earlier conditional/overriding rule is a
// conflict; a shared route.final also breaks exclusivity.
func ExclusiveRouteRule(rules []json.RawMessage, final, user, outboundTag string) (int, string, bool) {
	if outboundTag != "" && final == outboundTag {
		return -1, "outbound_shared", false
	}
	candidate := -1
	for i, raw := range rules {
		object, verdict, ok := decodeRouteRule(raw, user)
		if !ok {
			// Unparseable rules are preserved as manual; cannot prove safe.
			return -1, "invalid_rule", false
		}
		if verdict == RuleVerdictNo {
			continue
		}
		action := ruleAction(object)
		if action != "" && action != "route" && action != "reject" {
			// sniff/hijack-dns/resolve and other non-routing actions do not
			// choose an egress.
			continue
		}
		if action == "reject" || ruleOutbound(object) != outboundTag {
			if verdict == RuleVerdictYes {
				return -1, "route_override", false
			}
			return -1, "conditional_or_priority_conflict", false
		}
		// Action is route with the same outbound.
		if !ruleIsSimpleUserRoute(raw, user, outboundTag) {
			return -1, "conditional_or_priority_conflict", false
		}
		candidate = i
		break
	}
	if candidate < 0 {
		return -1, "no_matching_rule", false
	}
	// The outbound must not also be used by another user or a conditional/
	// shared rule; otherwise it is not an exclusive managed outbound.
	for i, raw := range rules {
		if i == candidate {
			continue
		}
		object, _, ok := decodeRouteRule(raw, user)
		if !ok {
			return -1, "invalid_rule", false
		}
		if ruleOutbound(object) != outboundTag {
			continue
		}
		if !ruleIsSimpleUserRoute(raw, user, outboundTag) {
			return -1, "outbound_shared", false
		}
	}
	return candidate, "", true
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
