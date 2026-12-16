package api

import (
	"encoding/json"
	"errors"

	"github.com/alireza0/s-ui/logger"

	"github.com/gin-gonic/gin"
)

const databaseSwitchAuthHooksKey = "DATABASE_SWITCH_AUTH_HOOKS"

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
	if err := advancePanelSessionGenerationAfterSwitch(); err != nil {
		logger.Warning("unable to advance panel session generation during switch failure")
	}
}

// loadTokensForDatabaseSwitch is a test seam around the real LoadTokens /
// ReloadTokens path. Production always reads the switched database; tests only
// override it to simulate a refresh failure (never to inject token values).
var loadTokensForDatabaseSwitch = func(a *APIv2Handler) error {
	tokens, err := a.ApiService.LoadTokens()
	if err != nil {
		return err
	}
	var newTokens []TokenInMemory
	if err := json.Unmarshal(tokens, &newTokens); err != nil {
		return err
	}
	a.tokensMu.Lock()
	a.tokens = newTokens
	a.tokensMu.Unlock()
	return nil
}

func (a *APIv2Handler) clearTokenCache() {
	a.tokensMu.Lock()
	a.tokens = nil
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

func databaseSwitchAuthHooksFor(tokenHandler *APIv2Handler) databaseSwitchAuthHooks {
	return databaseSwitchAuthHooks{
		refresh: func() error {
			tokenErr := tokenHandler.reloadTokensAfterDatabaseSwitch()
			sessionErr := advancePanelSessionGenerationAfterSwitch()
			if tokenErr != nil {
				return tokenErr
			}
			return sessionErr
		},
		abandon: func() {
			if tokenHandler != nil {
				tokenHandler.clearTokenCache()
			}
			if err := advancePanelSessionGenerationAfterSwitch(); err != nil {
				logger.Warning("unable to advance panel session generation during switch failure")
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
