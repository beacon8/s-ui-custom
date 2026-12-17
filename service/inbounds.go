package service

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/protocol/vless"
	"github.com/alireza0/s-ui/core/usageorigin"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util"
	"github.com/alireza0/s-ui/util/common"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/auth"
	"gorm.io/gorm"
)

type InboundService struct {
	ClientService
}

func (s *InboundService) Get(ids string) (*[]map[string]interface{}, error) {
	if ids == "" {
		return s.GetAll()
	}
	return s.getById(ids)
}

func (s *InboundService) getById(ids string) (*[]map[string]interface{}, error) {
	var inbound []model.Inbound
	var result []map[string]interface{}
	db := database.GetDB()
	err := db.Model(model.Inbound{}).Where("id in ?", strings.Split(ids, ",")).Scan(&inbound).Error
	if err != nil {
		return nil, err
	}
	for _, inb := range inbound {
		inbData, err := inb.MarshalFull()
		if err != nil {
			return nil, err
		}
		result = append(result, *inbData)
	}
	return &result, nil
}

func (s *InboundService) GetAll() (*[]map[string]interface{}, error) {
	db := database.GetDB()
	inbounds := []model.Inbound{}
	err := db.Model(model.Inbound{}).Scan(&inbounds).Error
	if err != nil {
		return nil, err
	}
	var data []map[string]interface{}
	for _, inbound := range inbounds {
		var shadowtls_version uint
		ss_managed := false
		inbData := map[string]interface{}{
			"id":     inbound.Id,
			"type":   inbound.Type,
			"tag":    inbound.Tag,
			"enable": inbound.Enable,
			"tls_id": inbound.TlsId,
		}
		if len(inbound.ProxyProtocol) > 0 {
			inbData["proxyProtocol"] = inbound.ProxyProtocol
		}
		if inbound.Options != nil {
			var restFields map[string]json.RawMessage
			if err := json.Unmarshal(inbound.Options, &restFields); err != nil {
				return nil, err
			}
			inbData["listen"] = restFields["listen"]
			inbData["listen_port"] = restFields["listen_port"]
			if inbound.Type == "shadowtls" {
				json.Unmarshal(restFields["version"], &shadowtls_version)
			}
			if inbound.Type == "shadowsocks" {
				json.Unmarshal(restFields["managed"], &ss_managed)
			}
		}
		if s.hasUser(inbound.Type) &&
			!(inbound.Type == "shadowtls" && shadowtls_version < 3) &&
			!(inbound.Type == "shadowsocks" && ss_managed) {
			users := []string{}
			users, err = clientNamesByInbound(db, inbound.Id, false)
			if err != nil {
				return nil, err
			}
			inbData["users"] = users
		}

		data = append(data, inbData)
	}
	return &data, nil
}

func (s *InboundService) FromIds(ids []uint) ([]*model.Inbound, error) {
	db := database.GetDB()
	inbounds := []*model.Inbound{}
	err := db.Model(model.Inbound{}).Where("id in ?", ids).Scan(&inbounds).Error
	if err != nil {
		return nil, err
	}
	return inbounds, nil
}

// proxyProtocolOptions is the panel-side shape stored on the inbound row. It
// is deliberately not part of the sing-box JSON. Enabled is a pointer so an
// old caller that only knows the boolean switch is still distinguishable from
// one that sends the new mode field.
type proxyProtocolOptions struct {
	Enabled       *bool    `json:"enabled,omitempty"`
	Mode          string   `json:"mode,omitempty"`
	TrustedCidrs  []string `json:"trustedCidrs"`
	HeaderTimeout int      `json:"headerTimeout"`
}

const (
	// New TCP inbounds default to auto detection: relays may send a header,
	// while a direct client or a relay without the header keeps working.
	defaultProxyTrustedCIDR          = "0.0.0.0/0"
	defaultProxyHeaderTimeoutSeconds = 5
)

// proxyProtocolInboundTypes matches the frontend list: these protocols read
// the PROXY header from a TCP listener before their own handshake. QUIC/UDP
// inbounds and listenerless types are not included.
var proxyProtocolInboundTypes = map[string]bool{
	"mixed":       true,
	"socks":       true,
	"http":        true,
	"shadowsocks": true,
	"snell":       true,
	"vmess":       true,
	"trojan":      true,
	"naive":       true,
	"shadowtls":   true,
	"vless":       true,
	"anytls":      true,
}

func cleanTrustedCidrs(values []string) []string {
	cleaned := make([]string, 0, len(values))
	for _, cidr := range values {
		cidr = strings.TrimSpace(cidr)
		if cidr != "" {
			cleaned = append(cleaned, cidr)
		}
	}
	return cleaned
}

func marshalProxyProtocolOptions(mode core.ProxyProtocolMode, cidrs []string, headerTimeout int) json.RawMessage {
	enabled := mode.Enabled()
	encoded, err := json.Marshal(proxyProtocolOptions{
		Enabled:       &enabled,
		Mode:          string(mode),
		TrustedCidrs:  cidrs,
		HeaderTimeout: headerTimeout,
	})
	if err != nil {
		return nil
	}
	return encoded
}

// defaultProxyProtocolOptions is applied only when a new TCP inbound omits the
// whole policy. Existing rows are never rewritten by a migration.
func defaultProxyProtocolOptions() json.RawMessage {
	return marshalProxyProtocolOptions(core.ProxyProtocolModeAuto,
		[]string{defaultProxyTrustedCIDR}, defaultProxyHeaderTimeoutSeconds)
}

// parseProxyProtocolOptions maps both the current mode field and the legacy
// boolean switch. A missing policy is off, enabled=true without a mode stays
// strict, and an explicit mode is authoritative.
func parseProxyProtocolOptions(raw json.RawMessage) (proxyProtocolOptions, core.ProxyProtocolMode, []netip.Prefix, error) {
	var options proxyProtocolOptions
	mode := core.ProxyProtocolModeOff
	if len(raw) == 0 || string(raw) == "null" {
		return options, mode, nil, nil
	}
	if err := json.Unmarshal(raw, &options); err != nil {
		return options, mode, nil, common.NewErrorf("proxyProtocol: %v", err)
	}
	if options.HeaderTimeout < 0 {
		return options, mode, nil, common.NewError("proxyProtocol.headerTimeout must not be negative")
	}
	trusted := make([]netip.Prefix, 0, len(options.TrustedCidrs))
	for _, cidr := range options.TrustedCidrs {
		cidr = strings.TrimSpace(cidr)
		if cidr == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			return options, mode, nil, common.NewErrorf("proxyProtocol: invalid trusted CIDR %q", cidr)
		}
		trusted = append(trusted, prefix.Masked())
	}
	if options.Mode != "" {
		mode = core.ProxyProtocolMode(strings.ToLower(strings.TrimSpace(options.Mode)))
		switch mode {
		case core.ProxyProtocolModeOff, core.ProxyProtocolModeStrict, core.ProxyProtocolModeAuto:
		default:
			return options, mode, nil, common.NewErrorf("proxyProtocol: invalid mode %q", options.Mode)
		}
		if options.Enabled != nil && *options.Enabled != mode.Enabled() {
			return options, mode, nil, common.NewError("proxyProtocol: mode conflicts with enabled")
		}
	} else if options.Enabled != nil && *options.Enabled {
		mode = core.ProxyProtocolModeStrict
	}
	if mode.Enabled() && len(trusted) == 0 {
		return options, mode, nil, common.NewError("proxyProtocol: at least one trusted CIDR is required when enabled")
	}
	return options, mode, trusted, nil
}

func proxyProtocolFieldPresent(data json.RawMessage) bool {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return false
	}
	_, present := fields["proxyProtocol"]
	return present
}

// GetProxyProtocolPolicies builds the listen-port keyed policy the connection
// preprocessor reads. Invalid rows are logged and skipped: one bad inbound
// must not stop the listed ones from protecting their users.
func (s *InboundService) GetProxyProtocolPolicies(db *gorm.DB) (map[uint16]core.ProxyProtocolConfig, error) {
	if db == nil {
		db = database.GetDB()
	}
	var inbounds []model.Inbound
	if err := db.Model(model.Inbound{}).Where("enable = ?", true).Find(&inbounds).Error; err != nil {
		return nil, err
	}
	policies := make(map[uint16]core.ProxyProtocolConfig)
	for _, inbound := range inbounds {
		if len(inbound.ProxyProtocol) == 0 {
			continue
		}
		options, mode, trusted, err := parseProxyProtocolOptions(inbound.ProxyProtocol)
		if err != nil {
			logger.Warning("inbound ", inbound.Tag, ": ", err)
			continue
		}
		if !mode.Enabled() {
			continue
		}
		var rawOptions map[string]json.RawMessage
		if err = json.Unmarshal(inbound.Options, &rawOptions); err != nil {
			logger.Warning("inbound ", inbound.Tag, ": read options: ", err)
			continue
		}
		var listenPort int
		if rawPort, loaded := rawOptions["listen_port"]; loaded {
			if err = json.Unmarshal(rawPort, &listenPort); err != nil {
				logger.Warning("inbound ", inbound.Tag, ": invalid listen_port: ", err)
				continue
			}
		}
		if listenPort < 1 || listenPort > 65535 {
			logger.Warning("inbound ", inbound.Tag, ": proxyProtocol needs a valid listen_port")
			continue
		}
		policies[uint16(listenPort)] = core.ProxyProtocolConfig{
			Mode:          mode,
			InboundTag:    inbound.Tag,
			Trusted:       trusted,
			HeaderTimeout: time.Duration(options.HeaderTimeout) * time.Second,
		}
	}
	return policies, nil
}

func (s *InboundService) Save(tx *gorm.DB, act string, data json.RawMessage, initUserIds string, hostname string) error {
	return s.saveWithClientSelection(tx, act, data, initUserIds, hostname, nil)
}

func (s *InboundService) saveWithClientSelection(tx *gorm.DB, act string, data json.RawMessage, initUserIds string, hostname string, selection *InboundClientSelection) error {
	var err error
	plan := coreApplyPlanFrom(tx)

	switch act {
	case "new", "edit":
		var inbound model.Inbound
		err = inbound.UnmarshalJSON(data)
		if err != nil {
			return err
		}
		if selection != nil {
			if err := s.validateClientSelection(data, inbound.Type); err != nil {
				return err
			}
		}
		if inbound.TlsId > 0 {
			err = tx.Model(model.Tls{}).Where("id = ?", inbound.TlsId).Find(&inbound.Tls).Error
			if err != nil {
				return err
			}
		}
		var oldTag string
		preservedProxyProtocol := false
		if act == "edit" {
			err = tx.Model(model.Inbound{}).Select("tag").Where("id = ?", inbound.Id).Find(&oldTag).Error
			if err != nil {
				return err
			}
			if !proxyProtocolFieldPresent(data) {
				var existing model.Inbound
				if err = tx.Select("proxy_protocol").First(&existing, inbound.Id).Error; err == nil {
					inbound.ProxyProtocol = existing.ProxyProtocol
					preservedProxyProtocol = true
				}
			}
		}
		if act == "new" && !proxyProtocolFieldPresent(data) && proxyProtocolInboundTypes[inbound.Type] {
			// Only a brand-new TCP inbound gets the auto default. Historical
			// rows are read with their old semantics and never backfilled.
			inbound.ProxyProtocol = defaultProxyProtocolOptions()
		}
		proxyOptions, proxyMode, _, err := parseProxyProtocolOptions(inbound.ProxyProtocol)
		if err != nil {
			return err
		}
		if !preservedProxyProtocol && len(inbound.ProxyProtocol) > 0 && string(inbound.ProxyProtocol) != "null" {
			inbound.ProxyProtocol = marshalProxyProtocolOptions(proxyMode,
				cleanTrustedCidrs(proxyOptions.TrustedCidrs), proxyOptions.HeaderTimeout)
		}
		if err = ValidateInboundAddrs(inbound.Addrs); err != nil {
			return err
		}

		// Inside ConfigService.Save the core is never touched before commit:
		// the planned operation is applied from the committed snapshot.
		if plan == nil && corePtr.IsRunning() {
			if act == "edit" {
				err = corePtr.RemoveInbound(oldTag)
				if err != nil && err != os.ErrInvalid {
					return err
				}
				// Removing the listener leaves accepted connections open
				if box := corePtr.GetInstance(); box != nil && !inbound.Enable {
					box.SessionTracker().CloseByInbound(oldTag)
				}
			}

			if inbound.Enable {
				var inboundConfig []byte
				var usage usageorigin.Rendered
				if act == "edit" {
					inboundConfig, err = s.renderInboundArtifact(tx, &inbound, inboundUserSources{}, &usage)
				} else {
					inboundConfig, err = inbound.MarshalJSON()
					if err == nil {
						inboundConfig, err = s.initUsers(tx, inboundConfig, initUserIds, inbound.Type)
					}
				}
				if err != nil {
					return err
				}

				err = corePtr.AddInboundWithArtifact(inboundConfig, nil, nil, usage)
				if err != nil {
					return err
				}
			}
		}
		err = util.FillOutJson(&inbound, hostname)
		if err != nil {
			return err
		}

		// Create skips a false bool for the column default and reads the
		// default back into the struct, so the flag is kept and set after it
		enable := inbound.Enable
		err = tx.Save(&inbound).Error
		if err != nil {
			return err
		}
		if act == "new" && !enable {
			inbound.Enable = false
			err = tx.Model(model.Inbound{}).Where("id = ?", inbound.Id).Update("enable", false).Error
			if err != nil {
				return err
			}
		}
		switch act {
		case "new":
			if selection == nil {
				err = s.ClientService.UpdateClientsOnInboundAdd(tx, initUserIds, inbound.Id, hostname)
			} else {
				err = bindInboundClientSelection(tx, inbound.Id, selection)
			}
		case "edit":
			err = s.ClientService.UpdateLinksByInboundChange(tx, &[]model.Inbound{inbound}, hostname, oldTag)
		}
		if err != nil {
			return err
		}
		if plan != nil {
			plan.addInboundUpsert(inbound.Id, oldTag)
		}
	case "del":
		var tag string
		err = json.Unmarshal(data, &tag)
		if err != nil {
			return err
		}
		if plan != nil {
			plan.addInboundDelete(tag)
		} else if corePtr.IsRunning() {
			err = corePtr.RemoveInbound(tag)
			if err != nil && err != os.ErrInvalid {
				return err
			}
		}
		var id uint
		err = tx.Model(model.Inbound{}).Select("id").Where("tag = ?", tag).Scan(&id).Error
		if err != nil {
			return err
		}
		err = s.ClientService.UpdateClientsOnInboundDelete(tx, id, tag)
		if err != nil {
			return err
		}
		if err = CleanupRelayBindingsForInbound(tx, id); err != nil {
			return err
		}
		err = tx.Where("tag = ?", tag).Delete(model.Inbound{}).Error
		if err != nil {
			return err
		}
	default:
		return common.NewErrorf("unknown action: %s", act)
	}
	return nil
}

func (s *InboundService) UpdateOutJsons(tx *gorm.DB, inboundIds []uint, hostname string) error {
	var inbounds []model.Inbound
	err := tx.Model(model.Inbound{}).Preload("Tls").Where("id in ?", inboundIds).Find(&inbounds).Error
	if err != nil {
		return err
	}
	for _, inbound := range inbounds {
		err = util.FillOutJson(&inbound, hostname)
		if err != nil {
			return err
		}
		err = tx.Model(model.Inbound{}).Where("tag = ?", inbound.Tag).Update("out_json", inbound.OutJson).Error
		if err != nil {
			return err
		}
	}

	return nil
}

func (s *InboundService) GetAllConfig(db *gorm.DB) ([]json.RawMessage, error) {
	return s.getAllConfig(db, nil, nil, nil)
}

type inboundUserSources struct {
	proxy    *[]core.ProxyAuthOwner
	vless    *[]core.VLESSUsageOrigin
	usageIDs *[]uint64
}

func (s *InboundService) getAllConfig(db *gorm.DB, owners map[string][]core.ProxyAuthOwner, vlessOrigins map[string][]core.VLESSUsageOrigin, usage *[]usageorigin.Rendered) ([]json.RawMessage, error) {
	var inboundsJson []json.RawMessage
	var inbounds []*model.Inbound
	err := db.Model(model.Inbound{}).Preload("Tls").Where("enable = ?", true).Find(&inbounds).Error
	if err != nil {
		return nil, newStorageReadError(err)
	}
	var renderedUsage []usageorigin.Rendered
	if usage != nil {
		renderedUsage = make([]usageorigin.Rendered, len(inbounds))
	}
	for i, inbound := range inbounds {
		var captured []core.ProxyAuthOwner
		var vless []core.VLESSUsageOrigin
		var capture inboundUserSources
		if owners != nil {
			capture.proxy = &captured
		}
		if vlessOrigins != nil {
			capture.vless = &vless
		}
		var usageTarget *usageorigin.Rendered
		if usage != nil {
			usageTarget = &renderedUsage[i]
		}
		inboundJson, err := s.renderInboundArtifact(db, inbound, capture, usageTarget)
		if err != nil {
			return nil, err
		}
		if len(captured) > 0 {
			owners[inbound.Tag] = captured
		}
		if len(vless) > 0 {
			vlessOrigins[inbound.Tag] = vless
		}
		inboundsJson = append(inboundsJson, inboundJson)
	}
	if usage != nil {
		*usage = renderedUsage
	}
	return inboundsJson, nil
}

func (s *InboundService) hasUser(inboundType string) bool {
	switch inboundType {
	case "mixed", "socks", "http", "shadowsocks", "vmess", "trojan", "naive", "hysteria", "shadowtls", "tuic", "hysteria2", "vless", "anytls", "snell":
		return true
	}
	return false
}

func (s *InboundService) fetchUsers(db *gorm.DB, inboundType string, condition string, args []any, inbound map[string]interface{}, capture ...inboundUserSources) ([]json.RawMessage, error) {
	if inboundType == "shadowtls" {
		version, _ := inbound["version"].(float64)
		if int(version) < 3 {
			return nil, nil
		}
	}
	if inboundType == "shadowsocks" {
		method, _ := inbound["method"].(string)
		inboundType = util.ShadowsocksClientConfigKey(method)
	}

	var sources inboundUserSources
	var idColumn string
	if len(capture) > 0 {
		sources = capture[0]
		if sources.proxy != nil || sources.vless != nil || sources.usageIDs != nil {
			idColumn = ", clients.id AS client_id"
		}
	}
	var rawUsers []struct {
		Config   sql.NullString
		ClientID uint64
	}
	var err error
	if db.Dialector.Name() == "postgres" {
		err = db.Raw(
			fmt.Sprintf(`SELECT convert_from(clients.config, 'UTF8')::jsonb ->> ?::text AS config%s
			FROM clients WHERE enable = true AND %s`, idColumn, condition),
			append([]any{inboundType}, args...)...).Scan(&rawUsers).Error
	} else {
		err = db.Raw(
			fmt.Sprintf(`SELECT json_extract(CAST(clients.config AS TEXT), "$.%s") AS config%s
			FROM clients WHERE enable = true AND %s`,
				inboundType, idColumn, condition), args...).Scan(&rawUsers).Error
	}
	if err != nil {
		return nil, newStorageReadError(err)
	}
	stripVision := false
	if inboundType == "vless" {
		transportType := ""
		if tr, ok := inbound["transport"].(map[string]interface{}); ok {
			transportType, _ = tr["type"].(string)
		}
		stripVision = inbound["tls"] == nil || transportType != ""
	}
	method, _ := inbound["method"].(string)

	var usersJson []json.RawMessage
	for _, raw := range rawUsers {
		if !raw.Config.Valid {
			return nil, common.NewError("inbound user configuration is NULL")
		}
		user := raw.Config.String
		if method != "" && util.IsShadowsocks2022(method) {
			var fields map[string]interface{}
			if json.Unmarshal([]byte(user), &fields) == nil {
				stored, _ := fields["password"].(string)
				derived, err := util.ShadowsocksUserPasswordForConfig(stored, method)
				if err != nil {
					return nil, err
				}
				fields["password"] = derived
				encoded, err := json.Marshal(fields)
				if err != nil {
					return nil, err
				}
				user = string(encoded)
			}
		}
		if stripVision {
			user = strings.ReplaceAll(user, "xtls-rprx-vision", "")
		}
		if sources.proxy != nil {
			var credential auth.User
			if err := json.Unmarshal([]byte(user), &credential); err != nil {
				credential = auth.User{}
			}
			*sources.proxy = append(*sources.proxy, core.NewProxyAuthOwner(raw.ClientID, credential))
		}
		if sources.vless != nil {
			var origin core.VLESSUsageOrigin
			var credential option.VLESSUser
			if err := json.Unmarshal([]byte(user), &credential); err == nil {
				origin = vless.NewPanelUsageOrigin(raw.ClientID, credential)
			}
			*sources.vless = append(*sources.vless, origin)
		}
		usersJson = append(usersJson, json.RawMessage(user))
		if sources.usageIDs != nil {
			*sources.usageIDs = append(*sources.usageIDs, raw.ClientID)
		}
	}
	return usersJson, nil
}

func (s *InboundService) renderInboundArtifact(db *gorm.DB, inbound *model.Inbound, sources inboundUserSources, usage *usageorigin.Rendered) ([]byte, error) {
	if usage != nil {
		*usage = usageorigin.Rendered{}
	}
	if usage == nil || !usageorigin.Handles(inbound.Type) {
		return s.renderInboundConfig(db, inbound, &sources)
	}
	var ids []uint64
	sources.usageIDs = &ids
	config, err := s.renderInboundConfig(db, inbound, &sources)
	if err == nil {
		*usage = usageorigin.Capture(inbound.Id, config, ids)
	}
	return config, err
}

func (s *InboundService) renderInboundConfig(db *gorm.DB, inbound *model.Inbound, sources *inboundUserSources) ([]byte, error) {
	inboundJson, err := inbound.MarshalJSON()
	if err != nil {
		return nil, err
	}
	if sources == nil {
		return s.addUsers(db, inboundJson, inbound.Id, inbound.Type)
	}
	return s.addUsers(db, inboundJson, inbound.Id, inbound.Type, *sources)
}

func (s *InboundService) addUsers(db *gorm.DB, inboundJson []byte, inboundId uint, inboundType string, capture ...inboundUserSources) ([]byte, error) {
	if !s.hasUser(inboundType) {
		return inboundJson, nil
	}

	var inbound map[string]interface{}
	err := json.Unmarshal(inboundJson, &inbound)
	if err != nil {
		return nil, err
	}

	var sources inboundUserSources
	if len(capture) != 0 {
		switch inboundType {
		case "socks", "http", "mixed":
			sources.proxy = capture[0].proxy
		case "vless":
			sources.vless = capture[0].vless
		default:
			if usageorigin.Handles(inboundType) {
				sources.usageIDs = capture[0].usageIDs
			}
		}
	}
	condition := "id IN (SELECT client_id FROM client_inbounds WHERE inbound_id = ?)"
	inbound["users"], err = s.fetchUsers(db, inboundType, condition, []any{inboundId}, inbound, sources)
	if err != nil {
		return nil, err
	}

	return json.Marshal(inbound)
}

func (s *InboundService) initUsers(db *gorm.DB, inboundJson []byte, clientIds string, inboundType string) ([]byte, error) {
	if strings.TrimSpace(clientIds) == "" {
		return inboundJson, nil
	}

	if !s.hasUser(inboundType) {
		return inboundJson, nil
	}

	var inbound map[string]interface{}
	err := json.Unmarshal(inboundJson, &inbound)
	if err != nil {
		return nil, err
	}

	// The ids arrive as a form value, so they are attacker-shaped text, not
	// numbers: splicing them into the SQL condition (id IN (%s)) let a value
	// like "0) OR (1=1" select every enabled client, the same injection
	// class fixed for /api/changes in #1131. Parse each id and pass the
	// numbers as arguments instead, so nothing in the value can change
	// the shape of the query.
	parts := strings.Split(clientIds, ",")
	ids := make([]any, 0, len(parts))
	marks := make([]string, 0, len(parts))
	for _, part := range parts {
		id, err := strconv.ParseUint(strings.TrimSpace(part), 10, 64)
		if err != nil {
			return nil, common.NewError("invalid client id: ", part)
		}
		ids = append(ids, id)
		marks = append(marks, "?")
	}

	condition := "id IN (" + strings.Join(marks, ",") + ")"
	inbound["users"], err = s.fetchUsers(db, inboundType, condition, ids, inbound)
	if err != nil {
		return nil, err
	}

	return json.Marshal(inbound)
}

func (s *InboundService) enabledClientNames(tx *gorm.DB, inboundId uint) (map[string]struct{}, error) {
	names, err := clientNamesByInbound(tx, inboundId, true)
	if err != nil {
		return nil, err
	}
	keep := make(map[string]struct{}, len(names))
	for _, name := range names {
		keep[name] = struct{}{}
	}
	return keep, nil
}

// UpdateInboundsUsers registers a committed post-commit core apply for the
// changed inbounds. Inside ConfigService.Save the transaction's plan collects
// it and nothing touches the core before commit. A direct caller (cron reset,
// manual traffic reset) passes database.GetDB() after its own commit and gets
// a narrow versioned transaction plus post-commit publish.
func (s *InboundService) UpdateInboundsUsers(tx *gorm.DB, ids []uint) error {
	if len(ids) == 0 {
		return nil
	}
	if plan := coreApplyPlanFrom(tx); plan != nil {
		plan.addInboundUsers(ids)
		return nil
	}
	handle, err := RunCoreApplyTx(CoreApplyRequest{InboundIDs: ids, IdentityChanged: true}, nil)
	if err != nil {
		return err
	}
	result := PublishCoreApply(handle)
	if result.State == "failed" {
		return common.NewError(result.Error)
	}
	return nil
}

func (s *InboundService) RestartInbounds(tx *gorm.DB, ids []uint) error {
	if plan := coreApplyPlanFrom(tx); plan != nil {
		plan.addRestartInbounds(ids)
		return nil
	}
	box := corePtr.GetInstance()
	if box == nil {
		return nil
	}
	var inbounds []*model.Inbound
	err := tx.Model(model.Inbound{}).Preload("Tls").Where("id in ? AND enable = ?", ids, true).Find(&inbounds).Error
	if err != nil {
		return err
	}
	for _, inbound := range inbounds {
		err = corePtr.RemoveInbound(inbound.Tag)
		if err != nil && err != os.ErrInvalid {
			return err
		}
		// Close all existing connections
		box.SessionTracker().CloseByInbound(inbound.Tag)

		inboundConfig, err := inbound.MarshalJSON()
		if err != nil {
			return err
		}
		inboundConfig, err = s.addUsers(tx, inboundConfig, inbound.Id, inbound.Type)
		if err != nil {
			return err
		}
		err = corePtr.AddInbound(inboundConfig)
		if err != nil {
			return err
		}
	}
	return nil
}
