package api

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"gorm.io/gorm"
)

type rebindApply struct {
	State   string `json:"state"`
	Version string `json:"version"`
}

type rebindBatchResult struct {
	Matched int         `json:"matched"`
	Changed int         `json:"changed"`
	DryRun  bool        `json:"dryRun"`
	Apply   rebindApply `json:"apply"`
}

type rebindFixture struct {
	t         *testing.T
	srv       *httptest.Server
	token     string
	db        *gorm.DB
	panel     *http.Client
	inboundID uint
}

func rebindFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("release loopback port: %v", err)
	}
	return port
}

func newRebindFixture(t *testing.T, configValue string, seedDirect bool) *rebindFixture {
	t.Helper()
	srv, token, apiv2 := clientResourceServer(t)
	apiv2.ReloadTokens()
	service.NewConfigService(core.NewCore())
	t.Cleanup(func() { service.NewConfigService(nil) })
	db := database.GetDB()
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("seed settings: %v", err)
	}
	if configValue == "" {
		configValue = `{"route":{"final":"direct","rules":[{"action":"sniff"}]}}`
	}
	if err := db.Where("key = ?", "config").Delete(&model.Setting{}).Error; err != nil {
		t.Fatalf("reset stored config: %v", err)
	}
	if err := db.Create(&model.Setting{Key: "config", Value: configValue}).Error; err != nil {
		t.Fatalf("seed stored config: %v", err)
	}
	if seedDirect {
		if err := db.Where("tag = ?", "direct").FirstOrCreate(&model.Outbound{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}).Error; err != nil {
			t.Fatalf("seed direct outbound: %v", err)
		}
	}
	inbound := &model.Inbound{
		Type: "mixed", Tag: "rebind-in", Enable: true,
		Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`),
		Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":18091}`),
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("seed inbound: %v", err)
	}
	panel := loginClientResource(t, srv)
	return &rebindFixture{t: t, srv: srv, token: token, db: db, panel: panel, inboundID: inbound.Id}
}

func (f *rebindFixture) addOutbound(tag, kind string) uint {
	f.t.Helper()
	options := json.RawMessage(`{}`)
	if kind != "direct" && kind != "block" {
		options = json.RawMessage(`{"server":"127.0.0.1","server_port":1080}`)
	}
	row := &model.Outbound{Type: kind, Tag: tag, Options: options}
	if err := f.db.Create(row).Error; err != nil {
		f.t.Fatalf("create outbound %s: %v", tag, err)
	}
	return row.Id
}

func (f *rebindFixture) directOutboundID() uint {
	f.t.Helper()
	var row model.Outbound
	if err := f.db.Where("tag = ?", "direct").First(&row).Error; err != nil {
		f.t.Fatalf("load direct outbound: %v", err)
	}
	return row.Id
}

func (f *rebindFixture) setRouteConfig(value string) {
	f.t.Helper()
	res := f.db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", value)
	if res.Error != nil || res.RowsAffected != 1 {
		f.t.Fatalf("update stored config: err=%v rows=%d", res.Error, res.RowsAffected)
	}
}

func (f *rebindFixture) createClient(name, group string) uint {
	f.t.Helper()
	body := fmt.Sprintf(`{"name":%q,"enable":true,"group":%q,"config":{"mixed":{"username":%q,"password":"pw"}}}`, name, group, name)
	status, _, msg, raw := iv6Req(f.t, f.panel, http.MethodPost, f.srv.URL+"/api/clients", "", "", body, true)
	if status != http.StatusOK || !msg.Success {
		f.t.Fatalf("create client %s status=%d body=%s", name, status, raw)
	}
	var out struct {
		ID uint `json:"id"`
	}
	iv5DecodeObj(f.t, msg, &out)
	if out.ID == 0 {
		f.t.Fatalf("create client %s returned no id: %s", name, raw)
	}
	return out.ID
}

func (f *rebindFixture) patchOutbound(clientID, outboundID uint) {
	f.t.Helper()
	body := fmt.Sprintf(`{"outboundId":%d}`, outboundID)
	status, _, msg, raw := iv6Req(f.t, f.panel, http.MethodPatch, f.srv.URL+fmt.Sprintf("/api/clients/%d", clientID), "", "", body, true)
	if status != http.StatusOK || !msg.Success {
		f.t.Fatalf("patch client %d outbound %d status=%d body=%s", clientID, outboundID, status, raw)
	}
}

func (f *rebindFixture) requestBatch(body, key string, viaToken bool) (Msg, []byte) {
	f.t.Helper()
	if viaToken {
		status, _, msg, raw := iv6Req(f.t, f.srv.Client(), http.MethodPost, f.srv.URL+"/apiv2/clients/batch", f.token, key, body, false)
		if status != http.StatusOK {
			f.t.Fatalf("token batch status=%d body=%s", status, raw)
		}
		return msg, raw
	}
	status, _, msg, raw := iv6Req(f.t, f.panel, http.MethodPost, f.srv.URL+"/api/clients/batch", "", key, body, true)
	if status != http.StatusOK {
		f.t.Fatalf("panel batch status=%d body=%s", status, raw)
	}
	return msg, raw
}

func (f *rebindFixture) bindingsMap() map[uint]uint {
	f.t.Helper()
	var rows []model.ClientEgressBinding
	if err := f.db.Order("client_id ASC").Find(&rows).Error; err != nil {
		f.t.Fatalf("load bindings: %v", err)
	}
	out := make(map[uint]uint, len(rows))
	for _, row := range rows {
		if _, dup := out[row.ClientId]; dup {
			f.t.Fatalf("duplicate client binding row: %+v", rows)
		}
		out[row.ClientId] = row.OutboundId
	}
	return out
}

func (f *rebindFixture) changesCount() int64 {
	f.t.Helper()
	var n int64
	if err := f.db.Model(&model.Changes{}).Count(&n).Error; err != nil {
		f.t.Fatalf("count changes: %v", err)
	}
	return n
}

func (f *rebindFixture) actionAuditCount(action string) int64 {
	f.t.Helper()
	var n int64
	if err := f.db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", action).Count(&n).Error; err != nil {
		f.t.Fatalf("count audit %s: %v", action, err)
	}
	return n
}

func (f *rebindFixture) idempotencyCount(key string) int64 {
	f.t.Helper()
	var n int64
	if err := f.db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", key).Count(&n).Error; err != nil {
		f.t.Fatalf("count idempotency %s: %v", key, err)
	}
	return n
}

func rebindErrorCode(t *testing.T, msg Msg) string {
	t.Helper()
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatalf("marshal error obj: %v", err)
	}
	var obj struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(raw, &obj)
	return obj.Code
}

func rebindParseVersion(t *testing.T, apply rebindApply, state string) uint64 {
	t.Helper()
	if apply.State != state {
		t.Fatalf("apply.state = %q, want %q (apply=%+v)", apply.State, state, apply)
	}
	if state == "notRequired" {
		if apply.Version != "" {
			t.Fatalf("notRequired apply must not carry a version: %+v", apply)
		}
		return 0
	}
	var v uint64
	for _, ch := range apply.Version {
		if ch < '0' || ch > '9' {
			t.Fatalf("apply.version = %q is not canonical decimal", apply.Version)
		}
		v = v*10 + uint64(ch-'0')
	}
	if apply.Version == "" || apply.Version[0] == '0' || v == 0 {
		t.Fatalf("apply.version = %q is not canonical positive decimal", apply.Version)
	}
	return v
}

func rebindExplicitTarget(ids ...uint) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, fmt.Sprint(id))
	}
	return `{"ids":[` + strings.Join(parts, ",") + `]}`
}

func rebindPairs(fields ...string) string {
	return `[` + strings.Join(fields, ",") + `]`
}

func rebindPair(clientID uint, expected string, outboundID uint) string {
	return fmt.Sprintf(`{"clientId":%d,"expectedOutboundId":%s,"outboundId":%d}`, clientID, expected, outboundID)
}

func rebindParams(dryRun bool, pairs string) string {
	return fmt.Sprintf(`{"dryRun":%t,"pairs":%s}`, dryRun, pairs)
}

func rebindBatchBody(target string, params string) string {
	return fmt.Sprintf(`{"target":%s,"action":"rebindOutbounds","params":%s}`, target, params)
}

func rebindApplyState(t *testing.T) (pending int, version, applied uint64) {
	t.Helper()
	p, v, a, err := service.CoreApplyPending()
	if err != nil {
		t.Fatalf("CoreApplyPending: %v", err)
	}
	return p, v, a
}

func rebindAssertNoSensitiveEcho(t *testing.T, label string, raw []byte) {
	t.Helper()
	for _, key := range []string{`"config":`, `"uuid":`, `"password"`} {
		if strings.Contains(string(raw), key) {
			t.Fatalf("%s echoed sensitive key %s: %s", label, key, raw)
		}
	}
}

func TestClientRebindOutboundsHTTPDualAuthDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		service.InvalidateClientSelections()
		t.Cleanup(service.InvalidateClientSelections)
		f := newRebindFixture(t, "", true)
		out1 := f.addOutbound("rebind-out-1", "socks")
		out2 := f.addOutbound("rebind-out-2", "socks")
		out3 := f.addOutbound("rebind-out-3", "socks")
		out4 := f.addOutbound("rebind-out-4", "socks")
		a := f.createClient("rebind-a", "rebind-g")
		b := f.createClient("rebind-b", "rebind-g")
		f.patchOutbound(a, out1)
		f.patchOutbound(b, out2)

		target := rebindExplicitTarget(a, b)
		pairs := rebindPairs(rebindPair(a, fmt.Sprint(out1), out3), rebindPair(b, fmt.Sprint(out2), out4))
		dryBody := rebindBatchBody(target, rebindParams(true, pairs))
		for _, path := range []string{"/api/clients/batch", "/apiv2/clients/batch"} {
			status, _, _, _ := iv6Req(t, &http.Client{}, http.MethodPost, f.srv.URL+path, "", "", dryBody, true)
			if status != http.StatusUnauthorized {
				t.Fatalf("anonymous POST %s status=%d, want 401", path, status)
			}
		}

		atomic.StoreInt64(&service.LastUpdate, 100)
		pendingBefore, verBefore, appliedBefore := rebindApplyState(t)
		changesBefore := f.changesCount()
		bindingsBefore := f.bindingsMap()
		msg, raw := f.requestBatch(dryBody, "rebind-dry-1", false)
		if !msg.Success {
			t.Fatalf("panel dry run failed: %+v %s", msg, raw)
		}
		var dry rebindBatchResult
		iv5DecodeObj(t, msg, &dry)
		if dry.Matched != 2 || dry.Changed != 2 || !dry.DryRun || dry.Apply.State != "notRequired" || dry.Apply.Version != "" {
			t.Fatalf("dry run result = %+v", dry)
		}
		if !strings.Contains(string(raw), `"dryRun":true`) {
			t.Fatalf("dry run payload missing dryRun:true: %s", raw)
		}
		rebindAssertNoSensitiveEcho(t, "dry run", raw)
		if got := f.bindingsMap(); fmt.Sprint(got) != fmt.Sprint(bindingsBefore) {
			t.Fatalf("dry run changed bindings: before=%v after=%v", bindingsBefore, got)
		}
		if f.changesCount() != changesBefore || f.idempotencyCount("rebind-dry-1") != 0 {
			t.Fatalf("dry run wrote changes=%d/%d idem=%d", f.changesCount(), changesBefore, f.idempotencyCount("rebind-dry-1"))
		}
		pendingAfter, verAfter, appliedAfter := rebindApplyState(t)
		if pendingAfter != pendingBefore || verAfter != verBefore || appliedAfter != appliedBefore {
			t.Fatalf("dry run changed apply state: before=%d/%d/%d after=%d/%d/%d", pendingBefore, verBefore, appliedBefore, pendingAfter, verAfter, appliedAfter)
		}
		if got := atomic.LoadInt64(&service.LastUpdate); got != 100 {
			t.Fatalf("dry run changed LastUpdate = %d", got)
		}
		// Same dry-run key is not consumed: repeating it remains a read-only preflight.
		msg, raw = f.requestBatch(dryBody, "rebind-dry-1", true)
		if !msg.Success {
			t.Fatalf("token dry run repeat failed: %+v %s", msg, raw)
		}
		if raw2, _ := json.Marshal(msg.Obj); !strings.Contains(string(raw2), `"dryRun":true`) || !strings.Contains(string(raw2), `"matched":2`) || !strings.Contains(string(raw2), `"changed":2`) {
			t.Fatalf("token dry run repeat obj = %s", raw2)
		}
		if f.idempotencyCount("rebind-dry-1") != 0 || f.changesCount() != changesBefore {
			t.Fatal("repeated dry run wrote state")
		}

		// Confirmation uses a new key through the token route and commits atomically.
		confirmBody := rebindBatchBody(target, rebindParams(false, pairs))
		pendingConfirmBefore, verConfirmBefore, appliedConfirmBefore := rebindApplyState(t)
		msg, raw = f.requestBatch(confirmBody, "rebind-confirm-1", true)
		if !msg.Success {
			t.Fatalf("token confirm failed: %+v %s", msg, raw)
		}
		var confirmed rebindBatchResult
		iv5DecodeObj(t, msg, &confirmed)
		if confirmed.Matched != 2 || confirmed.Changed != 2 || confirmed.DryRun {
			t.Fatalf("confirm result = %+v", confirmed)
		}
		if strings.Contains(string(raw), `"dryRun"`) {
			t.Fatalf("confirm response unexpectedly carried dryRun: %s", raw)
		}
		version := rebindParseVersion(t, confirmed.Apply, "pending")
		rebindAssertNoSensitiveEcho(t, "confirm", raw)
		if got := f.bindingsMap(); got[a] != out3 || got[b] != out4 || len(got) != 2 {
			t.Fatalf("confirm bindings = %v, want a->%d b->%d", got, out3, out4)
		}
		if got := f.changesCount(); got != changesBefore+1 {
			t.Fatalf("confirm changes rows = %d, want %d", got, changesBefore+1)
		}
		if f.actionAuditCount("rebindOutbounds") != 1 || f.idempotencyCount("rebind-confirm-1") != 1 {
			t.Fatalf("confirm audit/idempotency mismatch audit=%d idem=%d", f.actionAuditCount("rebindOutbounds"), f.idempotencyCount("rebind-confirm-1"))
		}
		if got := atomic.LoadInt64(&service.LastUpdate); got <= 100 {
			t.Fatalf("confirm LastUpdate = %d, want > 100", got)
		}
		pendingConfirmAfter, verConfirmAfter, appliedConfirmAfter := rebindApplyState(t)
		if pendingConfirmAfter != pendingConfirmBefore+1 || verConfirmAfter != verConfirmBefore+1 || appliedConfirmAfter != appliedConfirmBefore {
			t.Fatalf("confirm apply state: before=%d/%d/%d after=%d/%d/%d", pendingConfirmBefore, verConfirmBefore, appliedConfirmBefore, pendingConfirmAfter, verConfirmAfter, appliedConfirmAfter)
		}
		if res := service.CoreApplyResultOf(version); res.Version != version || res.State != "pending" {
			t.Fatalf("CoreApplyResultOf(%d) = %+v, want pending", version, res)
		}

		// Replay through the cookie route returns the persisted result without
		// moving bindings, audit, idempotency or apply versions.
		msg, raw = f.requestBatch(confirmBody, "rebind-confirm-1", false)
		if !msg.Success {
			t.Fatalf("cookie replay failed: %+v %s", msg, raw)
		}
		var replayed rebindBatchResult
		iv5DecodeObj(t, msg, &replayed)
		if replayed.Matched != 2 || replayed.Changed != 2 || replayed.Apply.State != "pending" || replayed.Apply.Version != confirmed.Apply.Version {
			t.Fatalf("replay result = %+v, want %+v", replayed, confirmed)
		}
		if f.changesCount() != changesBefore+1 || f.idempotencyCount("rebind-confirm-1") != 1 {
			t.Fatalf("replay wrote extra rows: changes=%d idem=%d", f.changesCount(), f.idempotencyCount("rebind-confirm-1"))
		}
		pendingReplay, verReplay, appliedReplay := rebindApplyState(t)
		if pendingReplay != pendingConfirmAfter || verReplay != verConfirmAfter || appliedReplay != appliedConfirmAfter {
			t.Fatalf("replay changed apply state")
		}

		// Same key with changed payload / dryRun remains an idempotency conflict.
		msg, raw = f.requestBatch(dryBody, "rebind-confirm-1", true)
		if msg.Success || rebindErrorCode(t, msg) != "IDEMPOTENCY_CONFLICT" {
			t.Fatalf("same key with dryRun payload = %+v %s", msg, raw)
		}
		// Legacy batch patch.outboundId remains explicitly rejected.
		oldPatch := fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"outboundId":%d}}`, a, out1)
		msg, raw = f.requestBatch(oldPatch, "rebind-old-patch", true)
		if msg.Success || rebindErrorCode(t, msg) != "INVALID_PARAMS" {
			t.Fatalf("legacy patch.outboundId = success:%v code:%s raw:%s", msg.Success, rebindErrorCode(t, msg), raw)
		}
		if got := f.bindingsMap(); got[a] != out3 || got[b] != out4 {
			t.Fatalf("rejected legacy patch changed bindings: %v", got)
		}
		if f.idempotencyCount("rebind-old-patch") != 0 {
			t.Fatal("rejected legacy patch left idempotency row")
		}
	})
}

func TestClientRebindOutboundsSelectionConflictsAndRollbackDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		service.InvalidateClientSelections()
		t.Cleanup(service.InvalidateClientSelections)
		f := newRebindFixture(t, "", true)
		out1 := f.addOutbound("rebind-out-1", "socks")
		out2 := f.addOutbound("rebind-out-2", "socks")
		out3 := f.addOutbound("rebind-out-3", "socks")
		out4 := f.addOutbound("rebind-out-4", "socks")
		out5 := f.addOutbound("rebind-out-5", "socks")
		blockID := f.addOutbound("rebind-block", "block")
		a := f.createClient("rebind-a", "rebind-sel")
		b := f.createClient("rebind-b", "rebind-sel")
		f.patchOutbound(a, out1)
		f.patchOutbound(b, out2)

		// Atomic swaps and chains are rejected whole instead of forced through.
		swap := rebindBatchBody(rebindExplicitTarget(a, b), rebindParams(true, rebindPairs(
			rebindPair(a, fmt.Sprint(out1), out2), rebindPair(b, fmt.Sprint(out2), out1))))
		msg, raw := f.requestBatch(swap, "rebind-swap", false)
		if msg.Success || rebindErrorCode(t, msg) != "OUTBOUND_CONFLICT" {
			t.Fatalf("swap = success:%v code:%s raw:%s", msg.Success, rebindErrorCode(t, msg), raw)
		}
		chain := rebindBatchBody(rebindExplicitTarget(a, b), rebindParams(true, rebindPairs(
			rebindPair(a, fmt.Sprint(out1), out2), rebindPair(b, fmt.Sprint(out2), out3))))
		msg, raw = f.requestBatch(chain, "rebind-chain", false)
		if msg.Success || rebindErrorCode(t, msg) != "OUTBOUND_CONFLICT" {
			t.Fatalf("chain = success:%v code:%s raw:%s", msg.Success, rebindErrorCode(t, msg), raw)
		}
		if got := f.bindingsMap(); got[a] != out1 || got[b] != out2 {
			t.Fatalf("rejected swap/chain changed bindings: %v", got)
		}

		// Frozen selection plus exclusion is the effective target; late client
		// and excluded client stay untouched and cannot appear in pairs.
		selResp, selMsg := doClientResourceReq(t, f.panel, http.MethodPost, f.srv.URL+"/api/clients/selection", "", `{"filter":{"group":"rebind-sel"}}`, true)
		if selResp.StatusCode != http.StatusOK || !selMsg.Success {
			t.Fatalf("selection failed: %+v", selMsg)
		}
		var sel struct {
			SelectionID string `json:"selectionId"`
			Count       int    `json:"count"`
		}
		iv5DecodeObj(t, selMsg, &sel)
		if sel.SelectionID == "" || sel.Count != 2 {
			t.Fatalf("selection = %+v", sel)
		}
		late := f.createClient("rebind-late", "rebind-sel")
		excludeTarget := fmt.Sprintf(`{"selectionId":%q,"excludeIds":[%d]}`, sel.SelectionID, a)
		drySel := rebindBatchBody(excludeTarget, rebindParams(true, rebindPairs(rebindPair(b, fmt.Sprint(out2), out3))))
		msg, raw = f.requestBatch(drySel, "rebind-sel-dry", false)
		if !msg.Success {
			t.Fatalf("selection dry run failed: %+v %s", msg, raw)
		}
		var selDry rebindBatchResult
		iv5DecodeObj(t, msg, &selDry)
		if selDry.Matched != 1 || selDry.Changed != 1 || !selDry.DryRun || selDry.Apply.State != "notRequired" {
			t.Fatalf("selection dry run = %+v", selDry)
		}
		if got := f.bindingsMap(); got[a] != out1 || got[b] != out2 || got[late] != 0 {
			t.Fatalf("selection dry run changed bindings: %v", got)
		}
		for i, badPairs := range []string{
			rebindPairs(rebindPair(a, fmt.Sprint(out1), out4), rebindPair(b, fmt.Sprint(out2), out3)),
			rebindPairs(rebindPair(b, "null", out3)),
			"[]",
		} {
			body := rebindBatchBody(excludeTarget, rebindParams(true, badPairs))
			msg, raw = f.requestBatch(body, fmt.Sprintf("rebind-sel-bad-%d", i), false)
			if msg.Success {
				t.Fatalf("selection target mapping mismatch accepted pairs=%s raw=%s", badPairs, raw)
			}
		}
		confirmSel := rebindBatchBody(excludeTarget, rebindParams(false, rebindPairs(rebindPair(b, fmt.Sprint(out2), out3))))
		msg, raw = f.requestBatch(confirmSel, "rebind-sel-confirm", true)
		if !msg.Success {
			t.Fatalf("selection confirm failed: %+v %s", msg, raw)
		}
		if got := f.bindingsMap(); got[a] != out1 || got[b] != out3 || got[late] != 0 || len(got) != 2 {
			t.Fatalf("selection confirm bindings = %v", got)
		}

		// No-op pair is matched but not changed and does not register a core apply.
		pendingBefore, verBefore, appliedBefore := rebindApplyState(t)
		changesBefore := f.changesCount()
		noop := rebindBatchBody(rebindExplicitTarget(a), rebindParams(false, rebindPairs(rebindPair(a, fmt.Sprint(out1), out1))))
		msg, raw = f.requestBatch(noop, "rebind-noop", true)
		if !msg.Success {
			t.Fatalf("no-op confirm failed: %+v %s", msg, raw)
		}
		var noopRes rebindBatchResult
		iv5DecodeObj(t, msg, &noopRes)
		if noopRes.Matched != 1 || noopRes.Changed != 0 || noopRes.Apply.State != "notRequired" || noopRes.Apply.Version != "" {
			t.Fatalf("no-op result = %+v", noopRes)
		}
		pendingAfter, verAfter, appliedAfter := rebindApplyState(t)
		if pendingAfter != pendingBefore || verAfter != verBefore || appliedAfter != appliedBefore {
			t.Fatalf("no-op confirm changed apply state")
		}
		if f.changesCount() != changesBefore+1 || f.idempotencyCount("rebind-noop") != 1 {
			t.Fatalf("no-op confirm audit/idempotency rows mismatch")
		}

		// Expected old value conflicts: null when bound, wrong id, and stale
		// confirmation after the binding moved.
		for i, body := range []string{
			rebindBatchBody(rebindExplicitTarget(a), rebindParams(true, rebindPairs(rebindPair(a, "null", out4)))),
			rebindBatchBody(rebindExplicitTarget(a), rebindParams(false, rebindPairs(rebindPair(a, fmt.Sprint(out2), out4)))),
		} {
			msg, raw = f.requestBatch(body, fmt.Sprintf("rebind-old-%d", i), true)
			if msg.Success || rebindErrorCode(t, msg) != "REBIND_CONFLICT" {
				t.Fatalf("expected old-value conflict = success:%v code:%s raw:%s", msg.Success, rebindErrorCode(t, msg), raw)
			}
		}
		// Move a from out1 to out2 (out2 is free after b moved to out3), then
		// confirm a preflight that expected out1 -> out4 must fail.
		preflight := rebindBatchBody(rebindExplicitTarget(a), rebindParams(true, rebindPairs(rebindPair(a, fmt.Sprint(out1), out4))))
		msg, raw = f.requestBatch(preflight, "rebind-stale-preflight", false)
		if !msg.Success {
			t.Fatalf("stale preflight setup failed: %+v %s", msg, raw)
		}
		f.patchOutbound(a, out2)
		confirmStale := rebindBatchBody(rebindExplicitTarget(a), rebindParams(false, rebindPairs(rebindPair(a, fmt.Sprint(out1), out4))))
		msg, raw = f.requestBatch(confirmStale, "rebind-stale-confirm", true)
		if msg.Success || rebindErrorCode(t, msg) != "REBIND_CONFLICT" {
			t.Fatalf("stale confirm = success:%v code:%s raw:%s", msg.Success, rebindErrorCode(t, msg), raw)
		}
		if got := f.bindingsMap(); got[a] != out2 || got[b] != out3 {
			t.Fatalf("stale confirm changed bindings: %v", got)
		}

		// A multi-pair request where one pair conflicts rejects the whole batch:
		// the valid pair must not write bindings, audit, idempotency or version.
		changesBefore = f.changesCount()
		pendingBefore, verBefore, appliedBefore = rebindApplyState(t)
		multiBad := rebindBatchBody(rebindExplicitTarget(a, b), rebindParams(false, rebindPairs(
			rebindPair(a, fmt.Sprint(out2), out5), rebindPair(b, fmt.Sprint(out3), out2))))
		msg, raw = f.requestBatch(multiBad, "rebind-multi-fail", true)
		if msg.Success || rebindErrorCode(t, msg) != "OUTBOUND_CONFLICT" {
			t.Fatalf("multi-pair conflict = success:%v code:%s raw:%s", msg.Success, rebindErrorCode(t, msg), raw)
		}
		if got := f.bindingsMap(); got[a] != out2 || got[b] != out3 {
			t.Fatalf("multi-pair failure partially changed bindings: %v", got)
		}
		if f.changesCount() != changesBefore || f.idempotencyCount("rebind-multi-fail") != 0 {
			t.Fatal("multi-pair failure left audit or idempotency rows")
		}
		pendingAfter, verAfter, appliedAfter = rebindApplyState(t)
		if pendingAfter != pendingBefore || verAfter != verBefore || appliedAfter != appliedBefore {
			t.Fatal("multi-pair failure changed apply state")
		}

		// Direct/block, missing, manual-rule and route.final/default targets fail.
		directID := f.directOutboundID()
		msg, raw = f.requestBatch(rebindBatchBody(rebindExplicitTarget(a), rebindParams(true, rebindPairs(rebindPair(a, fmt.Sprint(out2), directID)))), "rebind-direct", false)
		if msg.Success || rebindErrorCode(t, msg) != "OUTBOUND_NOT_EXCLUSIVE" {
			t.Fatalf("direct target = success:%v code:%s raw:%s", msg.Success, rebindErrorCode(t, msg), raw)
		}
		msg, raw = f.requestBatch(rebindBatchBody(rebindExplicitTarget(a), rebindParams(true, rebindPairs(rebindPair(a, fmt.Sprint(out2), blockID)))), "rebind-block", false)
		if msg.Success || rebindErrorCode(t, msg) != "OUTBOUND_NOT_EXCLUSIVE" {
			t.Fatalf("block target = success:%v code:%s raw:%s", msg.Success, rebindErrorCode(t, msg), raw)
		}
		msg, raw = f.requestBatch(rebindBatchBody(rebindExplicitTarget(a), rebindParams(true, rebindPairs(rebindPair(a, fmt.Sprint(out2), 999999)))), "rebind-missing", false)
		if msg.Success || rebindErrorCode(t, msg) != "OUTBOUND_NOT_FOUND" {
			t.Fatalf("missing target = success:%v code:%s raw:%s", msg.Success, rebindErrorCode(t, msg), raw)
		}
		targetOut5 := rebindBatchBody(rebindExplicitTarget(a), rebindParams(true, rebindPairs(rebindPair(a, fmt.Sprint(out2), out5))))
		f.setRouteConfig(`{"route":{"final":"direct","rules":[{"action":"sniff"},{"auth_user":["manual-user"],"action":"route","outbound":"rebind-out-5"}]}}`)
		msg, raw = f.requestBatch(targetOut5, "rebind-manual-tag", false)
		if msg.Success || rebindErrorCode(t, msg) != "OUTBOUND_CONFLICT" {
			t.Fatalf("manual tag rule = success:%v code:%s raw:%s", msg.Success, rebindErrorCode(t, msg), raw)
		}
		f.setRouteConfig(`{"route":{"final":"direct","rules":[{"action":"sniff"},{"auth_user":["rebind-a"],"action":"route","outbound":"direct"}]}}`)
		msg, raw = f.requestBatch(targetOut5, "rebind-manual-user", false)
		if msg.Success || rebindErrorCode(t, msg) != "OUTBOUND_CONFLICT" {
			t.Fatalf("manual user rule = success:%v code:%s raw:%s", msg.Success, rebindErrorCode(t, msg), raw)
		}
		f.setRouteConfig(`{"route":{"final":"rebind-out-5","rules":[{"action":"sniff"}]}}`)
		msg, raw = f.requestBatch(targetOut5, "rebind-final", false)
		if msg.Success || rebindErrorCode(t, msg) != "OUTBOUND_CONFLICT" {
			t.Fatalf("route.final conflict = success:%v code:%s raw:%s", msg.Success, rebindErrorCode(t, msg), raw)
		}
		f.setRouteConfig(`{"route":{"final":"direct","rules":[{"action":"sniff"}]}}`)
		if got := f.bindingsMap(); got[a] != out2 || got[b] != out3 || got[late] != 0 {
			t.Fatalf("rejected rule/default targets changed bindings: %v", got)
		}

		// Syntax/canonical-ID/type/one-to-one validation rejects before any write.
		validPairs := rebindPairs(rebindPair(a, fmt.Sprint(out2), out4))
		invalidBodies := []string{
			fmt.Sprintf(`{"target":%s,"action":"rebindOutbounds","params":{"pairs":%s}}`, rebindExplicitTarget(a), validPairs),
			fmt.Sprintf(`{"target":%s,"action":"rebindOutbounds","params":{"dryRun":true}}`, rebindExplicitTarget(a)),
			fmt.Sprintf(`{"target":%s,"action":"rebindOutbounds","params":{"dryRun":"true","pairs":%s}}`, rebindExplicitTarget(a), validPairs),
			fmt.Sprintf(`{"target":%s,"action":"rebindOutbounds","params":{"dryRun":null,"pairs":%s}}`, rebindExplicitTarget(a), validPairs),
			fmt.Sprintf(`{"target":%s,"action":"rebindOutbounds","params":{"dryRun":true,"pairs":[]}}`, rebindExplicitTarget(a)),
			fmt.Sprintf(`{"target":%s,"action":"rebindOutbounds","params":{"dryRun":true,"pairs":%s,"extra":1}}`, rebindExplicitTarget(a), validPairs),
			rebindBatchBody(rebindExplicitTarget(a), rebindParams(true, `[{"clientId":`+fmt.Sprint(a)+`,"outboundId":`+fmt.Sprint(out4)+`}]`)),
			rebindBatchBody(rebindExplicitTarget(a), rebindParams(true, `[{"clientId":`+fmt.Sprint(a)+`,"expectedOutboundId":`+fmt.Sprint(out2)+`,"outboundId":null}]`)),
			rebindBatchBody(rebindExplicitTarget(a), rebindParams(true, `[{"clientId":`+fmt.Sprint(a)+`,"expectedOutboundId":`+fmt.Sprint(out2)+`,"outboundId":0}]`)),
			rebindBatchBody(rebindExplicitTarget(a), rebindParams(true, `[{"clientId":`+fmt.Sprint(a)+`,"expectedOutboundId":`+fmt.Sprint(out2)+`,"outboundId":-1}]`)),
			rebindBatchBody(rebindExplicitTarget(a), rebindParams(true, `[{"clientId":`+fmt.Sprint(a)+`,"expectedOutboundId":`+fmt.Sprint(out2)+`,"outboundId":1.5}]`)),
			rebindBatchBody(rebindExplicitTarget(a), rebindParams(true, `[{"clientId":`+fmt.Sprint(a)+`,"expectedOutboundId":`+fmt.Sprint(out2)+`,"outboundId":"`+fmt.Sprint(out4)+`"}]`)),
			rebindBatchBody(rebindExplicitTarget(a), rebindParams(true, `[{"clientId":9007199254740992,"expectedOutboundId":`+fmt.Sprint(out2)+`,"outboundId":`+fmt.Sprint(out4)+`}]`)),
			rebindBatchBody(rebindExplicitTarget(a), rebindParams(true, `[{"clientId":`+fmt.Sprint(a)+`,"expectedOutboundId":9007199254740992,"outboundId":`+fmt.Sprint(out4)+`}]`)),
			rebindBatchBody(rebindExplicitTarget(a, b), rebindParams(true, rebindPairs(
				rebindPair(a, fmt.Sprint(out2), out4), rebindPair(a, fmt.Sprint(out2), out4)))),
			rebindBatchBody(rebindExplicitTarget(a, b), rebindParams(true, rebindPairs(
				rebindPair(a, fmt.Sprint(out2), out4), rebindPair(b, fmt.Sprint(out3), out4)))),
			rebindBatchBody(rebindExplicitTarget(a), rebindParams(true, `[{"clientId":`+fmt.Sprint(a)+`,"expectedOutboundId":`+fmt.Sprint(out2)+`,"outboundId":`+fmt.Sprint(out4)+`,"name":"rebind-a"}]`)),
			rebindBatchBody(rebindExplicitTarget(a, b), rebindParams(true, validPairs)),
		}
		changesBefore = f.changesCount()
		for i, body := range invalidBodies {
			key := fmt.Sprintf("rebind-invalid-%d", i)
			msg, raw = f.requestBatch(body, key, false)
			if msg.Success {
				t.Fatalf("invalid rebind body %d accepted: %s raw=%s", i, body, raw)
			}
			if f.idempotencyCount(key) != 0 {
				t.Fatalf("invalid rebind body %d left idempotency row", i)
			}
		}
		if f.changesCount() != changesBefore {
			t.Fatal("invalid rebind bodies wrote audit rows")
		}
		if got := f.bindingsMap(); got[a] != out2 || got[b] != out3 || got[late] != 0 {
			t.Fatalf("invalid rebind bodies changed bindings: %v", got)
		}

		// expectedOutboundId null binds a currently unbound client; dry run
		// then confirm inserts the new exclusive binding atomically.
		insertBody := rebindBatchBody(rebindExplicitTarget(late), rebindParams(false, rebindPairs(rebindPair(late, "null", out4))))
		insertDry := rebindBatchBody(rebindExplicitTarget(late), rebindParams(true, rebindPairs(rebindPair(late, "null", out4))))
		msg, raw = f.requestBatch(insertDry, "rebind-insert-dry", false)
		if !msg.Success {
			t.Fatalf("insert dry run failed: %+v %s", msg, raw)
		}
		if got := f.bindingsMap(); got[late] != 0 {
			t.Fatalf("insert dry run bound late client: %v", got)
		}
		msg, raw = f.requestBatch(insertBody, "rebind-insert-confirm", true)
		if !msg.Success {
			t.Fatalf("insert confirm failed: %+v %s", msg, raw)
		}
		var insertRes rebindBatchResult
		iv5DecodeObj(t, msg, &insertRes)
		if insertRes.Matched != 1 || insertRes.Changed != 1 {
			t.Fatalf("insert confirm result = %+v", insertRes)
		}
		rebindParseVersion(t, insertRes.Apply, "pending")
		if got := f.bindingsMap(); got[late] != out4 || got[a] != out2 || got[b] != out3 {
			t.Fatalf("insert confirm bindings = %v", got)
		}

		// One grouped confirmation updates an existing binding and inserts a
		// new one for another target client in the same transaction.
		fresh := f.createClient("rebind-fresh", "rebind-other")
		mixedBody := rebindBatchBody(rebindExplicitTarget(a, fresh), rebindParams(false, rebindPairs(
			rebindPair(a, fmt.Sprint(out2), out1), rebindPair(fresh, "null", out5))))
		msg, raw = f.requestBatch(mixedBody, "rebind-mixed-confirm", true)
		if !msg.Success {
			t.Fatalf("mixed confirm failed: %+v %s", msg, raw)
		}
		var mixedRes rebindBatchResult
		iv5DecodeObj(t, msg, &mixedRes)
		if mixedRes.Matched != 2 || mixedRes.Changed != 2 {
			t.Fatalf("mixed confirm result = %+v", mixedRes)
		}
		rebindParseVersion(t, mixedRes.Apply, "pending")
		if got := f.bindingsMap(); got[a] != out1 || got[fresh] != out5 || got[b] != out3 || got[late] != out4 {
			t.Fatalf("mixed confirm bindings = %v", got)
		}
	})
}

func TestClientRebindOutboundsImplicitDefaultRejectedDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		f := newRebindFixture(t, `{"route":{"rules":[{"action":"sniff"}]}}`, false)
		c := f.createClient("rebind-default-client", "rebind-g")
		if err := f.db.Where("1 = 1").Delete(&model.Outbound{}).Error; err != nil {
			t.Fatalf("clear seeded outbounds: %v", err)
		}
		firstOut := f.addOutbound("rebind-first", "socks")
		body := rebindBatchBody(rebindExplicitTarget(c), rebindParams(true, rebindPairs(rebindPair(c, "null", firstOut))))
		msg, raw := f.requestBatch(body, "rebind-implicit-default", false)
		if msg.Success || rebindErrorCode(t, msg) != "OUTBOUND_CONFLICT" {
			t.Fatalf("implicit default target = success:%v code:%s raw:%s", msg.Success, rebindErrorCode(t, msg), raw)
		}
		if len(f.bindingsMap()) != 0 {
			t.Fatalf("implicit default rejection wrote bindings: %v", f.bindingsMap())
		}
	})
}

type rebindCallResult struct {
	res *service.ClientBatchResult
	ce  *service.ClientResourceError
}

func TestClientRebindOutboundsConcurrencyAndReplayDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		service.InvalidateClientSelections()
		t.Cleanup(service.InvalidateClientSelections)
		f := newRebindFixture(t, "", true)
		outs := make([]uint, 0, 10)
		for i := 1; i <= 10; i++ {
			outs = append(outs, f.addOutbound(fmt.Sprintf("rebind-out-%d", i), "socks"))
		}
		a := f.createClient("rebind-a", "rebind-g")
		b := f.createClient("rebind-b", "rebind-g")
		c := f.createClient("rebind-c", "rebind-g")
		d := f.createClient("rebind-d", "rebind-g")
		e := f.createClient("rebind-e", "rebind-g")
		f.patchOutbound(a, outs[0])
		f.patchOutbound(b, outs[1])
		f.patchOutbound(c, outs[5])
		f.patchOutbound(d, outs[6])
		f.patchOutbound(e, outs[8])

		runConcurrent := func(body1, key1, body2, key2 string) (rebindCallResult, rebindCallResult) {
			start := make(chan struct{})
			results := make(chan rebindCallResult, 2)
			run := func(body, key string) {
				<-start
				res, ce := (&service.ClientResourceService{}).ClientBatch(json.RawMessage(body), "admin", key)
				results <- rebindCallResult{res: res, ce: ce}
			}
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); run(body1, key1) }()
			go func() { defer wg.Done(); run(body2, key2) }()
			close(start)
			wg.Wait()
			close(results)
			r1 := <-results
			r2 := <-results
			return r1, r2
		}

		// Same client, two different destinations: one wins; the loser sees the
		// stale expected binding and writes nothing.
		auditBefore := f.actionAuditCount("rebindOutbounds")
		bodyA1 := rebindBatchBody(rebindExplicitTarget(a), rebindParams(false, rebindPairs(rebindPair(a, fmt.Sprint(outs[0]), outs[2]))))
		bodyA2 := rebindBatchBody(rebindExplicitTarget(a), rebindParams(false, rebindPairs(rebindPair(a, fmt.Sprint(outs[0]), outs[3]))))
		r1, r2 := runConcurrent(bodyA1, "rebind-race-a1", bodyA2, "rebind-race-a2")
		successA, conflictA := 0, 0
		for _, r := range []rebindCallResult{r1, r2} {
			if r.ce == nil && r.res != nil && r.res.Matched == 1 && r.res.Changed == 1 {
				successA++
			} else if r.ce != nil && r.ce.Code == "REBIND_CONFLICT" {
				conflictA++
			} else {
				t.Fatalf("unexpected same-client race result res=%+v ce=%+v", r.res, r.ce)
			}
		}
		if successA != 1 || conflictA != 1 {
			t.Fatalf("same-client race success=%d conflict=%d", successA, conflictA)
		}
		if got := f.bindingsMap(); got[a] != outs[2] && got[a] != outs[3] {
			t.Fatalf("same-client race final binding a=%d", got[a])
		}
		if got := f.actionAuditCount("rebindOutbounds"); got != auditBefore+1 {
			t.Fatalf("same-client race audit rows = %d, want %d", got, auditBefore+1)
		}
		winnerAKey := "rebind-race-a1"
		if f.idempotencyCount("rebind-race-a2") == 1 {
			winnerAKey = "rebind-race-a2"
		}
		if f.idempotencyCount(winnerAKey) != 1 || f.idempotencyCount("rebind-race-a1")+f.idempotencyCount("rebind-race-a2") != 1 {
			t.Fatalf("same-client race idempotency rows mismatch")
		}

		// Two different clients claim the same unbound outbound: one wins and
		// the other is rejected after waiting for the outbound row lock.
		auditBefore = f.actionAuditCount("rebindOutbounds")
		bodyC := rebindBatchBody(rebindExplicitTarget(c), rebindParams(false, rebindPairs(rebindPair(c, fmt.Sprint(outs[5]), outs[4]))))
		bodyD := rebindBatchBody(rebindExplicitTarget(d), rebindParams(false, rebindPairs(rebindPair(d, fmt.Sprint(outs[6]), outs[4]))))
		r1, r2 = runConcurrent(bodyC, "rebind-race-c", bodyD, "rebind-race-d")
		successClaim, conflictClaim := 0, 0
		for _, r := range []rebindCallResult{r1, r2} {
			if r.ce == nil && r.res != nil && r.res.Matched == 1 && r.res.Changed == 1 {
				successClaim++
			} else if r.ce != nil && r.ce.Code == "OUTBOUND_CONFLICT" {
				conflictClaim++
			} else {
				t.Fatalf("unexpected outbound-claim race result res=%+v ce=%+v", r.res, r.ce)
			}
		}
		if successClaim != 1 || conflictClaim != 1 {
			t.Fatalf("outbound-claim race success=%d conflict=%d", successClaim, conflictClaim)
		}
		got := f.bindingsMap()
		if (got[c] == outs[4]) == (got[d] == outs[4]) {
			t.Fatalf("outbound-claim race binding not exclusive: c=%d d=%d want one of %d", got[c], got[d], outs[4])
		}
		if got[c] != outs[4] && got[c] != outs[5] {
			t.Fatalf("outbound-claim race c unexpectedly moved: %d", got[c])
		}
		if got[d] != outs[4] && got[d] != outs[6] {
			t.Fatalf("outbound-claim race d unexpectedly moved: %d", got[d])
		}
		if got := f.actionAuditCount("rebindOutbounds"); got != auditBefore+1 {
			t.Fatalf("outbound-claim race audit rows = %d, want %d", got, auditBefore+1)
		}
		if f.idempotencyCount("rebind-race-c")+f.idempotencyCount("rebind-race-d") != 1 {
			t.Fatalf("outbound-claim race idempotency rows mismatch")
		}

		// Concurrent duplicate submission with the same key executes once and
		// both callers get the same committed result.
		auditBefore = f.actionAuditCount("rebindOutbounds")
		bodyE := rebindBatchBody(rebindExplicitTarget(e), rebindParams(false, rebindPairs(rebindPair(e, fmt.Sprint(outs[8]), outs[9]))))
		r1, r2 = runConcurrent(bodyE, "rebind-race-same-key", bodyE, "rebind-race-same-key")
		for _, r := range []rebindCallResult{r1, r2} {
			if r.ce != nil || r.res == nil || r.res.Matched != 1 || r.res.Changed != 1 {
				t.Fatalf("duplicate same-key result res=%+v ce=%+v", r.res, r.ce)
			}
		}
		if r1.res.Apply.Version != r2.res.Apply.Version || r1.res.Apply.State != r2.res.Apply.State {
			t.Fatalf("duplicate same-key apply mismatch: %+v vs %+v", r1.res.Apply, r2.res.Apply)
		}
		if got := f.bindingsMap(); got[e] != outs[9] {
			t.Fatalf("duplicate same-key final binding e=%d, want %d", got[e], outs[9])
		}
		if got := f.actionAuditCount("rebindOutbounds"); got != auditBefore+1 {
			t.Fatalf("duplicate same-key audit rows = %d, want %d", got, auditBefore+1)
		}
		if f.idempotencyCount("rebind-race-same-key") != 1 {
			t.Fatalf("duplicate same-key idempotency rows = %d", f.idempotencyCount("rebind-race-same-key"))
		}
	})
}

func TestClientRebindOutboundsRealApplyBoundaryDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, token, apiv2 := clientResourceServer(t)
		apiv2.ReloadTokens()
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatalf("seed settings: %v", err)
		}
		db := database.GetDB()
		diagCore := core.NewCore()
		cfgSvc := service.NewConfigService(diagCore)
		t.Cleanup(func() {
			if diagCore.IsRunning() {
				if err := cfgSvc.StopCore(); err != nil {
					t.Errorf("stop diagnostic core: %v", err)
				}
			}
			service.NewConfigService(nil)
		})
		if err := cfgSvc.SetMaintenance(true); err != nil {
			t.Fatalf("enable maintenance: %v", err)
		}
		port := rebindFreePort(t)
		inboundPayload, err := json.Marshal(map[string]any{
			"type": "vless", "tag": "rebind-apply-in", "enable": true,
			"addrs": []any{}, "out_json": map[string]any{"server": "panel.example"},
			"listen": "127.0.0.1", "listen_port": port,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cfgSvc.Save("inbounds", "new", inboundPayload, "", "admin", "panel.example"); err != nil {
			t.Fatalf("save loopback inbound: %v", err)
		}
		var inbound model.Inbound
		if err := db.Where("tag = ?", "rebind-apply-in").First(&inbound).Error; err != nil {
			t.Fatalf("load loopback inbound: %v", err)
		}
		if err := db.Where("key = ?", "config").Delete(&model.Setting{}).Error; err != nil {
			t.Fatalf("reset config: %v", err)
		}
		if err := db.Create(&model.Setting{Key: "config", Value: `{"route":{"final":"direct","rules":[{"action":"sniff"}]}}`}).Error; err != nil {
			t.Fatalf("seed config: %v", err)
		}
		if err := db.Where("tag = ?", "direct").FirstOrCreate(&model.Outbound{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}).Error; err != nil {
			t.Fatalf("seed direct: %v", err)
		}
		outA := &model.Outbound{Type: "socks", Tag: "rebind-apply-a", Options: json.RawMessage(`{"server":"127.0.0.1","server_port":1080}`)}
		outB := &model.Outbound{Type: "socks", Tag: "rebind-apply-b", Options: json.RawMessage(`{"server":"127.0.0.1","server_port":1081}`)}
		if err := db.Create(outA).Error; err != nil {
			t.Fatalf("seed outbound A: %v", err)
		}
		if err := db.Create(outB).Error; err != nil {
			t.Fatalf("seed outbound B: %v", err)
		}
		panel := loginClientResource(t, srv)
		const clientName = "rebind-apply-client"
		createBody := fmt.Sprintf(`{"name":%q,"enable":true,"remark":"initial","inbounds":[%d],"outboundId":%d,"config":{"vless":{"name":%q,"uuid":"a1b2c3d4-1111-4111-8111-111111111111","flow":""}}}`, clientName, inbound.Id, outA.Id, clientName)
		status, _, msg, raw := iv6Req(t, panel, http.MethodPost, srv.URL+"/api/clients", "", "", createBody, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("create initial bound client status=%d body=%s", status, raw)
		}
		var created struct {
			ID    uint        `json:"id"`
			Apply rebindApply `json:"apply"`
		}
		iv5DecodeObj(t, msg, &created)
		if created.ID == 0 {
			t.Fatalf("create returned no id: %s", raw)
		}
		createVersion := rebindParseVersion(t, created.Apply, "pending")
		if err := cfgSvc.SetMaintenance(false); err != nil {
			t.Fatalf("start real core: %v", err)
		}
		if !diagCore.IsRunning() {
			t.Fatal("core did not start after maintenance off")
		}
		if res := service.CoreApplyResultOf(createVersion); res.Version != createVersion || res.State != "applied" {
			t.Fatalf("initial create apply = %+v, want applied", res)
		}
		if got := diagCore.ClientIdentities()[clientName]; got != uint64(created.ID) {
			t.Fatalf("core identity for %s = %d, want %d", clientName, got, created.ID)
		}
		checkBinding := func(want uint) {
			t.Helper()
			var rows []model.ClientEgressBinding
			if err := db.Where("client_id = ?", created.ID).Find(&rows).Error; err != nil {
				t.Fatalf("load binding: %v", err)
			}
			if len(rows) != 1 || rows[0].OutboundId != want {
				t.Fatalf("binding for client %d = %+v, want outbound %d", created.ID, rows, want)
			}
		}
		checkBinding(outA.Id)

		target := rebindExplicitTarget(created.ID)
		pairs := rebindPairs(rebindPair(created.ID, fmt.Sprint(outA.Id), outB.Id))
		dryBody := rebindBatchBody(target, rebindParams(true, pairs))
		pendingBefore, verBefore, appliedBefore := rebindApplyState(t)
		auditBefore := int64(0)
		db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "rebindOutbounds").Count(&auditBefore)
		// Direct HTTP request wrapper for full status/body diagnostics.
		doRebindReq := func(body, key string) (Msg, []byte) {
			t.Helper()
			status, _, m, r := iv6Req(t, srv.Client(), http.MethodPost, srv.URL+"/apiv2/clients/batch", token, key, body, false)
			if status != http.StatusOK {
				t.Fatalf("token batch status=%d body=%s", status, r)
			}
			return m, r
		}
		msg, raw = doRebindReq(dryBody, "rebind-apply-dry")
		if !msg.Success {
			t.Fatalf("running dry run failed: %+v %s", msg, raw)
		}
		var dryRes rebindBatchResult
		iv5DecodeObj(t, msg, &dryRes)
		if dryRes.Matched != 1 || dryRes.Changed != 1 || !dryRes.DryRun || dryRes.Apply.State != "notRequired" {
			t.Fatalf("running dry run = %+v", dryRes)
		}
		checkBinding(outA.Id)
		pendingAfter, verAfter, appliedAfter := rebindApplyState(t)
		if pendingAfter != pendingBefore || verAfter != verBefore || appliedAfter != appliedBefore {
			t.Fatal("running dry run changed apply state")
		}
		var dryIdem int64
		db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "rebind-apply-dry").Count(&dryIdem)
		if dryIdem != 0 {
			t.Fatalf("running dry run wrote idempotency rows=%d", dryIdem)
		}
		var auditAfterDry int64
		db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "rebindOutbounds").Count(&auditAfterDry)
		if auditAfterDry != auditBefore {
			t.Fatalf("running dry run wrote rebind audit rows: before=%d after=%d", auditBefore, auditAfterDry)
		}

		// While the real core is running, confirmation must reject and roll back.
		confirmBody := rebindBatchBody(target, rebindParams(false, pairs))
		msg, raw = doRebindReq(confirmBody, "rebind-apply-running")
		if msg.Success || rebindErrorCode(t, msg) != "DEPENDENCY_UNAVAILABLE" {
			t.Fatalf("running confirm = success:%v code:%s raw:%s", msg.Success, rebindErrorCode(t, msg), raw)
		}
		checkBinding(outA.Id)
		var runningIdem int64
		db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "rebind-apply-running").Count(&runningIdem)
		if runningIdem != 0 {
			t.Fatal("running confirm left idempotency row")
		}
		var auditAfterRunning int64
		db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "rebindOutbounds").Count(&auditAfterRunning)
		if auditAfterRunning != auditBefore {
			t.Fatalf("running confirm wrote rebind audit rows: before=%d after=%d", auditBefore, auditAfterRunning)
		}
		pendingAfter, verAfter, appliedAfter = rebindApplyState(t)
		if pendingAfter != pendingBefore || verAfter != verBefore || appliedAfter != appliedBefore {
			t.Fatal("running confirm changed apply state")
		}

		// Stop the core: confirmation commits a pending ReloadConfig task; start
		// the core again and verify the real managed route switches to outB.
		if err := cfgSvc.SetMaintenance(true); err != nil {
			t.Fatalf("stop core for maintenance: %v", err)
		}
		if diagCore.IsRunning() {
			t.Fatal("core still running after maintenance on")
		}
		msg, raw = doRebindReq(confirmBody, "rebind-apply-confirm")
		if !msg.Success {
			t.Fatalf("stopped confirm failed: %+v %s", msg, raw)
		}
		var confirmed rebindBatchResult
		iv5DecodeObj(t, msg, &confirmed)
		if confirmed.Matched != 1 || confirmed.Changed != 1 || confirmed.DryRun {
			t.Fatalf("stopped confirm result = %+v", confirmed)
		}
		confirmVersion := rebindParseVersion(t, confirmed.Apply, "pending")
		checkBinding(outB.Id)
		if res := service.CoreApplyResultOf(confirmVersion); res.Version != confirmVersion || res.State != "pending" {
			t.Fatalf("stopped confirm apply = %+v, want pending", res)
		}
		var auditAfterConfirm int64
		db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "rebindOutbounds").Count(&auditAfterConfirm)
		if auditAfterConfirm != auditBefore+1 {
			t.Fatalf("stopped confirm rebind audit rows = %d, want %d", auditAfterConfirm, auditBefore+1)
		}
		if err := cfgSvc.SetMaintenance(false); err != nil {
			t.Fatalf("restart core: %v", err)
		}
		if !diagCore.IsRunning() {
			t.Fatal("core did not restart after maintenance off")
		}
		if res := service.CoreApplyResultOf(confirmVersion); res.Version != confirmVersion || res.State != "applied" {
			t.Fatalf("restarted confirm apply = %+v, want applied", res)
		}
		pendingFinal, _, appliedFinal := rebindApplyState(t)
		if pendingFinal != 0 || appliedFinal < confirmVersion {
			t.Fatalf("core apply after restart pending=%d applied=%d want 0/%d+", pendingFinal, appliedFinal, confirmVersion)
		}
		if got := diagCore.ClientIdentities()[clientName]; got != uint64(created.ID) {
			t.Fatalf("core identity after rebind = %d, want %d", got, created.ID)
		}
		rendered, err := cfgSvc.GetConfig("")
		if err != nil {
			t.Fatalf("render effective config: %v", err)
		}
		var effective struct {
			Route struct {
				Rules []map[string]any `json:"rules"`
			} `json:"route"`
		}
		if err := json.Unmarshal(*rendered, &effective); err != nil {
			t.Fatalf("decode effective config: %v", err)
		}
		managedOutbound := ""
		for _, rule := range effective.Route.Rules {
			outbound, _ := rule["outbound"].(string)
			switch users := rule["auth_user"].(type) {
			case string:
				if users == clientName {
					managedOutbound = outbound
				}
			case []any:
				for _, rawUser := range users {
					if user, _ := rawUser.(string); user == clientName {
						managedOutbound = outbound
					}
				}
			}
		}
		if managedOutbound != outB.Tag {
			t.Fatalf("effective managed route for %s = %q, want %q (rules=%+v)", clientName, managedOutbound, outB.Tag, effective.Route.Rules)
		}
		// Replaying the committed request after application reconciles to applied
		// without moving versions or rewriting the binding.
		msg, raw = doRebindReq(confirmBody, "rebind-apply-confirm")
		if !msg.Success {
			t.Fatalf("applied replay failed: %+v %s", msg, raw)
		}
		var replayed rebindBatchResult
		iv5DecodeObj(t, msg, &replayed)
		if replayed.Matched != 1 || replayed.Changed != 1 || replayed.Apply.State != "applied" || replayed.Apply.Version != confirmed.Apply.Version {
			t.Fatalf("applied replay = %+v, want applied version %s", replayed, confirmed.Apply.Version)
		}
		checkBinding(outB.Id)
	})
}
