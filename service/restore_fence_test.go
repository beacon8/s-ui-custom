package service

import (
	"sync"
	"testing"
)

func restoreFenceResetForTest(t *testing.T) {
	t.Helper()
	DatabaseSwitchFence.ResetForTest()
	t.Cleanup(DatabaseSwitchFence.ResetForTest)
}

func TestDatabaseSwitchFenceSharedNormalSwitchAndQuarantine(t *testing.T) {
	restoreFenceResetForTest(t)

	const workers = 8
	var wg sync.WaitGroup
	entered := make(chan struct{}, workers)
	release := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, reason := DatabaseSwitchFence.TryEnterNormal()
			if !ok || reason != "" {
				t.Errorf("normal entry rejected: ok=%v reason=%q", ok, reason)
				return
			}
			defer DatabaseSwitchFence.EndNormal()
			entered <- struct{}{}
			<-release
		}()
	}
	for i := 0; i < workers; i++ {
		<-entered
	}
	if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); ok || reason != DatabaseSwitchBusyMessage {
		t.Fatalf("switch while normals active: ok=%v reason=%q", ok, reason)
	}
	close(release)
	wg.Wait()

	if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); !ok || reason != "" {
		t.Fatalf("switch after normals finished: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := DatabaseSwitchFence.TryEnterNormal(); ok || reason != DatabaseSwitchBusyMessage {
		t.Fatalf("normal during switch: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); ok || reason != DatabaseSwitchBusyMessage {
		t.Fatalf("second switch while active: ok=%v reason=%q", ok, reason)
	}
	DatabaseSwitchFence.EndSwitch()

	if ok, reason := DatabaseSwitchFence.TryEnterNormal(); !ok || reason != "" {
		t.Fatalf("normal after switch: ok=%v reason=%q", ok, reason)
	}
	DatabaseSwitchFence.EndNormal()
	DatabaseSwitchFence.EndNormal() // stray release cannot underflow

	DatabaseSwitchFence.Block("manual verification required")
	if ok, reason := DatabaseSwitchFence.TryEnterNormal(); ok || reason != "manual verification required" {
		t.Fatalf("normal while blocked: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); ok || reason != "manual verification required" {
		t.Fatalf("switch while blocked: ok=%v reason=%q", ok, reason)
	}
	DatabaseSwitchFence.ResetForTest()
	if ok, reason := DatabaseSwitchFence.TryEnterNormal(); !ok || reason != "" {
		t.Fatalf("normal after reset: ok=%v reason=%q", ok, reason)
	}
	DatabaseSwitchFence.EndNormal()
}

func TestDatabaseSwitchFenceCountsAfterPanic(t *testing.T) {
	restoreFenceResetForTest(t)

	func() {
		defer func() { _ = recover() }()
		ok, reason := DatabaseSwitchFence.TryEnterNormal()
		if !ok {
			t.Fatalf("normal entry rejected: %q", reason)
		}
		defer DatabaseSwitchFence.EndNormal()
		panic("normal panic")
	}()
	if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); !ok || reason != "" {
		t.Fatalf("normal panic left active slot: ok=%v reason=%q", ok, reason)
	}
	func() {
		defer func() { _ = recover() }()
		defer DatabaseSwitchFence.EndSwitch()
		panic("switch panic")
	}()
	if ok, reason := DatabaseSwitchFence.TryEnterNormal(); !ok || reason != "" {
		t.Fatalf("switch panic left switching set: ok=%v reason=%q", ok, reason)
	}
	DatabaseSwitchFence.EndNormal()
}

func TestDatabaseSwitchFenceGenerationBindsAndRejectsOldTasks(t *testing.T) {
	restoreFenceResetForTest(t)

	generation, ok, reason := DatabaseSwitchFence.CaptureGeneration()
	if !ok || reason != "" || generation != 0 {
		t.Fatalf("initial capture: generation=%d ok=%v reason=%q", generation, ok, reason)
	}
	if ok, reason := DatabaseSwitchFence.TryEnterNormalForGeneration(generation); !ok || reason != "" {
		t.Fatalf("current generation normal entry: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); ok || reason != DatabaseSwitchBusyMessage {
		t.Fatalf("switch with generation task active: ok=%v reason=%q", ok, reason)
	}
	DatabaseSwitchFence.EndNormal()

	if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); !ok || reason != "" {
		t.Fatalf("switch before generation change: ok=%v reason=%q", ok, reason)
	}
	DatabaseSwitchFence.InvalidateGeneration()
	if _, ok, reason := DatabaseSwitchFence.CaptureGeneration(); ok || reason != DatabaseSwitchBusyMessage {
		t.Fatalf("capture during exclusive switch: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := DatabaseSwitchFence.TryEnterNormalForGeneration(generation); ok || reason != DatabaseSwitchBusyMessage {
		t.Fatalf("old generation entry during switch: ok=%v reason=%q", ok, reason)
	}
	DatabaseSwitchFence.EndSwitch()

	next, ok, reason := DatabaseSwitchFence.CaptureGeneration()
	if !ok || reason != "" || next != generation+1 {
		t.Fatalf("capture after switch: generation=%d ok=%v reason=%q", next, ok, reason)
	}
	if ok, reason := DatabaseSwitchFence.TryEnterNormalForGeneration(generation); ok || reason != DatabaseSwitchStaleGenerationMessage {
		t.Fatalf("stale generation normal entry: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := DatabaseSwitchFence.TryEnterNormalForGeneration(next); !ok || reason != "" {
		t.Fatalf("new generation normal entry: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := DatabaseSwitchFence.TryEnterNormal(); !ok || reason != "" {
		t.Fatalf("unguarded normal entry after switch: ok=%v reason=%q", ok, reason)
	}
	DatabaseSwitchFence.EndNormal()
	DatabaseSwitchFence.EndNormal()

	DatabaseSwitchFence.Block("manual verification required")
	if _, ok, reason := DatabaseSwitchFence.CaptureGeneration(); ok || reason != "manual verification required" {
		t.Fatalf("capture while blocked: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := DatabaseSwitchFence.TryEnterNormalForGeneration(next); ok || reason != "manual verification required" {
		t.Fatalf("generation entry while blocked: ok=%v reason=%q", ok, reason)
	}
}
