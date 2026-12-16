package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"path/filepath"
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
)

// Inject a counter boundary without allocating or transmitting that many bytes.
type rejectedStatsBoundaryConn struct {
	net.Conn
	written int
}

func (c *rejectedStatsBoundaryConn) Write(p []byte) (int, error) {
	if c.written == 0 {
		return c.Conn.Write(p)
	}
	n := c.written
	c.written = 0
	return n, nil
}

func TestDatabaseSwitchRejectsRetainedStats(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("counter boundary fixture requires 64-bit int")
	}
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		var restarts, importCalls, restoreCalls atomic.Int32
		fenceSwapRestart(t, func() error { restarts.Add(1); return nil })
		previousImport, previousRestore := importDatabaseFile, afterRestorePreviewRevalidate
		importDatabaseFile = func(multipart.File) error {
			importCalls.Add(1)
			// The real importer can signal the process itself. Stop at its seam
			// even when testing a broken gate so the regression is signal-free.
			return errors.New("rejected sample unexpectedly reached raw replacement")
		}
		afterRestorePreviewRevalidate = func(string) { restoreCalls.Add(1) }
		t.Cleanup(func() {
			importDatabaseFile = previousImport
			afterRestorePreviewRevalidate = previousRestore
		})

		srv, token, _ := clientResourceServer(t)
		_, auth := fenceAuthPair(srv, nil, token)
		db := database.GetDB()
		client := model.Client{Name: "before-restore", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(&client).Error; err != nil {
			t.Fatal(err)
		}
		backup := buildCurrentBackupForConfirmTest(t)
		var rawSnapshot []byte
		if db.Dialector.Name() == "sqlite" {
			rawSnapshot = fenceSQLiteSnapshot(t)
		}
		client.Name = "live-rejected-owner"
		if err := db.Model(&client).Update("name", client.Name).Error; err != nil {
			t.Fatal(err)
		}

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
				edge := "rejected-stats-" + strconv.Itoa(i)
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
			t.Fatalf("expected one durable rejected sample alongside the retention lock, entries=%v", entries)
		}
		recordPath := filepath.Join(recordDir, recordNames[0])
		read := func(path string) []byte {
			t.Helper()
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
		recordBytes := read(recordPath)
		if !json.Valid(recordBytes) || !strings.Contains(saveErr.Error(), strings.TrimSuffix(recordNames[0], ".entry.json")) {
			t.Fatal("written rejection record does not match the SaveStats receipt")
		}
		preview := fencePreview(t, srv, auth, "retained-stats.suibak", backup)
		previewBytes := read(preview.path)
		assertOwner := func(want string) {
			t.Helper()
			var owner model.Client
			if err := db.First(&owner, client.Id).Error; err != nil {
				t.Fatal(err)
			}
			if owner.Name != want {
				t.Fatalf("live owner=%q, want %q", owner.Name, want)
			}
		}
		assertRejected := func(route string, status int, msg Msg, raw []byte) {
			t.Helper()
			const blocked = "rejected traffic requires reconciliation before database switch"
			if status != http.StatusOK || msg.Success || strings.TrimPrefix(msg.Msg, ": ") != blocked {
				t.Fatalf("%s expected durable retention rejection: status=%d body=%s", route, status, raw)
			}
			current, ok, reason := service.DatabaseSwitchFence.CaptureGeneration()
			if !ok || current != generation || database.GetDB() != db || restoreCalls.Load() != 0 || importCalls.Load() != 0 || restarts.Load() != 0 {
				t.Fatalf("%s changed the live switch state: generation=%d ok=%t reason=%q restore=%d import=%d restart=%d", route, current, ok, reason, restoreCalls.Load(), importCalls.Load(), restarts.Load())
			}
			if fencePendingCount() != 1 || !bytes.Equal(read(preview.path), previewBytes) || !bytes.Equal(read(recordPath), recordBytes) {
				t.Fatalf("%s changed the approved preview or rejected record", route)
			}
			assertOwner(client.Name)
			t.Logf("%s rejected only by the durable record; preview, database and generation %d retained", route, current)
		}
		status, msg, raw := fenceConfirm(t, srv, auth, preview.uploadID)
		assertRejected("restoreConfirm", status, msg, raw)
		if rawSnapshot != nil {
			status, msg, raw = fenceUpload(t, srv, auth, "/importdb", "db", "retained-stats.db", rawSnapshot)
			assertRejected("importdb multipart", status, msg, raw)
		}

		// Bind the default scheduler to the original database and finish the
		// ordinary maintenance stop before changing the retention directory.
		cron := fenceCronStart(t)
		needsStop, err := (&service.ConfigService{}).PrepareLegacyMaintenance()
		if err != nil || !needsStop {
			t.Fatalf("live tracker did not enter maintenance: stop=%t err=%v", needsStop, err)
		}
		checkOldScheduler248(t, cron, liveCore, false)
		if liveCore.IsRunning() || liveCore.GetInstance() != nil {
			t.Fatal("maintenance stop did not detach the original tracker")
		}
		if !bytes.Equal(read(recordPath), recordBytes) {
			t.Fatal("maintenance stop modified the original rejection record")
		}

		// Keep the original record untouched. Only the lookup directory changes;
		// the approved upload and the live database are the same as above.
		emptyFolder := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", emptyFolder)
		if entries, err := os.ReadDir(emptyFolder); err != nil || len(entries) != 0 {
			t.Fatalf("positive control folder is not empty: %v, %v", entries, err)
		}
		status, msg, raw = fenceConfirm(t, srv, auth, preview.uploadID)
		if status != http.StatusOK || !msg.Success || restoreCalls.Load() != 1 || importCalls.Load() != 0 || restarts.Load() != 1 {
			t.Fatalf("same approved restore should succeed with no retention record: status=%d restore=%d import=%d restart=%d body=%s", status, restoreCalls.Load(), importCalls.Load(), restarts.Load(), raw)
		}
		assertOwner("before-restore")
		current, ok, reason := service.DatabaseSwitchFence.CaptureGeneration()
		if !ok || current != generation+1 || fencePendingCount() != 0 || !bytes.Equal(read(recordPath), recordBytes) {
			t.Fatalf("positive control did not complete or modified the original record: generation=%d ok=%t reason=%q previews=%d", current, ok, reason, fencePendingCount())
		}
		t.Logf("restoreConfirm replaced the same live database at generation %d with restart stub only; original rejected record unchanged", current)
	})
}
