package api

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/middleware"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const (
	iv5Fixture16SHA        = "f4f5fca00c6e77f0848562d8d83c479e10cc1b3fd58ebe900c09d6437fae81a6"
	iv5Fixture16NoStatsSHA = "c2fbb3172a80e40ef9f4c29754e27006cab78832aa5b341a73d25b2cab9d9c20"
	iv5Fixture19SHA        = "105aafe5f68abf14a2bd347c5f39c670d21782a835d4f84a39aa5c6af17f8e6e"
)

func iv5StartAPIServer(t *testing.T) (*httptest.Server, *http.Client) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	previousRestart := triggerRestart
	triggerRestart = func() error { return nil }
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() {
		triggerRestart = previousRestart
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})

	engine := gin.New()
	store := cookie.NewStore([]byte("v5-test-session-secret"))
	store.Options(BaseSessionOptions(0))
	engine.Use(sessions.Sessions("s-ui", store))
	apiv2 := NewAPIv2Handler(engine.Group("/apiv2"))
	NewAPIHandler(engine.Group("/api", middleware.SameOrigin()), apiv2)
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := srv.Client()
	client.Jar = jar
	return srv, client
}

func iv5LoginReal(t *testing.T, srv *httptest.Server, client *http.Client, user, pass string) {
	t.Helper()
	form := url.Values{"user": {user}, "pass": {pass}}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/login", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", srv.URL)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("real login request: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("real login status=%d body=%s", resp.StatusCode, body)
	}
	var msg Msg
	if err := json.Unmarshal(body, &msg); err != nil {
		t.Fatalf("real login JSON: %v body=%s", err, body)
	}
	if !msg.Success {
		t.Fatalf("real login failed: %s", body)
	}
	found := false
	for _, c := range resp.Cookies() {
		if c.Name == "s-ui" {
			found = true
		}
	}
	if !found {
		t.Fatalf("real login returned no s-ui session cookie")
	}
}

func iv5Fixture(t *testing.T, name, wantSHA string) []byte {
	t.Helper()
	dir := os.Getenv("SUI_SCHEMA_FIXTURE_DIR")
	if dir == "" {
		t.Skip("SUI_SCHEMA_FIXTURE_DIR is not set; skipping historical fixture HTTP test")
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != wantSHA {
		t.Fatalf("fixture %s SHA256=%s, want %s", name, got, wantSHA)
	}
	return data
}

func iv5RewriteExcluded(t *testing.T, data []byte, excluded []string) []byte {
	t.Helper()
	first := bytes.IndexByte(data, '\n')
	if first < 0 {
		t.Fatal("fixture missing SUIBAK1 line")
	}
	rest := data[first+1:]
	second := bytes.IndexByte(rest, '\n')
	if second < 0 {
		t.Fatal("fixture missing manifest line")
	}
	var manifest map[string]any
	if err := json.Unmarshal(rest[:second], &manifest); err != nil {
		t.Fatalf("fixture manifest: %v", err)
	}
	manifest["excluded"] = excluded
	line, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	out.Write(data[:first+1])
	out.Write(line)
	out.WriteByte('\n')
	out.Write(rest[second+1:])
	return out.Bytes()
}

func iv5DecodeTableRows(t *testing.T, path, table string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read suibak %s: %v", path, err)
	}
	first := bytes.IndexByte(data, '\n')
	rest := data[first+1:]
	second := bytes.IndexByte(rest, '\n')
	gz, err := gzip.NewReader(bytes.NewReader(rest[second+1:]))
	if err != nil {
		t.Fatalf("gzip suibak %s: %v", path, err)
	}
	defer gz.Close()
	dec := json.NewDecoder(gz)
	var rows []map[string]any
	for {
		var chunk struct {
			Table string           `json:"table"`
			Rows  []map[string]any `json:"rows"`
		}
		err := dec.Decode(&chunk)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("decode suibak %s: %v", path, err)
		}
		if chunk.Table == table {
			rows = append(rows, chunk.Rows...)
		}
	}
	return rows
}

func iv5MultipartUpload(t *testing.T, client *http.Client, srvURL, field, filename string, data []byte, path string) (int, Msg, []byte) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile(field, filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, srvURL+path, &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Origin", srvURL)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("multipart POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var msg Msg
	if len(raw) > 0 && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		_ = json.Unmarshal(raw, &msg)
	}
	return resp.StatusCode, msg, raw
}

func iv5PostAction(t *testing.T, client *http.Client, srvURL, action string, values url.Values) (int, Msg, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srvURL+"/api/"+action, strings.NewReader(values.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Origin", srvURL)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /api/%s: %v", action, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var msg Msg
	if len(raw) > 0 && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		_ = json.Unmarshal(raw, &msg)
	}
	return resp.StatusCode, msg, raw
}

func iv5DecodeObj(t *testing.T, msg Msg, out any) {
	t.Helper()
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatalf("encode obj: %v", err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("decode obj %s: %v", raw, err)
	}
}

func iv5VerifyLegacyFixtureRestored(t *testing.T, db *gorm.DB, expectStatsIncluded, expectStatsSentinel bool) {
	t.Helper()
	var client model.Client
	if err := db.Where("id = ?", 42).First(&client).Error; err != nil {
		t.Fatalf("restored fixture client 42 missing: %v", err)
	}
	if client.Name != "fixture" || !strings.Contains(string(client.Config), `"username":"fixture"`) {
		t.Fatalf("restored client credentials changed: %+v config=%s", client, client.Config)
	}
	if !strings.Contains(string(client.Links), "https://example.invalid/fixture") {
		t.Fatalf("restored external link lost: %s", client.Links)
	}
	var rels []model.ClientInbound
	if err := db.Where("client_id = ?", 42).Order("position ASC").Find(&rels).Error; err != nil {
		t.Fatal(err)
	}
	if len(rels) != 3 || rels[0].InboundId != 12 || rels[1].InboundId != 10 || rels[2].InboundId != 11 {
		t.Fatalf("restored relation order = %+v, want [12,10,11]", rels)
	}
	enabled, err := service.LoadClientInboundProjection(db, []uint{42})
	if err != nil {
		t.Fatal(err)
	}
	enabledIDs := make([]uint, 0, len(enabled[42]))
	for _, in := range enabled[42] {
		enabledIDs = append(enabledIDs, in.Id)
	}
	if fmt.Sprint(enabledIDs) != "[12 10]" {
		t.Fatalf("restored enabled relationship projection = %v, want [12 10]", enabledIDs)
	}
	usage, err := database.LoadClientUsage(db, []uint{42})
	if err != nil {
		t.Fatal(err)
	}
	row := usage[42]
	if row.TotalUp != 117 || row.TotalDown != 223 || row.BaseUp != 100 || row.BaseDown != 200 || row.OnlineAt != 1700000001 || row.Cycle != 0 {
		t.Fatalf("restored usage = %+v, want total 117/223 base 100/200 online 1700000001 cycle0", row)
	}
	proj, err := service.LoadSubscriptionClientProjection(db, []uint{42})
	if err != nil || len(proj) != 1 {
		t.Fatalf("restored subscription projection = %+v %v", proj, err)
	}
	if proj[0].Client.Up != 17 || proj[0].Client.Down != 23 || proj[0].Client.TotalUp != 100 || proj[0].Client.TotalDown != 200 {
		t.Fatalf("restored projected usage = up/down %d/%d total %d/%d", proj[0].Client.Up, proj[0].Client.Down, proj[0].Client.TotalUp, proj[0].Client.TotalDown)
	}
	var inbound11 model.Inbound
	if err := db.First(&inbound11, 11).Error; err != nil || inbound11.Enable {
		t.Fatalf("restored disabled inbound 11 changed: %+v err=%v", inbound11, err)
	}
	var cfgRow model.Setting
	if err := db.Where("key = ?", "config").First(&cfgRow).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cfgRow.Value, `"auth_user"`) || !strings.Contains(cfgRow.Value, `"out-fixture"`) || !strings.Contains(cfgRow.Value, `"final"`) {
		t.Fatalf("restored manual route config lost: %s", cfgRow.Value)
	}
	var bindingCount int64
	db.Model(&model.ClientEgressBinding{}).Count(&bindingCount)
	if bindingCount != 0 {
		t.Fatalf("manual route without stable import evidence created binding rows: %d", bindingCount)
	}
	var idemCount int64
	db.Model(&model.ClientIdempotency{}).Count(&idemCount)
	if idemCount != 0 {
		t.Fatalf("restored old fixture retained target idempotency rows: %d", idemCount)
	}
	var totalStats, sentinelStats, fixtureStats int64
	db.Model(&model.Stats{}).Count(&totalStats)
	db.Model(&model.Stats{}).Where("tag = ?", "api-target-keep-stats").Count(&sentinelStats)
	db.Model(&model.Stats{}).Where("tag = ?", "fixture").Count(&fixtureStats)
	if expectStatsIncluded {
		if totalStats != 1 || fixtureStats != 1 || sentinelStats != 0 {
			t.Fatalf("included history stats = total=%d fixture=%d sentinel=%d", totalStats, fixtureStats, sentinelStats)
		}
	}
	if expectStatsIncluded == false && expectStatsSentinel {
		if totalStats != 1 || sentinelStats != 1 || fixtureStats != 0 {
			t.Fatalf("excluded history stats = total=%d fixture=%d sentinel=%d", totalStats, fixtureStats, sentinelStats)
		}
	}
}

func TestIntegrationV503HistoricalBackupHTTPRestore(t *testing.T) {
	for _, tc := range []struct {
		name            string
		fixture         string
		sha             string
		previewTables   int
		previewExcluded []string
		expectStats     bool
		expectSentinel  bool
	}{
		{name: "16_full", fixture: "01f-16.suibak", sha: iv5Fixture16SHA, previewTables: 16, expectStats: true},
		{name: "16_exclude_stats", fixture: "01f-16-no-stats.suibak", sha: iv5Fixture16NoStatsSHA, previewTables: 15, previewExcluded: []string{"stats"}, expectSentinel: true},
		{name: "19_relations_usage", fixture: "02d-19.suibak", sha: iv5Fixture19SHA, previewTables: 19, expectStats: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixtureBytes := iv5Fixture(t, tc.fixture, tc.sha)
			srv, client := iv5StartAPIServer(t)
			db := database.GetDB()

			// Unauthenticated upload is rejected; then authenticate through the
			// real login endpoint with the seeded admin credentials.
			status, _, _ := iv5MultipartUpload(t, srv.Client(), srv.URL, "backup", tc.fixture, fixtureBytes, "/api/restorePreview")
			if status != http.StatusUnauthorized {
				t.Fatalf("unauthenticated upload status = %d, want 401", status)
			}
			iv5LoginReal(t, srv, client, "admin", "admin")

			// Pre-existing target state: stale idempotency and target-only stats
			// must appear in the safety backup; old fixture restores clear stale
			// idempotency and keep target stats only when stats is excluded.
			if err := db.Create(&model.ClientIdempotency{ActorId: 1, IdemKey: "api-stale-check", RequestHash: "hash", Kind: "batch", Result: `{"clientId":99}`, CreatedAt: 123}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&model.Stats{Resource: "user", Tag: "api-target-keep-stats", DateTime: 999, Direction: true, Traffic: 777}).Error; err != nil {
				t.Fatal(err)
			}

			// Real authenticated multipart upload preview.
			status, previewMsg, previewRaw := iv5MultipartUpload(t, client, srv.URL, "backup", tc.fixture, fixtureBytes, "/api/restorePreview")
			if status != http.StatusOK || !previewMsg.Success {
				t.Fatalf("restorePreview status=%d body=%s", status, previewRaw)
			}
			var preview struct {
				UploadID   string                  `json:"uploadId"`
				Compatible bool                    `json:"compatible"`
				Manifest   database.BackupManifest `json:"manifest"`
			}
			iv5DecodeObj(t, previewMsg, &preview)
			if preview.UploadID == "" || !preview.Compatible {
				t.Fatalf("preview response = %+v", preview)
			}
			// Preview exposes the historical layout (no marker, legacy table count),
			// while the normalized restore response below exposes the 21-table layout.
			if preview.Manifest.SchemaLayout != "" {
				t.Fatalf("historical preview unexpectedly had schemaLayout=%q", preview.Manifest.SchemaLayout)
			}
			if len(preview.Manifest.Tables) != tc.previewTables {
				t.Fatalf("preview historical tables = %d, want %d (raw=%s)", len(preview.Manifest.Tables), tc.previewTables, previewRaw)
			}
			if len(tc.previewExcluded) > 0 {
				if fmt.Sprint(preview.Manifest.Excluded) != fmt.Sprint(tc.previewExcluded) {
					t.Fatalf("preview excluded = %v, want %v", preview.Manifest.Excluded, tc.previewExcluded)
				}
			}

			// Busy maintenance lock keeps the preview unconsumed; retry after release succeeds.
			lockStarted := make(chan struct{})
			lockRelease := make(chan struct{})
			lockDone := make(chan error, 1)
			go func() {
				lockDone <- service.WithDatabaseOperation(func() error {
					close(lockStarted)
					<-lockRelease
					return nil
				})
			}()
			<-lockStarted
			status, busyMsg, busyRaw := iv5PostAction(t, client, srv.URL, "restoreConfirm", url.Values{"uploadId": {preview.UploadID}})
			close(lockRelease)
			if err := <-lockDone; err != nil {
				t.Fatal(err)
			}
			if status != http.StatusOK || busyMsg.Success || !strings.Contains(busyMsg.Msg, "another database operation is in progress") {
				t.Fatalf("busy restoreConfirm status=%d body=%s", status, busyRaw)
			}
			// Preview must still exist after busy rejection.
			pendingRestoreMu.Lock()
			_, stillPending := pendingRestores[preview.UploadID]
			pendingRestoreMu.Unlock()
			if !stillPending {
				t.Fatal("busy restoreConfirm consumed pending preview")
			}

			// Confirm inside the maintenance lock; one-time confirmation.
			status, confirmMsg, confirmRaw := iv5PostAction(t, client, srv.URL, "restoreConfirm", url.Values{"uploadId": {preview.UploadID}})
			if status != http.StatusOK || !confirmMsg.Success {
				t.Fatalf("restoreConfirm status=%d body=%s", status, confirmRaw)
			}
			var confirmed struct {
				SafetyBackup string                  `json:"safetyBackup"`
				Manifest     database.BackupManifest `json:"manifest"`
			}
			iv5DecodeObj(t, confirmMsg, &confirmed)
			if confirmed.SafetyBackup == "" {
				t.Fatalf("confirm response missing safety backup: %s", confirmRaw)
			}
			if _, err := os.Stat(confirmed.SafetyBackup); err != nil {
				t.Fatalf("safety backup missing: %v", err)
			}
			wantNormalizedTables := 21
			if len(tc.previewExcluded) > 0 {
				// Excluded tables are listed under Excluded, not Tables; the
				// normalized layout still covers the full 21-table set.
				wantNormalizedTables = 21 - len(tc.previewExcluded)
			}
			if confirmed.Manifest.SchemaLayout != "s-ui-21" || len(confirmed.Manifest.Tables) != wantNormalizedTables || !apiManifestHasTable(confirmed.Manifest, "traffic_checkpoints") {
				t.Fatalf("normalized confirm manifest = layout:%q tables:%d (want s-ui-21/%d) checkpoint:%v excluded=%v",
					confirmed.Manifest.SchemaLayout, len(confirmed.Manifest.Tables), wantNormalizedTables, apiManifestHasTable(confirmed.Manifest, "traffic_checkpoints"), confirmed.Manifest.Excluded)
			}
			if len(tc.previewExcluded) > 0 && fmt.Sprint(confirmed.Manifest.Excluded) != fmt.Sprint(tc.previewExcluded) {
				t.Fatalf("normalized confirm excluded = %v, want %v", confirmed.Manifest.Excluded, tc.previewExcluded)
			}
			// Safety backup is the actual pre-restore current 21-table state,
			// including the old stale idempotency row.
			safetyManifest, err := database.InspectBackup(confirmed.SafetyBackup)
			if err != nil {
				t.Fatalf("InspectBackup safety: %v", err)
			}
			if safetyManifest.SchemaLayout != "s-ui-21" || len(safetyManifest.Tables) != 21 || !apiManifestHasTable(*safetyManifest, "traffic_checkpoints") {
				t.Fatalf("safety backup manifest = layout:%q tables:%d checkpoint:%v", safetyManifest.SchemaLayout, len(safetyManifest.Tables), apiManifestHasTable(*safetyManifest, "traffic_checkpoints"))
			}
			safetyIdem := iv5DecodeTableRows(t, confirmed.SafetyBackup, "client_idempotencies")
			foundStale := false
			for _, row := range safetyIdem {
				if row["idem_key"] == "api-stale-check" && row["actor_id"] == float64(1) {
					foundStale = true
				}
			}
			if !foundStale {
				t.Fatalf("safety backup missing pre-restore idempotency row: %+v", safetyIdem)
			}

			// Verify actual restored target through production readers and raw data.
			iv5VerifyLegacyFixtureRestored(t, database.GetDB(), tc.expectStats, tc.expectSentinel)

			// The old panel cookie must not be assumed valid after a restore that
			// replaces the admin table. Perform a fresh real login before checking
			// that the one-time upload id cannot be confirmed again.
			freshJar, _ := cookiejar.New(nil)
			freshClient := srv.Client()
			freshClient.Jar = freshJar
			iv5LoginReal(t, srv, freshClient, "admin", "admin")
			status, replayMsg, replayRaw := iv5PostAction(t, freshClient, srv.URL, "restoreConfirm", url.Values{"uploadId": {preview.UploadID}})
			if status == http.StatusUnauthorized {
				// A restore may replace the admin subject; an authentication refusal
				// is also a rejection, not a successful replay.
				return
			}
			if replayMsg.Success {
				t.Fatalf("repeated restoreConfirm succeeded: %s", replayRaw)
			}
		})
	}
}

func TestIntegrationV503AmbiguousLegacyFixtureHTTPPreviewRejected(t *testing.T) {
	fixture := iv5Fixture(t, "02d-19.suibak", iv5Fixture19SHA)
	ambiguous := iv5RewriteExcluded(t, fixture, []string{"client_idempotencies"})
	srv, client := iv5StartAPIServer(t)
	db := database.GetDB()
	iv5LoginReal(t, srv, client, "admin", "admin")

	if err := db.Create(&model.ClientIdempotency{ActorId: 1, IdemKey: "check-stale", RequestHash: "hash", Kind: "batch", Result: `{"clientId":42}`}).Error; err != nil {
		t.Fatal(err)
	}
	status, previewMsg, previewRaw := iv5MultipartUpload(t, client, srv.URL, "backup", "ambiguous-19.suibak", ambiguous, "/api/restorePreview")
	if status == http.StatusUnauthorized {
		t.Fatalf("real authorized preview got 401: %s", previewRaw)
	}
	if previewMsg.Success {
		t.Fatalf("ambiguous 19+excluded client_idempotencies was accepted by real HTTP preview: %s", previewRaw)
	}
	if !strings.Contains(previewMsg.Msg, "indistinguishable") {
		t.Fatalf("ambiguous preview error = %q, want indistinguishable-layout refusal", previewMsg.Msg)
	}
	// Rejected preview leaves the live database and stale idempotency row intact.
	var stale int64
	db.Model(&model.ClientIdempotency{}).Where("actor_id = ? AND idem_key = ?", 1, "check-stale").Count(&stale)
	if stale != 1 {
		t.Fatalf("rejected preview changed target stale idempotency row: count=%d", stale)
	}
	pendingRestoreMu.Lock()
	pendingCount := len(pendingRestores)
	pendingRestoreMu.Unlock()
	if pendingCount != 0 {
		t.Fatalf("rejected ambiguous preview created %d pending restore(s)", pendingCount)
	}
}
