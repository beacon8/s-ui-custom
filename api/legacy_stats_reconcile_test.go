package api

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	singservice "github.com/sagernet/sing/service"
	"gorm.io/gorm"
)

func TestRejectedTrafficAPIReconcileUnblocksSameRestore(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("counter boundary fixture requires 64-bit int")
	}
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		var restarts, restoreCalls atomic.Int32
		fenceSwapRestart(t, func() error { restarts.Add(1); return nil })
		previousRestore := afterRestorePreviewRevalidate
		afterRestorePreviewRevalidate = func(string) { restoreCalls.Add(1) }
		t.Cleanup(func() { afterRestorePreviewRevalidate = previousRestore })

		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		cookie, tokenAuth := fenceAuthPair(srv, panel, token)
		db := database.GetDB()
		client := model.Client{Name: "before-restore", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(&client).Error; err != nil {
			t.Fatal(err)
		}
		backup := buildCurrentBackupForConfirmTest(t)
		preview := fencePreview(t, srv, cookie, "reconcile.suibak", backup)
		client.Name = "live-rejected-owner"
		if err := db.Model(&client).Update("name", client.Name).Error; err != nil {
			t.Fatal(err)
		}
		usageBefore := readClientUsageForReconcile(t, db, client.Id)

		liveCore, tracker := restoreTrafficCore(t)
		manager := singservice.FromContext[adapter.ConnectionManager](liveCore.GetCtx())
		listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		if manager == nil {
			t.Fatal("missing production traffic drain connection manager")
		}
		for i, amount := range []int64{math.MaxInt64, 1} {
			func() {
				ctx := context.Background()
				if i == 0 {
					ctx = identity.WithPrincipal(ctx, identity.Principal{ClientID: uint64(client.Id), Name: client.Name})
				}
				peer, remote := net.Pipe()
				defer remote.Close()
				edge := "reconcile-stats-" + strconv.Itoa(i)
				metadata := adapter.InboundContext{Inbound: edge, RouteOutbound: edge, User: client.Name, Network: "tcp", Destination: M.ParseSocksaddr(listener.Addr().String())}
				tracked := tracker.RoutedConnection(ctx, &rejectedStatsBoundaryConn{Conn: peer, written: int(amount)}, metadata, nil, nil)
				defer tracked.Close()
				if n, err := tracked.Write([]byte{0}); int64(n) != amount || err != nil {
					t.Fatalf("synthetic routed write=%d, err=%v", n, err)
				}
				deadline := time.Now().Add(2 * time.Second)
				if err := listener.SetDeadline(deadline); err != nil {
					t.Fatal(err)
				}
				if err := remote.SetDeadline(deadline); err != nil {
					t.Fatal(err)
				}
				closed := make(chan error, 1)
				manager.NewConnection(ctx, liveCore.GetInstance().Outbound().Default(), tracked, metadata, func(err error) { closed <- err })
				destination, err := listener.AcceptTCP()
				if err != nil {
					t.Fatal(err)
				}
				defer destination.Close()
				if err := destination.SetReadDeadline(deadline); err != nil {
					t.Fatal(err)
				}
				if _, err := remote.Write([]byte{42}); err != nil {
					t.Fatal(err)
				}
				var copied [1]byte
				if _, err := io.ReadFull(destination, copied[:]); err != nil || copied[0] != 42 {
					t.Fatalf("real copy through the drain manager: payload=%v err=%v", copied, err)
				}
				_ = remote.Close()
				_ = destination.Close()
				select {
				case <-closed:
				case <-time.After(2 * time.Second):
					t.Fatal("production connection manager did not finish the copy")
				}
			}()
		}
		generation, ok, reason := service.DatabaseSwitchFence.CaptureGeneration()
		if !ok {
			t.Fatal(reason)
		}
		if ok, reason := service.DatabaseSwitchFence.TryEnterNormalForGeneration(generation); !ok {
			t.Fatal(reason)
		}
		saveErr := func() error {
			defer service.DatabaseSwitchFence.EndNormal()
			return (&service.StatsService{}).SaveStats(true, 60)
		}()
		if saveErr == nil || !strings.Contains(saveErr.Error(), "user history overflow (retained as ") {
			t.Fatalf("default SaveStats did not retain the overflow: %v", saveErr)
		}
		recordDir := filepath.Join(config.GetDBFolderPath(), ".legacy-stats-rejected")
		entries, err := os.ReadDir(recordDir)
		if err != nil {
			t.Fatal(err)
		}
		var recordNames []string
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".entry.json") {
				recordNames = append(recordNames, entry.Name())
			}
		}
		if len(recordNames) != 1 {
			t.Fatalf("expected one durable rejected sample, entries=%v", entries)
		}
		recordID := strings.TrimSuffix(recordNames[0], ".entry.json")
		recordPath := filepath.Join(recordDir, recordNames[0])
		recordBytes, err := os.ReadFile(recordPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(saveErr.Error(), recordID) {
			t.Fatal("written rejection record does not match the SaveStats receipt")
		}
		if usage := readClientUsageForReconcile(t, db, client.Id); !reflect.DeepEqual(usage, usageBefore) {
			t.Fatalf("rejected overflow billed the client: before=%+v after=%+v", usageBefore, usage)
		}

		// Recovery is rejected by the durable record before anything changes.
		status, msg, raw := fenceConfirm(t, srv, cookie, preview.uploadID)
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "rejected traffic requires reconciliation before database switch") {
			t.Fatalf("restoreConfirm expected retention rejection: status=%d body=%s", status, raw)
		}
		if restoreCalls.Load() != 0 || restarts.Load() != 0 {
			t.Fatalf("blocked restore had side effects: restore=%d restart=%d", restoreCalls.Load(), restarts.Load())
		}

		// The restricted page API lists the current database record, redacted.
		status, msg, raw = fenceReq(t, srv, tokenAuth, http.MethodGet, "/rejectedTraffic", "", "")
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("rejectedTraffic list failed: status=%d body=%s", status, raw)
		}
		var envelope struct {
			Success bool                        `json:"success"`
			Msg     string                      `json:"msg"`
			Obj     service.RejectedTrafficView `json:"obj"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			t.Fatalf("decode rejectedTraffic raw=%s: %v", raw, err)
		}
		list := envelope.Obj
		if len(list.Records) != 1 || list.PendingCount != 1 || !list.Blocked || list.Records[0].ID != recordID || !list.Records[0].TargetMatches {
			t.Fatalf("rejectedTraffic list = %+v raw=%s", list, raw)
		}
		if list.Records[0].Usage.Up != 2 || list.Records[0].Usage.Down != math.MaxInt64 || !list.Records[0].Usage.Overflow ||
			list.Records[0].Reason == "" || list.Records[0].CapturedAt.IsZero() {
			t.Fatalf("record view missing time/reason/usage: %+v", list.Records[0])
		}
		if strings.Contains(string(raw), client.Name) || strings.Contains(string(raw), config.GetDBFolderPath()) {
			t.Fatalf("list response leaked unmasked identity/path: %s", raw)
		}
		for _, attribution := range list.Records[0].Attributions {
			if attribution.NameMasked != "" && strings.Contains(attribution.NameMasked, client.Name) {
				t.Fatalf("attribution not masked: %+v", attribution)
			}
		}

		// Explicit second confirmation is required; missing/false is rejected
		// without removing the pending record.
		for _, body := range []string{
			`{"recordId":"` + recordID + `","confirmed":true}`,
			`{"recordId":"` + recordID + `","confirmed":false,"confirmation":"manually-verified"}`,
			`{"recordId":"` + recordID + `","confirmed":true,"confirmation":"auto"}`,
		} {
			status, msg, raw = fenceReq(t, srv, tokenAuth, http.MethodPost, "/reconcileRejectedTraffic", "", body)
			if status != http.StatusOK || msg.Success {
				t.Fatalf("unconfirmed reconcile unexpectedly succeeded: status=%d body=%s", status, raw)
			}
		}
		if current, _ := os.ReadFile(recordPath); string(current) != string(recordBytes) {
			t.Fatal("rejected confirmation altered original evidence")
		}

		// Confirming the last pending record leaves audit proof and removes it
		// from the pending queue without billing or deleting evidence.
		confirmBody := `{"recordId":"` + recordID + `","confirmed":true,"confirmation":"manually-verified","note":"synthetic review"}`
		status, msg, raw = fenceReq(t, srv, tokenAuth, http.MethodPost, "/reconcileRejectedTraffic", "", confirmBody)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("reconcile confirm failed: status=%d body=%s", status, raw)
		}
		var confirmedEnvelope struct {
			Obj service.RejectedTrafficConfirmResult `json:"obj"`
		}
		if err := json.Unmarshal(raw, &confirmedEnvelope); err != nil {
			t.Fatalf("decode confirm raw=%s: %v", raw, err)
		}
		confirmed := confirmedEnvelope.Obj
		if confirmed.PendingCount != 0 || confirmed.Blocked || !confirmed.OriginalEvidenceKept || confirmed.Record.Status != "acknowledged" {
			t.Fatalf("confirm result = %+v raw=%s", confirmed, raw)
		}
		if current, _ := os.ReadFile(recordPath); string(current) != string(recordBytes) {
			t.Fatal("confirmation altered or removed original evidence")
		}
		if _, err := os.Stat(filepath.Join(recordDir, recordID+".reconciled.json")); err != nil {
			t.Fatalf("missing durable audit proof: %v", err)
		}
		if usage := readClientUsageForReconcile(t, db, client.Id); !reflect.DeepEqual(usage, usageBefore) {
			t.Fatalf("confirmation billed rejected usage: before=%+v after=%+v", usageBefore, usage)
		}
		// Duplicate confirmation has no duplicate side effect.
		status, msg, raw = fenceReq(t, srv, tokenAuth, http.MethodPost, "/reconcileRejectedTraffic", "", confirmBody)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("duplicate reconcile failed: status=%d body=%s", status, raw)
		}
		var duplicateEnvelope struct {
			Obj service.RejectedTrafficConfirmResult `json:"obj"`
		}
		if err := json.Unmarshal(raw, &duplicateEnvelope); err != nil {
			t.Fatalf("decode duplicate raw=%s: %v", raw, err)
		}
		duplicate := duplicateEnvelope.Obj
		if !duplicate.AlreadyAcknowledged || duplicate.PendingCount != 0 {
			t.Fatalf("duplicate confirm = %+v", duplicate)
		}

		// The same recovery path now proceeds after the ordinary maintenance
		// stop, even though the original evidence file remains on disk.
		cron := fenceCronStart(t)
		needsStop, err := (&service.ConfigService{}).PrepareLegacyMaintenance()
		if err != nil || !needsStop {
			t.Fatalf("live tracker did not enter maintenance: stop=%t err=%v", needsStop, err)
		}
		checkOldScheduler248(t, cron, liveCore, false)
		if liveCore.IsRunning() || liveCore.GetInstance() != nil {
			t.Fatal("maintenance stop did not detach the original tracker")
		}
		if current, _ := os.ReadFile(recordPath); string(current) != string(recordBytes) {
			t.Fatal("maintenance stop modified original evidence")
		}
		status, msg, raw = fenceConfirm(t, srv, cookie, preview.uploadID)
		if status != http.StatusOK || !msg.Success || restoreCalls.Load() != 1 || restarts.Load() != 1 {
			t.Fatalf("same approved restore after confirmation failed: status=%d restore=%d restart=%d body=%s", status, restoreCalls.Load(), restarts.Load(), raw)
		}
		if current, _ := os.ReadFile(recordPath); string(current) != string(recordBytes) {
			t.Fatal("restore modified original evidence")
		}
		if usage := readClientUsageForReconcile(t, database.GetDB(), client.Id); !reflect.DeepEqual(usage, usageBefore) {
			t.Fatalf("restore path billed rejected usage: before=%+v after=%+v", usageBefore, usage)
		}
	})
}

func readClientUsageForReconcile(t *testing.T, db *gorm.DB, clientID uint) []model.ClientUsage {
	t.Helper()
	var rows []model.ClientUsage
	if err := db.Where("client_id = ?", clientID).Order("client_id ASC").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}
