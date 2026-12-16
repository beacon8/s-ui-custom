package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	"gorm.io/gorm"
)

func audit251Traffic(t *testing.T, box *core.Box, target string, id uint64, name, payload string) {
	t.Helper()
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: id, Name: name})
	audit251RouteTraffic(t, box, target, ctx, name, payload)
}

func audit251RouteTraffic(t *testing.T, box *core.Box, target string, ctx context.Context, name, payload string) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := net.DialTimeout("tcp4", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	closed := make(chan error, 1)
	box.Router().RouteConnectionEx(ctx, server, adapter.InboundContext{
		Inbound: "audit251-in", InboundType: "vless", Network: "tcp", RouteOutbound: "direct", User: name,
		Source: M.ParseSocksaddr(client.LocalAddr().String()), Destination: M.ParseSocksaddr(target),
	}, func(err error) { closed <- err })
	tail225Exchange(t, client, payload)
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("routed traffic did not finish both copy directions")
	}
}

func TestAudit251DefaultAppStopRetention(t *testing.T) {
	testAudit251DefaultAppStopRetentionNegative(t)
}

func TestAudit261DefaultAppStopRetentionWithConfirmedSource(t *testing.T) {
	testAudit251DefaultAppStopRetention(t, func(t *testing.T, box *core.Box, target string, id uint64, name, payload string) {
		t.Helper()
		// This separate synthetic input declares the matching principal and
		// accounting origin. The original 251 input still declares only an ID.
		ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: id, Name: name})
		ctx = core.WithTrafficOrigin(ctx, core.TrafficOriginPanel, id)
		audit251RouteTraffic(t, box, target, ctx, name, payload)
	}, service.CheckLegacyStatsBeforeDatabaseSwitch)
}

func testAudit251DefaultAppStopRetention(t *testing.T, validTraffic func(*testing.T, *core.Box, string, uint64, string, string), observeCron func() error) {
	t.Helper()
	appTrafficForEachBackend(t, func(t *testing.T) {
		for _, mode := range []string{"cron_then_stop", "first_stop_then_new_context"} {
			t.Run(mode, func(t *testing.T) {
				t.Setenv("SUI_DB_FOLDER", t.TempDir())
				appTrafficSeedSettings(t)
				appCronUpdateSetting(t, "maintenance", "false")
				appCronUpdateSetting(t, "trafficAge", "1")
				appCronUpdateSetting(t, "config", `{"log":{"level":"warn"},"route":{"final":"direct"}}`)
				db := database.GetDB()
				client := model.Client{Name: "audit251-valid-" + mode, Enable: true, Volume: 100,
					Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
				if err := db.Create(&client).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&model.ClientUsage{ClientId: client.Id}).Error; err != nil {
					t.Fatal(err)
				}
				a := appTrafficInit(t)
				path := filepath.Join(config.GetDBFolderPath(), ".legacy-stats-rejected")
				if err := os.WriteFile(path, []byte("fixture directory failure"), 0o600); err != nil {
					t.Fatal(err)
				}
				stop := func() error {
					ctx, cancel := appTrafficBoundedCtx(4)
					defer cancel()
					return a.Stop(ctx)
				}
				t.Cleanup(func() {
					_ = os.Remove(path)
					if err := stop(); err != nil {
						t.Logf("cleanup original APP stop: %v", err)
					}
				})
				if err := a.Start(); err != nil {
					t.Fatal(err)
				}
				box := a.GetCore().GetInstance()
				echo := tail225Echo(t)
				validTraffic(t, box, echo, uint64(client.Id), client.Name, "one")
				if err := (&service.StatsService{}).SaveStats(true, 60); err != nil {
					t.Fatal(err)
				}
				audit251Traffic(t, box, echo, uint64(math.MaxInt64)+1, "audit251-out-of-range", "fault")
				switchAdmission := func() error {
					if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
						return fmt.Errorf("fence: %s", reason)
					}
					defer service.DatabaseSwitchFence.EndSwitch()
					release, err := service.BeginLegacyStatsDatabaseSwitch()
					if release != nil {
						release()
					}
					return err
				}
				wantUp, wantDown := int64(3), int64(3)
				if mode == "cron_then_stop" {
					check := switchAdmission
					if observeCron != nil {
						// Observe the held sample without racing the scheduler for the switch fence.
						check = observeCron
					}
					deadline := time.Now().Add(13 * time.Second)
					for {
						err := check()
						if err != nil && strings.Contains(err.Error(), "retention of rejected traffic is unconfirmed") {
							break
						}
						if time.Now().After(deadline) {
							t.Fatalf("real cron did not encounter the directory failure: %v", err)
						}
						time.Sleep(10 * time.Millisecond)
					}
					validTraffic(t, box, echo, uint64(client.Id), client.Name, "pending")
					wantUp, wantDown = 10, 10
				} else {
					err := stop()
					if err == nil || !strings.Contains(err.Error(), "retention of rejected traffic is unconfirmed") || strings.Contains(err.Error(), "different database handle") || a.GetCore().IsRunning() {
						t.Fatalf("expected first stop to detach core then surface write error: %v", err)
					}
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := stop(); err != nil {
					t.Fatalf("same APP with fresh context failed to retain original cut: %v", err)
				}
				if err := stop(); err != nil {
					t.Fatalf("empty repeated APP.Stop: %v", err)
				}
				files, err := filepath.Glob(filepath.Join(path, "*.entry.json"))
				if err != nil || len(files) != 1 {
					t.Fatalf("expected one durable record after stop: %v %v", files, err)
				}
				usage, err := database.LoadClientUsage(db, []uint{client.Id})
				if err != nil || usage[client.Id].TotalUp != wantUp || usage[client.Id].TotalDown != wantDown {
					t.Fatalf("valid bytes lost or charged twice: %+v %v", usage, err)
				}
				if err := switchAdmission(); err == nil || !strings.Contains(err.Error(), "requires reconciliation") {
					t.Fatalf("actual BeginLegacyStatsDatabaseSwitch ignored retained record: %v", err)
				}
				t.Logf("backend=%s mode=%s valid=%d/%d one durable record and switch denied", db.Dialector.Name(), mode, wantUp, wantDown)
			})
		}
	})
}

type audit251RejectedFile struct {
	Record   json.RawMessage `json:"record"`
	Checksum string          `json:"checksum"`
}

type audit251RejectedRecord struct {
	Version       int                    `json:"version"`
	ID            string                 `json:"id"`
	Target        string                 `json:"target"`
	Generation    uint64                 `json:"generation"`
	CapturedAt    time.Time              `json:"capturedAt"`
	Reason        string                 `json:"reason"`
	EnableTraffic bool                   `json:"enableTraffic"`
	BucketSeconds int64                  `json:"bucketSeconds"`
	Sample        core.LegacyStatsSample `json:"sample"`
}

func audit251ReadRecord(t *testing.T, path string) (audit251RejectedRecord, []byte) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file audit251RejectedFile
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(file.Record)
	if file.Checksum != hex.EncodeToString(sum[:]) {
		t.Fatalf("retained record checksum mismatch at %s", path)
	}
	var record audit251RejectedRecord
	if err := json.Unmarshal(file.Record, &record); err != nil {
		t.Fatal(err)
	}
	return record, data
}

func audit251Ledger(t *testing.T, db *gorm.DB, id uint) (model.Client, model.ClientUsage, int64) {
	t.Helper()
	var client model.Client
	if err := db.First(&client, id).Error; err != nil {
		t.Fatal(err)
	}
	usage, err := database.LoadClientUsage(db, []uint{id})
	if err != nil {
		t.Fatal(err)
	}
	row := usage[id]
	balance := client.Volume - (row.TotalUp - row.BaseUp) - (row.TotalDown - row.BaseDown)
	return client, row, balance
}

func audit251History(t *testing.T, db *gorm.DB, name string) (int64, int64) {
	t.Helper()
	var rows []model.Stats
	if err := db.Where("resource = ? AND tag = ?", "user", name).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	var up, down int64
	for _, row := range rows {
		if row.Direction {
			up += row.Traffic
		} else {
			down += row.Traffic
		}
	}
	return up, down
}

func audit251AssertLedger(t *testing.T, db *gorm.DB, id uint, wantUp, wantDown, wantBalance int64, label string) {
	t.Helper()
	client, usage, balance := audit251Ledger(t, db, id)
	if usage.TotalUp != wantUp || usage.TotalDown != wantDown || usage.BaseUp != 0 || usage.BaseDown != 0 ||
		client.Volume != 100 || client.TotalUp != 0 || client.TotalDown != 0 || balance != wantBalance {
		t.Fatalf("%s ledger changed: client_volume=%d client_total=%d/%d usage=%+v balance=%d want usage=%d/%d balance=%d",
			label, client.Volume, client.TotalUp, client.TotalDown, usage, balance, wantUp, wantDown, wantBalance)
	}
}

func audit251HeldID(t *testing.T, err error) string {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "retention of rejected traffic is unconfirmed") {
		t.Fatalf("missing retention failure: %v", err)
	}
	match := regexp.MustCompile(`unconfirmed for ([A-Z0-9]+):`).FindStringSubmatch(err.Error())
	if len(match) != 2 {
		t.Fatalf("retention failure did not identify the held record: %v", err)
	}
	return match[1]
}

func testAudit251DefaultAppStopRetentionNegative(t *testing.T) {
	t.Helper()
	appTrafficForEachBackend(t, func(t *testing.T) {
		for _, mode := range []string{"cron_then_stop", "first_stop_then_new_context"} {
			t.Run(mode, func(t *testing.T) {
				t.Setenv("SUI_DB_FOLDER", t.TempDir())
				appTrafficSeedSettings(t)
				appCronUpdateSetting(t, "maintenance", "false")
				appCronUpdateSetting(t, "trafficAge", "1")
				appCronUpdateSetting(t, "config", `{"log":{"level":"warn"},"route":{"final":"direct"}}`)
				db := database.GetDB()
				client := model.Client{Name: "audit251-unconfirmed-" + mode, Enable: true, Volume: 100,
					Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
				if err := db.Create(&client).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&model.ClientUsage{ClientId: client.Id}).Error; err != nil {
					t.Fatal(err)
				}
				a := appTrafficInit(t)
				dir := filepath.Join(config.GetDBFolderPath(), ".legacy-stats-rejected")
				fixture := []byte("fixture directory failure")
				if err := os.WriteFile(dir, fixture, 0o600); err != nil {
					t.Fatal(err)
				}
				stop := func() error {
					ctx, cancel := appTrafficBoundedCtx(4)
					defer cancel()
					return a.Stop(ctx)
				}
				t.Cleanup(func() {
					_ = os.Remove(dir)
					if err := stop(); err != nil {
						t.Logf("cleanup original APP stop: %v", err)
					}
				})
				if err := a.Start(); err != nil {
					t.Fatal(err)
				}
				box := a.GetCore().GetInstance()
				echo := tail225Echo(t)
				switchAdmission := func() error {
					if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
						return fmt.Errorf("fence: %s", reason)
					}
					defer service.DatabaseSwitchFence.EndSwitch()
					release, err := service.BeginLegacyStatsDatabaseSwitch()
					if release != nil {
						release()
					}
					return err
				}

				// The original principal-only input has no confirmed source. It
				// must never bill the client while durable retention is unavailable.
				audit251Traffic(t, box, echo, uint64(client.Id), client.Name, "one")
				var firstFailedStop error
				laterTag := "audit251-later-" + mode
				wantLater := int64(0)
				if mode == "cron_then_stop" {
					wantLater = 5
					deadline := time.Now().Add(25 * time.Second)
					for {
						err := service.CheckLegacyStatsBeforeDatabaseSwitch()
						if err != nil && strings.Contains(err.Error(), "retention of rejected traffic is unconfirmed") {
							break
						}
						if time.Now().After(deadline) {
							t.Fatalf("real cron did not encounter the directory failure: %v", err)
						}
						time.Sleep(10 * time.Millisecond)
					}
					audit251AssertLedger(t, db, client.Id, 0, 0, 100, "after real cron retention failure")
					if up, down := audit251History(t, db, client.Name); up != 3 || down != 3 {
						t.Fatalf("unconfirmed history lost or duplicated after cron failure: %d/%d", up, down)
					}
					// New static traffic after the failed cut must wait: the retry
					// path never drains again while the original cut is unconfirmed.
					staticCtx := core.WithTrafficOrigin(context.Background(), core.TrafficOriginStatic, 0)
					audit251RouteTraffic(t, box, echo, staticCtx, laterTag, "later")
					firstFailedStop = stop()
				} else {
					firstFailedStop = stop()
					if a.GetCore().IsRunning() {
						t.Fatal("first stop did not detach the core after retention failure")
					}
				}
				heldID := audit251HeldID(t, firstFailedStop)
				if strings.Contains(firstFailedStop.Error(), "different database handle") {
					t.Fatalf("first stop used a different database handle: %v", firstFailedStop)
				}
				audit251AssertLedger(t, db, client.Id, 0, 0, 100, "after first failed stop")
				if up, down := audit251History(t, db, client.Name); up != 3 || down != 3 {
					t.Fatalf("unconfirmed history lost or duplicated after first stop: %d/%d", up, down)
				}
				if up, down := audit251History(t, db, laterTag); up != 0 || down != 0 {
					t.Fatalf("failed retention sampled new traffic: %d/%d", up, down)
				}
				if err := switchAdmission(); err == nil {
					t.Fatal("database switch was admitted while the first cut was unconfirmed")
				}
				if data, err := os.ReadFile(dir); err != nil || string(data) != string(fixture) {
					t.Fatalf("failed retention changed the unsafe fixture: %q %v", data, err)
				}

				// A fresh context must not lose, replace or resample the held cut.
				secondFailedStop := stop()
				if secondHeldID := audit251HeldID(t, secondFailedStop); secondHeldID != heldID {
					t.Fatalf("fresh-context retry changed the held cut id: %s -> %s", heldID, secondHeldID)
				}
				if strings.Contains(secondFailedStop.Error(), "different database handle") {
					t.Fatalf("fresh-context stop used a different database handle: %v", secondFailedStop)
				}
				audit251AssertLedger(t, db, client.Id, 0, 0, 100, "after second failed stop")
				if up, down := audit251History(t, db, client.Name); up != 3 || down != 3 {
					t.Fatalf("second failed stop changed unconfirmed history: %d/%d", up, down)
				}
				if up, down := audit251History(t, db, laterTag); up != 0 || down != 0 {
					t.Fatalf("second failed stop sampled new traffic: %d/%d", up, down)
				}

				if err := os.Remove(dir); err != nil {
					t.Fatal(err)
				}
				if err := stop(); err != nil {
					t.Fatalf("same APP with fresh context failed to retain original cut: %v", err)
				}
				if err := stop(); err != nil {
					t.Fatalf("empty repeated APP.Stop: %v", err)
				}
				globbed, err := filepath.Glob(filepath.Join(dir, "*.entry.json"))
				if err != nil {
					t.Fatal(err)
				}
				var files []string
				for _, file := range globbed {
					if !strings.HasPrefix(filepath.Base(file), ".traffic-tmp-") {
						files = append(files, file)
					}
				}
				if len(files) != 1 {
					t.Fatalf("expected one durable record after recovery: %v %v", files, err)
				}
				if filepath.Base(files[0]) != heldID+".entry.json" {
					t.Fatalf("recovered record id %s does not match held id %s", filepath.Base(files[0]), heldID)
				}
				record, recordBytes := audit251ReadRecord(t, files[0])
				generation, ok, reason := service.DatabaseSwitchFence.CaptureGeneration()
				if !ok {
					t.Fatalf("generation unavailable after recovery: %s", reason)
				}
				target, err := database.UsageBatchTargetIdentity(db)
				if err != nil {
					t.Fatal(err)
				}
				wantDelta := core.UserTrafficDelta{ClientID: uint64(client.Id), Name: client.Name, Up: 3, Down: 3}
				if record.ID != heldID || record.Target != target || record.Generation != generation ||
					record.Reason != "unconfirmed legacy traffic requires reconciliation" || !record.EnableTraffic || record.BucketSeconds != 60 ||
					!reflect.DeepEqual(record.Sample.Users, []core.UserTrafficDelta{wantDelta}) ||
					!reflect.DeepEqual(record.Sample.UnverifiedUsers, []core.UserTrafficDelta{wantDelta}) ||
					len(record.Sample.ConfirmedUsers) != 0 {
					t.Fatalf("recovered record lost source/id/reason/sample: %+v", record)
				}
				audit251AssertLedger(t, db, client.Id, 0, 0, 100, "after durable recovery")
				if up, down := audit251History(t, db, client.Name); up != 3 || down != 3 {
					t.Fatalf("recovered unconfirmed history=%d/%d want 3/3", up, down)
				}
				if up, down := audit251History(t, db, laterTag); up != wantLater || down != wantLater {
					t.Fatalf("recovered static history=%d/%d want %d/%d", up, down, wantLater, wantLater)
				}
				if after, err := os.ReadFile(files[0]); err != nil || string(after) != string(recordBytes) {
					t.Fatalf("repeated stop changed retained record bytes: %v", err)
				}
				if err := switchAdmission(); err == nil || !strings.Contains(err.Error(), "requires reconciliation") {
					t.Fatalf("actual BeginLegacyStatsDatabaseSwitch ignored retained record: %v", err)
				}
				if after, err := os.ReadFile(files[0]); err != nil || string(after) != string(recordBytes) {
					t.Fatalf("blocked switch changed retained record bytes: %v", err)
				}
				t.Logf("backend=%s mode=%s unconfirmed=0/0 balance=100 history=3/3 id=%s one_record=true switch_blocked=true",
					db.Dialector.Name(), mode, heldID)
			})
		}
	})
}
