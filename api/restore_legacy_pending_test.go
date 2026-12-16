package api

import (
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func TestDatabaseSwitchRejectsLegacyPending(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		var restarts atomic.Int32
		fenceSwapRestart(t, func() error {
			restarts.Add(1)
			return nil
		})
		srv, token, _ := clientResourceServer(t)
		cookie, tokenAuth := fenceAuthPair(srv, loginClientResource(t, srv), token)
		db := database.GetDB()
		client := model.Client{Name: "restore-replacement", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(&client).Error; err != nil {
			t.Fatal(err)
		}
		backup := buildCurrentBackupForConfirmTest(t)
		var rawSnapshot []byte
		sqlite := db.Dialector.Name() == "sqlite"
		if sqlite {
			rawSnapshot = fenceSQLiteSnapshot(t)
		}
		client.Name = "live-traffic-owner"
		if err := db.Model(&client).Update("name", client.Name).Error; err != nil {
			t.Fatal(err)
		}

		_, tracker := restoreTrafficCore(t)
		principal := &identity.Principal{ClientID: uint64(client.Id), Name: client.Name}
		conn := crpSessionHTTPOpen(t, tracker, uint64(client.Id), client.Name, "127.0.0.1:40000", principal, "")
		crpHTTPRateExchangeTraffic(t, conn.client, conn.tracked, 3, 4)
		conn.close()
		runStats := func() error {
			t.Helper()
			generation, ok, reason := service.DatabaseSwitchFence.CaptureGeneration()
			if !ok {
				t.Fatalf("capture stats generation: %s", reason)
			}
			if ok, reason := service.DatabaseSwitchFence.TryEnterNormalForGeneration(generation); !ok {
				t.Fatalf("enter stats generation: %s", reason)
			}
			defer service.DatabaseSwitchFence.EndNormal()
			return (&service.StatsService{}).SaveStats(true, 60)
		}
		exec := func(query string) {
			t.Helper()
			if err := db.Exec(query).Error; err != nil {
				t.Fatal(err)
			}
		}
		const denied = "legacy switch fixture rejects usage write"
		if sqlite {
			exec(`CREATE TRIGGER reject_switch_usage BEFORE INSERT ON client_usage BEGIN SELECT RAISE(ABORT, '` + denied + `'); END`)
		} else {
			exec(`CREATE FUNCTION reject_switch_usage() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION '` + denied + `'; END; $$`)
			exec(`CREATE TRIGGER reject_switch_usage BEFORE INSERT ON client_usage FOR EACH ROW EXECUTE FUNCTION reject_switch_usage()`)
		}
		if err := runStats(); err == nil || !strings.Contains(err.Error(), denied) {
			t.Fatalf("expected real usage write rollback, got %v", err)
		}
		if sqlite {
			exec(`DROP TRIGGER reject_switch_usage`)
		} else {
			exec(`DROP TRIGGER reject_switch_usage ON client_usage`)
			exec(`DROP FUNCTION reject_switch_usage()`)
		}

		usage := func() model.ClientUsage {
			t.Helper()
			var row model.ClientUsage
			if err := db.Where("client_id = ?", client.Id).Find(&row).Error; err != nil {
				t.Fatal(err)
			}
			return row
		}
		if row := usage(); row.TotalUp != 0 || row.TotalDown != 0 {
			t.Fatalf("failed usage transaction changed totals: %+v", row)
		}
		preview := fencePreview(t, srv, cookie, "legacy-pending.suibak", backup)
		status, msg, raw := fenceConfirm(t, srv, cookie, preview.uploadID)
		if status == http.StatusOK && msg.Success {
			// Prove the original failure through a real restore, then a zero-traffic
			// tick admitted in the generation established by that restore.
			var replaced model.Client
			if err := db.First(&replaced, client.Id).Error; err != nil {
				t.Fatal(err)
			}
			if err := runStats(); err != nil {
				t.Fatal(err)
			}
			row := usage()
			t.Fatalf("restore admitted pending; zero-traffic tick wrote %d/%d to %q at reused ID %d", row.TotalUp, row.TotalDown, replaced.Name, replaced.Id)
		}
		const blocked = "traffic settlement is pending; retry the database switch after settlement succeeds"
		if status != http.StatusOK || strings.TrimPrefix(msg.Msg, ": ") != blocked {
			t.Fatalf("restore with legacy pending: status=%d body=%s", status, raw)
		}
		if sqlite {
			var imports atomic.Int32
			previousImport := importDatabaseFile
			importDatabaseFile = func(multipart.File) error {
				imports.Add(1)
				return errors.New("pending import reached database replacement")
			}
			t.Cleanup(func() { importDatabaseFile = previousImport })
			status, msg, raw = fenceUpload(t, srv, tokenAuth, "/importdb", "db", "legacy-pending.db", rawSnapshot)
			if status != http.StatusOK || msg.Success || strings.TrimPrefix(msg.Msg, ": ") != blocked || imports.Load() != 0 {
				t.Fatalf("raw import with legacy pending: status=%d calls=%d body=%s", status, imports.Load(), raw)
			}
		}
		generation, ok, reason := service.DatabaseSwitchFence.CaptureGeneration()
		if !ok || generation != 0 || restarts.Load() != 0 || fencePendingCount() != 1 {
			t.Fatalf("blocked switch changed state: generation=%d reason=%q restarts=%d previews=%d", generation, reason, restarts.Load(), fencePendingCount())
		}
		if _, err := os.Stat(preview.path); err != nil {
			t.Fatalf("blocked switch lost approved upload: %v", err)
		}
		if err := runStats(); err != nil {
			t.Fatalf("confirmed rollback could not retry on original target: %v", err)
		}
		var owner model.Client
		if err := db.First(&owner, client.Id).Error; err != nil {
			t.Fatal(err)
		}
		if row := usage(); owner.Name != client.Name || row.TotalUp != 3 || row.TotalDown != 4 {
			t.Fatalf("retry wrote the wrong owner or amount: owner=%q usage=%+v", owner.Name, row)
		}
		status, msg, raw = fenceConfirm(t, srv, cookie, preview.uploadID)
		if status != http.StatusOK || !msg.Success || restarts.Load() != 1 {
			t.Fatalf("restore after successful settlement: status=%d restarts=%d body=%s", status, restarts.Load(), raw)
		}
		if err := db.First(&owner, client.Id).Error; err != nil || owner.Name != "restore-replacement" {
			t.Fatalf("clean restore retained old owner: owner=%q err=%v", owner.Name, err)
		}
		if err := runStats(); err != nil {
			t.Fatal(err)
		}
		if row := usage(); row.TotalUp != 0 || row.TotalDown != 0 {
			t.Fatalf("after switch, zero-traffic tick credited replacement: %+v", row)
		}
	})
}
