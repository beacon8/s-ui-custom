package service

import (
	"fmt"
	"sync"

	"github.com/alireza0/s-ui/database"

	"gorm.io/gorm"
)

// ConfigTrafficCycleLifecycle is the candidate TrafficCycleJobLifecycle bound
// to one ConfigService instance and one initialized database generation. It
// reuses the existing process lifecycleMu: Acquire holds it until Release so
// ConfigService start/stop/restart/maintenance sequences cannot switch the
// active core/tracker underneath the cycle. A busy transition, stopped core,
// missing active tracker, database handle replacement, target identity change
// or DB failure is refused before sampling with ErrTrafficCycleLifecycleUnproven.
//
// Restore/import admission is deliberately not implemented here. Until the
// shared restore protection is integrated at the holder wiring point, this
// adapter only proves the current running tracker/database pair in isolated
// lifecycle tests and must not be treated as a real database switch guard.
type ConfigTrafficCycleLifecycle struct {
	configService *ConfigService
	boundDB       *gorm.DB
	boundIdentity string

	// pendingStop is guarded by lifecycleMu. It retains the sealed old
	// generation after a successful core stop whose final settlement failed,
	// or after a stop result could not be confirmed, so retries can only use
	// the same tracker/ledger/target.
	pendingStop *trafficCycleStopPending
}

var _ TrafficCycleJobLifecycle = (*ConfigTrafficCycleLifecycle)(nil)

// NewConfigTrafficCycleLifecycle binds the lifecycle adapter to the same
// ConfigService instance that owns start/stop/maintenance transitions and to
// the currently initialized database generation/target identity.
func NewConfigTrafficCycleLifecycle(configService *ConfigService) (*ConfigTrafficCycleLifecycle, error) {
	if configService == nil {
		return nil, fmt.Errorf("%w: config service is nil", ErrTrafficCycleJobInvalid)
	}
	db := database.GetDB()
	if db == nil {
		return nil, fmt.Errorf("%w: database is not initialized", ErrTrafficCycleJobInvalid)
	}
	identity, err := database.UsageBatchTargetIdentity(db)
	if err != nil {
		return nil, fmt.Errorf("%w: database target identity: %v", ErrTrafficCycleJobInvalid, err)
	}
	return &ConfigTrafficCycleLifecycle{
		configService: configService,
		boundDB:       db,
		boundIdentity: identity,
	}, nil
}

func (l *ConfigTrafficCycleLifecycle) refuse(reason string) error {
	return fmt.Errorf("%w: %s", ErrTrafficCycleLifecycleUnproven, reason)
}

// AcquireTrafficCycleTarget non-blockingly takes lifecycleMu and captures the
// currently running Box/SessionTracker plus the bound database generation. The
// returned Release is idempotent and must be called once the cycle attempt
// (including failure) has finished.
func (l *ConfigTrafficCycleLifecycle) AcquireTrafficCycleTarget() (TrafficCycleJobTarget, error) {
	if l == nil || l.configService == nil || l.boundDB == nil {
		return TrafficCycleJobTarget{}, l.refuse("lifecycle adapter is not initialized")
	}
	if !lifecycleMu.TryLock() {
		return TrafficCycleJobTarget{}, l.refuse("core lifecycle transition in progress")
	}
	fail := func(reason string) (TrafficCycleJobTarget, error) {
		lifecycleMu.Unlock()
		return TrafficCycleJobTarget{}, l.refuse(reason)
	}
	if l.pendingStop != nil {
		return fail("previous stop settlement is still pending or unconfirmed")
	}
	coreInstance := corePtr
	if coreInstance == nil || !coreInstance.IsRunning() {
		return fail("core is not running")
	}
	box := coreInstance.GetInstance()
	if box == nil || !coreInstance.IsRunning() || coreInstance.GetInstance() != box {
		return fail("core instance changed during acquisition")
	}
	tracker := box.SessionTracker()
	if tracker == nil {
		return fail("active tracker is nil")
	}
	if tracker.UserRuntimeSnapshot(nil).Instance == "" {
		return fail("active tracker has no instance id")
	}
	db := database.GetDB()
	if db == nil || db != l.boundDB {
		return fail("database generation changed")
	}
	identity, err := database.UsageBatchTargetIdentity(db)
	if err != nil {
		return fail("database target identity unavailable: " + err.Error())
	}
	if identity != l.boundIdentity {
		return fail("database target identity changed")
	}
	var releaseOnce sync.Once
	return TrafficCycleJobTarget{
		Tracker: tracker,
		DB:      db,
		Release: func() {
			releaseOnce.Do(lifecycleMu.Unlock)
		},
	}, nil
}
