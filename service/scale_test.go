package service

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

// TestScaleSeedAndQueries seeds synthetic clients and outbounds in an isolated
// database (SQLite or PostgreSQL, chosen by SUI_DB_TYPE/SUI_DB_DSN) and times
// the hot lookups. It only runs when SUI_SCALE_CLIENTS is set, e.g. 50000 or
// 100000, and refuses to write into a database that already has clients.
//
//	SUI_DB_TYPE=postgres SUI_DB_DSN=postgres://.../sui_scale \
//	  SUI_SCALE_CLIENTS=50000 go test ./service -run TestScaleSeedAndQueries -v -count=1 -timeout 30m
func TestScaleSeedAndQueries(t *testing.T) {
	raw := os.Getenv("SUI_SCALE_CLIENTS")
	if raw == "" {
		t.Skip("SUI_SCALE_CLIENTS is not set; skipping scale test")
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		t.Fatalf("SUI_SCALE_CLIENTS=%q: want a positive integer", raw)
	}

	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	defer closeTestDB(t)
	db := database.GetDB()

	var existing int64
	if err := db.Model(&model.Client{}).Count(&existing).Error; err != nil {
		t.Fatal(err)
	}
	if existing != 0 {
		t.Fatalf("scale test needs an empty isolated database, found %d clients", existing)
	}

	const batchSize = 500
	seedStart := time.Now()
	inbound := &model.Inbound{
		Type: "trojan", Tag: "scale-in", Enable: true,
		Addrs:   json.RawMessage(`["0.0.0.0"]`),
		OutJson: json.RawMessage(`{}`),
		Options: json.RawMessage(`{}`),
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	inboundsJSON := json.RawMessage(fmt.Sprintf(`[%d]`, inbound.Id))

	clients := make([]model.Client, 0, batchSize)
	for i := 1; i <= n; i++ {
		clients = append(clients, model.Client{
			Name:     fmt.Sprintf("user-%06d", i),
			Enable:   true,
			Config:   json.RawMessage(`{"trojan":{"password":"pw"}}`),
			Inbounds: inboundsJSON,
			Links:    json.RawMessage(`[]`),
		})
		if len(clients) == batchSize || i == n {
			if err := db.CreateInBatches(clients, batchSize).Error; err != nil {
				t.Fatalf("seeding clients at %d: %v", i, err)
			}
			clients = clients[:0]
		}
	}
	seedClients := time.Since(seedStart)

	seedStart = time.Now()
	relations := make([]model.ClientInbound, 0, batchSize)
	for i := 1; i <= n; i++ {
		relations = append(relations, model.ClientInbound{ClientId: uint(i), InboundId: inbound.Id, Position: 0})
		if len(relations) == batchSize || i == n {
			if err := db.CreateInBatches(relations, batchSize).Error; err != nil {
				t.Fatalf("seeding client_inbounds at %d: %v", i, err)
			}
			relations = relations[:0]
		}
	}
	seedRelations := time.Since(seedStart)
	_ = seedRelations

	seedStart = time.Now()
	outbounds := make([]model.Outbound, 0, batchSize)
	for i := 1; i <= n; i++ {
		outbounds = append(outbounds, model.Outbound{
			Type: "socks", Tag: fmt.Sprintf("out-%06d", i), Options: json.RawMessage(`{}`),
		})
		if len(outbounds) == batchSize || i == n {
			if err := db.CreateInBatches(outbounds, batchSize).Error; err != nil {
				t.Fatalf("seeding outbounds at %d: %v", i, err)
			}
			outbounds = outbounds[:0]
		}
	}
	seedOutbounds := time.Since(seedStart)

	probeID := uint(n / 2)
	var probe model.Client
	lookupStart := time.Now()
	if err := db.First(&probe, probeID).Error; err != nil {
		t.Fatalf("lookup by id: %v", err)
	}
	idLookup := time.Since(lookupStart)

	probeName := fmt.Sprintf("user-%06d", n/2)
	lookupStart = time.Now()
	if err := db.Where("name = ?", probeName).First(&probe).Error; err != nil {
		t.Fatalf("lookup by name: %v", err)
	}
	nameLookup := time.Since(lookupStart)

	lookupStart = time.Now()
	ids, err := clientIDsByInbound(db, inbound.Id)
	if err != nil {
		t.Fatalf("clientIDsByInbound: %v", err)
	}
	inboundIDsLookup := time.Since(lookupStart)
	if len(ids) != n {
		t.Fatalf("clientIDsByInbound = %d ids, want %d", len(ids), n)
	}

	lookupStart = time.Now()
	names, err := clientNamesByInbound(db, inbound.Id, true)
	if err != nil {
		t.Fatalf("clientNamesByInbound: %v", err)
	}
	inboundNamesLookup := time.Since(lookupStart)
	if len(names) != n {
		t.Fatalf("clientNamesByInbound = %d names, want %d", len(names), n)
	}

	batchCount := n / 10
	writeStart := time.Now()
	for i := 0; i < batchCount; i += 1000 {
		end := i + 1000
		if end > batchCount {
			end = batchCount
		}
		rows := make([]model.Stats, 0, end-i)
		for j := i; j < end; j++ {
			rows = append(rows, model.Stats{
				Resource: "user", Tag: fmt.Sprintf("user-%06d", j+1), Direction: true, Traffic: 1,
			})
		}
		if err := upsertStats(db, rows, 60); err != nil {
			t.Fatalf("batch stats write: %v", err)
		}
	}
	batchWrite := time.Since(writeStart)

	// Repeated startup: close the pool and run InitDB again against the seeded data.
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	restartStart := time.Now()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	restart := time.Since(restartStart)

	db = database.GetDB()
	var clientCount, outboundCount, statsCount int64
	db.Model(&model.Client{}).Count(&clientCount)
	db.Model(&model.Outbound{}).Count(&outboundCount)
	db.Model(&model.Stats{}).Count(&statsCount)
	// InitDB adds the default "direct" outbound alongside the n synthetic ones.
	if clientCount != int64(n) || outboundCount != int64(n+1) || statsCount != int64(batchCount) {
		t.Fatalf("row counts after restart: clients=%d outbounds=%d stats=%d, want %d/%d/%d",
			clientCount, outboundCount, statsCount, n, n+1, batchCount)
	}

	t.Logf("backend=%s platform=%s/%s cpus=%d clients=%d",
		db.Dialector.Name(), runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), n)
	t.Logf("rows: clients=%d outbounds=%d inbounds=1 stats=%d", clientCount, outboundCount, statsCount)
	t.Logf("seed: clients=%s outbounds=%s", seedClients.Round(time.Millisecond), seedOutbounds.Round(time.Millisecond))
	t.Logf("lookups: by_id=%s by_name=%s inbound_member_ids(%d)=%s inbound_member_names(%d)=%s",
		idLookup.Round(time.Microsecond), nameLookup.Round(time.Microsecond),
		len(ids), inboundIDsLookup.Round(time.Millisecond),
		len(names), inboundNamesLookup.Round(time.Millisecond))
	t.Logf("batch write: %d stats rows via upserts=%s", batchCount, batchWrite.Round(time.Millisecond))
	t.Logf("repeated startup (close + InitDB): %s", restart.Round(time.Millisecond))
}
