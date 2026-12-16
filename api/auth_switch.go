package api

import (
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/alireza0/s-ui/logger"

	"github.com/gin-gonic/gin"
)

const databaseSwitchAuthHooksKey = "DATABASE_SWITCH_AUTH_HOOKS"

// panelTokenEpoch is the in-process authorization generation shared by every
// APIv2Handler in this process. Each handler token cache records the epoch it
// loaded; a switch advances the epoch so stale caches reject all tokens without
// keeping global references to old handlers or reading disk/DB per request.
var (
	panelTokenEpoch                   atomic.Uint64
	afterPanelTokensLoadedForTestHook func()
)

func init() {
	panelTokenEpoch.Store(1)
}

func currentPanelTokenEpoch() uint64 {
	return panelTokenEpoch.Load()
}

func advancePanelTokenEpoch() uint64 {
	return panelTokenEpoch.Add(1)
}

type databaseSwitchAuthHooks struct {
	refresh func() error
	abandon func()
}

func setDatabaseSwitchAuthHooks(c *gin.Context, hooks databaseSwitchAuthHooks) {
	c.Set(databaseSwitchAuthHooksKey, hooks)
}

func databaseSwitchAuthHooksFromContext(c *gin.Context) (databaseSwitchAuthHooks, bool) {
	value, ok := c.Get(databaseSwitchAuthHooksKey)
	if !ok {
		return databaseSwitchAuthHooks{}, false
	}
	hooks, ok := value.(databaseSwitchAuthHooks)
	return hooks, ok
}

func refreshDatabaseSwitchAuth(c *gin.Context) error {
	hooks, ok := databaseSwitchAuthHooksFromContext(c)
	if !ok || hooks.refresh == nil {
		return errors.New("database switch authentication refresh is unavailable")
	}
	return hooks.refresh()
}

func abandonDatabaseSwitchAuth(c *gin.Context) {
	if hooks, ok := databaseSwitchAuthHooksFromContext(c); ok && hooks.abandon != nil {
		hooks.abandon()
		return
	}
	advancePanelTokenEpoch()
	if err := advancePanelSessionGenerationAfterSwitch(); err != nil {
		logger.Warning("unable to advance panel session generation during switch failure")
	}
}

// loadTokensSnapshot is the single real LoadTokens + JSON decode path shared
// by normal ReloadTokens and switch refresh. The hook is a test-only pause
// point after a real load/decode and before publication; production is nil.
func (a *APIv2Handler) loadTokensSnapshot() ([]TokenInMemory, error) {
	tokens, err := a.ApiService.LoadTokens()
	if err != nil {
		return nil, err
	}
	var newTokens []TokenInMemory
	if err := json.Unmarshal(tokens, &newTokens); err != nil {
		return nil, err
	}
	if afterPanelTokensLoadedForTestHook != nil {
		afterPanelTokensLoadedForTestHook()
	}
	return newTokens, nil
}

// publishTokensAtEpoch publishes a loaded snapshot only while the in-process
// epoch is still the same epoch that started the load. A late load from an old
// epoch is discarded instead of becoming a fresh cache.
func (a *APIv2Handler) publishTokensAtEpoch(epoch uint64, tokens []TokenInMemory) bool {
	a.tokensMu.Lock()
	defer a.tokensMu.Unlock()
	if epoch == 0 || currentPanelTokenEpoch() != epoch {
		return false
	}
	a.tokens = tokens
	a.tokenEpoch = epoch
	return true
}

// loadTokensForDatabaseSwitch is a test seam around the real switch token
// refresh path. Production always reads the switched database through
// loadTokensSnapshot/publishTokensAtEpoch; tests only override it to simulate
// a refresh failure (never to inject token values).
var loadTokensForDatabaseSwitch = func(a *APIv2Handler) error {
	startEpoch := currentPanelTokenEpoch()
	tokens, err := a.loadTokensSnapshot()
	if err != nil {
		return err
	}
	if !a.publishTokensAtEpoch(startEpoch, tokens) {
		return errors.New("database switch token epoch changed during refresh")
	}
	return nil
}

func (a *APIv2Handler) clearTokenCache() {
	a.tokensMu.Lock()
	a.tokens = nil
	a.tokenEpoch = 0
	a.tokensMu.Unlock()
}

// reloadTokensAfterDatabaseSwitch clears the previous database's token cache
// before loading the switched database, so a load/unmarshal error can never
// leave old tokens usable.
func (a *APIv2Handler) reloadTokensAfterDatabaseSwitch() error {
	if a == nil {
		return nil
	}
	a.clearTokenCache()
	return loadTokensForDatabaseSwitch(a)
}

// databaseSwitchAuthHooksFor returns one-shot hooks for a single switch
// request. refresh advances the process token epoch once, reloads this route's
// handler and advances the session generation once. abandon either performs
// the same one-shot transition when refresh was never attempted, or (after a
// successful refresh that failed a later post-commit step) only clears the
// handler token cache. A failed refresh is terminal: abandon never retries or
// performs a second generation write that could mask the first error.
func databaseSwitchAuthHooksFor(tokenHandler *APIv2Handler) databaseSwitchAuthHooks {
	var mu sync.Mutex
	attempted := false
	refreshSucceeded := false
	var refreshErr error

	return databaseSwitchAuthHooks{
		refresh: func() error {
			mu.Lock()
			defer mu.Unlock()
			if attempted {
				return refreshErr
			}
			attempted = true
			advancePanelTokenEpoch()
			tokenErr := tokenHandler.reloadTokensAfterDatabaseSwitch()
			sessionErr := advancePanelSessionGenerationAfterSwitch()
			if tokenErr != nil {
				if tokenHandler != nil {
					tokenHandler.clearTokenCache()
				}
				refreshErr = tokenErr
				return refreshErr
			}
			if sessionErr != nil {
				if tokenHandler != nil {
					tokenHandler.clearTokenCache()
				}
				refreshErr = sessionErr
				return refreshErr
			}
			refreshSucceeded = true
			return nil
		},
		abandon: func() {
			mu.Lock()
			defer mu.Unlock()
			if !attempted {
				attempted = true
				advancePanelTokenEpoch()
				if tokenHandler != nil {
					tokenHandler.clearTokenCache()
				}
				if err := advancePanelSessionGenerationAfterSwitch(); err != nil {
					logger.Warning("unable to advance panel session generation during switch failure")
				}
				return
			}
			if refreshErr != nil {
				// Preserve the first refresh error and do not retry or mask it
				// with a second session generation write.
				return
			}
			if refreshSucceeded {
				// Auth generation already advanced; clear the newly loaded
				// token cache for quarantine without another generation write.
				if tokenHandler != nil {
					tokenHandler.clearTokenCache()
				}
				refreshSucceeded = false
			}
		},
	}
}

func (a *APIHandler) databaseSwitchAuthHooks() databaseSwitchAuthHooks {
	return databaseSwitchAuthHooksFor(a.apiv2)
}

func (a *APIv2Handler) databaseSwitchAuthHooks() databaseSwitchAuthHooks {
	return databaseSwitchAuthHooksFor(a)
}
