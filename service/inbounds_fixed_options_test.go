package service

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func TestInboundFixedOptionsOfflineConfig(t *testing.T) {
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "database.env"))
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	inbounds := enableTestService(t)
	db := database.GetDB()
	t.Cleanup(func() {
		if underlying, err := db.DB(); err == nil {
			_ = underlying.Close()
		}
	})
	saveInbound(t, inbounds, "new", `{"type":"socks","tag":"created","addrs":[],"out_json":{}}`)
	var panel model.Inbound
	if err := db.Where("tag = ?", "created").Take(&panel).Error; err != nil {
		t.Fatal(err)
	}
	saveInbound(t, inbounds, "edit", fmt.Sprintf(`{"id":%d,"type":"mixed","tag":"edited","addrs":[],"out_json":{}}`, panel.Id))

	legacy := model.Inbound{Type: "socks", Tag: "legacy", Enable: true, Options: json.RawMessage(`{"type":"socks","tag":"legacy"}`)}
	if err := db.Create(&legacy).Error; err != nil {
		t.Fatal(err)
	}
	cfg := &ConfigService{}
	base := model.Setting{Key: "config", Value: `{"log":{"disabled":true}}`}
	if err := db.Where("key = ?", base.Key).Assign(base).FirstOrCreate(&base).Error; err != nil {
		t.Fatal(err)
	}
	built, err := cfg.GetConfig("")
	if err != nil || built == nil {
		t.Fatalf("compatible config render: %v", err)
	}
	var generated struct {
		Inbounds []struct{ Type, Tag string }
	}
	if err := json.Unmarshal(*built, &generated); err != nil {
		t.Fatal(err)
	}
	byTag := make(map[string]string)
	for _, inbound := range generated.Inbounds {
		byTag[inbound.Tag] = inbound.Type
	}
	if len(generated.Inbounds) != 2 || byTag["edited"] != "mixed" || byTag["legacy"] != "socks" {
		t.Fatalf("missing or incorrect created/edited and legacy inbounds: %v", byTag)
	}
	ids := fmt.Sprintf("%d,%d", panel.Id, legacy.Id)
	detail, err := inbounds.Get(ids)
	if err != nil || detail == nil || len(*detail) != 2 {
		t.Fatalf("compatible detail lookup: %v", err)
	}
	for _, item := range *detail {
		tag, _ := item["tag"].(string)
		if item["type"] != byTag[tag] || byTag[tag] == "" || item["enable"] != true {
			t.Fatalf("unexpected detail fields for %q", tag)
		}
	}
	if snapshot, err := loadStartSnapshot(""); err != nil || snapshot == nil {
		t.Fatalf("compatible startup snapshot: %v", err)
	}
	for _, request := range []CoreApplyRequest{{InboundUpsertIDs: []uint{legacy.Id}}, {ReloadConfig: true}} {
		if err := preValidateCoreApplyTx(db, request); err != nil {
			t.Fatalf("compatible config failed pre-validation: %v", err)
		}
	}

	for _, tc := range []struct{ field, options string }{
		{"type", `{"type":"http"}`}, {"tag", `{"tag":"edited"}`},
	} {
		t.Run(tc.field, func(t *testing.T) {
			if err := db.Model(&legacy).Update("options", json.RawMessage(tc.options)).Error; err != nil {
				t.Fatal(err)
			}
			assertConflict := func(renderErr error) {
				t.Helper()
				want := fmt.Sprintf("inbound %d: option %q", legacy.Id, tc.field)
				if renderErr == nil || !strings.Contains(renderErr.Error(), want) {
					t.Fatalf("expected %q diagnostic, got %v", want, renderErr)
				}
			}
			rows, err := inbounds.GetAllConfig(db)
			assertConflict(err)
			if rows != nil {
				t.Fatalf("runtime render returned a partial inbound list: %v", rows)
			}
			built, err := cfg.GetConfig("")
			assertConflict(err)
			if built != nil {
				t.Fatal("service returned a partial configuration")
			}
			snapshot, err := loadStartSnapshot("")
			assertConflict(err)
			if snapshot != nil {
				t.Fatal("startup returned a partial snapshot")
			}
			detail, err := inbounds.Get(ids)
			assertConflict(err)
			if detail != nil {
				t.Fatal("detail lookup returned partial output")
			}
			if err := preValidateCoreApplyTx(db, CoreApplyRequest{InboundUpsertIDs: []uint{legacy.Id}}); err == nil || !strings.Contains(err.Error(), `invalid inbound "legacy": configuration rejected`) {
				t.Fatalf("targeted apply did not reject the render: %v", err)
			}
			if err := preValidateCoreApplyTx(db, CoreApplyRequest{ReloadConfig: true}); err == nil || !strings.Contains(err.Error(), "configuration rejected: invalid core config") {
				t.Fatalf("full reload did not reject the render: %v", err)
			}
		})
	}
}
