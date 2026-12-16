package api

import (
	"context"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
)

func TestSQLiteImportRollbackWithConfirmedFixture263(t *testing.T) {
	testSQLiteImportFailureSwitchObservation248(t, func(t *testing.T, c *core.Core, principal identity.Principal, up, down string) {
		t.Helper()
		// This synthetic source uses the row ID read from the private SQLite
		// fixture. The original 248/258 principal-only control still uses its
		// original route. Confirmation here does not stand in for panel auth.
		ctx := identity.WithPrincipal(context.Background(), principal)
		ctx = core.WithTrafficOrigin(ctx, core.TrafficOriginPanel, principal.ClientID)
		legacySwitchTCPWithContext(t, c, ctx, principal.Name, up, down)
	}, true, "post_replacement_rollback")
}
