package service

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database/model"
)

func TestOutboundBatchStoredReferencesBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		batch := &OutboundBatchService{}
		save := func(object, action string, raw json.RawMessage) {
			t.Helper()
			if _, err := (&ConfigService{}).Save(object, action, raw, "", "admin", "panel.example"); err != nil {
				t.Fatalf("legacy %s %s: %v", object, action, err)
			}
		}
		assertRejected := func(req *OutboundBatchRequest, key string, index int, code string) {
			t.Helper()
			before := outboundBatchSnapshot(t, db)
			dry := *req
			dry.DryRun = true
			res, err := batch.CreateBatch(&dry, "admin", key)
			if err != nil || res == nil || res.Valid || res.Saved || !outboundBatchIssueCodeAt(res.Issues, index, code) {
				t.Fatalf("dry run should reject %s at %d: res=%+v err=%+v", code, index, res, err)
			}
			requireOutboundBatchUnchanged(t, before, outboundBatchSnapshot(t, db), "dry run")
			res, err = batch.CreateBatch(req, "admin", key)
			if res != nil || err == nil || err.Code != "VALIDATION_FAILED" || err.Saved || !outboundBatchIssueCodeAt(err.Issues, index, code) {
				t.Fatalf("confirm should reject %s at %d: res=%+v err=%+v", code, index, res, err)
			}
			encoded, _ := json.Marshal(err)
			if strings.Contains(string(encoded), "graph-private") || strings.Contains(string(encoded), "127.0.0.1") {
				t.Fatalf("leaked outbound data: %s", encoded)
			}
			requireOutboundBatchUnchanged(t, before, outboundBatchSnapshot(t, db), "confirm")
		}

		t.Run("legacy edit closes cycle after successful preflight", func(t *testing.T) {
			save("outbounds", "new", outboundBatchSelector("graph-private-selector", []string{"direct"}, ""))
			save("outbounds", "new", outboundBatchGroup("graph-private-urltest", []string{"graph-private-selector"}, ""))
			req := outboundBatchReq(outboundBatchSocks("graph-private-peer", "graph-private-password"),
				outboundBatchSocksDetour("graph-private-new", "graph-private-urltest", "graph-private-password"))
			dry := *req
			dry.DryRun = true
			if res, err := batch.CreateBatch(&dry, "admin", "between-preview-and-confirm"); err != nil || res == nil || !res.Valid {
				t.Fatalf("initial preflight: res=%+v err=%+v", res, err)
			}
			var selector model.Outbound
			if err := db.Where("tag = ?", "graph-private-selector").First(&selector).Error; err != nil {
				t.Fatal(err)
			}
			save("outbounds", "edit", json.RawMessage(fmt.Sprintf(`{"id":%d,"type":"selector","tag":"graph-private-selector","outbounds":["graph-private-new"]}`, selector.Id)))
			assertRejected(req, "between-preview-and-confirm", 1, "OUTBOUND_REFERENCE_CYCLE")
		})

		t.Run("stored endpoint detour", func(t *testing.T) {
			save("endpoints", "new", json.RawMessage(`{"type":"wireguard","tag":"graph-private-endpoint","detour":"graph-private-return","address":["10.66.0.2/32"],"private_key":"yAnz5TF+lXXJte14tji3zlMNq+hd2rYUIgJBgB3fBmk="}`))
			assertRejected(outboundBatchReq(outboundBatchSelector("graph-private-return", []string{"graph-private-endpoint"}, "")), "endpoint-detour", 0, "OUTBOUND_REFERENCE_CYCLE")
		})

		t.Run("bounded distinct tags, edges and frontier depth", func(t *testing.T) {
			refs := make([]string, outboundBatchGraphMaxTags+1)
			for i := range refs {
				refs[i] = fmt.Sprintf("graph-private-wide-%04d", i)
			}
			assertRejected(outboundBatchReq(outboundBatchSelector("graph-private-wide", refs, "")), "graph-width", -1, "OUTBOUND_REFERENCE_GRAPH_LIMIT")
			edges := make([]string, outboundBatchGraphMaxEdges+1)
			for i := range edges {
				edges[i] = "direct"
			}
			assertRejected(outboundBatchReq(outboundBatchSelector("graph-private-fanout", edges, "")), "graph-edges", -1, "OUTBOUND_REFERENCE_GRAPH_LIMIT")
			var stored []model.Outbound
			for i := 0; i <= outboundBatchGraphMaxRounds; i++ {
				stored = append(stored, model.Outbound{Type: "selector", Tag: fmt.Sprintf("graph-private-depth-%02d", i),
					Options: json.RawMessage(fmt.Sprintf(`{"outbounds":["graph-private-depth-%02d"]}`, i+1))})
			}
			if err := db.Create(&stored).Error; err != nil {
				t.Fatal(err)
			}
			assertRejected(outboundBatchReq(outboundBatchSelector("graph-private-deep", []string{"graph-private-depth-00"}, "")), "graph-depth", -1, "OUTBOUND_REFERENCE_GRAPH_LIMIT")
		})

		t.Run("legal forward references and replay", func(t *testing.T) {
			save("outbounds", "new", outboundBatchSelector("graph-private-existing", []string{"direct"}, ""))
			req := outboundBatchReq(outboundBatchSelector("graph-private-forward", []string{"graph-private-later"}, ""),
				outboundBatchSelector("graph-private-later", []string{"graph-private-existing"}, ""))
			res, err := batch.CreateBatch(req, "admin", "graph-forward")
			if err != nil || res == nil || !res.Saved {
				t.Fatalf("legal batch: res=%+v err=%+v", res, err)
			}
			var rows []model.Outbound
			if err := db.Where("tag IN ?", []string{"direct", "graph-private-existing", "graph-private-forward", "graph-private-later"}).Order("id ASC").Find(&rows).Error; err != nil {
				t.Fatal(err)
			}
			configuration, marshalErr := json.Marshal(map[string]any{"outbounds": rows})
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			instance := core.NewCore()
			if err := instance.Start(configuration); err != nil {
				t.Fatalf("legal forward references cannot cold start: %v", err)
			}
			instance.Stop()
			for _, row := range rows {
				if row.Tag == "graph-private-existing" {
					save("outbounds", "edit", json.RawMessage(fmt.Sprintf(`{"id":%d,"type":"selector","tag":"graph-private-existing","outbounds":["graph-private-forward"]}`, row.Id)))
				}
			}
			before := outboundBatchSnapshot(t, db)
			replay, err := batch.CreateBatch(req, "admin", "graph-forward")
			if err != nil || replay == nil || !replay.Replayed || replay.BatchID != res.BatchID || replay.Core.ApplyVersion != res.Core.ApplyVersion {
				t.Fatalf("stored result no longer replays: res=%+v err=%+v", replay, err)
			}
			requireOutboundBatchUnchanged(t, before, outboundBatchSnapshot(t, db), "replay")
		})
	})
}

func TestOutboundBatchStoredReferenceRevalidatesUnderTagLockPG(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if os.Getenv("SUI_DB_TYPE") != config.DBPostgres {
			t.Skip("PostgreSQL advisory-lock observation")
		}
		db := clientPageSetup(t)
		const oldTag = "graph-pg-existing"
		const newTag = "graph-pg-new"
		if res := outboundTagConfigSave("outbounds", "new", outboundBatchSelector(oldTag, []string{"direct"}, "")); !res.ok {
			t.Fatalf("legacy setup: %s", res)
		}
		var old model.Outbound
		if err := db.Where("tag = ?", oldTag).First(&old).Error; err != nil {
			t.Fatal(err)
		}
		req := outboundBatchReq(outboundBatchSocksDetour(newTag, oldTag, "graph-synthetic"))
		edit := json.RawMessage(fmt.Sprintf(`{"id":%d,"type":"selector","tag":%q,"outbounds":[%q]}`, old.Id, oldTag, newTag))
		before := outboundTagSnapshot(t, db)
		legacy, confirm := runOutboundTagBarrierPG(t, db, "outbounds", "update",
			func() outboundTagResult { return outboundTagConfigSave("outbounds", "edit", edit) },
			func() outboundTagResult { return outboundTagBatchCall(req, "graph-pg-key") })
		if !legacy.ok || confirm.ok || confirm.code != "VALIDATION_FAILED" || confirm.issues[0] != "OUTBOUND_REFERENCE_CYCLE" {
			t.Fatalf("expected the waiting batch to recheck committed references: edit=%s confirm=%s", legacy, confirm)
		}
		requireOutboundTagDelta(t, before, outboundTagSnapshot(t, db), map[string]int64{"changes": 1, "version": 1}, "only legacy edit committed")
	})
}

func TestOutboundBatchStoredReferenceQueryFrontiersBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		var tags []string
		var rows []model.Outbound
		for i := 0; i <= dataQueryChunk; i++ {
			tag := fmt.Sprintf("graph-frontier-%04d", i)
			tags = append(tags, tag)
			rows = append(rows, model.Outbound{Type: "selector", Tag: tag, Options: json.RawMessage(`{"outbounds":["graph-shared-tail"]}`)})
		}
		rows = append(rows, model.Outbound{Type: "direct", Tag: "graph-shared-tail", Options: json.RawMessage(`{}`)})
		if err := db.CreateInBatches(&rows, dataQueryChunk).Error; err != nil {
			t.Fatal(err)
		}
		rec := &clientPageSQLLogger{}
		original := db.Logger
		db.Logger = rec
		defer func() { db.Logger = original }()
		assertQueries := func(mode string) {
			t.Helper()
			graphReads := 0
			for _, sql := range strings.Split(rec.all(), "\n") {
				query := strings.NewReplacer(`"`, "", "`", "").Replace(strings.ToLower(sql))
				if strings.HasPrefix(query, "select ") && strings.Contains(query, " from outbounds") && !strings.Contains(query, " where ") && !strings.Contains(query, " limit ") {
					t.Fatalf("full outbound read in %s: %s", mode, query)
				}
				if strings.Contains(query, "select tag,type,options from outbounds") {
					if !strings.Contains(query, "where tag in (") {
						t.Fatalf("unbounded graph SQL in %s: %s", mode, query)
					}
					graphReads++
				}
			}
			if graphReads != 3 {
				t.Fatalf("%s %s graph queries = %d, want two frontier chunks plus one shared tail", db.Dialector.Name(), mode, graphReads)
			}
			t.Logf("%s %s graph SQL=%d total SQL=%d", db.Dialector.Name(), mode, graphReads, rec.count())
		}
		req := outboundBatchReq(outboundBatchSelector("graph-frontier-root", tags, ""),
			outboundBatchSelector("graph-frontier-second-root", tags, ""))
		req.DryRun = true
		res, err := (&OutboundBatchService{}).CreateBatch(req, "admin", "graph-frontier")
		if err != nil || res == nil || !res.Valid {
			t.Fatalf("frontier preflight: res=%+v err=%+v", res, err)
		}
		assertQueries("preview")
		rec.reset()
		req.DryRun = false
		res, err = (&OutboundBatchService{}).CreateBatch(req, "admin", "graph-frontier")
		if err != nil || res == nil || !res.Saved {
			t.Fatalf("frontier confirm: res=%+v err=%+v", res, err)
		}
		assertQueries("confirm")
	})
}
