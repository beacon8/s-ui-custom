package service

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
)

// TestClientBatchScaleSynthetic is the gated batch comparison probe:
//
//	SUI_CLIENT_BATCH_SCALE=1000 SUI_TEST_PG_DSN=... \
//	  go test ./service -run TestClientBatchScaleSynthetic -v -count=1 -timeout 30m
//
// It measures 1/100/1,000 explicit target batch patches and prints matched,
// changed, SQL statements, response bytes and elapsed time for both backends.
func TestClientBatchScaleSynthetic(t *testing.T) {
	rawN := os.Getenv("SUI_CLIENT_BATCH_SCALE")
	if rawN == "" {
		t.Skip("SUI_CLIENT_BATCH_SCALE is not set; skipping gated batch scale probe")
	}
	n, err := strconv.Atoi(rawN)
	if err != nil || n < 1000 {
		t.Fatalf("invalid SUI_CLIENT_BATCH_SCALE=%q (need >=1000)", rawN)
	}
	forEachBackend(t, func(t *testing.T) {
		t.Setenv("SUI_DB_ENV_FILE", t.TempDir()+"/absent.env")
		db := clientPageSetup(t)
		clientSelections.mu.Lock()
		clientSelections.byID = map[string]*clientSelectionSnapshot{}
		clientSelections.totalIDs = 0
		clientSelections.mu.Unlock()
		t.Cleanup(InvalidateClientSelections)
		seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		ids := make([]uint, 0, n)
		for start := 0; start < n; start += 500 {
			end := start + 500
			if end > n {
				end = n
			}
			clients := make([]model.Client, 0, end-start)
			for i := start; i < end; i++ {
				clients = append(clients, model.Client{
					Name: fmt.Sprintf("scale-batch-%05d", i+1), Enable: true,
					Config:   json.RawMessage(`{"mixed":{"username":"u","password":"p"}}`),
					UUID:     fmt.Sprintf("44444444-4444-4444-4444-%012d", i+1),
					Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
				})
			}
			if err := db.CreateInBatches(clients, 500).Error; err != nil {
				t.Fatalf("seed batch clients: %v", err)
			}
			usages := make([]model.ClientUsage, 0, len(clients))
			for i := range clients {
				ids = append(ids, clients[i].Id)
				usages = append(usages, model.ClientUsage{ClientId: clients[i].Id})
			}
			if err := db.CreateInBatches(usages, 500).Error; err != nil {
				t.Fatalf("seed batch usage: %v", err)
			}
		}
		rec := &clientPageSQLLogger{}
		previousLogger := db.Logger
		db.Logger = rec
		defer func() { db.Logger = previousLogger }()
		for _, size := range []int{1, 100, 1000} {
			target := append([]uint(nil), ids[:size]...)
			rawBody, _ := json.Marshal(map[string]any{
				"target": map[string]any{"ids": target},
				"action": "patch",
				"params": map[string]any{"maxConns": size, "upMbps": 11},
			})
			rec.reset()
			start := time.Now()
			res, ce := svc.ClientBatch(rawBody, "admin", fmt.Sprintf("scale-batch-%d", size))
			elapsed := time.Since(start)
			if ce != nil {
				t.Fatalf("batch size %d: %+v", size, ce)
			}
			respBytes, _ := json.Marshal(res)
			t.Logf("batch-scale=%d backend=%s target=%d matched=%d changed=%d sql=%d bytes=%d elapsed=%s",
				n, db.Dialector.Name(), size, res.Matched, res.Changed, rec.count(), len(respBytes), elapsed)
		}
		// 50-row page percentile sample after batches.
		var samples []time.Duration
		for round := 0; round < 20; round++ {
			start := time.Now()
			if _, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Sort: "name", Order: "asc"}); ce != nil {
				t.Fatalf("page sample: %+v", ce)
			}
			samples = append(samples, time.Since(start))
		}
		sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
		t.Logf("page50 backend=%s p50=%s p95=%s p99=%s", db.Dialector.Name(), clientQuantile(samples, 0.5), clientQuantile(samples, 0.95), clientQuantile(samples, 0.99))
	})
}
