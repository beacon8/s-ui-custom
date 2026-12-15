package service

import (
	"encoding/json"

	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
)

func clientQuantile(sorted []time.Duration, q float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * q)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// TestClientPageScaleSynthetic is the gated 03/04 page/plan probe:
//
//	SUI_CLIENT_PAGE_SCALE=10000 SUI_TEST_PG_DSN=... \
//	  go test ./service -run TestClientPageScaleSynthetic -v -count=1 -timeout 30m
//
// It seeds synthetic clients, outbounds, bindings, memberships and usage,
// samples 50-row pages with managed exits, prints SQL counts/bytes/percentiles
// and the query plans for overview and sort paths. The full 50k/100k matrix
// stays a separate gated run.
func TestClientPageScaleSynthetic(t *testing.T) {
	rawN := os.Getenv("SUI_CLIENT_PAGE_SCALE")
	if rawN == "" {
		t.Skip("SUI_CLIENT_PAGE_SCALE is not set; skipping gated client page scale probe")
	}
	n, err := strconv.Atoi(rawN)
	if err != nil || n <= 0 {
		t.Fatalf("invalid SUI_CLIENT_PAGE_SCALE=%q", rawN)
	}
	forEachBackend(t, func(t *testing.T) {
		t.Setenv("SUI_DB_ENV_FILE", t.TempDir()+"/absent.env")
		db := clientPageSetup(t)
		seedStart := time.Now()
		inbound := &model.Inbound{Type: "mixed", Tag: "scale-in", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":1080}`)}
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("key = ?", "config").Delete(&model.Setting{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Setting{Key: "config", Value: `{"route":{"final":"direct","rules":[{"action":"sniff"}]}}`}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("tag = ?", "direct").FirstOrCreate(&model.Outbound{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}).Error; err != nil {
			t.Fatal(err)
		}
		const batchSize = 500
		now := time.Now().Unix()
		for start := 0; start < n; start += batchSize {
			end := start + batchSize
			if end > n {
				end = n
			}
			clients := make([]model.Client, 0, end-start)
			outbounds := make([]model.Outbound, 0, end-start)
			for i := start; i < end; i++ {
				name := fmt.Sprintf("user-%06d", i+1)
				clients = append(clients, model.Client{
					Name: name, Enable: i%7 != 0, Group: fmt.Sprintf("g-%02d", i%10),
					Desc: fmt.Sprintf("desc-%d", i%50), Remark: fmt.Sprintf("rmk-%d", i%25),
					Volume: int64(1000 + i%1000), Expiry: now + int64((i%30+1)*86400),
					Config:   json.RawMessage(`{"mixed":{"username":"scale","password":"pw"}}`),
					UUID:     fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1),
					Inbounds: json.RawMessage(fmt.Sprintf(`[%d]`, inbound.Id)),
					Links:    json.RawMessage(`[]`),
				})
				tag := fmt.Sprintf("out-%06d", i+1)
				outbounds = append(outbounds, model.Outbound{
					Type: "socks", Tag: tag,
					Options: json.RawMessage(fmt.Sprintf(`{"server":"198.51.%d.%d","server_port":%d}`, (i/250)%256, i%250+1, 10000+i%50000)),
				})
			}
			if err := db.CreateInBatches(clients, batchSize).Error; err != nil {
				t.Fatalf("seed clients: %v", err)
			}
			if err := db.CreateInBatches(outbounds, batchSize).Error; err != nil {
				t.Fatalf("seed outbounds: %v", err)
			}
			rels := make([]model.ClientInbound, 0, len(clients))
			usages := make([]model.ClientUsage, 0, len(clients))
			bindings := make([]model.ClientEgressBinding, 0, len(clients))
			for i := range clients {
				rels = append(rels, model.ClientInbound{ClientId: clients[i].Id, InboundId: inbound.Id, Position: 0})
				base := int64((i + 1) * 10)
				usages = append(usages, model.ClientUsage{
					ClientId: clients[i].Id,
					TotalUp:  base + int64(i%500), TotalDown: base + int64((i*3)%700),
					BaseUp: base, BaseDown: base, OnlineAt: now - int64(i%3600),
				})
				bindings = append(bindings, model.ClientEgressBinding{ClientId: clients[i].Id, OutboundId: outbounds[i].Id, CreatedAt: now})
			}
			if err := db.CreateInBatches(rels, batchSize).Error; err != nil {
				t.Fatalf("seed relations: %v", err)
			}
			if err := db.CreateInBatches(usages, batchSize).Error; err != nil {
				t.Fatalf("seed usage: %v", err)
			}
			if err := db.CreateInBatches(bindings, batchSize).Error; err != nil {
				t.Fatalf("seed bindings: %v", err)
			}
		}
		seedDur := time.Since(seedStart)

		rec := &clientPageSQLLogger{}
		previousLogger := db.Logger
		db.Logger = rec
		defer func() { db.Logger = previousLogger }()
		svc := &ClientResourceService{}
		cases := []struct {
			name string
			req  ClientPageRequest
		}{
			{"first-id", ClientPageRequest{Limit: 50}},
			{"mid-name", ClientPageRequest{Limit: 50, Page: n/100 + 1, Sort: "name", Order: "asc"}},
			{"last-volume", ClientPageRequest{Limit: 50, Sort: "volume", Order: "desc", Page: (n + 49) / 50}},
			{"onlineAt-desc", ClientPageRequest{Limit: 50, Sort: "onlineAt", Order: "desc"}},
			{"address-asc", ClientPageRequest{Limit: 50, Sort: "address", Order: "asc"}},
			{"filter-q", ClientPageRequest{Limit: 50, Filter: ClientPageFilter{Q: "desc-1"}}},
		}
		var all []time.Duration
		for _, tc := range cases {
			// warmup one request
			if _, ce := svc.ClientPage(tc.req); ce != nil {
				t.Fatalf("warmup %s: %+v", tc.name, ce)
			}
			var samples []time.Duration
			var bytes int
			var sqlCount int
			for round := 0; round < 20; round++ {
				rec.reset()
				start := time.Now()
				page, ce := svc.ClientPage(tc.req)
				elapsed := time.Since(start)
				if ce != nil {
					t.Fatalf("%s: %+v", tc.name, ce)
				}
				raw, _ := json.Marshal(page)
				bytes = len(raw)
				sqlCount = rec.count()
				samples = append(samples, elapsed)
				all = append(all, elapsed)
			}
			sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
			t.Logf("scale=%d backend=%s case=%s n=%d seed=%s p50=%s p95=%s p99=%s sql=%d bytes=%d",
				n, db.Dialector.Name(), tc.name, len(samples), seedDur,
				clientQuantile(samples, 0.50), clientQuantile(samples, 0.95), clientQuantile(samples, 0.99),
				sqlCount, bytes)
		}
		sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
		t.Logf("scale=%d backend=%s all-samples=%d p50=%s p95=%s p99=%s",
			n, db.Dialector.Name(), len(all), clientQuantile(all, 0.50), clientQuantile(all, 0.95), clientQuantile(all, 0.99))

		// Record plans for the overview aggregate and the volume/address sort.
		nowMs := time.Now().UnixMilli()
		planQueries := []struct {
			name string
			sql  string
			args []any
		}{
			{"overview-counts", `SELECT COALESCE(SUM(CASE WHEN clients.expiry > 0 AND clients.expiry <= ? THEN 1 ELSE 0 END), 0) AS expired FROM clients`, []any{nowMs / 1000}},
			{"volume-sort", `SELECT clients.id, (` + clientPageUsageExpr + `) AS sort_key FROM clients LEFT JOIN client_usage cu ON cu.client_id = clients.id ORDER BY ` + clientPageUsageExpr + ` DESC, clients.id ASC LIMIT 51`, nil},
		}
		for _, q := range planQueries {
			prefix := "EXPLAIN QUERY PLAN "
			if db.Dialector.Name() == "postgres" {
				prefix = "EXPLAIN "
			}
			var rows []map[string]any
			if err := db.Raw(prefix+q.sql, q.args...).Scan(&rows).Error; err != nil {
				t.Fatalf("plan %s: %v", q.name, err)
			}
			raw, _ := json.Marshal(rows)
			t.Logf("plan backend=%s case=%s %s", db.Dialector.Name(), q.name, strings.TrimSpace(string(raw)))
		}
	})
}
