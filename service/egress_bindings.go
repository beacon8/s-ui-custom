package service

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

const OutboundAddressReasonBinding = "binding"

type managedBindingRule struct {
	ClientId    uint
	OutboundId  uint
	ClientName  string
	OutboundTag string
}

func loadClientNamesByIDsTx(tx *gorm.DB, ids []uint) (map[uint]string, error) {
	names := make(map[uint]string)
	for _, chunk := range chunkUintIDs(normalizeUintList(ids)) {
		var rows []struct {
			Id   uint   `gorm:"column:id"`
			Name string `gorm:"column:name"`
		}
		if err := tx.Model(&model.Client{}).Select("id", "name").Where("id IN ?", chunk).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			names[row.Id] = row.Name
		}
	}
	return names, nil
}

type storedRouteDefinition struct {
	Final    string
	Rules    []json.RawMessage
	RawRoute json.RawMessage
}

type storedRouteParseError struct {
	Section string // "config" or "route"
	Err     error
}

func (e *storedRouteParseError) Error() string { return e.Err.Error() }

// parseStoredRouteValue is the single JSON decoder for the stored base config's
// route section. Callers keep their existing error classifications and
// messages based on the typed Section rather than inspecting error strings.
func parseStoredRouteValue(value string) (storedRouteDefinition, *storedRouteParseError) {
	var out storedRouteDefinition
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(value), &root); err != nil {
		return out, &storedRouteParseError{Section: "config", Err: err}
	}
	rawRoute, ok := root["route"]
	if !ok || len(bytes.TrimSpace(rawRoute)) == 0 || bytes.Equal(bytes.TrimSpace(rawRoute), []byte("null")) {
		return out, nil
	}
	var route struct {
		Final string            `json:"final"`
		Rules []json.RawMessage `json:"rules"`
	}
	if err := json.Unmarshal(rawRoute, &route); err != nil {
		return out, &storedRouteParseError{Section: "route", Err: err}
	}
	out.Final = route.Final
	out.Rules = route.Rules
	out.RawRoute = append(json.RawMessage(nil), rawRoute...)
	return out, nil
}

func readStoredRouteDefinition(tx *gorm.DB) (storedRouteDefinition, *storedRouteParseError, error) {
	var out storedRouteDefinition
	var setting model.Setting
	if err := tx.Where("key = ?", "config").Limit(1).Find(&setting).Error; err != nil {
		return out, nil, err
	}
	value := setting.Value
	if strings.TrimSpace(value) == "" {
		value = defaultConfig
	}
	out, parseErr := parseStoredRouteValue(value)
	return out, parseErr, nil
}

func readStoredRouteConstraints(tx *gorm.DB) (storedRouteDefinition, error) {
	route, parseErr, err := readStoredRouteDefinition(tx)
	if err != nil {
		return route, err
	}
	if parseErr != nil {
		if parseErr.Section == "config" {
			return route, common.NewError("cannot read stored route config: ", parseErr.Err)
		}
		return route, common.NewError("cannot read stored route: ", parseErr.Err)
	}
	return route, nil
}

type routeRuleConstraint struct {
	RuleIndex int
	Action    string
	Outbound  string
	AuthUsers []string
}

func parseRouteRuleConstraints(rules []json.RawMessage) ([]routeRuleConstraint, error) {
	out := make([]routeRuleConstraint, 0, len(rules))
	for i, raw := range rules {
		action, outbound, ok := routeRuleSummaryForConstraints(raw)
		if !ok {
			return nil, common.NewErrorf("manual rule #%d is not a JSON object", i+1)
		}
		if action != "" && action != "route" && action != "reject" {
			continue
		}
		out = append(out, routeRuleConstraint{
			RuleIndex: i + 1,
			Action:    action,
			Outbound:  outbound,
			AuthUsers: database.RouteRuleAuthUsers(raw),
		})
	}
	return out, nil
}

// routeRuleSummaryForConstraints parses one rule once. Action normalization
// matches the existing route summary contract, while the outbound tag is kept
// exactly as stored because the compiled sing-box config matches literal tag
// strings without trimming whitespace.
func routeRuleSummaryForConstraints(raw json.RawMessage) (action, outbound string, ok bool) {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return "", "", false
	}
	if rawAction, exists := object["action"]; exists {
		var value string
		if json.Unmarshal(rawAction, &value) == nil {
			action = strings.TrimSpace(value)
		}
	}
	if rawOutbound, exists := object["outbound"]; exists {
		_ = json.Unmarshal(rawOutbound, &outbound)
	}
	return action, outbound, true
}

type routeConstraintLookup struct {
	tagOwners  map[string]string
	userTags   map[string]string
	firstTag   string
	firstOwner string
	firstBound bool
}

func routeFinalConflictError(tag, owner string) error {
	if owner == "" {
		return common.NewErrorf("route.final %q is exclusively bound; change the binding or route.final before saving", tag)
	}
	return common.NewErrorf("route.final %q is exclusively bound to client %q; change the binding or route.final before saving", tag, owner)
}

type routeFirstDefaultConflict struct {
	err error
}

func (e *routeFirstDefaultConflict) Error() string {
	if e == nil || e.err == nil {
		return "route.final is unset and the first outbound is exclusively bound"
	}
	return e.err.Error()
}

func routeFirstDefaultConflictError(tag, owner string) error {
	if owner == "" {
		return &routeFirstDefaultConflict{err: common.NewErrorf("route.final is unset and the first outbound %q is exclusively bound; set route.final before saving", tag)}
	}
	return &routeFirstDefaultConflict{err: common.NewErrorf("route.final is unset and the first outbound %q is exclusively bound to client %q; set route.final before saving", tag, owner)}
}

func routeRuleOutboundConflictError(ruleIndex int, outbound, owner string) error {
	if owner == "" {
		return common.NewErrorf("manual rule #%d references exclusively bound outbound %q; rebind or remove the binding first", ruleIndex, outbound)
	}
	return common.NewErrorf("manual rule #%d references exclusively bound outbound %q of client %q; rebind or remove the binding first", ruleIndex, outbound, owner)
}

func routeRuleAuthUserConflictError(ruleIndex int, user, boundTag string) error {
	return common.NewErrorf("manual rule #%d targets client %q whose egress is exclusively bound to %q; update the binding or remove the manual rule first", ruleIndex, user, boundTag)
}

func validateRouteRuleConstraints(route storedRouteDefinition, rules []routeRuleConstraint, lookup routeConstraintLookup) error {
	if route.Final != "" {
		if owner, bound := lookup.tagOwners[route.Final]; bound {
			return routeFinalConflictError(route.Final, owner)
		}
	} else if lookup.firstBound {
		return routeFirstDefaultConflictError(lookup.firstTag, lookup.firstOwner)
	}
	for _, rule := range rules {
		if rule.Outbound != "" {
			if owner, bound := lookup.tagOwners[rule.Outbound]; bound {
				return routeRuleOutboundConflictError(rule.RuleIndex, rule.Outbound, owner)
			}
		}
		for _, user := range rule.AuthUsers {
			if boundTag, bound := lookup.userTags[user]; bound {
				return routeRuleAuthUserConflictError(rule.RuleIndex, user, boundTag)
			}
		}
	}
	return nil
}

func routeConstraintLookupFromMaps(tx *gorm.DB, route storedRouteDefinition, tagOwner, boundUsers map[string]string) (routeConstraintLookup, error) {
	lookup := routeConstraintLookup{tagOwners: tagOwner, userTags: boundUsers}
	if route.Final == "" && len(tagOwner) > 0 {
		first, ok, err := firstEffectiveOutbound(tx)
		if err != nil {
			return lookup, err
		}
		if ok {
			if owner, bound := tagOwner[first.Tag]; bound {
				lookup.firstTag = first.Tag
				lookup.firstOwner = owner
				lookup.firstBound = true
			}
		}
	}
	return lookup, nil
}

// validateRouteAgainstBindingMaps applies the existing managed-route invariant
// to explicit tag/user ownership maps without scanning all bindings.
func validateRouteAgainstBindingMaps(tx *gorm.DB, route storedRouteDefinition, tagOwner, boundUsers map[string]string) error {
	rules, err := parseRouteRuleConstraints(route.Rules)
	if err != nil {
		return err
	}
	lookup, err := routeConstraintLookupFromMaps(tx, route, tagOwner, boundUsers)
	if err != nil {
		return err
	}
	return validateRouteRuleConstraints(route, rules, lookup)
}

func validateProspectiveBindingsAgainstStoredRoute(tx *gorm.DB, tagOwner, boundUsers map[string]string) error {
	if len(tagOwner) == 0 && len(boundUsers) == 0 {
		return nil
	}
	route, err := readStoredRouteConstraints(tx)
	if err != nil {
		return err
	}
	return validateRouteAgainstBindingMaps(tx, route, tagOwner, boundUsers)
}

func validateBoundClientNameAgainstStoredConfig(tx *gorm.DB, name, outboundTag string) error {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	return validateProspectiveBindingsAgainstStoredRoute(tx,
		map[string]string{outboundTag: name},
		map[string]string{name: outboundTag})
}

func loadBoundTagOwnersTx(tx *gorm.DB, tags []string) (map[string]string, error) {
	owners := make(map[string]string)
	for _, chunk := range chunkStringIDs(uniqueExactStrings(tags)) {
		var rows []struct {
			Tag        string `gorm:"column:tag"`
			ClientName string `gorm:"column:client_name"`
		}
		err := tx.Table("outbounds").
			Select("outbounds.tag AS tag, COALESCE(clients.name, '') AS client_name").
			Joins("JOIN client_egress_bindings ON client_egress_bindings.outbound_id = outbounds.id").
			Joins("LEFT JOIN clients ON clients.id = client_egress_bindings.client_id").
			Where("outbounds.tag IN ?", chunk).
			Order("outbounds.id ASC, client_egress_bindings.client_id ASC").
			Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if _, exists := owners[row.Tag]; !exists {
				owners[row.Tag] = row.ClientName
			}
		}
	}
	return owners, nil
}

func loadBoundUserTagsTx(tx *gorm.DB, users []string) (map[string]string, error) {
	tags := make(map[string]string)
	for _, chunk := range chunkStringIDs(uniqueExactStrings(users)) {
		var rows []struct {
			Name string `gorm:"column:name"`
			Tag  string `gorm:"column:tag"`
		}
		err := tx.Table("clients").
			Select("clients.name AS name, COALESCE(outbounds.tag, '') AS tag").
			Joins("JOIN client_egress_bindings ON client_egress_bindings.client_id = clients.id").
			Joins("LEFT JOIN outbounds ON outbounds.id = client_egress_bindings.outbound_id").
			Where("clients.name IN ?", chunk).
			Order("clients.id ASC, client_egress_bindings.outbound_id ASC").
			Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if _, exists := tags[row.Name]; !exists {
				tags[row.Name] = row.Tag
			}
		}
	}
	return tags, nil
}

func firstEffectiveOutboundBindingTx(tx *gorm.DB) (tag, owner string, bound, ok bool, err error) {
	var row struct {
		Tag        string `gorm:"column:tag"`
		ClientId   uint   `gorm:"column:client_id"`
		ClientName string `gorm:"column:client_name"`
	}
	err = tx.Table("outbounds").
		Select("outbounds.tag AS tag, COALESCE(client_egress_bindings.client_id, 0) AS client_id, COALESCE(clients.name, '') AS client_name").
		Joins("LEFT JOIN client_egress_bindings ON client_egress_bindings.outbound_id = outbounds.id").
		Joins("LEFT JOIN clients ON clients.id = client_egress_bindings.client_id").
		Order("outbounds.id ASC").
		Limit(1).
		Scan(&row).Error
	if err != nil {
		return "", "", false, false, err
	}
	if row.Tag == "" && row.ClientId == 0 {
		return "", "", false, false, nil
	}
	return row.Tag, row.ClientName, row.ClientId != 0, true, nil
}

// validateStoredRouteAgainstCurrentBindingsTargeted rechecks route.final,
// implicit first outbound, manual/nested auth_user names and top-level outbound
// tags against current committed bindings. References are deduplicated and
// loaded with chunked JOIN queries (no per-reference query and no full binding
// load); incomplete binding rows (missing client/outbound) stay present in maps
// with an empty owner/tag so they are rejected rather than skipped.
func validateStoredRouteAgainstCurrentBindingsTargeted(tx *gorm.DB) error {
	route, err := readStoredRouteConstraints(tx)
	if err != nil {
		return err
	}
	rules, err := parseRouteRuleConstraints(route.Rules)
	if err != nil {
		return err
	}
	tagSet := map[string]bool{}
	userSet := map[string]bool{}
	if route.Final != "" {
		tagSet[route.Final] = true
	}
	for _, rule := range rules {
		if rule.Outbound != "" {
			tagSet[rule.Outbound] = true
		}
		for _, user := range rule.AuthUsers {
			userSet[user] = true
		}
	}
	tags := make([]string, 0, len(tagSet))
	for tag := range tagSet {
		tags = append(tags, tag)
	}
	users := make([]string, 0, len(userSet))
	for user := range userSet {
		users = append(users, user)
	}
	tagOwners, err := loadBoundTagOwnersTx(tx, tags)
	if err != nil {
		return err
	}
	userTags, err := loadBoundUserTagsTx(tx, users)
	if err != nil {
		return err
	}
	lookup := routeConstraintLookup{tagOwners: tagOwners, userTags: userTags}
	if route.Final == "" {
		firstTag, firstOwner, firstBound, ok, err := firstEffectiveOutboundBindingTx(tx)
		if err != nil {
			return err
		}
		if ok {
			lookup.firstTag = firstTag
			lookup.firstOwner = firstOwner
			lookup.firstBound = firstBound
		}
	}
	return validateRouteRuleConstraints(route, rules, lookup)
}

func storedRouteConfigMissingTx(tx *gorm.DB) (bool, error) {
	var setting model.Setting
	res := tx.Where("key = ?", "config").Limit(1).Find(&setting)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 0 || strings.TrimSpace(setting.Value) == "", nil
}

// CreateImportBindings writes one exclusive binding per imported
// client/outbound pair inside the import transaction. Any existing binding on
// an outbound makes the whole batch fail and roll back. It follows the same
// route-config advisory lock protocol as the other managed writers: outbound
// rows are locked in ascending stable-ID order first, then the route lock is
// acquired once (exclusive when a missing base config will be initialized,
// otherwise shared), then current users/outbounds/route constraints are
// revalidated from fresh READ COMMITTED statements before any binding write.
func CreateImportBindings(tx *gorm.DB, clients []*model.Client, outbounds []*model.Outbound) error {
	if len(clients) != len(outbounds) {
		return common.NewError("import binding data is incomplete")
	}
	if len(clients) == 0 {
		return nil
	}
	outboundIDs := make([]uint, 0, len(outbounds))
	for _, o := range outbounds {
		if o == nil || o.Id == 0 {
			return common.NewError("import outbound was not saved")
		}
		if o.Type == "direct" || o.Type == "block" {
			return common.NewErrorf("outbound %q of type %s cannot be an exclusive managed binding", o.Tag, o.Type)
		}
		outboundIDs = append(outboundIDs, o.Id)
	}
	clientIDs := make([]uint, len(clients))
	for i, client := range clients {
		if client == nil || client.Id == 0 {
			return common.NewError("import client was not saved")
		}
		clientIDs[i] = client.Id
	}
	// Ordering: lock client rows first (name lock is already held by the
	// import transaction), then outbound rows in ascending stable-ID order,
	// and only then acquire the route-config lock.
	if err := lockClientResourceRows(tx, clientIDs); err != nil {
		return err
	}
	lockedOutbounds, err := lockOutboundRowsByIDsTx(tx, outboundIDs)
	if err != nil {
		return err
	}
	missingConfig, err := storedRouteConfigMissingTx(tx)
	if err != nil {
		return err
	}
	if missingConfig {
		if err = lockRouteConfigExclusiveTx(tx); err != nil {
			return err
		}
	} else {
		if err = lockRouteConfigSharedTx(tx); err != nil {
			return err
		}
	}
	for _, o := range outbounds {
		locked, ok := lockedOutbounds[o.Id]
		if !ok {
			return common.NewError("import outbound was not saved")
		}
		kind := strings.ToLower(strings.TrimSpace(locked.Type))
		if kind == "direct" || kind == "block" {
			return common.NewErrorf("outbound %q of type %s cannot be an exclusive managed binding", locked.Tag, locked.Type)
		}
	}
	var boundOutbounds []uint
	if err := tx.Model(&model.ClientEgressBinding{}).
		Where("outbound_id IN ?", normalizeUintList(outboundIDs)).
		Pluck("outbound_id", &boundOutbounds).Error; err != nil {
		return err
	}
	if len(boundOutbounds) > 0 {
		boundSet := make(map[uint]bool, len(boundOutbounds))
		for _, id := range boundOutbounds {
			boundSet[id] = true
		}
		for _, o := range outbounds {
			if boundSet[o.Id] {
				return common.NewErrorf("outbound %q is already exclusively bound", o.Tag)
			}
		}
	}
	clientNames, err := loadClientNamesByIDsTx(tx, clientIDs)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	rows := make([]model.ClientEgressBinding, 0, len(clients))
	tagOwner := make(map[string]string, len(clients))
	boundUsers := make(map[string]string, len(clients))
	for i, client := range clients {
		name, ok := clientNames[client.Id]
		if !ok {
			return common.NewError("import client was not saved")
		}
		outbound := lockedOutbounds[outbounds[i].Id]
		tagOwner[outbound.Tag] = name
		boundUsers[name] = outbound.Tag
		rows = append(rows, model.ClientEgressBinding{
			ClientId: client.Id, OutboundId: outbound.Id, CreatedAt: now,
		})
	}
	if err := validateProspectiveBindingsAgainstStoredRoute(tx, tagOwner, boundUsers); err != nil {
		return err
	}
	if err := tx.Create(&rows).Error; err != nil {
		return common.NewError("unable to save exclusive bindings: ", err.Error())
	}
	return nil
}

func loadBindingRules(db *gorm.DB) ([]managedBindingRule, error) {
	var scanned []struct {
		ClientId    uint
		OutboundId  uint
		ClientName  sql.NullString `gorm:"column:client_name"`
		OutboundTag sql.NullString `gorm:"column:outbound_tag"`
	}
	err := db.Table("client_egress_bindings").
		Select("client_egress_bindings.client_id, client_egress_bindings.outbound_id, clients.name AS client_name, outbounds.tag AS outbound_tag").
		Joins("LEFT JOIN clients ON clients.id = client_egress_bindings.client_id").
		Joins("LEFT JOIN outbounds ON outbounds.id = client_egress_bindings.outbound_id").
		Order("client_egress_bindings.client_id ASC").
		Scan(&scanned).Error
	if err != nil {
		return nil, newStorageReadError(err)
	}
	rows := make([]managedBindingRule, 0, len(scanned))
	for _, row := range scanned {
		if !row.ClientName.Valid || !row.OutboundTag.Valid || row.ClientName.String == "" || row.OutboundTag.String == "" {
			return nil, common.NewError("managed route bindings reference incomplete client or outbound data")
		}
		rows = append(rows, managedBindingRule{
			ClientId:    row.ClientId,
			OutboundId:  row.OutboundId,
			ClientName:  row.ClientName.String,
			OutboundTag: row.OutboundTag.String,
		})
	}
	return rows, nil
}

// exactManagedRulePair returns the single auth_user/outbound pair only when
// the rule is exactly a generated managed rule signature using the literal
// outbound tag (no whitespace trimming, unlike the legacy public helper).
func exactManagedRulePair(raw json.RawMessage) (user, outbound string, ok bool) {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return "", "", false
	}
	action := ""
	if rawAction, exists := object["action"]; exists {
		var value string
		if json.Unmarshal(rawAction, &value) == nil {
			action = strings.TrimSpace(value)
		}
	}
	if action != "" && action != "route" {
		return "", "", false
	}
	if rawType, exists := object["type"]; exists {
		var ruleType string
		if json.Unmarshal(rawType, &ruleType) == nil && ruleType == "logical" {
			return "", "", false
		}
	}
	if rawInvert, exists := object["invert"]; exists {
		var invert bool
		if json.Unmarshal(rawInvert, &invert) == nil && invert {
			return "", "", false
		}
	}
	for key := range object {
		if key != "auth_user" && key != "action" && key != "outbound" {
			return "", "", false
		}
	}
	rawUsers, exists := object["auth_user"]
	if !exists {
		return "", "", false
	}
	var users []string
	if json.Unmarshal(rawUsers, &users) != nil {
		var single string
		if json.Unmarshal(rawUsers, &single) != nil {
			return "", "", false
		}
		users = []string{single}
	}
	if len(users) != 1 || users[0] == "" {
		return "", "", false
	}
	rawOutbound, exists := object["outbound"]
	if !exists {
		return "", "", false
	}
	if json.Unmarshal(rawOutbound, &outbound) != nil || outbound == "" {
		return "", "", false
	}
	return users[0], outbound, true
}

func bindingPairSet(rows []managedBindingRule) [][2]string {
	pairs := make([][2]string, 0, len(rows))
	for _, row := range rows {
		pairs = append(pairs, [2]string{row.ClientName, row.OutboundTag})
	}
	return pairs
}

// injectManagedRouteRules adds the generated auth_user rules for managed
// bindings after the leading sniff/hijack-dns rules. Generated rules already
// present in the input are stripped first, so saving the whole config from the
// admin UI cannot duplicate them. Manual rules keep their relative order.
func injectManagedRouteRules(db *gorm.DB, routeRaw json.RawMessage) (json.RawMessage, error) {
	rows, err := loadBindingRules(db)
	if err != nil {
		return nil, err
	}
	route := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(routeRaw)) > 0 && !bytes.Equal(bytes.TrimSpace(routeRaw), []byte("null")) {
		if err := json.Unmarshal(routeRaw, &route); err != nil {
			return nil, common.NewError("cannot read route: ", err.Error())
		}
	}
	var rules []json.RawMessage
	if raw, ok := route["rules"]; ok && len(bytes.TrimSpace(raw)) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if err := json.Unmarshal(raw, &rules); err != nil {
			return nil, common.NewError("cannot read route rules: ", err.Error())
		}
	}
	pairs := make(map[string]bool, len(rows))
	for _, row := range rows {
		pairs[row.ClientName+"\x00"+row.OutboundTag] = true
	}
	filtered := make([]json.RawMessage, 0, len(rules))
	for _, rule := range rules {
		if user, tag, ok := exactManagedRulePair(rule); ok && pairs[user+"\x00"+tag] {
			continue
		}
		filtered = append(filtered, rule)
	}
	if len(rows) == 0 {
		if len(filtered) == len(rules) {
			return routeRaw, nil
		}
	} else {
		insertAt := 0
		for insertAt < len(filtered) {
			var probe struct {
				Action string `json:"action"`
			}
			if err := json.Unmarshal(filtered[insertAt], &probe); err != nil {
				break
			}
			if probe.Action == "sniff" || probe.Action == "hijack-dns" {
				insertAt++
				continue
			}
			break
		}
		merged := make([]json.RawMessage, 0, len(filtered)+len(rows))
		merged = append(merged, filtered[:insertAt]...)
		for _, row := range rows {
			encoded, err := json.Marshal(map[string]any{
				"auth_user": []string{row.ClientName},
				"action":    "route",
				"outbound":  row.OutboundTag,
			})
			if err != nil {
				return nil, err
			}
			merged = append(merged, encoded)
		}
		merged = append(merged, filtered[insertAt:]...)
		filtered = merged
	}
	encodedRules, err := json.Marshal(filtered)
	if err != nil {
		return nil, err
	}
	route["rules"] = encodedRules
	encodedRoute, err := json.Marshal(route)
	if err != nil {
		return nil, err
	}
	return encodedRoute, nil
}

// stripManagedRouteRules removes the canonical generated managed block before
// a full base-config save is stored. If a managed rule was moved out of the
// leading block, duplicated, or partially removed, the save is rejected with an
// explicit error instead of silently reordering the operator's rules. Unknown
// top-level keys and manual rules are preserved raw.
func stripManagedRouteRules(db *gorm.DB, data json.RawMessage) (json.RawMessage, error) {
	rows, err := loadBindingRules(db)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return data, nil
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, common.NewError("cannot read config: ", err.Error())
	}
	rawRoute, ok := config["route"]
	if !ok || len(bytes.TrimSpace(rawRoute)) == 0 || bytes.Equal(bytes.TrimSpace(rawRoute), []byte("null")) {
		return data, nil
	}
	var route map[string]json.RawMessage
	if err := json.Unmarshal(rawRoute, &route); err != nil {
		return nil, common.NewError("cannot read route: ", err.Error())
	}
	var rules []json.RawMessage
	if raw, ok := route["rules"]; ok && len(bytes.TrimSpace(raw)) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if err := json.Unmarshal(raw, &rules); err != nil {
			return nil, common.NewError("cannot read route rules: ", err.Error())
		}
	}
	expected := make(map[string]bool, len(rows))
	owner := make(map[string]string, len(rows))
	for _, row := range rows {
		key := row.ClientName + "\x00" + row.OutboundTag
		expected[key] = true
		owner[key] = row.ClientName
	}
	type parsedPair struct {
		key string
		ok  bool
	}
	rulePairs := make([]parsedPair, len(rules))
	hasManaged := false
	for i, rule := range rules {
		if user, tag, ok := exactManagedRulePair(rule); ok {
			key := user + "\x00" + tag
			rulePairs[i] = parsedPair{key: key, ok: expected[key]}
			if rulePairs[i].ok {
				hasManaged = true
			}
		}
	}
	if !hasManaged {
		return data, nil
	}
	insertAt := 0
	for insertAt < len(rules) {
		action, _, ok := database.RouteRuleSummary(rules[insertAt])
		if !ok {
			break
		}
		if action == "sniff" || action == "hijack-dns" {
			insertAt++
			continue
		}
		break
	}
	if insertAt+len(expected) > len(rules) {
		return nil, common.NewError("the managed route block is incomplete or was moved; keep the generated auth_user rules together after sniff/hijack-dns")
	}
	seen := make(map[string]bool, len(expected))
	for i := insertAt; i < insertAt+len(expected); i++ {
		pair := rulePairs[i]
		if !pair.ok {
			return nil, common.NewErrorf("managed route rules were moved or modified at rule #%d; rebind through the exclusive binding instead of editing generated rules", i+1)
		}
		if seen[pair.key] {
			return nil, common.NewErrorf("duplicate managed route rule at rule #%d", i+1)
		}
		seen[pair.key] = true
	}
	if len(seen) != len(expected) {
		return nil, common.NewError("the managed route block is incomplete; all exclusive bindings must keep their generated rules together")
	}
	for i := insertAt + len(expected); i < len(rules); i++ {
		if rulePairs[i].ok {
			return nil, common.NewErrorf("managed route rule was moved after manual rules (rule #%d); update the binding instead", i+1)
		}
	}
	kept := make([]json.RawMessage, 0, len(rules)-len(expected))
	kept = append(kept, rules[:insertAt]...)
	kept = append(kept, rules[insertAt+len(expected):]...)
	encodedRules, err := json.Marshal(kept)
	if err != nil {
		return nil, err
	}
	route["rules"] = encodedRules
	encodedRoute, err := json.Marshal(route)
	if err != nil {
		return nil, err
	}
	config["route"] = encodedRoute
	encoded, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

// validateBindingsAgainstManualRules rejects a config save that would break an
// exclusive binding: a manual rule using a bound outbound tag, route.final
// pointing at it, or a manual rule explicitly naming a bound client. Global
// manual rules (domain/port/etc.) and rules for unbound users stay legal.
func validateBindingsAgainstManualRules(db *gorm.DB, data json.RawMessage) error {
	rows, err := loadBindingRules(db)
	if err != nil || len(rows) == 0 {
		return err
	}
	tagOwner := make(map[string]string, len(rows))
	boundUsers := make(map[string]string, len(rows))
	for _, row := range rows {
		tagOwner[row.OutboundTag] = row.ClientName
		boundUsers[row.ClientName] = row.OutboundTag
	}
	route, parseErr := parseStoredRouteValue(string(data))
	if parseErr != nil {
		if parseErr.Section == "config" {
			return common.NewError("cannot read config: ", parseErr.Err)
		}
		return common.NewError("cannot read route: ", parseErr.Err)
	}
	rules, err := parseRouteRuleConstraints(route.Rules)
	if err != nil {
		return err
	}
	lookup, err := routeConstraintLookupFromMaps(db, route, tagOwner, boundUsers)
	if err != nil {
		return err
	}
	return validateRouteRuleConstraints(route, rules, lookup)
}

func loadClientBindingsTx(tx *gorm.DB, clientIDs []uint) ([]model.ClientEgressBinding, error) {
	ids := normalizeUintList(clientIDs)
	var rows []model.ClientEgressBinding
	for _, chunk := range chunkUintIDs(ids) {
		var batch []model.ClientEgressBinding
		if err := tx.Where("client_id IN ?", chunk).Order("client_id ASC").Find(&batch).Error; err != nil {
			return nil, err
		}
		rows = append(rows, batch...)
	}
	return rows, nil
}

func sameClientBindingSet(a, b []model.ClientEgressBinding) bool {
	if len(a) != len(b) {
		return false
	}
	byClient := make(map[uint]uint, len(a))
	for _, row := range a {
		byClient[row.ClientId] = row.OutboundId
	}
	for _, row := range b {
		if outboundID, ok := byClient[row.ClientId]; !ok || outboundID != row.OutboundId {
			return false
		}
	}
	return true
}

type clientRouteRemovalPlan struct {
	setting       model.Setting
	removed       bool
	encodedValue  string
	candidateTags []string
}

func planClientRouteRemoval(tx *gorm.DB, names map[string]bool) (clientRouteRemovalPlan, error) {
	var plan clientRouteRemovalPlan
	if len(names) == 0 {
		return plan, nil
	}
	var setting model.Setting
	if err := tx.Where("key = ?", "config").Limit(1).Find(&setting).Error; err != nil {
		return plan, err
	}
	if strings.TrimSpace(setting.Value) == "" {
		return plan, nil
	}
	var cfg SingBoxConfig
	if err := json.Unmarshal([]byte(setting.Value), &cfg); err != nil {
		return plan, common.NewError("cannot read the stored route config: ", err)
	}
	route := map[string]json.RawMessage{}
	if len(cfg.Route) > 0 {
		if err := json.Unmarshal(cfg.Route, &route); err != nil {
			return plan, common.NewError("cannot read route: ", err)
		}
	}
	var rules []json.RawMessage
	if raw, ok := route["rules"]; ok && len(raw) > 0 {
		if err := json.Unmarshal(raw, &rules); err != nil {
			return plan, common.NewError("cannot read route rules: ", err)
		}
	}
	removedTags := make(map[string]bool)
	removedRule := false
	kept := make([]json.RawMessage, 0, len(rules))
	for _, rule := range rules {
		var probe struct {
			AuthUser json.RawMessage `json:"auth_user"`
			Action   string          `json:"action"`
			Outbound string          `json:"outbound"`
			Type     string          `json:"type"`
			Invert   bool            `json:"invert"`
		}
		if err := json.Unmarshal(rule, &probe); err != nil {
			kept = append(kept, rule)
			continue
		}
		users := authUserNames(probe.AuthUser)
		// Only simple top-level auth_user rules are safe to delete. Logical or
		// inverted rules, including nested rules inside them, stay untouched.
		if len(users) == 0 || probe.Type == "logical" || probe.Invert {
			kept = append(kept, rule)
			continue
		}
		allDeleted := true
		for _, user := range users {
			if !names[user] {
				allDeleted = false
				break
			}
		}
		if !allDeleted {
			kept = append(kept, rule)
			continue
		}
		if probe.Outbound != "" {
			removedTags[probe.Outbound] = true
		}
		removedRule = true
	}
	if !removedRule {
		return plan, nil
	}
	encodedRules, err := json.Marshal(kept)
	if err != nil {
		return plan, err
	}
	route["rules"] = encodedRules
	encodedRoute, err := json.Marshal(route)
	if err != nil {
		return plan, err
	}
	cfg.Route = encodedRoute
	encodedConfig, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return plan, err
	}
	// Retained rules can reference outbounds at any depth (logical nesting,
	// etc.) and route.final is always a live reference. Exclude every
	// referenced tag before choosing legacy rows to lock/clean.
	referenced := make(map[string]bool)
	var routeValue any
	if err := json.Unmarshal(encodedRoute, &routeValue); err != nil {
		return plan, err
	}
	collectOutboundTags(routeValue, referenced)
	candidates := make([]string, 0, len(removedTags))
	for tag := range removedTags {
		if !referenced[tag] {
			candidates = append(candidates, tag)
		}
	}
	plan.setting = setting
	plan.removed = true
	plan.encodedValue = string(encodedConfig)
	plan.candidateTags = uniqueExactStrings(candidates)
	return plan, nil
}

func deleteClientResources(tx *gorm.DB, names map[string]bool, clientIDs []uint) (bool, error) {
	if len(clientIDs) == 0 {
		return false, nil
	}
	ids := normalizeUintList(clientIDs)
	removed, err := loadClientBindingsTx(tx, ids)
	if err != nil {
		return false, err
	}
	routePlan, err := planClientRouteRemoval(tx, names)
	if err != nil {
		return false, err
	}
	legacyRowsByTag := make(map[string]model.Outbound)
	if len(routePlan.candidateTags) > 0 {
		legacyRowsByTag, err = loadOutboundsByTagsTx(tx, routePlan.candidateTags)
		if err != nil {
			return false, err
		}
	}
	if len(removed) == 0 && !routePlan.removed {
		return false, nil
	}
	outboundIDs := make([]uint, 0, len(removed)+len(legacyRowsByTag))
	for _, binding := range removed {
		outboundIDs = append(outboundIDs, binding.OutboundId)
	}
	for _, row := range legacyRowsByTag {
		outboundIDs = append(outboundIDs, row.Id)
	}
	// Ordering: client rows/names are already locked by the caller; lock every
	// involved outbound row in ascending stable-ID order before taking the
	// route-config exclusive lock. No additional row lock is attempted after
	// the route lock is held.
	lockedOutbounds, err := lockOutboundRowsByIDsTx(tx, outboundIDs)
	if err != nil {
		return false, err
	}
	if err := lockRouteConfigExclusiveTx(tx); err != nil {
		return false, err
	}
	current, err := loadClientBindingsTx(tx, ids)
	if err != nil {
		return false, err
	}
	if !sameClientBindingSet(removed, current) {
		return false, common.NewError("client egress bindings changed during client deletion")
	}
	// Match legacy candidates against the exact rows locked above. A row that
	// existed under the planned tag must still have the same stable ID and tag;
	// an initially missing tag is simply not part of the deletion plan, so a
	// row created later with that tag is never touched.
	legacyIDs := make([]uint, 0, len(legacyRowsByTag))
	for tag, row := range legacyRowsByTag {
		lockedRow, ok := lockedOutbounds[row.Id]
		if !ok || lockedRow.Tag != tag {
			return false, common.NewErrorf("outbound %q changed during client deletion", tag)
		}
		legacyIDs = append(legacyIDs, row.Id)
	}
	for _, chunk := range chunkUintIDs(ids) {
		if err := tx.Where("client_id IN ?", chunk).Delete(&model.ClientEgressBinding{}).Error; err != nil {
			return false, err
		}
	}
	if routePlan.removed {
		res := tx.Model(&model.Setting{}).
			Where("id = ? AND key = ? AND value = ?", routePlan.setting.Id, "config", routePlan.setting.Value).
			Update("value", routePlan.encodedValue)
		if res.Error != nil {
			return false, res.Error
		}
		if res.RowsAffected != 1 {
			return false, common.NewError("stored route config changed during client deletion")
		}
	}
	cleanupIDs := make([]uint, 0, len(removed)+len(legacyIDs))
	for _, binding := range removed {
		if _, ok := lockedOutbounds[binding.OutboundId]; ok {
			cleanupIDs = append(cleanupIDs, binding.OutboundId)
		}
	}
	cleanupIDs = append(cleanupIDs, legacyIDs...)
	if err := cleanupDeletedOutboundIDs(tx, cleanupIDs); err != nil {
		return false, err
	}
	// Revalidate the effective stored route under the exclusive lock after
	// deleting bindings/routes/outbounds: route.final/首有效出站 and manual
	// rule outbound/auth_user references must still match the remaining
	// committed bindings. Queries are targeted per rule/tag/user.
	if err := validateStoredRouteAgainstCurrentBindingsTargeted(tx); err != nil {
		return false, err
	}
	return routePlan.removed || len(removed) > 0, nil
}

func deleteBindingForOutboundTx(tx *gorm.DB, outboundID uint) error {
	if outboundID == 0 {
		return nil
	}
	return tx.Where("outbound_id = ?", outboundID).Delete(&model.ClientEgressBinding{}).Error
}

func storedConfigReferencedOutboundTags(tx *gorm.DB) (map[string]bool, error) {
	referenced := make(map[string]bool)
	route, parseErr, err := readStoredRouteDefinition(tx)
	if err != nil {
		return nil, err
	}
	if parseErr != nil {
		if parseErr.Section == "config" {
			return nil, common.NewError("cannot read stored route config: ", parseErr.Err)
		}
		return nil, common.NewError("cannot read route: ", parseErr.Err)
	}
	if len(route.RawRoute) == 0 {
		return referenced, nil
	}
	var value any
	if err := json.Unmarshal(route.RawRoute, &value); err != nil {
		return nil, common.NewError("cannot read route: ", err)
	}
	collectOutboundTags(value, referenced)
	return referenced, nil
}

func collectOutboundTags(value any, out map[string]bool) {
	switch typed := value.(type) {
	case map[string]any:
		for k, v := range typed {
			if k == "outbound" || k == "final" {
				if s, ok := v.(string); ok && s != "" {
					out[s] = true
				}
			}
			collectOutboundTags(v, out)
		}
	case []any:
		for _, item := range typed {
			collectOutboundTags(item, out)
		}
	}
}

// cleanupDeletedOutboundIDs removes the given stable outbound IDs unless a
// remaining client binding, a stored route reference/final, or a built-in
// direct/block type keeps them. IDs are deduplicated and deleted in chunks.
func cleanupDeletedOutboundIDs(tx *gorm.DB, ids []uint) error {
	uniqueIDs := normalizeUintList(ids)
	if len(uniqueIDs) == 0 {
		return nil
	}
	outboundByID := make(map[uint]model.Outbound, len(uniqueIDs))
	for _, chunk := range chunkUintIDs(uniqueIDs) {
		var rows []model.Outbound
		if err := tx.Where("id IN ?", chunk).Find(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			outboundByID[row.Id] = row
		}
	}
	stillBound := make(map[uint]bool)
	var countRows []struct {
		OutboundId uint
		Count      int64
	}
	for _, chunk := range chunkUintIDs(uniqueIDs) {
		var rows []struct {
			OutboundId uint
			Count      int64
		}
		if err := tx.Model(&model.ClientEgressBinding{}).
			Select("outbound_id, COUNT(*) AS count").
			Where("outbound_id IN ?", chunk).
			Group("outbound_id").Scan(&rows).Error; err != nil {
			return err
		}
		countRows = append(countRows, rows...)
	}
	for _, row := range countRows {
		if row.Count > 0 {
			stillBound[row.OutboundId] = true
		}
	}
	referencedTags, err := storedConfigReferencedOutboundTags(tx)
	if err != nil {
		return err
	}
	toDelete := make([]uint, 0, len(uniqueIDs))
	for _, id := range uniqueIDs {
		outbound, ok := outboundByID[id]
		if !ok || stillBound[id] || referencedTags[outbound.Tag] {
			continue
		}
		if outbound.Type == "direct" || outbound.Type == "block" {
			continue
		}
		toDelete = append(toDelete, id)
	}
	for _, chunk := range chunkUintIDs(toDelete) {
		if err := tx.Where("id IN ?", chunk).Delete(&model.Outbound{}).Error; err != nil {
			return err
		}
	}
	return nil
}

// loadBindingAddresses resolves the page's users through their stable bindings
// in a constant number of queries. It never builds the whole core config or
// scans route rules.
func loadBindingAddresses(db *gorm.DB, names []string) (map[string]OutboundAddress, error) {
	result := make(map[string]OutboundAddress)
	if len(names) == 0 {
		return result, nil
	}
	type row struct {
		ClientId   uint
		Name       string
		OutboundId uint
		Tag        string
		Type       string
		Options    []byte
	}
	for start := 0; start < len(names); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(names) {
			end = len(names)
		}
		var rows []row
		err := db.Table("clients").
			Select("clients.id AS client_id, clients.name AS name, outbounds.id AS outbound_id, outbounds.tag AS tag, outbounds.type AS type, outbounds.options AS options").
			Joins("JOIN client_egress_bindings ON client_egress_bindings.client_id = clients.id").
			Joins("JOIN outbounds ON outbounds.id = client_egress_bindings.outbound_id").
			Where("clients.name IN ?", names[start:end]).
			Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			addr := OutboundAddress{Outbound: r.Tag, Type: r.Type, RuleIndex: -1}
			var options struct {
				Server     string `json:"server"`
				ServerPort uint16 `json:"server_port"`
			}
			if len(r.Options) > 0 {
				_ = json.Unmarshal(r.Options, &options)
			}
			switch {
			case strings.EqualFold(r.Type, "direct"):
				addr.Status = OutboundAddressStatusDirect
				addr.Reason = "direct"
			case strings.EqualFold(r.Type, "selector") || strings.EqualFold(r.Type, "urltest"):
				addr.Status = OutboundAddressStatusMulti
				addr.Reason = strings.ToLower(r.Type)
			case strings.EqualFold(r.Type, "block"):
				addr = OutboundAddress{Status: OutboundAddressStatusUnbound, Reason: "reject", RuleIndex: -1}
			case strings.TrimSpace(options.Server) != "":
				addr.Status = OutboundAddressStatusOK
				addr.Address = strings.TrimSpace(options.Server)
				addr.Port = options.ServerPort
				addr.Reason = OutboundAddressReasonBinding
			default:
				addr.Status = OutboundAddressStatusNone
				addr.Reason = "no-address"
			}
			result[r.Name] = addr
		}
	}
	return result, nil
}

// GetBindingByClientIDs is a small read helper for projections/tests.
func GetBindingByClientIDs(db *gorm.DB, clientIDs []uint) (map[uint]uint, error) {
	if db == nil {
		db = database.GetDB()
	}
	out := make(map[uint]uint)
	if len(clientIDs) == 0 {
		return out, nil
	}
	for start := 0; start < len(clientIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(clientIDs) {
			end = len(clientIDs)
		}
		var rows []model.ClientEgressBinding
		if err := db.Where("client_id IN ?", clientIDs[start:end]).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.ClientId] = row.OutboundId
		}
	}
	return out, nil
}

// firstEffectiveOutbound returns the outbound that sing-box would treat as the
// implicit default when route.final is unset. It uses the same DB scan order as
// OutboundService.GetAllConfig; it never guesses or rewrites route.final.
// firstEffectiveOutbound returns the first outbound in the same stable order
// used by OutboundService.GetAllConfig (primary key ascending when no explicit
// position exists). It avoids reading full options rows for every outbound.
func firstEffectiveOutbound(db *gorm.DB) (model.Outbound, bool, error) {
	var outbound model.Outbound
	res := db.Model(&model.Outbound{}).Select("id", "tag").Order("id ASC").Limit(1).Scan(&outbound)
	if res.Error != nil {
		return model.Outbound{}, false, res.Error
	}
	if res.RowsAffected == 0 || outbound.Id == 0 {
		return model.Outbound{}, false, nil
	}
	return outbound, true, nil
}

func isBoundOutbound(tx *gorm.DB, outboundID uint) (bool, error) {
	var count int64
	if err := tx.Model(&model.ClientEgressBinding{}).Where("outbound_id = ?", outboundID).Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

func routeFinalFromStoredConfig(tx *gorm.DB) (string, error) {
	route, parseErr, err := readStoredRouteDefinition(tx)
	if err != nil {
		return "", err
	}
	if parseErr != nil {
		return "", common.NewError("cannot read stored route config: ", parseErr.Err)
	}
	return route.Final, nil
}

// validateManagedOutboundChange rejects changes that would turn an exclusively
// bound outbound into direct/block, break manual references/route.final by a
// tag rename, or leave it as the implicit default while route.final is unset.
func validateManagedOutboundChange(tx *gorm.DB, existing model.Outbound, edited model.Outbound, tagChanged bool) error {
	_, err := validateManagedOutboundChangeStatus(tx, existing, edited, tagChanged)
	return err
}

// validateManagedOutboundChangeStatus validates the existing managed-outbound
// invariants and also returns whether the row is exclusively bound, so the
// single-row edit path does not need a second identical binding query.
func validateManagedOutboundChangeStatus(tx *gorm.DB, existing model.Outbound, edited model.Outbound, tagChanged bool) (bool, error) {
	bound, err := isBoundOutbound(tx, existing.Id)
	if err != nil {
		return false, err
	}
	return validateManagedOutboundChangeStatusWithBound(tx, existing, edited, tagChanged, bound)
}

func validateManagedOutboundChangeStatusWithBound(tx *gorm.DB, existing model.Outbound, edited model.Outbound, tagChanged bool, bound bool) (bool, error) {
	if !bound {
		return false, nil
	}
	kind := strings.ToLower(strings.TrimSpace(edited.Type))
	if kind == "direct" || kind == "block" {
		return true, common.NewErrorf("outbound %q is exclusively bound; it cannot be changed to type %q", existing.Tag, edited.Type)
	}
	if tagChanged {
		refs, err := storedConfigReferencedOutboundTags(tx)
		if err != nil {
			return true, err
		}
		if refs[existing.Tag] {
			return true, common.NewErrorf("cannot rename exclusively bound outbound %q: the old tag is referenced by a manual route or route.final", existing.Tag)
		}
		if refs[edited.Tag] {
			return true, common.NewErrorf("cannot rename exclusively bound outbound to %q: the new tag is referenced by a manual route or route.final", edited.Tag)
		}
	}
	final, err := routeFinalFromStoredConfig(tx)
	if err != nil {
		return true, err
	}
	if final == "" {
		first, ok, err := firstEffectiveOutbound(tx)
		if err != nil {
			return true, err
		}
		if ok && first.Id == edited.Id {
			return true, common.NewErrorf("route.final is unset and outbound %q would remain the implicit default; set route.final before changing an exclusively bound outbound", edited.Tag)
		}
	}
	return true, nil
}

// ensureNoBoundImplicitDefault rejects a prospective config where route.final
// is unset and the first declared outbound is exclusively bound: sing-box would
// use it as the default for every unbound user, sharing an exclusive exit.
func ensureNoBoundImplicitDefault(db *gorm.DB, routeRaw json.RawMessage, outboundsJSON []json.RawMessage, extraBoundTags map[string]bool) error {
	var route struct {
		Final string `json:"final"`
	}
	if len(bytes.TrimSpace(routeRaw)) > 0 && !bytes.Equal(bytes.TrimSpace(routeRaw), []byte("null")) {
		if err := json.Unmarshal(routeRaw, &route); err != nil {
			return common.NewError("cannot read route: ", err.Error())
		}
	}
	if route.Final != "" || len(outboundsJSON) == 0 {
		return nil
	}
	var first struct {
		Tag string `json:"tag"`
	}
	if err := json.Unmarshal(outboundsJSON[0], &first); err != nil || first.Tag == "" {
		return nil
	}
	if extraBoundTags[first.Tag] {
		return common.NewErrorf("route.final is unset and the first outbound %q would be exclusively bound after this change; configure route.final before this change", first.Tag)
	}
	rows, err := loadBindingRules(db)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.OutboundTag == first.Tag {
			return common.NewErrorf("route.final is unset and the first outbound %q is exclusively bound to client %q; configure route.final before this change", first.Tag, row.ClientName)
		}
	}
	return nil
}

// validateNoBoundImplicitDefaultAfterChange checks the effective outbound
// order after a pending new/edit/delete when route.final is unset. Any
// exclusively bound outbound at the head would become sing-box's implicit
// default for every unbound user, so the change is rejected explicitly.
// Explicit route.final is never guessed or rewritten here.
func validateNoBoundImplicitDefaultAfterChange(tx *gorm.DB, removedID uint, updated *model.Outbound) error {
	final, err := routeFinalFromStoredConfig(tx)
	if err != nil {
		return err
	}
	if final != "" {
		return nil
	}
	var first model.Outbound
	q := tx.Model(&model.Outbound{}).Select("id", "tag")
	if removedID != 0 {
		q = q.Where("id <> ?", removedID)
	}
	if err := q.Order("id ASC").Limit(1).Scan(&first).Error; err != nil {
		return err
	}
	if first.Id == 0 {
		return nil
	}
	if updated != nil && updated.Id == first.Id {
		first.Id = updated.Id
		first.Tag = updated.Tag
	}
	bound, err := isBoundOutbound(tx, first.Id)
	if err != nil {
		return err
	}
	if !bound {
		return nil
	}
	var binding model.ClientEgressBinding
	owner := ""
	if err := tx.Where("outbound_id = ?", first.Id).Limit(1).Find(&binding).Error; err == nil && binding.ClientId != 0 {
		var client model.Client
		if err := tx.Select("name").First(&client, binding.ClientId).Error; err == nil {
			owner = client.Name
		}
	}
	if owner != "" {
		return common.NewErrorf("route.final is unset and the first effective outbound %q would be the implicitly shared default of exclusively bound client %q; set route.final or keep an unbound default outbound", first.Tag, owner)
	}
	return common.NewErrorf("route.final is unset and the first effective outbound %q would be an implicitly shared default for an exclusively bound client; set route.final first", first.Tag)
}
