package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

type v76CRUDApply struct {
	State   string `json:"state"`
	Version string `json:"version"`
}

type v76CRUDResult struct {
	ID      uint           `json:"id"`
	Changes map[string]any `json:"changes"`
	Apply   v76CRUDApply  `json:"apply"`
}

func v76CRUDLoopbackPort(t *testing.T) int {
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

func v76CRUDParsedVersion(t *testing.T, apply v76CRUDApply, state string) uint64 {
	t.Helper()
	if apply.State != state {
		t.Fatalf("apply.state = %q, want %q (apply=%+v)", apply.State, state, apply)
	}
	v, err := strconv.ParseUint(apply.Version, 10, 64)
	if err != nil || v == 0 || strconv.FormatUint(v, 10) != apply.Version {
		t.Fatalf("apply.version = %q, want canonical positive decimal", apply.Version)
	}
	return v
}

func v76CRUDNoSensitiveEcho(t *testing.T, label string, raw []byte, credential string) {
	t.Helper()
	for _, key := range []string{`"uuid"`, `"config"`} {
		if bytes.Contains(raw, []byte(key)) {
			t.Fatalf("%s response echoed sensitive key %s: %s", label, key, raw)
		}
	}
	if credential != "" && bytes.Contains(raw, []byte(credential)) {
		t.Fatalf("%s response echoed client credential: %s", label, raw)
	}
}

func TestIntegrationV705ClientCRUDHTTPVersionsDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, token, apiv2 := clientResourceServer(t)
		apiv2.ReloadTokens()
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatalf("seed settings: %v", err)
		}
		db := database.GetDB()

		diagCore := core.NewCore()
		svc := service.NewConfigService(diagCore)
		t.Cleanup(func() {
			if diagCore.IsRunning() {
				if err := svc.StopCore(); err != nil {
					t.Errorf("stop diagnostic core: %v", err)
				}
			}
			service.NewConfigService(nil)
		})
		if err := svc.SetMaintenance(true); err != nil {
			t.Fatalf("enable maintenance: %v", err)
		}
		if diagCore.IsRunning() {
			t.Fatal("core started while maintenance was enabled")
		}

		// Isolated maintenance setup: one random-loopback VLESS inbound, no
		// default panel/proxy listeners, written through the real ConfigService.
		port := v76CRUDLoopbackPort(t)
		inboundPayload, err := json.Marshal(map[string]any{
			"type": "vless", "tag": "v76-http-in", "enable": true,
			"addrs": []any{}, "out_json": map[string]any{"server": "panel.example"},
			"listen": "127.0.0.1", "listen_port": port,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Save("inbounds", "new", inboundPayload, "", "admin", "panel.example"); err != nil {
			t.Fatalf("save loopback VLESS inbound: %v", err)
		}
		var inbound model.Inbound
		if err := db.Where("tag = ?", "v76-http-in").First(&inbound).Error; err != nil {
			t.Fatalf("load loopback inbound: %v", err)
		}
		rendered, err := svc.GetConfig("")
		if err != nil {
			t.Fatalf("render effective config: %v", err)
		}
		var cfg struct {
			Inbounds []struct {
				Tag        string `json:"tag"`
				Listen     string `json:"listen"`
				ListenPort int    `json:"listen_port"`
			} `json:"inbounds"`
		}
		if err := json.Unmarshal(*rendered, &cfg); err != nil {
			t.Fatalf("decode effective config: %v", err)
		}
		if len(cfg.Inbounds) != 1 || cfg.Inbounds[0].Tag != "v76-http-in" || cfg.Inbounds[0].Listen != "127.0.0.1" || cfg.Inbounds[0].ListenPort != port {
			t.Fatalf("effective inbounds = %+v, want only loopback VLESS tag v76-http-in port %d", cfg.Inbounds, port)
		}
		if diagCore.IsRunning() {
			t.Fatal("inbound write started core during maintenance")
		}

		panel := loginClientResource(t, srv)
		createBody := fmt.Sprintf(`{"name":"v76-http-alice","enable":true,"remark":"v76-initial","inbounds":[%d]}`, inbound.Id)
		status, _, msg, raw := iv6Req(t, panel, http.MethodPost, srv.URL+"/api/clients", "", "", createBody, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("HTTP panel create status=%d body=%s", status, raw)
		}
		var created v76CRUDResult
		iv5DecodeObj(t, msg, &created)
		if created.ID == 0 {
			t.Fatalf("create returned no id: %s", raw)
		}
		createVersion := v76CRUDParsedVersion(t, created.Apply, "pending")
		if res := service.CoreApplyResultOf(createVersion); res.Version != createVersion || res.State != "pending" {
			t.Fatalf("CoreApplyResultOf(create=%d) = %+v, want persisted pending", createVersion, res)
		}
		var createdRow model.Client
		if err := db.First(&createdRow, created.ID).Error; err != nil {
			t.Fatalf("load created client: %v", err)
		}
		if createdRow.Name != "v76-http-alice" || !createdRow.Enable || createdRow.UUID == "" {
			t.Fatalf("created client row = %+v", createdRow)
		}
		v76CRUDNoSensitiveEcho(t, "create", raw, createdRow.UUID)

		if err := svc.SetMaintenance(false); err != nil {
			t.Fatalf("disable maintenance and start core: %v", err)
		}
		if !diagCore.IsRunning() {
			t.Fatal("real core did not start after maintenance off")
		}
		if res := service.CoreApplyResultOf(createVersion); res.Version != createVersion || res.State != "applied" {
			t.Fatalf("CoreApplyResultOf(create=%d) after start = %+v, want applied", createVersion, res)
		}
		if got := diagCore.ClientIdentities()["v76-http-alice"]; got != uint64(created.ID) {
			t.Fatalf("core ClientIdentities after create = %+v, want v76-http-alice=%d", diagCore.ClientIdentities(), created.ID)
		}

		pendingBefore, versionBefore, appliedBefore, err := service.CoreApplyPending()
		if err != nil {
			t.Fatalf("CoreApplyPending after create start: %v", err)
		}
		if pendingBefore != 0 || appliedBefore < createVersion || versionBefore < createVersion {
			t.Fatalf("core apply state after create start = pending:%d version:%d applied:%d", pendingBefore, versionBefore, appliedBefore)
		}

		status, _, msg, raw = iv6Req(t, srv.Client(), http.MethodPatch, srv.URL+fmt.Sprintf("/apiv2/clients/%d", created.ID), token, "", `{"remark":"v76-remark"}`, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("HTTP token remark patch status=%d body=%s", status, raw)
		}
		var remarkResult v76CRUDResult
		iv5DecodeObj(t, msg, &remarkResult)
		if remarkResult.Apply.State != "notRequired" || remarkResult.Apply.Version != "" {
			t.Fatalf("remark patch apply = %+v, want notRequired without version", remarkResult.Apply)
		}
		var remarkRow model.Client
		if err := db.First(&remarkRow, created.ID).Error; err != nil {
			t.Fatalf("load remark client: %v", err)
		}
		if remarkRow.Remark != "v76-remark" || remarkRow.Name != "v76-http-alice" || remarkRow.UUID != createdRow.UUID {
			t.Fatalf("remark patch changed unrelated fields: %+v", remarkRow)
		}
		pendingAfter, versionAfter, appliedAfter, err := service.CoreApplyPending()
		if err != nil {
			t.Fatalf("CoreApplyPending after remark: %v", err)
		}
		if pendingAfter != pendingBefore || versionAfter != versionBefore || appliedAfter != appliedBefore {
			t.Fatalf("remark notRequired changed persistent versions: before pending=%d version=%d applied=%d after=%d/%d/%d", pendingBefore, versionBefore, appliedBefore, pendingAfter, versionAfter, appliedAfter)
		}
		v76CRUDNoSensitiveEcho(t, "remark", raw, createdRow.UUID)

		status, _, msg, raw = iv6Req(t, panel, http.MethodPatch, srv.URL+fmt.Sprintf("/api/clients/%d", created.ID), "", "", `{"name":"v76-http-alice-renamed"}`, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("HTTP panel rename status=%d body=%s", status, raw)
		}
		var renameResult v76CRUDResult
		iv5DecodeObj(t, msg, &renameResult)
		renameVersion := v76CRUDParsedVersion(t, renameResult.Apply, "applied")
		if renameVersion <= createVersion {
			t.Fatalf("rename version = %d, want > create version %d", renameVersion, createVersion)
		}
		if res := service.CoreApplyResultOf(renameVersion); res.Version != renameVersion || res.State != "applied" {
			t.Fatalf("CoreApplyResultOf(rename=%d) = %+v, want applied", renameVersion, res)
		}
		identities := diagCore.ClientIdentities()
		if _, old := identities["v76-http-alice"]; old || identities["v76-http-alice-renamed"] != uint64(created.ID) {
			t.Fatalf("core ClientIdentities after rename = %+v, want only v76-http-alice-renamed=%d", identities, created.ID)
		}
		var renamedRow model.Client
		if err := db.First(&renamedRow, created.ID).Error; err != nil {
			t.Fatalf("load renamed client: %v", err)
		}
		if renamedRow.Name != "v76-http-alice-renamed" || renamedRow.UUID != createdRow.UUID {
			t.Fatalf("renamed client row = %+v", renamedRow)
		}
		v76CRUDNoSensitiveEcho(t, "rename", raw, createdRow.UUID)

		status, _, msg, raw = iv6Req(t, srv.Client(), http.MethodDelete, srv.URL+fmt.Sprintf("/apiv2/clients/%d", created.ID), token, "", "", false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("HTTP token delete status=%d body=%s", status, raw)
		}
		var deleteResult v76CRUDResult
		iv5DecodeObj(t, msg, &deleteResult)
		deleteVersion := v76CRUDParsedVersion(t, deleteResult.Apply, "applied")
		if deleteVersion <= renameVersion {
			t.Fatalf("delete version = %d, want > rename version %d", deleteVersion, renameVersion)
		}
		if res := service.CoreApplyResultOf(deleteVersion); res.Version != deleteVersion || res.State != "applied" {
			t.Fatalf("CoreApplyResultOf(delete=%d) = %+v, want applied", deleteVersion, res)
		}
		if identities := diagCore.ClientIdentities(); identities["v76-http-alice-renamed"] != 0 || identities["v76-http-alice"] != 0 {
			t.Fatalf("core ClientIdentities after delete = %+v, want no deleted client", identities)
		}
		var remaining int64
		if err := db.Model(&model.Client{}).Where("id = ?", created.ID).Count(&remaining).Error; err != nil {
			t.Fatalf("count deleted client: %v", err)
		}
		if remaining != 0 {
			t.Fatalf("deleted client rows = %d, want 0", remaining)
		}
		pendingFinal, versionFinal, appliedFinal, err := service.CoreApplyPending()
		if err != nil {
			t.Fatalf("CoreApplyPending after delete: %v", err)
		}
		if pendingFinal != 0 || versionFinal < deleteVersion || appliedFinal < deleteVersion {
			t.Fatalf("core apply state after delete = pending:%d version:%d applied:%d", pendingFinal, versionFinal, appliedFinal)
		}
		v76CRUDNoSensitiveEcho(t, "delete", raw, createdRow.UUID)
	})
}
