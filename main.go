package main

import (
	"log"
	"os"
	"os/signal"
	"syscall"
	_ "time/tzdata"

	"github.com/alireza0/s-ui/app"
	"github.com/alireza0/s-ui/cmd"
	"github.com/alireza0/s-ui/service"
)

type runtimeApplication interface {
	Init() error
	Start() error
	RestartApp()
	Stop()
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
	// Trap shutdown signals
	signal.Notify(sigCh, syscall.SIGHUP, syscall.SIGTERM)
	for {
		sig := <-sigCh

		switch sig {
		case syscall.SIGHUP:
			application.RestartApp()
		default:
			application.Stop()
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
