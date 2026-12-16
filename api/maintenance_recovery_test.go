package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
)

func maintenanceTestPost(t *testing.T, engine *gin.Engine, contentType, body string) Msg {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/maintenance", strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("maintenance status=%d body=%s", rec.Code, rec.Body.String())
	}
	var msg Msg
	if err := json.Unmarshal(rec.Body.Bytes(), &msg); err != nil {
		t.Fatalf("maintenance response decode: %v body=%s", err, rec.Body.String())
	}
	return msg
}

func TestMaintenanceRecoveryRealHandlerStrictFalseOnly(t *testing.T) {
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", t.TempDir()+"/absent.env")
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatal(err)
	}
	diagCore := core.NewCore()
	cfg := service.NewConfigService(diagCore)
	t.Cleanup(func() {
		if diagCore.IsRunning() {
			_ = cfg.StopCore()
		}
		service.NewConfigService(nil)
	})
	if err := (&service.SettingService{}).SetMaintenance(true); err != nil {
		t.Fatal(err)
	}

	handler := &APIHandler{}
	handler.ApiService.ConfigService = *cfg
	engine := gin.New()
	store := cookie.NewStore([]byte("maintenance-test-secret"))
	store.Options(BaseSessionOptions(0))
	engine.Use(sessions.Sessions("s-ui", store))
	engine.POST("/api/:postAction", handler.postHandler)

	// enable=true is rejected and never stops/changes anything.
	for _, tc := range []struct {
		name, ct, body string
	}{
		{"form true", "application/x-www-form-urlencoded", url.Values{"enable": {"true"}}.Encode()},
		{"form missing", "application/x-www-form-urlencoded", ""},
		{"form invalid", "application/x-www-form-urlencoded", url.Values{"enable": {"0"}}.Encode()},
		{"form duplicate", "application/x-www-form-urlencoded", url.Values{"enable": {"false", "false"}}.Encode()},
		{"form extra", "application/x-www-form-urlencoded", url.Values{"enable": {"false"}, "extra": {"1"}}.Encode()},
		{"json true", "application/json", `{"enable":true}`},
		{"json extra", "application/json", `{"enable":false,"x":1}`},
		{"json invalid", "application/json", `{"enable":`},
	} {
		msg := maintenanceTestPost(t, engine, tc.ct, tc.body)
		if msg.Success {
			t.Fatalf("%s unexpectedly succeeded: %+v", tc.name, msg)
		}
		stored, err := (&service.SettingService{}).GetMaintenance()
		if err != nil || !stored {
			t.Fatalf("%s changed maintenance=%v err=%v", tc.name, stored, err)
		}
		if diagCore.IsRunning() {
			t.Fatalf("%s stopped or started core", tc.name)
		}
	}

	// Explicit form enable=false recovers: clears maintenance and starts core.
	msg := maintenanceTestPost(t, engine, "application/x-www-form-urlencoded", url.Values{"enable": {"false"}}.Encode())
	if !msg.Success {
		t.Fatalf("explicit recovery failed: %+v", msg)
	}
	stored, err := (&service.SettingService{}).GetMaintenance()
	if err != nil || stored {
		t.Fatalf("recovery maintenance=%v err=%v", stored, err)
	}
	if !diagCore.IsRunning() {
		t.Fatal("explicit recovery did not start core")
	}
	box := diagCore.GetInstance()

	// true is still rejected while running and must not stop the core.
	msg = maintenanceTestPost(t, engine, "application/x-www-form-urlencoded", url.Values{"enable": {"true"}}.Encode())
	if msg.Success {
		t.Fatalf("enable=true while running succeeded: %+v", msg)
	}
	if !diagCore.IsRunning() || diagCore.GetInstance() != box {
		t.Fatal("rejected enable=true stopped or replaced running core")
	}
	if stored, _ := (&service.SettingService{}).GetMaintenance(); stored {
		t.Fatal("rejected enable=true changed maintenance")
	}

	// Explicit JSON boolean false is also accepted for already-off state.
	msg = maintenanceTestPost(t, engine, "application/json", `{"enable":false}`)
	if !msg.Success {
		t.Fatalf("explicit JSON recovery rejected: %+v", msg)
	}
	if !diagCore.IsRunning() || diagCore.GetInstance() != box {
		t.Fatal("explicit false while running replaced/stopped core")
	}
}
