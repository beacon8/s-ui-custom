package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
	singvless "github.com/sagernet/sing-vmess/vless"
	singlogger "github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
)

func TestDefaultTCPRestartTail232(t *testing.T) {
	const name, uuid, inboundTag = "client-225", "44444444-4444-4444-8444-444444444444", "vless-225"
	const volume = int64(100)
	for _, tc := range []struct {
		name          string
		cutBeforeStop bool
		wantAfterStop int64
	}{
		{"last_tick_only", false, 13},
		{"sample_before_stop", true, 13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SUI_DB_TYPE", "sqlite")
			t.Setenv("SUI_DB_DSN", "")
			service.DatabaseSwitchFence.ResetForTest()
			t.Cleanup(service.DatabaseSwitchFence.ResetForTest)
			webPort, subPort := appTrafficSeedSettings(t)
			inPort := appCronFreePort(t)
			for inPort == webPort || inPort == subPort {
				inPort = appCronFreePort(t)
			}
			appCronUpdateSetting(t, "config", `{"log":{"level":"warn"},"route":{"final":"direct"}}`)
			appCronUpdateSetting(t, "trafficAge", "1")
			appCronUpdateSetting(t, "maintenance", "false")
			db := database.GetDB()
			if err := db.Where("tag <> ?", "direct").Delete(&model.Outbound{}).Error; err != nil {
				t.Fatal(err)
			}
			var outbounds []model.Outbound
			if err := db.Find(&outbounds).Error; err != nil || len(outbounds) != 1 || outbounds[0].Type != "direct" || outbounds[0].Tag != "direct" || string(outbounds[0].Options) != "{}" {
				t.Fatalf("fixture must have one unconfigured direct outbound: count=%d err=%v", len(outbounds), err)
			}
			in := model.Inbound{Type: "vless", Tag: inboundTag, Enable: true,
				Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`),
				Options: json.RawMessage(fmt.Sprintf(`{"listen":"127.0.0.1","listen_port":%d}`, inPort))}
			if err := db.Create(&in).Error; err != nil {
				t.Fatal(err)
			}
			client := model.Client{Name: name, UUID: uuid, Enable: true, Volume: volume,
				Config:   json.RawMessage(fmt.Sprintf(`{"vless":{"name":%q,"uuid":%q}}`, name, uuid)),
				Inbounds: json.RawMessage(fmt.Sprintf(`[%d]`, in.Id)), Links: json.RawMessage(`[]`)}
			if err := db.Create(&client).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: in.Id}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&model.ClientUsage{ClientId: client.Id}).Error; err != nil {
				t.Fatal(err)
			}

			echo := tail225Echo(t)
			a := appTrafficInit(t)
			t.Cleanup(appCronCloseDB)
			rendered, err := a.configService.GetConfig("")
			if err != nil || rendered == nil || !bytes.Contains(*rendered, []byte(uuid)) {
				t.Fatalf("isolated rendered VLESS config omitted the fixture account: %v", err)
			}
			var relation model.ClientInbound
			if err := db.Where("client_id = ? AND inbound_id = ?", client.Id, in.Id).Take(&relation).Error; err != nil {
				t.Fatalf("isolated client_inbounds preflight: %v", err)
			}
			if relation.ClientId != client.Id || relation.InboundId != in.Id {
				t.Fatalf("render input used wrong inbound relation: %+v", relation)
			}
			t.Logf("TAIL225_PREFLIGHT relation=%d/%d rendered_vless_account=true", relation.ClientId, relation.InboundId)
			t.Cleanup(func() {
				ctx, cancel := appTrafficBoundedCtx(5)
				defer cancel()
				if err := a.Stop(ctx); err != nil {
					t.Errorf("cleanup APP.Stop: %v", err)
				}
			})
			if err := a.Start(); err != nil {
				t.Fatal(err)
			}
			oldBox := a.GetCore().GetInstance()
			if a.trafficCycle != nil || oldBox == nil || !a.GetCore().IsRunning() {
				t.Fatal("expected a live APP with the default consumer")
			}
			if got := a.GetCore().ClientIdentities()[name]; got != uint64(client.Id) {
				t.Fatalf("client identity=%d want %d", got, client.Id)
			}
			old := oldBox.SessionTracker()
			oldConn := tail225Dial(t, inPort, echo, uuid)
			tail225Exchange(t, oldConn, "first")
			oldID := tail225WaitTracker(t, old, client.Id, 5)

			// Allow the unmodified default scheduler to make the first commit.
			deadline := time.Now().Add(13 * time.Second)
			for {
				usage, err := database.LoadClientUsage(database.GetDB(), []uint{client.Id})
				if err != nil {
					t.Fatal(err)
				}
				if usage[client.Id].TotalUp == 5 && usage[client.Id].TotalDown == 5 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("default scheduled commit did not reach 5/5: %+v", usage[client.Id])
				}
				time.Sleep(20 * time.Millisecond)
			}
			requireLedger := func(stage string, want int64) {
				t.Helper()
				liveDB := database.GetDB()
				usages, err := database.LoadClientUsage(liveDB, []uint{client.Id})
				if err != nil {
					t.Fatal(err)
				}
				u, ok := usages[client.Id]
				var stored model.Client
				if err := liveDB.Select("id", "volume").First(&stored, client.Id).Error; err != nil {
					t.Fatal(err)
				}
				balance := stored.Volume - (u.TotalUp - u.BaseUp) - (u.TotalDown - u.BaseDown)
				if !ok || u.TotalUp != want || u.TotalDown != want || u.BaseUp != 0 || u.BaseDown != 0 || stored.Volume != volume || balance != volume-2*want {
					t.Fatalf("%s usage=%+v balance=%d want %d/%d balance=%d", stage, u, balance, want, want, volume-2*want)
				}
				var histories []string
				for _, dimension := range []struct{ resource, tag string }{{"user", name}, {"inbound", inboundTag}, {"outbound", "direct"}} {
					var h struct{ Up, Down int64 }
					if err := liveDB.Model(&model.Stats{}).Where("resource = ? AND tag = ?", dimension.resource, dimension.tag).
						Select("COALESCE(SUM(CASE WHEN direction THEN traffic ELSE 0 END), 0) AS up, COALESCE(SUM(CASE WHEN NOT direction THEN traffic ELSE 0 END), 0) AS down").Scan(&h).Error; err != nil {
						t.Fatal(err)
					}
					if h.Up != want || h.Down != want {
						t.Fatalf("%s history %s=%d/%d want %d/%d", stage, dimension.resource, h.Up, h.Down, want, want)
					}
					histories = append(histories, fmt.Sprintf("%s=%d/%d", dimension.resource, h.Up, h.Down))
				}
				t.Logf("TAIL225_LEDGER stage=%s usage=%d/%d balance=%d %s", stage, u.TotalUp, u.TotalDown, balance, strings.Join(histories, " "))
			}
			requireLedger("scheduled-first", 5)
			tail225Exchange(t, oldConn, "tail-225")
			if tail225WaitTracker(t, old, client.Id, 13) != oldID {
				t.Fatal("tail did not land in the old tracker")
			}
			requireLedger("tail-delivered-before-next-tick", 5)
			t.Logf("TAIL225_DELIVERY old_tracker=%s delivered=8/8 runtime=13/13", oldID)

			bucket, err := a.SettingService.GetStatsBucketSeconds()
			if err != nil {
				t.Fatal(err)
			}
			stats := &service.StatsService{}
			save := func() {
				t.Helper()
				if err := stats.SaveStats(true, bucket); err != nil {
					t.Fatal(err)
				}
			}
			if tc.cutBeforeStop {
				save()
				requireLedger("pre-stop-control-cut", 13)
			}
			ctx, cancel := appTrafficBoundedCtx(5)
			err = a.RestartApp(ctx)
			cancel()
			if err != nil {
				t.Fatalf("APP.RestartApp: %v", err)
			}
			freshBox := a.GetCore().GetInstance()
			if a.trafficCycle != nil || freshBox == nil || freshBox == oldBox || a.stopPending {
				t.Fatal("default restart did not publish a fresh, ready core")
			}
			fresh := freshBox.SessionTracker()
			freshID := fresh.UserRuntimeSnapshot(nil).Instance
			if freshID == "" || freshID == oldID {
				t.Fatalf("new tracker generation=%q old=%q", freshID, oldID)
			}
			if tail225WaitTracker(t, old, client.Id, 13) != oldID {
				t.Fatal("old runtime observation changed generation")
			}
			t.Logf("TAIL225_RESTART app_restart=true old_tracker=%s new_tracker=%s old_runtime=13/13", oldID, freshID)
			requireLedger("post-restart-before-new-traffic", tc.wantAfterStop)
			newConn := tail225Dial(t, inPort, echo, uuid)
			tail225Exchange(t, newConn, "new")
			tail225WaitTracker(t, fresh, client.Id, 3)
			save()
			requireLedger("post-restart-normal-save", tc.wantAfterStop+3)
			for round := 1; round <= 2; round++ {
				save()
				requireLedger(fmt.Sprintf("empty-%d", round), tc.wantAfterStop+3)
			}
		})
	}
}

func tail225Echo(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return ln.Addr().String()
}

func tail225Dial(t *testing.T, port int, target, uuid string) net.Conn {
	t.Helper()
	client, err := singvless.NewClient(uuid, "", singlogger.NOP())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if err := raw.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := client.DialConn(raw, M.ParseSocksaddr(target))
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func tail225Exchange(t *testing.T, conn net.Conn, payload string) {
	t.Helper()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, err := io.WriteString(conn, payload); n != len(payload) || err != nil {
		t.Fatalf("TCP write=%d err=%v", n, err)
	}
	echo := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, echo); err != nil || string(echo) != payload {
		t.Fatalf("TCP echo=%q err=%v, want %q", echo, err, payload)
	}
}

func tail225WaitTracker(t *testing.T, tracker *core.SessionTracker, id uint, want int64) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		snap := tracker.ClientRuntimeSummarySnapshot([]uint64{uint64(id)})
		if len(snap.Clients) == 1 && snap.Clients[0].Up == want && snap.Clients[0].Down == want && snap.Instance != "" {
			return snap.Instance
		}
		if time.Now().After(deadline) {
			t.Fatalf("tracker snapshot=%+v want %d/%d", snap, want, want)
		}
		time.Sleep(time.Millisecond)
	}
}
