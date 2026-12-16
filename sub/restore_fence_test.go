package sub

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
)

func resetSubscriptionFenceTest(t *testing.T) {
	t.Helper()
	service.DatabaseSwitchFence.ResetForTest()
	clearSubscriptionCacheForTest()
	t.Cleanup(func() {
		service.DatabaseSwitchFence.ResetForTest()
		clearSubscriptionCacheForTest()
	})
}

func TestSubscriptionFenceRejectsBeforeHandlerAndHidesState(t *testing.T) {
	resetSubscriptionFenceTest(t)
	gin.SetMode(gin.TestMode)
	var handlerCalls int
	engine := gin.New()
	group := engine.Group("/sub")
	group.Use(subscriptionFenceMiddleware())
	group.GET("/g/:subid", func(c *gin.Context) {
		handlerCalls++
		c.String(http.StatusOK, "SHOULD-NOT-RUN")
	})
	group.HEAD("/g/:subid", func(c *gin.Context) {
		handlerCalls++
		c.Status(http.StatusOK)
	})

	// Warm the render cache to make sure rejection happens before cache use.
	subscriptionCache.put("warm-key", "CACHED-BODY", []string{"Subscription-Userinfo: up=1"})
	before := subscriptionCache.stats()

	request := func(method string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/sub/g/secret-subid?token=secret-token", nil)
		engine.ServeHTTP(rec, req)
		return rec
	}

	// Switching state: generic non-cacheable non-empty 503.
	if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
		t.Fatalf("enter switch: %q", reason)
	}
	switching := request(http.MethodGet)
	service.DatabaseSwitchFence.EndSwitch()

	if handlerCalls != 0 {
		t.Fatalf("handler called %d times during switch", handlerCalls)
	}
	if switching.Code != http.StatusServiceUnavailable {
		t.Fatalf("switch response status=%d body=%q", switching.Code, switching.Body.String())
	}
	if got := switching.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("switch Cache-Control=%q", got)
	}
	if got := switching.Header().Get("Pragma"); got != "no-cache" {
		t.Fatalf("switch Pragma=%q", got)
	}
	body := switching.Body.String()
	if strings.TrimSpace(body) == "" || strings.Contains(body, "SHOULD-NOT-RUN") || strings.Contains(body, "CACHED-BODY") {
		t.Fatalf("switch body not safe non-empty rejection: %q", body)
	}
	if strings.Contains(body, "secret") || strings.Contains(switching.Header().Get("Subscription-Userinfo"), "up=1") {
		t.Fatalf("switch response leaked request/cache data: body=%q headers=%v", body, switching.Header())
	}

	// Quarantined state: same body/status, never leaks the internal message.
	service.DatabaseSwitchFence.Block("manual verification: injected internal detail")
	quarantined := request(http.MethodGet)
	if quarantined.Code != http.StatusServiceUnavailable || quarantined.Body.String() != body {
		t.Fatalf("quarantine response differs: status=%d body=%q", quarantined.Code, quarantined.Body.String())
	}
	if strings.Contains(quarantined.Body.String(), "manual verification") || strings.Contains(quarantined.Body.String(), "injected") {
		t.Fatalf("quarantine leaked internal message: %q", quarantined.Body.String())
	}
	if got := quarantined.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("quarantine Cache-Control=%q", got)
	}
	head := request(http.MethodHead)
	if head.Code != http.StatusServiceUnavailable || head.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("HEAD rejection status=%d headers=%v", head.Code, head.Header())
	}
	if handlerCalls != 0 {
		t.Fatalf("handler called %d times while blocked/quarantined", handlerCalls)
	}
	if after := subscriptionCache.stats(); after != before {
		t.Fatalf("rejected request touched cache: before=%+v after=%+v", before, after)
	}

	service.DatabaseSwitchFence.ResetForTest()
	ok := request(http.MethodGet)
	if ok.Code != http.StatusOK || ok.Body.String() != "SHOULD-NOT-RUN" || handlerCalls != 1 {
		t.Fatalf("normal request after release: status=%d body=%q calls=%d", ok.Code, ok.Body.String(), handlerCalls)
	}
}

func TestSubscriptionFenceAllowsConcurrentNormalAndReleasesOnPanic(t *testing.T) {
	resetSubscriptionFenceTest(t)
	gin.SetMode(gin.TestMode)
	var panicCalls int
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	engine := gin.New()
	engine.Use(gin.Recovery())
	group := engine.Group("/sub")
	group.Use(subscriptionFenceMiddleware())
	group.GET("/hold/:subid", func(c *gin.Context) {
		entered <- struct{}{}
		<-release
		c.String(http.StatusOK, "ok")
	})
	group.GET("/panic/:subid", func(c *gin.Context) {
		panicCalls++
		panic("injected subscription handler panic")
	})

	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sub/panic/x", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("panic response status=%d", rec.Code)
	}
	if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok || reason != "" {
		t.Fatalf("handler panic left normal slot active: ok=%v reason=%q", ok, reason)
	}
	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sub/hold/x", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("subscription route allowed during switch: status=%d", rec.Code)
	}
	service.DatabaseSwitchFence.EndSwitch()

	// Multiple concurrent normal requests share the gate; a switch fails busy
	// non-blocking without queueing while they are in flight.
	results := make(chan int, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRecorder()
			engine.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/sub/hold/concurrent", nil))
			results <- r.Code
		}()
	}
	<-entered
	<-entered
	if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); ok || reason != service.DatabaseSwitchBusyMessage {
		t.Fatalf("switch while subscription requests in flight: ok=%v reason=%q", ok, reason)
	}
	close(release)
	wg.Wait()
	close(results)
	for code := range results {
		if code != http.StatusOK {
			t.Fatalf("concurrent normal request status=%d", code)
		}
	}
	if panicCalls != 1 {
		t.Fatalf("panic handler calls=%d want 1", panicCalls)
	}
}
