package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/alireza0/s-ui/app"
	"github.com/alireza0/s-ui/cmd"
	"github.com/alireza0/s-ui/service"
)

var runtimeLifecycleWaitBudget = 30 * time.Second

type runtimeApplication interface {
	Init() error
	Start() error
	RestartApp(ctx context.Context) error
	Stop(ctx context.Context) error
}

// newRuntimeApp is a test seam for exercising the real runApp lock lifetime
// without starting network listeners or the core; production always returns
// app.NewApp().
var newRuntimeApp = func() runtimeApplication {
	return app.NewApp()
}

func runApp() {
	runtimeRelease, err := service.AcquireDatabaseRuntimeLock()
	if err != nil {
		log.Fatal(err)
	}
	defer runtimeRelease()

	// A crash between a CLI restore commit and session-generation/finalization
	// leaves a durable restore intent. Fail closed before app.Init/InitDB (or
	// any listener) so the operator verifies through the managed procedure.
	if err := service.CheckPendingRestoreIntent(); err != nil {
		log.Fatal(err)
	}

	application := newRuntimeApp()
	if err := application.Init(); err != nil {
		log.Fatal(err)
	}

	if err := application.Start(); err != nil {
		log.Fatal(err)
	}

	sigCh := make(chan os.Signal, 1)
	// Trap shutdown signals. Dispatch is serial: a failed restart/stop keeps
	// the runtime lock and current lifecycle state, logs the error, and lets a
	// later signal retry with a fresh bounded wait budget.
	signal.Notify(sigCh, syscall.SIGHUP, syscall.SIGTERM)
	for {
		sig := <-sigCh

		switch sig {
		case syscall.SIGHUP:
			ctx, cancel := context.WithTimeout(context.Background(), runtimeLifecycleWaitBudget)
			err := application.RestartApp(ctx)
			cancel()
			if err != nil {
				log.Printf("restart failed: %v; runtime retained for next signal retry", err)
			}
		default:
			ctx, cancel := context.WithTimeout(context.Background(), runtimeLifecycleWaitBudget)
			err := application.Stop(ctx)
			cancel()
			if err != nil {
				log.Printf("stop failed: %v; runtime retained for next signal retry", err)
				continue
			}
			return
		}
	}
}

func main() {
	if len(os.Args) < 2 {
		runApp()
		return
	} else {
		cmd.ParseCmd()
	}
}
