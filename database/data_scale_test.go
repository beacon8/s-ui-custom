package database_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/cmd/migration"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type scaleSQLRecorder struct {
	mu      sync.Mutex
	queries []string
}

func (l *scaleSQLRecorder) LogMode(gormlogger.LogLevel) gormlogger.Interface { return l }
func (l *scaleSQLRecorder) Info(context.Context, string, ...interface{})     {}
func (l *scaleSQLRecorder) Warn(context.Context, string, ...interface{})     {}
func (l *scaleSQLRecorder) Error(context.Context, string, ...interface{})    {}
func (l *scaleSQLRecorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	l.mu.Lock()
	l.queries = append(l.queries, sql)
	l.mu.Unlock()
}
func (l *scaleSQLRecorder) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.queries)
}

// TestDataScaleSynthetic runs the phase-02 synthetic scale probe:
//
//	SUI_DATA_SCALE=10000 SUI_TEST_PG_DSN=... go test ./database -run TestDataScaleSynthetic -v -count=1 -timeout 30m
//
// It seeds an old-schema database directly, migrates it, builds the managed
// config and resolves a 50-user page.
func TestDataScaleSynthetic(t *testing.T) {
	rawN := os.Getenv("SUI_DATA_SCALE")
	if rawN == "" {
		t.Skip("SUI_DATA_SCALE is not set")
	}
	n, err := strconv.Atoi(rawN)
	if err != nil || n <= 0 {
		t.Fatalf("invalid SUI_DATA_SCALE=%q", rawN)
	}
	backend := config.DBSQLite
	if os.Getenv("SUI_DB_TYPE") == config.DBPostgres {
		backend = config.DBPostgres
	}
	var dsn string
	if backend == config.DBPostgres {
		dsn = newTestPostgres(t)
	} else {
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		dsn = config.GetDBPath()
	}
	raw := openRawOldDatabase(t, backend, dsn)
	seedStart := time.Now()
	seedSyntheticOld(t, raw, n)
	seedDur := time.Since(seedStart)
	if err := raw.AutoMigrate(&model.ClientEgressBinding{}); err != nil {
		t.Fatal(err)
	}
	preflightStart := time.Now()
	preflightReport, preflightPlans, preflightErr := database.PreflightEgressBindings(raw)
	preflightDur := time.Since(preflightStart)
	if preflightErr != nil || preflightReport == nil || len(preflightPlans) != n {
		t.Fatalf("preflight scale build failed: plans=%d err=%v report=%+v", len(preflightPlans), preflightErr, preflightReport)
	}
	sqlDB, err := raw.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}

	configureBackend(t, backend, dsn)
	upgradeStart := time.Now()
	var peakAlloc uint64
	if backend == config.DBSQLite {
		if err := migration.MigrateDb(); err != nil {
			t.Fatalf("MigrateDb: %v", err)
		}
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("InitDB: %v", err)
		}
	} else {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("InitDB: %v", err)
		}
	}
	upgradeDur := time.Since(upgradeStart)
	defer closeDB(t)
	db := database.GetDB()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	peakAlloc = mem.Alloc

	var bindings, usage, relations int64
	db.Model(&model.ClientEgressBinding{}).Count(&bindings)
	db.Model(&model.ClientUsage{}).Count(&usage)
	db.Model(&model.ClientInbound{}).Count(&relations)
	if bindings != int64(n) {
		t.Fatalf("bindings = %d, want %d", bindings, n)
	}
	if usage != int64(n) {
		t.Fatalf("usage rows = %d, want %d", usage, n)
	}
	wantRelations := int64(n + n/100)
	if relations != wantRelations {
		t.Fatalf("client_inbounds = %d, want %d", relations, wantRelations)
	}

	// Config build with n managed bindings and n simple managed rules.
	configStart := time.Now()
	rawCfg, err := (&service.ConfigService{}).GetConfig("")
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	configDur := time.Since(configStart)
	configBytes := len(*rawCfg)

	// 50-user managed address page: SQL count and timing.
	names := make([]string, 50)
	for i := 0; i < 50; i++ {
		names[i] = fmt.Sprintf("user-%06d", i*7%n+1)
	}
	recorder := &scaleSQLRecorder{}
	oldLogger := db.Logger
	db.Logger = recorder
	addrStart := time.Now()
	addrRes, err := (&service.OutboundAddressService{}).GetOutboundAddresses(names)
	addrDur := time.Since(addrStart)
	sqlCount := recorder.count()
	db.Logger = oldLogger
	if err != nil {
		t.Fatalf("GetOutboundAddresses: %v", err)
	}
	for _, name := range names {
		entry := addrRes.Users[name]
		if entry.Status != service.OutboundAddressStatusOK || entry.Reason != service.OutboundAddressReasonBinding {
			t.Fatalf("address for %s = %+v", name, entry)
		}
	}

	// Import dry-run build (1000 synthetic nodes) exercises validation against
	// the full generated config without writing.
	importStart := time.Now()
	inboundID := uint(1)
	req := &service.ImportRequest{
		Prefix: "SC", InboundIDs: []uint{inboundID}, DefaultProtocol: "socks5", DryRun: true,
		Nodes: make([]service.ImportNodeInput, 0, 1000),
	}
	for i := 0; i < 1000; i++ {
		line := fmt.Sprintf("192.0.2.10:1080:u%d:p%d", i, i)
		req.Nodes = append(req.Nodes, service.ImportNodeInput{Raw: &line})
	}
	impRes, impErr := (&service.ImportService{}).Import(req, "admin", "", "panel.example")
	importDur := time.Since(importStart)
	if impErr != nil || impRes == nil || !impRes.Valid {
		t.Fatalf("dry-run import failed: res=%+v err=%+v", impRes, impErr)
	}
	runtime.ReadMemStats(&mem)
	if mem.Alloc > peakAlloc {
		peakAlloc = mem.Alloc
	}
	t.Logf("SCALE backend=%s n=%d seed=%s preflight=%s upgrade=%s config=%s configBytes=%d addr50=%s addrSQL=%d import1000=%s heapAlloc=%d",
		backend, n, seedDur, preflightDur, upgradeDur, configDur, configBytes, addrDur, sqlCount, importDur, peakAlloc)
	_ = strings.Builder{}
}

func seedSyntheticOld(t *testing.T, db *gorm.DB, n int) {
	t.Helper()
	settings := []model.Setting{
		{Key: "version", Value: config.GetVersion()},
		{Key: "secret", Value: "scale-secret"},
		{Key: "subRemarkPrefix", Value: "true"},
	}
	if err := db.Create(&settings).Error; err != nil {
		t.Fatal(err)
	}
	inbounds := []model.Inbound{
		{Id: 1, Type: "vless", Tag: "in-a", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"panel.example"}`), Options: json.RawMessage(`{"listen_port":443}`)},
		{Id: 2, Type: "trojan", Tag: "in-b", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"panel.example"}`), Options: json.RawMessage(`{"listen_port":8443}`)},
	}
	if err := db.Create(&inbounds).Error; err != nil {
		t.Fatal(err)
	}
	const batch = 1000
	clients := make([]model.Client, 0, batch)
	outbounds := make([]model.Outbound, 0, batch)
	for i := 1; i <= n; i++ {
		inboundsJSON := json.RawMessage(`[1]`)
		if i%100 == 0 {
			inboundsJSON = json.RawMessage(`[2,1]`)
		}
		name := fmt.Sprintf("user-%06d", i)
		clients = append(clients, model.Client{
			Id: uint(i), Name: name, Enable: true,
			Config:   json.RawMessage(`{"vless":{"name":"x","uuid":"00000000-0000-4000-8000-000000000001"},"trojan":{"name":"x","password":"pw"}}`),
			Inbounds: inboundsJSON, Links: json.RawMessage(`[]`),
			Up: int64(i % 1000), Down: int64(i % 5000), TotalUp: int64(i), TotalDown: int64(i * 2), OnlineAt: 1700000000 + int64(i),
		})
		outbounds = append(outbounds, model.Outbound{
			Id: uint(i), Type: "socks", Tag: "out-" + name,
			Options: json.RawMessage(fmt.Sprintf(`{"server":"203.0.%d.%d","server_port":1080}`, (i/250)%250, i%250)),
		})
		if len(clients) == batch || i == n {
			if err := db.CreateInBatches(&clients, batch).Error; err != nil {
				t.Fatalf("seed clients at %d: %v", i, err)
			}
			if err := db.CreateInBatches(&outbounds, batch).Error; err != nil {
				t.Fatalf("seed outbounds at %d: %v", i, err)
			}
			clients = clients[:0]
			outbounds = outbounds[:0]
		}
	}
	// default direct outbound for route.final
	if err := db.Create(&model.Outbound{Id: uint(n + 1), Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}).Error; err != nil {
		t.Fatal(err)
	}
	// Import batches of 1000 items keep the result JSON parser workload linear.
	batches := make([]model.ImportBatch, 0, (n+batch-1)/batch)
	for b := 0; b < (n+batch-1)/batch; b++ {
		var sb strings.Builder
		sb.WriteString(`{"items":[`)
		for i := b*batch + 1; i <= n && i <= (b+1)*batch; i++ {
			if i > b*batch+1 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `{"clientId":%d,"clientName":"user-%06d","outboundTag":"out-user-%06d"}`, i, i, i)
		}
		sb.WriteString(`]}`)
		batches = append(batches, model.ImportBatch{
			Id: uint(b + 1), BatchId: fmt.Sprintf("imp-%04d", b+1), Actor: "admin",
			IdemKey: fmt.Sprintf("idem-%04d", b+1), RequestHash: "h", Count: 0, Status: "applied",
			Request: "{}", Result: sb.String(),
		})
	}
	if err := db.CreateInBatches(&batches, 100).Error; err != nil {
		t.Fatal(err)
	}
	// Stored config: leading sniff/hijack, n exclusive rules, 100 manual rules.
	var cfg strings.Builder
	cfg.WriteString(`{"route":{"final":"direct","rules":[{"action":"sniff"},{"protocol":["dns"],"action":"hijack-dns"}`)
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&cfg, `,{"auth_user":["user-%06d"],"action":"route","outbound":"out-user-%06d"}`, i, i)
	}
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&cfg, `,{"domain_suffix":["manual-%d.example"],"action":"route","outbound":"direct"}`, i)
	}
	cfg.WriteString(`]}}`)
	if err := db.Create(&model.Setting{Key: "config", Value: cfg.String()}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.User{Username: "admin", Password: "admin"}).Error; err != nil {
		t.Fatal(err)
	}
}
