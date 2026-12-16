package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm/logger"
)

type sqlCaptureLogger struct {
	mu      sync.Mutex
	queries []string
}

func (l *sqlCaptureLogger) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *sqlCaptureLogger) Info(context.Context, string, ...interface{}) {}
func (l *sqlCaptureLogger) Warn(context.Context, string, ...interface{}) {}
func (l *sqlCaptureLogger) Error(context.Context, string, ...interface{}) {}
func (l *sqlCaptureLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	l.mu.Lock()
	l.queries = append(l.queries, sql)
	l.mu.Unlock()
}
func (l *sqlCaptureLogger) reset() {
	l.mu.Lock()
	l.queries = nil
	l.mu.Unlock()
}
func (l *sqlCaptureLogger) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.queries...)
}

func TestClientInboundOccurrencesAreOrderedAndProjected(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeTestDB(t)
		db := database.GetDB()
		originalLogger := db.Logger
		defer func() { db.Logger = originalLogger }()
		if _, err := (&SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		listenPort := iv2FreePort(t)
		backupPort := iv2FreePort(t)
		for backupPort == listenPort {
			backupPort = iv2FreePort(t)
		}
		// Shared out_json host makes local link output deterministic. Listen
		// sockets are private loopback ports; Addrs keep their public external
		// endpoints (a.example/panel.example ports 443/8443) unchanged.
		in10 := &model.Inbound{Id: 10, Type: "vless", Tag: "in-a", Enable: true, Addrs: json.RawMessage(`[{"server":"a.example","server_port":443,"remark":"edge-a"}]`), OutJson: json.RawMessage(`{"server":"a.example"}`), Options: json.RawMessage(fmt.Sprintf(`{"listen":"127.0.0.1","listen_port":%d}`, listenPort))}
		in11 := &model.Inbound{Id: 11, Type: "trojan", Tag: "in-b", Enable: false, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"panel.example"}`), Options: json.RawMessage(fmt.Sprintf(`{"listen":"127.0.0.1","listen_port":%d}`, backupPort))}
		for _, in := range []*model.Inbound{in10, in11} {
			if err := db.Create(in).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Model(&model.Inbound{}).Where("id = ?", 11).Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		payload, _ := json.Marshal(map[string]any{
			"id":       0,
			"name":     "alice",
			"enable":   true,
			"remark":   "home",
			"config":   map[string]any{"vless": map[string]any{"name": "alice", "uuid": "11111111-1111-4111-8111-111111111111"}, "trojan": map[string]any{"name": "alice", "password": "pw"}},
			"inbounds": []uint{11, 10, 11},
			"links": []map[string]string{
				{"remark": "old-local", "type": "local", "uri": "vless://stale"},
				{"remark": "ext", "type": "external", "uri": "socks://203.0.113.9:1080#ext"},
			},
		})
		ids, err := (&ClientService{}).Save(tx, "new", payload, "evil-request-host.example")
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(ids) != "[11 10]" {
			t.Fatalf("save returned inbounds %v, want [11 10]", ids)
		}
		var rels []model.ClientInbound
		if err := db.Where("client_id = ?", 1).Order("position").Find(&rels).Error; err != nil {
			t.Fatal(err)
		}
		if len(rels) != 2 || rels[0].InboundId != 11 || rels[1].InboundId != 10 {
			t.Fatalf("stored relations = %+v", rels)
		}
		// The legacy JSON column is not a second online write source, and the
		// request hostname was not persisted into it.
		var raw model.Client
		if err := db.First(&raw, 1).Error; err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw.Inbounds), "11") || strings.Contains(string(raw.Links), "evil-request-host") {
			t.Fatalf("legacy JSON was written: inbounds=%s links=%s", raw.Inbounds, raw.Links)
		}

		// Hot queries use the relation table and never scan JSON arrays.
		capture := &sqlCaptureLogger{}
		oldLogger := db.Logger
		db.Logger = capture
		if _, err := clientIDsByInbound(db, 10); err != nil {
			t.Fatal(err)
		}
		if _, err := clientNamesByInbound(db, 10, true); err != nil {
			t.Fatal(err)
		}
		if _, err := loadInboundsByIDs(db, []uint{1}, true); err != nil {
			t.Fatal(err)
		}
		if _, err := (&InboundService{}).addUsers(db, []byte(`{"type":"vless","tag":"in-a"}`), 10, "vless"); err != nil {
			t.Fatal(err)
		}
		for _, q := range capture.all() {
			lower := strings.ToLower(q)
			if strings.Contains(lower, "json_each") || strings.Contains(lower, "jsonb_array_elements") || strings.Contains(lower, "clients.inbounds") {
				t.Fatalf("hot path scanned clients.inbounds JSON: %s", q)
			}
		}
		db.Logger = oldLogger

		// Detail projection preserves order, keeps external links, regenerates
		// local links with the stored host, and does not persist the request host.
		got, err := (&ClientService{}).Get("1")
		if err != nil || len(*got) != 1 {
			t.Fatalf("Get: %v %v", got, err)
		}
		client := (*got)[0]
		var inbounds []uint
		if err := json.Unmarshal(client.Inbounds, &inbounds); err != nil || fmt.Sprint(inbounds) != "[11 10]" {
			t.Fatalf("projected inbounds = %s (%v)", client.Inbounds, err)
		}
		var links []map[string]string
		if err := json.Unmarshal(client.Links, &links); err != nil {
			t.Fatal(err)
		}
		if len(links) != 3 || links[0]["remark"] != "in-b" || links[1]["remark"] != "in-a" || links[2]["type"] != "external" {
			t.Fatalf("projected links = %+v", links)
		}
		if strings.Contains(string(client.Links), "evil-request-host") {
			t.Fatalf("request host leaked into projected links: %s", client.Links)
		}
		if !strings.Contains(links[1]["uri"], "a.example") || !strings.Contains(links[0]["uri"], "panel.example") {
			t.Fatalf("link host resolution changed: %+v", links)
		}

		// Sub batch projection: enabled inbounds only, original order, one
		// bounded batch (the disabled inbound is filtered out).
		batch, err := LoadClientInboundProjection(db, []uint{1})
		if err != nil {
			t.Fatal(err)
		}
		if len(batch[1]) != 1 || batch[1][0].Id != 10 {
			t.Fatalf("enabled inbound projection = %+v", batch[1])
		}
		sub, err := LoadSubscriptionClientProjection(db, []uint{1})
		if err != nil || len(sub) != 1 {
			t.Fatalf("subscription projection = %+v %v", sub, err)
		}
		var subJSON []uint
		_ = json.Unmarshal(sub[0].Client.Inbounds, &subJSON)
		if fmt.Sprint(subJSON) != "[10]" || len(sub[0].Inbounds) != 1 || sub[0].Inbounds[0].Id != 10 {
			t.Fatalf("subscription projection inbounds = %s / %+v", sub[0].Client.Inbounds, sub[0].Inbounds)
		}

		// Editing a shared inbound's display fields must not UPDATE any client.
		prevCore := corePtr
		ownedCore := core.NewCore()
		corePtr = ownedCore
		// Registered after closeTestDB, so this runs before DB close on every
		// success/failure path: stop only the owned core, then let the logged
		// restoration defer run.
		defer func() {
			if err := ownedCore.Stop(); err != nil {
				t.Errorf("stop owned inbound test core: %v", err)
			}
			corePtr = prevCore
		}()
		capture.reset()
		db.Logger = capture
		edit := map[string]any{
			"id": 10, "type": "vless", "tag": "in-a", "enable": true, "tls_id": 0,
			"addrs":    []map[string]any{{"server": "a2.example", "server_port": 443, "remark": "renamed-line"}},
			"out_json": map[string]any{}, "listen": "127.0.0.1", "listen_port": listenPort, "users": []string{},
		}
		data, _ := json.Marshal(edit)
		if _, err := (&ConfigService{}).Save("inbounds", "edit", data, "", "admin", "panel.example"); err != nil {
			t.Fatalf("inbound edit: %v", err)
		}
		if !ownedCore.IsRunning() {
			t.Fatal("core did not start from production save")
		}
		clientUpdates := 0
		for _, q := range capture.all() {
			upper := strings.ToUpper(strings.TrimSpace(q))
			if strings.HasPrefix(upper, "UPDATE") && strings.Contains(strings.ToLower(q), "clients") && !strings.Contains(strings.ToLower(q), "client_inbounds") && !strings.Contains(strings.ToLower(q), "client_usage") && !strings.Contains(strings.ToLower(q), "client_egress_bindings") {
				clientUpdates++
			}
		}
		db.Logger = oldLogger
		if clientUpdates != 0 {
			t.Fatalf("inbound edit updated clients %d times: %v", clientUpdates, capture.all())
		}
		// Deleting the inbound removes memberships only.
		if _, err := (&ConfigService{}).Save("inbounds", "del", json.RawMessage(`"in-a"`), "", "admin", "panel.example"); err != nil {
			t.Fatalf("inbound delete: %v", err)
		}
		var after int64
		db.Model(&model.ClientInbound{}).Where("inbound_id = ?", 10).Count(&after)
		if after != 0 {
			t.Fatalf("inbound delete left %d memberships", after)
		}
		// The client row remains; its projected inbounds drop to [11].
		got, err = (&ClientService{}).Get("1")
		if err != nil || len(*got) != 1 {
			t.Fatal(err)
		}
		inbounds = nil
		_ = json.Unmarshal((*got)[0].Inbounds, &inbounds)
		if fmt.Sprint(inbounds) != "[11]" {
			t.Fatalf("inbounds after inbound delete = %v", inbounds)
		}
	})
}
