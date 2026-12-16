package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
)

func legacySwitchTCP(t *testing.T, c *core.Core, principal identity.Principal, up, down string) {
	t.Helper()
	legacySwitchTCPWithContext(t, c, identity.WithPrincipal(context.Background(), principal), principal.Name, up, down)
}

func legacySwitchPanelTCP(t *testing.T, c *core.Core, principal identity.Principal, up, down string) {
	t.Helper()
	ctx := identity.WithPrincipal(context.Background(), principal)
	ctx = core.WithTrafficOrigin(ctx, core.TrafficOriginPanel, principal.ClientID)
	legacySwitchTCPWithContext(t, c, ctx, principal.Name, up, down)
}

func legacySwitchTCPWithContext(t *testing.T, c *core.Core, ctx context.Context, name, up, down string) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan error, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer peer.Close()
		_ = peer.SetDeadline(time.Now().Add(3 * time.Second))
		payload := make([]byte, len(up))
		if _, err := io.ReadFull(peer, payload); err != nil {
			done <- err
			return
		}
		if string(payload) != up {
			done <- errors.New("legacy switch fixture upload differs")
			return
		}
		_, err = io.WriteString(peer, down)
		done <- err
	}()
	client, server := crpHTTPRateTCPPair(t)
	defer client.Close()
	defer server.Close()
	_ = client.SetDeadline(time.Now().Add(3 * time.Second))
	closed := make(chan struct{}, 1)
	c.GetInstance().Router().RouteConnectionEx(ctx, server, adapter.InboundContext{
		Inbound: "switch-240", InboundType: "vless", User: name, Source: M.ParseSocksaddr("127.0.0.1:12345"),
		Destination: M.ParseSocksaddr(listener.Addr().String()), Network: "tcp", RouteOutbound: "direct",
	}, func(error) { closed <- struct{}{} })
	if _, err := io.WriteString(client, up); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, len(down))
	if _, err := io.ReadFull(client, payload); err != nil || string(payload) != down {
		t.Fatalf("legacy switch fixture download: %q %v", payload, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	_ = client.Close()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("legacy switch route did not finish")
	}
}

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

		coreInstance, tracker := restoreTrafficCore(t)
		coreInstance.SetClientIdentities(map[string]uint64{client.Name: uint64(client.Id)})
		principal := identity.Principal{ClientID: uint64(client.Id), Name: client.Name}
		legacySwitchPanelTCP(t, coreInstance, principal, "abc", "defg")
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
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "old tracker can still hold traffic") || restarts.Load() != 0 || fencePendingCount() != 1 {
			t.Fatalf("settled tick with running tracker bypassed switch gate: %d %s", status, raw)
		}
		generation, ok, reason = service.DatabaseSwitchFence.CaptureGeneration()
		if !ok {
			t.Fatalf("capture maintenance generation: %s", reason)
		}
		retire := service.BindResetStatsScheduler(db, generation, true, true, 60)
		t.Cleanup(retire)
		maintenance := fenceDoAuth(cookie, srv, http.MethodPost, "/maintenance?enable=true", "", "")
		if maintenance.err != nil || maintenance.status != http.StatusOK || maintenance.msg.Success || !strings.Contains(maintenance.msg.Msg, "recovery-only") || restarts.Load() != 0 || !coreInstance.IsRunning() || coreInstance.GetInstance().SessionTracker() != tracker {
			t.Fatalf("maintenance enable=true was not rejected as recovery-only: %d %s %v", maintenance.status, maintenance.raw, maintenance.err)
		}
		// The maintenance endpoint is recovery-only in this tree. Drive the
		// scheduler retirement and the real default finalizer on this same old
		// DB before retrying the restore.
		legacySwitchPanelTCP(t, coreInstance, principal, "abcde", "fghijk")
		retire()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if retry, err := service.NewDefaultTrafficStop(db, generation, true, 60).StopCore(ctx, &service.ConfigService{}, coreInstance); retry || err != nil {
			t.Fatalf("orderly stop: retry=%t err=%v", retry, err)
		}
		if row := usage(); row.TotalUp != 8 || row.TotalDown != 10 {
			t.Fatalf("final old traffic not committed before restore: %+v", row)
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
