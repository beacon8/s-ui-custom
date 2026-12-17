package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/usageorigin"
	"github.com/alireza0/s-ui/database/model"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/option"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// The ten cases reuse the in-memory 253 fixture fields and add a second
// credential with the same display name to verify row alignment by ID.
func TestInboundPanelUsage260TenTypes(t *testing.T) {
	cases := []struct {
		typ, key, field string
		fields          map[string]any
		second          string
		options         string
	}{
		{"shadowsocks", "shadowsocks", "password", map[string]any{"name": "source253-ss", "password": "pw-ss-253"}, "second-ss", `{"method":"aes-128-gcm"}`},
		{"vmess", "vmess", "uuid", map[string]any{"name": "source253-vmess", "uuid": "11111111-1111-4111-8111-111111111111", "alterId": 0}, "11111111-1111-4111-8111-111111111112", `{}`},
		{"trojan", "trojan", "password", map[string]any{"name": "source253-trojan", "password": "pw-trojan-253"}, "second-trojan", `{}`},
		{"naive", "naive", "password", map[string]any{"username": "source253-naive", "password": "pw-naive-253"}, "second-naive", `{}`},
		{"hysteria", "hysteria", "auth_str", map[string]any{"name": "source253-hysteria", "auth_str": "auth-hysteria-253"}, "second-hysteria", `{}`},
		{"shadowtls", "shadowtls", "password", map[string]any{"name": "source253-shadowtls", "password": "pw-shadowtls-253"}, "second-shadowtls", `{"version":3}`},
		{"tuic", "tuic", "uuid", map[string]any{"name": "source253-tuic", "uuid": "22222222-2222-4222-8222-222222222222", "password": "pw-tuic-253"}, "22222222-2222-4222-8222-222222222223", `{}`},
		{"hysteria2", "hysteria2", "password", map[string]any{"name": "source253-hy2", "password": "pw-hy2-253"}, "second-hy2", `{}`},
		{"anytls", "anytls", "password", map[string]any{"name": "source253-anytls", "password": "pw-anytls-253"}, "second-anytls", `{}`},
		{"snell", "snell", "userkey", map[string]any{"name": "source253-snell", "userkey": "key-snell-253"}, "second-snell", `{"version":5,"psk":"synthetic-snell-key"}`},
	}
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			var dialector gorm.Dialector = sqlite.Open(":memory:")
			if backend == "postgres" {
				dialector = postgres.Open(newTestPostgres(t))
			}
			db, err := gorm.Open(dialector, &gorm.Config{Logger: gormlogger.Discard})
			if err != nil {
				t.Fatal(err)
			}
			conn, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			if err := db.AutoMigrate(&model.Client{}, &model.Inbound{}, &model.ClientInbound{}); err != nil {
				t.Fatal(err)
			}
			svc := &InboundService{}
			ctx := core.NewCore().GetCtx()
			for i, tc := range cases {
				t.Run(tc.typ, func(t *testing.T) {
					id := uint(253 + i)
					inbound := &model.Inbound{Id: id, Type: tc.typ, Tag: "in-" + tc.typ, Enable: true, Options: json.RawMessage(tc.options)}
					ids := make(map[string]uint64)
					fields := maps.Clone(tc.fields)
					for row, key := range []string{fields[tc.field].(string), tc.second} {
						fields[tc.field] = key
						config, err := json.Marshal(map[string]any{tc.key: fields})
						if err != nil {
							t.Fatal(err)
						}
						client := model.Client{Name: fmt.Sprintf("client-%s-%d", tc.typ, row), Enable: true, Config: config, Inbounds: json.RawMessage("[]"), Links: json.RawMessage("[]")}
						if err := db.Create(&client).Error; err != nil {
							t.Fatal(err)
						}
						if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: id, Position: 1 - row}).Error; err != nil {
							t.Fatal(err)
						}
						ids[key] = uint64(client.Id)
					}
					plainSQL, boundSQL := &clientPageSQLLogger{}, &clientPageSQLLogger{}
					plain, err := svc.renderInboundConfig(db.Session(&gorm.Session{Logger: plainSQL}), inbound, nil)
					if err != nil {
						t.Fatal(err)
					}
					var rendered usageorigin.Rendered
					bound, err := svc.renderInboundArtifact(db.Session(&gorm.Session{Logger: boundSQL}), inbound, inboundUserSources{}, &rendered)
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(plain, bound) {
						t.Fatal("capturing usage changed the rendered bytes")
					}
					const projection = ", clients.id AS client_id"
					if plainSQL.count() != 1 || boundSQL.count() != 1 || strings.Count(boundSQL.all(), projection) != 1 || strings.Replace(boundSQL.all(), projection, "", 1) != plainSQL.all() {
						t.Fatal("expected a single identical relation query with the additional ID projection")
					}
					var opts option.Inbound
					if err := opts.UnmarshalJSONContext(ctx, bound); err != nil {
						t.Fatal(err)
					}
					var output struct{ Users []map[string]json.RawMessage }
					if err := json.Unmarshal(bound, &output); err != nil {
						t.Fatal(err)
					}
					rows := rendered.Bind(bound, opts).Rows
					if rows.Len() != 2 || len(output.Users) != 2 {
						t.Fatal("both rendered credentials need a metadata row")
					}
					for slot, user := range output.Users {
						var key string
						if err := json.Unmarshal(user[tc.field], &key); err != nil {
							t.Fatal(err)
						}
						state, id := rows.At(slot)
						if state != usageorigin.Panel || id == 0 || id != ids[key] {
							t.Fatalf("slot %d has state=%d id=%d, want panel id %d", slot, state, id, ids[key])
						}
					}
				})
			}
		})
	}
}

func TestInboundPanelUsage260Apply(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, _ := setupProductionApplyCorePayload(t, map[string]any{"type": "vmess"})
		cfg := &ConfigService{}
		live := func() adapter.Inbound {
			t.Helper()
			instance, ok := corePtr.GetInstance().Inbound().Get(inbound.Tag)
			if !ok {
				t.Fatal("missing applied inbound")
			}
			return instance
		}
		check := func(instance adapter.Inbound, wantState usageorigin.State, wantID uint64) {
			t.Helper()
			if state, id := corePtr.InboundUsageRows(instance).At(0); state != wantState || id != wantID {
				t.Fatalf("got state=%d id=%d, want state=%d id=%d", state, id, wantState, wantID)
			}
		}
		apply := func(req CoreApplyRequest, mutate func(*gorm.DB) error) {
			t.Helper()
			handle, err := RunCoreApplyTx(req, mutate)
			if err != nil {
				t.Fatal(err)
			}
			if result := PublishCoreApply(handle); result.State != "applied" {
				t.Fatalf("apply result state=%s err=%s", result.State, result.Error)
			}
		}
		original := live()
		check(original, usageorigin.Empty, 0)
		client := model.Client{
			Name: "usage260-registered", Enable: true,
			Config:   json.RawMessage(`{"vmess":{"name":"usage260-display","uuid":"aaaaaaaa-1111-4111-8111-111111111111","alterId":0}}`),
			Inbounds: json.RawMessage("[]"), Links: json.RawMessage("[]"),
		}
		apply(CoreApplyRequest{InboundIDs: []uint{inbound.Id}, IdentityChanged: true}, func(tx *gorm.DB) error {
			if err := tx.Create(&client).Error; err != nil {
				return err
			}
			return tx.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id}).Error
		})
		if live() != original {
			t.Fatal("user update rebuilt the instance")
		}
		check(original, usageorigin.Panel, uint64(client.Id))

		plain, err := cfg.GetConfig("")
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := loadStartSnapshot("")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(*plain, snapshot.RawConfig) {
			t.Fatal("the full start artifact changed generated config bytes")
		}
		if err := cfg.StopCore(); err != nil {
			t.Fatal(err)
		}
		check(original, usageorigin.Unknown, 0)
		if err := cfg.StartCore(); err != nil {
			t.Fatal(err)
		}
		started := live()
		check(started, usageorigin.Panel, uint64(client.Id))

		apply(CoreApplyRequest{ReloadConfig: true}, nil)
		reloaded := live()
		if reloaded == started {
			t.Fatal("full reload did not replace the instance")
		}
		check(started, usageorigin.Unknown, 0)
		check(reloaded, usageorigin.Panel, uint64(client.Id))

		apply(CoreApplyRequest{RestartInboundIDs: []uint{inbound.Id}}, nil)
		restarted := live()
		if restarted == reloaded {
			t.Fatal("inbound restart did not replace the instance")
		}
		check(reloaded, usageorigin.Unknown, 0)
		check(restarted, usageorigin.Panel, uint64(client.Id))
	})
}
