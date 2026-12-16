package service

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

// clientCoreState is the committed-visible subset of one client used to build
// the minimal core apply request inside the business transaction itself.
type clientCoreState struct {
	ID          uint
	Name        string
	Enable      bool
	UUID        string
	Config      string
	MaxConns    int
	IPLimit     int
	UpMbps      int
	DownMbps    int
	Dynamic     DynamicDownRule
	Inbounds    []uint
	Bound       bool
	OutboundID  uint
	OutboundTag string
}

func (s *clientCoreState) hasLimits() bool {
	if s == nil {
		return false
	}
	return s.MaxConns > 0 || s.IPLimit > 0 || s.UpMbps > 0 || s.DownMbps > 0 || s.Dynamic.Enabled
}

type clientCoreRoutePair struct {
	Bound       bool
	OutboundID  uint
	OutboundTag string
	Name        string
}

func clientCoreRoutePairOf(s *clientCoreState) clientCoreRoutePair {
	if s == nil || !s.Bound {
		return clientCoreRoutePair{}
	}
	return clientCoreRoutePair{
		Bound: true, OutboundID: s.OutboundID, OutboundTag: s.OutboundTag, Name: s.Name,
	}
}

func clientLoadOutboundTagTx(tx *gorm.DB, outboundID uint) (string, error) {
	if outboundID == 0 {
		return "", nil
	}
	var row struct {
		Tag string
	}
	res := tx.Model(&model.Outbound{}).Select("tag").Where("id = ?", outboundID).Limit(1).Find(&row)
	if res.Error != nil {
		return "", res.Error
	}
	if res.RowsAffected == 0 || strings.TrimSpace(row.Tag) == "" {
		return "", fmt.Errorf("exclusive outbound %d does not exist", outboundID)
	}
	return row.Tag, nil
}

func loadClientCoreStateTx(tx *gorm.DB, id uint) (*clientCoreState, error) {
	var row model.Client
	err := tx.Select(
		"id", "name", "enable", "uuid", "config",
		"max_conns", "ip_limit", "up_mbps", "down_mbps",
		"dynamic_down_enabled", "dynamic_down_threshold_mbps",
		"dynamic_down_trigger_seconds", "dynamic_down_limit_mbps", "dynamic_down_limit_seconds",
	).Where("id = ?", id).First(&row).Error
	if err != nil {
		return nil, err
	}
	inboundMap, err := loadClientInboundIDs(tx, []uint{id})
	if err != nil {
		return nil, err
	}
	bindings, err := GetBindingByClientIDs(tx, []uint{id})
	if err != nil {
		return nil, err
	}
	outboundID := bindings[id]
	outboundTag := ""
	if outboundID != 0 {
		outboundTag, err = clientLoadOutboundTagTx(tx, outboundID)
		if err != nil {
			return nil, err
		}
	}
	return &clientCoreState{
		ID: row.Id, Name: row.Name, Enable: row.Enable, UUID: row.UUID, Config: string(row.Config),
		MaxConns: row.MaxConns, IPLimit: row.IPLimit, UpMbps: row.UpMbps, DownMbps: row.DownMbps,
		Dynamic:  dynamicRuleOf(&row),
		Inbounds: append([]uint{}, inboundMap[id]...),
		Bound:    outboundID != 0, OutboundID: outboundID, OutboundTag: outboundTag,
	}, nil
}

func clientCoreRequestForCreate(after *clientCoreState, routeChanged bool) CoreApplyRequest {
	req := CoreApplyRequest{
		InboundIDs:      append([]uint{}, after.Inbounds...),
		IdentityChanged: true,
		SyncLimits:      true,
	}
	if routeChanged {
		req.ReloadConfig = true
	}
	return req
}

func clientCoreRequestForPatch(before, after *clientCoreState) (CoreApplyRequest, bool) {
	nameChanged := before.Name != after.Name
	enableChanged := before.Enable != after.Enable
	configChanged := before.UUID != after.UUID || before.Config != after.Config
	inboundsChanged := !equalUintSlices(before.Inbounds, after.Inbounds)
	limitsChanged := before.MaxConns != after.MaxConns ||
		before.IPLimit != after.IPLimit ||
		before.UpMbps != after.UpMbps ||
		before.DownMbps != after.DownMbps ||
		before.Dynamic != after.Dynamic
	authChanged := nameChanged || enableChanged || configChanged || inboundsChanged
	var req CoreApplyRequest
	if authChanged {
		req.InboundIDs = common.UnionUintArray(before.Inbounds, after.Inbounds)
	}
	if nameChanged || enableChanged || configChanged {
		req.IdentityChanged = true
	}
	if limitsChanged || (nameChanged && (before.hasLimits() || after.hasLimits())) {
		req.SyncLimits = true
	}
	routeChanged := clientCoreRoutePairOf(before) != clientCoreRoutePairOf(after)
	if routeChanged {
		req.ReloadConfig = true
	}
	return req, routeChanged
}

func clientCoreRequestForDelete(inboundIDs []uint, routeChanged bool) CoreApplyRequest {
	req := CoreApplyRequest{
		InboundIDs:      append([]uint{}, inboundIDs...),
		IdentityChanged: true,
		SyncLimits:      true,
	}
	if routeChanged {
		req.ReloadConfig = true
	}
	return req
}

func clientCoreRequestForCredentialRotation(inboundIDs []uint) CoreApplyRequest {
	return CoreApplyRequest{
		InboundIDs:      append([]uint{}, inboundIDs...),
		IdentityChanged: true,
	}
}

func clientAcquireRouteWriteGuard() (*coreRouteWriteGuard, *ClientResourceError) {
	guard, err := tryAcquireCoreRouteWriteGuard()
	if err != nil {
		if guard != nil {
			guard.release()
		}
		return nil, clientErr("DEPENDENCY_UNAVAILABLE", err.Error())
	}
	return guard, nil
}

func clientRegisterCoreApplyTx(tx *gorm.DB, req CoreApplyRequest) (CoreApplyHandle, *ClientResourceError) {
	if !req.needsApply() {
		return CoreApplyHandle{}, nil
	}
	handle, err := RegisterCoreApplyTx(tx, req)
	if err != nil {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "configuration rejected") || strings.Contains(lower, "invalid inbound") {
			return handle, clientErr("CONFIG_INVALID", "the resulting configuration is invalid; no changes were committed")
		}
		return handle, clientDBError("register core apply", err)
	}
	return handle, nil
}

// clientCommitResourceTx classifies a commit error without guessing from the
// error string. A successful Rollback proves the transaction did not commit;
// any rollback error (including sql.ErrTxDone after a commit that actually
// succeeded) leaves the outcome uncertain, so callers must return
// COMMIT_UNCERTAIN instead of claiming that no changes were committed.
func clientCommitResourceTxOutcome(tx *gorm.DB, op string) (*ClientResourceError, bool) {
	if err := clientResourceCommit(tx); err != nil {
		if rollbackErr := tx.Rollback().Error; rollbackErr == nil {
			return clientDBError(op+" commit", err), false
		}
		logger.Error("client resource ", op, " commit outcome could not be confirmed")
		return clientErr("COMMIT_UNCERTAIN", "the commit result could not be confirmed; inspect the stored data before retrying and do not repeat this write blindly"), true
	}
	return nil, false
}

func clientCommitResourceTx(tx *gorm.DB, op string) *ClientResourceError {
	ce, _ := clientCommitResourceTxOutcome(tx, op)
	return ce
}

func clientApplyStateFromResult(result CoreApplyResult, version uint64) string {
	switch result.State {
	case "applied":
		return "applied"
	case "failed":
		return "failed"
	case "noop":
		return "notRequired"
	case "pending", "superseded", "unknown":
		if version > 0 && result.AppliedVersion >= version {
			return "applied"
		}
		// A superseded/higher task failure is not proof that this version's
		// effects failed; without an applied watermark report pending.
		return "pending"
	default:
		if version > 0 && result.AppliedVersion >= version {
			return "applied"
		}
		return "pending"
	}
}

func clientApplyResultFromHandle(handle CoreApplyHandle) ClientApply {
	if handle.Version == 0 || handle.Noop {
		return ClientApply{State: "notRequired"}
	}
	version := strconv.FormatUint(handle.Version, 10)
	if coreApplyPublishSkipped(handle) {
		return ClientApply{State: "pending", Version: version}
	}
	result := PublishCoreApply(handle)
	state := clientApplyStateFromResult(result, handle.Version)
	if state == "failed" {
		// result.Error is the sanitized core apply summary, never client config.
		logger.Warning("client resource core apply failed for version ", handle.Version, ": ", result.Error)
	}
	return ClientApply{State: state, Version: version}
}
