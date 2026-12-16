package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func clientExactTagSetRoute(t *testing.T, db *gorm.DB, final string, rules []map[string]any) {
	t.Helper()
	if rules == nil {
		rules = []map[string]any{}
	}
	raw, err := json.Marshal(map[string]any{"route": map[string]any{"final": final, "rules": rules}})
	if err != nil {
		t.Fatal(err)
	}
	var setting model.Setting
	res := db.Where("key = ?", "config").Limit(1).Find(&setting)
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if res.RowsAffected == 0 {
		if err := db.Create(&model.Setting{Key: "config", Value: string(raw)}).Error; err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := db.Model(&model.Setting{}).Where("id = ?", setting.Id).Update("value", string(raw)).Error; err != nil {
		t.Fatal(err)
	}
}

func clientExactTagCreateOutbound(t *testing.T, db *gorm.DB, tag string, port uint16, user, pass string) model.Outbound {
	t.Helper()
	opts, err := json.Marshal(map[string]any{"server": "127.0.0.1", "server_port": port, "username": user, "password": pass})
	if err != nil {
		t.Fatal(err)
	}
	row := model.Outbound{Type: "socks", Tag: tag, Options: opts}
	if err := db.Create(&row).Error; err != nil {
		t.Fatalf("create exact outbound %q: %v", tag, err)
	}
	return row
}

func TestClientRouteDomainExactRouteFinalCreateConfigDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, in1, _, _ := clientRouteDomainSetup(t)
		svc := &ClientResourceService{}
		cfg := &ConfigService{}
		var failures []string
		check := func(label string, cond bool, detail string) {
			if !cond {
				failures = append(failures, label+": "+detail)
			}
			t.Logf("EXACT_TAG %s: cond=%v detail=%s", label, cond, detail)
		}

		// API Create: route.final raw exact padded points only at the padded
		// outbound; binding padded must reject, binding unpadded must succeed.
		pad := clientExactTagCreateOutbound(t, db, " rd-final-x ", 1080, "u", "p")
		plain := clientExactTagCreateOutbound(t, db, "rd-final-x", 1080, "u", "p")
		clientExactTagSetRoute(t, db, pad.Tag, nil)
		_, cePad := svc.CreateClient(clientRouteDomainClientBody(t, "rd-exact-final-pad", "f9100001-0001-4001-8001-000000000001", in1.Id, &pad.Id), "admin")
		_, cePlain := svc.CreateClient(clientRouteDomainClientBody(t, "rd-exact-final-plain", "f9100001-0001-4001-8001-000000000002", in1.Id, &plain.Id), "admin")
		check("route-final padded binding rejected", cePad != nil && cePad.Code == "OUTBOUND_CONFLICT", fmt.Sprintf("ce=%+v", cePad))
		check("route-final plain binding allowed", cePlain == nil, fmt.Sprintf("ce=%+v", cePlain))

		// Config Save: exact route.final references padded row and not the
		// unpadded row; bound padded rejects, bound plain must not be mis-hit.
		savePad := clientExactTagCreateOutbound(t, db, " rd-save-x ", 1080, "u", "p")
		savePlain := clientExactTagCreateOutbound(t, db, "rd-save-x", 1080, "u", "p")
		boundPad := seedBatchClient(t, db, "rd-exact-save-pad", "g", 0, 0, []uint{in1.Id})
		clientRouteDomainDirectBinding(t, db, boundPad.Id, savePad.Id)
		savePayload := clientRouteDomainConfigPayload(t, db, func(route map[string]any) {
			route["final"] = savePad.Tag
			route["rules"] = []any{}
		})
		_, err := cfg.Save("config", "edit", savePayload, "", "admin", "panel.example")
		check("config final padded bound rejected", err != nil && strings.Contains(strings.ToLower(err.Error()), "exclusively bound"), fmt.Sprintf("err=%v", err))
		// Remove padded binding and bind plain; padding final still references
		// padded row only, so saving must succeed.
		if err := db.Where("outbound_id = ?", savePad.Id).Delete(&model.ClientEgressBinding{}).Error; err != nil {
			t.Fatal(err)
		}
		clientRouteDomainDirectBinding(t, db, boundPad.Id, savePlain.Id)
		savePayload2 := clientRouteDomainConfigPayload(t, db, func(route map[string]any) {
			route["final"] = savePad.Tag
			route["rules"] = []any{}
		})
		_, err = cfg.Save("config", "edit", savePayload2, "", "admin", "panel.example")
		check("config final padded does not mis-hit plain bound", err == nil, fmt.Sprintf("err=%v", err))

		if len(failures) > 0 {
			t.Fatalf("exact route.final failures: %s", strings.Join(failures, "; "))
		}
	})
}

func TestClientRouteDomainExactManualRuleCreatePatchBatchDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, in1, _, _ := clientRouteDomainSetup(t)
		svc := &ClientResourceService{}
		var failures []string
		check := func(label string, cond bool, detail string) {
			if !cond {
				failures = append(failures, label+": "+detail)
			}
			t.Logf("EXACT_TAG %s: cond=%v detail=%s", label, cond, detail)
		}
		setManual := func(base string) (model.Outbound, model.Outbound) {
			pad := clientExactTagCreateOutbound(t, db, " "+base+" ", 1080, "u", "p")
			plain := clientExactTagCreateOutbound(t, db, base, 1080, "u", "p")
			clientExactTagSetRoute(t, db, "direct", []map[string]any{{
				"auth_user": []string{"rd-exact-manual-user"},
				"action":    "route",
				"outbound":  pad.Tag,
			}})
			return pad, plain
		}

		// API Create.
		pad, plain := setManual("rd-exact-manual-create")
		_, cePad := svc.CreateClient(clientRouteDomainClientBody(t, "rd-exact-manual-create-pad", "f9200001-0001-4001-8001-000000000001", in1.Id, &pad.Id), "admin")
		_, cePlain := svc.CreateClient(clientRouteDomainClientBody(t, "rd-exact-manual-create-plain", "f9200001-0001-4001-8001-000000000002", in1.Id, &plain.Id), "admin")
		check("manual rule padded create rejected", cePad != nil && cePad.Code == "OUTBOUND_CONFLICT", fmt.Sprintf("ce=%+v", cePad))
		check("manual rule plain create allowed", cePlain == nil, fmt.Sprintf("ce=%+v", cePlain))

		// API Patch binding.
		pad, plain = setManual("rd-exact-manual-patch")
		patchPad := seedBatchClient(t, db, "rd-exact-manual-patch-pad", "g", 0, 0, []uint{in1.Id})
		patchPlain := seedBatchClient(t, db, "rd-exact-manual-patch-plain", "g", 0, 0, []uint{in1.Id})
		_, cePad = svc.PatchClient(patchPad.Id, json.RawMessage(fmt.Sprintf(`{"outboundId":%d}`, pad.Id)), "admin")
		_, cePlain = svc.PatchClient(patchPlain.Id, json.RawMessage(fmt.Sprintf(`{"outboundId":%d}`, plain.Id)), "admin")
		check("manual rule padded patch rejected", cePad != nil && cePad.Code == "OUTBOUND_CONFLICT", fmt.Sprintf("ce=%+v", cePad))
		check("manual rule plain patch allowed", cePlain == nil, fmt.Sprintf("ce=%+v", cePlain))

		// ClientBatch create.
		pad, plain = setManual("rd-exact-manual-batch")
		batchBody := func(name string, outboundID uint) json.RawMessage {
			body, err := json.Marshal(map[string]any{
				"action": "create",
				"params": map[string]any{"items": []map[string]any{{
					"name": name, "enable": true, "inbounds": []uint{in1.Id}, "outboundId": outboundID,
					"config": map[string]any{"mixed": map[string]any{"username": name, "password": "pw"}},
				}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			return body
		}
		_, cePad = svc.ClientBatch(batchBody("rd-exact-manual-batch-pad", pad.Id), "admin", "rd-exact-manual-batch-pad-key")
		_, cePlain = svc.ClientBatch(batchBody("rd-exact-manual-batch-plain", plain.Id), "admin", "rd-exact-manual-batch-plain-key")
		check("manual rule padded batch rejected", cePad != nil && cePad.Code == "OUTBOUND_CONFLICT" && cePad.Field == "items[0].outboundId", fmt.Sprintf("ce=%+v", cePad))
		check("manual rule plain batch allowed", cePlain == nil, fmt.Sprintf("ce=%+v", cePlain))

		if len(failures) > 0 {
			t.Fatalf("exact manual rule failures: %s", strings.Join(failures, "; "))
		}
	})
}

func TestClientRouteDomainExactPatchRenameDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, in1, _, _ := clientRouteDomainSetup(t)
		svc := &ClientResourceService{}
		pad := clientExactTagCreateOutbound(t, db, " rd-rename-x ", 1080, "u", "p")
		plain := clientExactTagCreateOutbound(t, db, "rd-rename-x", 1080, "u", "p")
		clientExactTagSetRoute(t, db, pad.Tag, nil)
		client := seedBatchClient(t, db, "rd-exact-rename-old", "g", 0, 0, []uint{in1.Id})
		clientRouteDomainDirectBinding(t, db, client.Id, plain.Id)
		res, ce := svc.PatchClient(client.Id, json.RawMessage(`{"name":"rd-exact-rename-new"}`), "admin")
		if ce != nil || res == nil {
			t.Fatalf("bound client rename with route.final referencing padded sibling was mis-rejected: res=%v ce=%+v", res != nil, ce)
		}
	})
}

func TestClientRouteDomainExactManagedRuleStripDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, in1, _, _ := clientRouteDomainSetup(t)
		cfg := &ConfigService{}
		var failures []string
		check := func(label string, cond bool, detail string) {
			if !cond {
				failures = append(failures, label+": "+detail)
			}
			t.Logf("EXACT_TAG %s: cond=%v detail=%s", label, cond, detail)
		}
		// Generated managed rule for a padded exact tag must be stripped.
		pad := clientExactTagCreateOutbound(t, db, " rd-managed-gen ", 1080, "u", "p")
		client := seedBatchClient(t, db, "rd-exact-managed-gen", "g", 0, 0, []uint{in1.Id})
		clientRouteDomainDirectBinding(t, db, client.Id, pad.Id)
		genPayload := clientRouteDomainConfigPayload(t, db, func(route map[string]any) {
			route["final"] = "direct"
			route["rules"] = []any{
				map[string]any{"action": "sniff"},
				map[string]any{"action": "hijack-dns"},
				map[string]any{"auth_user": []string{client.Name}, "action": "route", "outbound": pad.Tag},
			}
		})
		_, err := cfg.Save("config", "edit", genPayload, "", "admin", "panel.example")
		var stored model.Setting
		_ = db.Where("key = ?", "config").Limit(1).Find(&stored).Error
		check("padded managed generated rule stripped", err == nil && !strings.Contains(stored.Value, `"auth_user"`), fmt.Sprintf("err=%v config=%s", err, stored.Value))

		// Manual padded rule must not be mistaken for a generated rule of the
		// unpadded bound tag and stripped.
		plain := clientExactTagCreateOutbound(t, db, "rd-managed-manual", 1080, "u", "p")
		pad2 := clientExactTagCreateOutbound(t, db, " rd-managed-manual ", 1080, "u", "p")
		client2 := seedBatchClient(t, db, "rd-exact-managed-manual", "g", 0, 0, []uint{in1.Id})
		clientRouteDomainDirectBinding(t, db, client2.Id, plain.Id)
		clientExactTagSetRoute(t, db, "direct", nil)
		manualPayload := clientRouteDomainConfigPayload(t, db, func(route map[string]any) {
			route["final"] = "direct"
			route["rules"] = []any{
				map[string]any{"action": "sniff"},
				map[string]any{"action": "hijack-dns"},
				map[string]any{"auth_user": []string{client2.Name}, "action": "route", "outbound": pad2.Tag},
			}
		})
		_, err = cfg.Save("config", "edit", manualPayload, "", "admin", "panel.example")
		check("manual padded rule not stripped as generated", err != nil && strings.Contains(strings.ToLower(err.Error()), "targets client"), fmt.Sprintf("err=%v", err))
		if len(failures) > 0 {
			t.Fatalf("exact managed rule failures: %s", strings.Join(failures, "; "))
		}
	})
}

func TestClientRouteDomainExactTagCompiledDataPlanePG(t *testing.T) {
	outboundLockIsolate(t, func(t *testing.T) {
		env := outboundLockSetupPG(t)
		if err := env.cfg.SetMaintenance(true); err != nil {
			t.Fatalf("enter maintenance: %v", err)
		}
		const paddedTag = " rd-exact-exit "
		pad := clientExactTagCreateOutbound(t, env.db, paddedTag, uint16(env.exitCPort), "rg-user-c", "rg-pass-c")
		// Old-stock raw stored config: literal whitespace tag in route.final.
		var stored model.Setting
		if err := env.db.Where("key = ?", "config").Limit(1).Find(&stored).Error; err != nil {
			t.Fatal(err)
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(stored.Value), &cfg); err != nil {
			t.Fatal(err)
		}
		route, _ := cfg["route"].(map[string]any)
		if route == nil {
			route = map[string]any{}
			cfg["route"] = route
		}
		route["final"] = paddedTag
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := env.db.Model(&model.Setting{}).Where("id = ?", stored.Id).Update("value", string(raw)).Error; err != nil {
			t.Fatal(err)
		}
		if err := env.cfg.SetMaintenance(false); err != nil {
			t.Fatalf("core start with literal padded route.final tag: %v", err)
		}
		if corePtr == nil || !corePtr.IsRunning() {
			t.Fatal("core not running after padded tag config")
		}
		t.Logf("EXACT_TAG real VLESS core started with route.final=%q outbound_id=%d", paddedTag, pad.Id)
		got, probeErr := routeOutboundTryMarker(t, env, env.bob.UUID)
		if probeErr != nil || got != "EXIT-RG-C" {
			t.Fatalf("real VLESS Bob probe under exact padded route.final = %q err=%v, want EXIT-RG-C", got, probeErr)
		}
		t.Logf("EXACT_TAG real VLESS data plane Bob exit=%q (exact padded route.final matched padded outbound)", got)

		// Now prove binding guarded against the exact padded route.final.
		if err := env.cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance for bind attempt: %v", err)
		}
		svc := &ClientResourceService{}
		boundName := "rd-exact-padded-client"
		boundUUID := "f9300001-0001-4001-8001-000000000001"
		_, ce := svc.CreateClient(clientRouteDomainClientBody(t, boundName, boundUUID, env.inbound.Id, &pad.Id), "admin")
		if ce == nil {
			// Legacy observation for the red run: if the bypass commits, restart
			// the real core and record the shared exclusive exit.
			if startErr := env.cfg.SetMaintenance(false); startErr == nil && corePtr != nil && corePtr.IsRunning() {
				exclusiveExit, exErr := routeOutboundTryMarker(t, env, boundUUID)
				bobExit, bobErr := routeOutboundTryMarker(t, env, env.bob.UUID)
				t.Logf("EXACT_TAG OLD_STOCK_BYPASS exclusive_exit=%q err=%v bob_exit=%q err=%v", exclusiveExit, exErr, bobExit, bobErr)
			}
			t.Fatalf("API bound padded Egress outbound despite exact padded route.final")
		}
		if ce.Code != "OUTBOUND_CONFLICT" {
			t.Fatalf("padded route.final bind err=%+v, want OUTBOUND_CONFLICT", ce)
		}
	})
}
