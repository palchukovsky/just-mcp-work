// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runmanager

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/palchukovsky/just-mcp-work/internal/executor"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

func TestManagerReleasesFinishedRunsAndReportsCompletion(t *testing.T) {
	store := newStore(t)
	var finished atomic.Int64
	manager := New(func() { finished.Add(1) }, 0)
	run, runID := startHelper(t, store, "exit")
	if err := manager.Start(run); err != nil {
		t.Fatal(err)
	}
	run.Wait(context.Background())
	waitFor(t, func() bool {
		_, live := manager.Get(runID)
		return !live && finished.Load() == 1
	}, "run released and completion reported")
	if err := manager.Start(run); err != nil {
		t.Fatalf("re-registering a terminal run = %v, want nil", err)
	}
	if _, live := manager.Get(runID); live {
		t.Fatal("terminal run must not be tracked")
	}
	if _, retained := manager.Terminal(runID); retained {
		t.Fatal("terminal run with persisted metadata must not be retained")
	}
}

func TestManagerLimitsAndSerializesTerminalRepair(t *testing.T) {
	store := newStore(t)
	manager := New(nil, 2)
	for range 3 {
		run, runID := startHelper(t, store, "exit")
		<-run.Done()
		manager.terminal[runID] = run
	}

	manager.repairMu.Lock()
	repaired, err := manager.RepairTerminals()
	manager.repairMu.Unlock()
	if err != nil || repaired != 0 || len(manager.terminal) != 3 {
		t.Fatalf("concurrent repair = %d, %v; retained = %d", repaired, err, len(manager.terminal))
	}

	repaired, err = manager.RepairTerminals()
	if err != nil || repaired != 2 || len(manager.terminal) != 1 {
		t.Fatalf("bounded repair = %d, %v; retained = %d", repaired, err, len(manager.terminal))
	}
	repaired, err = manager.RepairTerminals()
	if err != nil || repaired != 1 || len(manager.terminal) != 0 {
		t.Fatalf("remaining repair = %d, %v; retained = %d", repaired, err, len(manager.terminal))
	}
}

func TestManagerRejectsExcessAndDuplicateRuns(t *testing.T) {
	store := newStore(t)
	manager := New(nil, 2)
	defer shutdown(t, manager)
	first, firstID := startHelper(t, store, "sleep")
	second, _ := startHelper(t, store, "sleep")
	third, _ := startHelper(t, store, "sleep")
	defer stop(t, third)
	if err := manager.Start(first); err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(second); err != nil {
		t.Fatal(err)
	}
	err := manager.Start(third)
	if err == nil || !strings.Contains(err.Error(), "too many concurrent runs: limit is 2") {
		t.Fatalf("third run = %v, want concurrency limit error", err)
	}
	if err := manager.Start(first); err == nil ||
		!strings.Contains(err.Error(), "already managed") {
		t.Fatalf("duplicate run = %v, want already-managed error", err)
	}
	if _, live := manager.Get(firstID); !live {
		t.Fatal("first run must stay tracked")
	}
	if err := manager.Start(nil); err == nil {
		t.Fatal("nil run must be rejected")
	}
}

func TestManagerReservationsApplyConcurrencyBeforeStart(t *testing.T) {
	manager := New(nil, 1)
	_, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	if err := manager.Reserve("first", cancel); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reserve("second", cancel); err == nil ||
		!strings.Contains(err.Error(), "too many concurrent runs") {
		t.Fatalf("second reservation = %v, want concurrency limit error", err)
	}
	manager.Release("first")
	if err := manager.Reserve("second", cancel); err != nil {
		t.Fatalf("reservation after release = %v", err)
	}
}

//nolint:gocyclo // The same assertions cover release and both promotion paths.
func TestManagerCancellableReservations(t *testing.T) {
	for _, mode := range []string{"release", "promote", "finished"} {
		t.Run(mode, func(t *testing.T) {
			manager := New(nil, 1)
			run, runID := startHelper(t, newStore(t), "sleep")
			defer stop(t, run)
			if mode == "finished" {
				stop(t, run)
			}
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			if err := manager.Reserve(runID, cancel); err != nil {
				t.Fatal(err)
			}
			if err := manager.Reserve(runID, cancel); err == nil {
				t.Fatal("duplicate reservation accepted")
			}
			cause := errors.New("stop launching")
			resolved, ok, err := manager.CancelLaunch(runID, cause)
			if err != nil || !ok || !errors.Is(context.Cause(ctx), cause) {
				t.Fatalf("cancel reservation = %v, %v, cause = %v", ok, err, context.Cause(ctx))
			}
			select {
			case <-resolved:
				t.Fatal("reservation resolved before release or promotion")
			default:
			}
			if mode == "release" {
				manager.Release(runID)
			} else {
				startErr := manager.Start(run)
				if mode == "promote" {
					if !errors.Is(startErr, cause) {
						t.Errorf("cancelled promotion = %v, want supplied cause", startErr)
					}
					select {
					case <-resolved:
						t.Error("cancelled promotion resolved a live reservation")
					default:
					}
					if _, live := manager.Get(runID); live {
						t.Error("cancelled promotion registered a live run")
					}
					if err := manager.Reserve("excess", cancel); err == nil {
						t.Error("refused promotion released concurrency slot")
					}
					stop(t, run)
					if err := manager.Start(run); err != nil {
						t.Fatal(err)
					}
				} else if startErr != nil {
					t.Fatal(startErr)
				}
			}
			select {
			case <-resolved:
			case <-time.After(time.Second):
				t.Fatal("reservation resolution was not signalled")
			}
			manager.Release(runID)
			if _, ok, err := manager.CancelLaunch(runID, cause); err != nil || ok {
				t.Fatalf("cancel resolved launch = %t, %v", ok, err)
			}
			if ch, ok, err := manager.CancelLaunch("unknown", cause); err != nil || ok || ch != nil {
				t.Fatalf("cancel unknown launch = %v, %t, %v", ch, ok, err)
			}
		})
	}
}

func TestManagerRejectsNilLaunchCancellationCause(t *testing.T) {
	manager := New(nil, 1)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	if err := manager.Reserve("launch", cancel); err != nil {
		t.Fatal(err)
	}
	defer manager.Release("launch")
	resolved, reserved, err := manager.CancelLaunch("launch", nil)
	if err == nil || err.Error() != "launch cancellation cause is required" ||
		resolved != nil || reserved {
		t.Fatalf("nil cancellation cause = %v, %t, %v", resolved, reserved, err)
	}
	if ctx.Err() != nil {
		t.Fatalf("nil cause cancelled the launch: %v", context.Cause(ctx))
	}
	called := false
	if err := manager.WithLaunchGate(
		t.Context(),
		"launch",
		func() { called = true },
	); err != nil || !called {
		t.Fatalf("gate after refused cancellation = %v, called = %t", err, called)
	}
	if err := manager.Reserve("excess", cancel); err == nil {
		t.Fatal("refused cancellation released the reservation")
	}
}

func TestManagerPromotedReservationSurvivesRelease(t *testing.T) {
	manager := New(nil, 1)
	run, runID := startHelper(t, newStore(t), "sleep")
	defer stop(t, run)
	_, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	if err := manager.Reserve(runID, cancel); err != nil {
		t.Fatal(err)
	}
	defer manager.Release(runID)
	if err := manager.Start(run); err != nil {
		t.Fatal(err)
	}
	manager.Release(runID)
	if got, live := manager.Get(runID); !live || got != run {
		t.Fatal("release removed the promoted run")
	}
	if err := manager.Reserve("excess", cancel); err == nil {
		t.Fatal("release freed the promoted run's concurrency slot")
	}
}

func TestManagerCancelledLaunchGate(t *testing.T) {
	manager := New(nil, 1)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	if err := manager.Reserve("launch", cancel); err != nil {
		t.Fatal(err)
	}
	defer manager.Release("launch")
	cause := errors.New("cancel at admission")
	if _, _, err := manager.CancelLaunch("launch", cause); err != nil {
		t.Fatal(err)
	}
	called := false
	err := manager.WithLaunchGate(t.Context(), "launch", func() { called = true })
	if !errors.Is(err, cause) || called || !errors.Is(context.Cause(ctx), cause) {
		t.Fatalf("cancelled gate = %v, called = %t, want supplied cause without spawn", err, called)
	}
}

func TestManagerShutdownCoordinatorsRespectDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := New(nil, 1)
		_, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		if err := manager.Reserve("unresolved", cancel); err != nil {
			t.Fatal(err)
		}
		ctx, expire := context.WithCancel(t.Context())
		expire()
		for range 8 {
			manager.Shutdown(ctx)
		}
		synctest.Wait()
	})
}

func TestManagerShutdownStopsRunsAndFinalizesLedger(t *testing.T) {
	store := newStore(t)
	manager := New(nil, 0)
	run, runID := startHelper(t, store, "sleep")
	if err := manager.Start(run); err != nil {
		t.Fatal(err)
	}
	shutdown(t, manager)
	assertShutdownRun(t, store, manager, runID)
}

func assertShutdownRun(t *testing.T, store *runstore.Store, manager *Manager, runID string) {
	t.Helper()
	meta, err := store.Get(runID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Status != runstore.StatusCancelled || meta.Error != "server shutdown" {
		t.Fatalf("meta after shutdown = %#v, want cancelled by server shutdown", meta)
	}
	if runstore.ProcessMatches(meta.PID, meta.ProcessIdentity) {
		t.Fatalf("process %d survived shutdown", meta.PID)
	}
	if _, live := manager.Get(runID); live {
		t.Fatal("stopped run must not stay tracked")
	}
}

func TestManagerShutdownCancelsAndWaitsForLaunch(t *testing.T) {
	manager := New(nil, 0)
	launchCtx, cancelLaunch := context.WithCancelCause(context.Background())
	defer cancelLaunch(nil)
	if err := manager.Reserve("launching", cancelLaunch); err != nil {
		t.Fatal(err)
	}
	defer manager.Release("launching")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		manager.Shutdown(ctx)
		close(done)
	}()
	select {
	case <-launchCtx.Done():
	case <-ctx.Done():
		t.Fatal("shutdown did not cancel launch reservation")
	}
	if cause := context.Cause(launchCtx); !errors.Is(cause, ErrServerShutdown) {
		t.Fatalf("launch cancellation cause = %v, want server shutdown", cause)
	}
	select {
	case <-done:
		t.Fatal("Shutdown returned before launch reservation was released")
	case <-time.After(50 * time.Millisecond):
	}
	if err := manager.Reserve("after-shutdown", cancelLaunch); err == nil ||
		!strings.Contains(err.Error(), "server is shutting down") {
		t.Fatalf("reservation after shutdown = %v, want shutting down rejection", err)
	}
	manager.Release("launching")
	manager.Release("launching")
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("Shutdown did not return after launch reservation was released")
	}
}

func TestManagerLaunchGateRefusesCancelledContext(t *testing.T) {
	manager := New(nil, 1)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	if err := manager.Reserve("launch", cancel); err != nil {
		t.Fatal(err)
	}
	defer manager.Release("launch")
	cause := errors.New("request cancelled before admission")
	cancel(cause)

	called := false
	err := manager.WithLaunchGate(ctx, "launch", func() { called = true })
	if !errors.Is(err, cause) || called {
		t.Errorf(
			"cancelled context gate = %v, called = %t, want supplied cause without start",
			err,
			called,
		)
	}
	if err := manager.Reserve("excess", cancel); err == nil {
		t.Error("refused gate released the reservation")
	}
}

func TestManagerLaunchGateRefusesAfterShutdown(t *testing.T) {
	manager := New(nil, 0)
	shutdown(t, manager)
	called := false
	err := manager.WithLaunchGate(t.Context(), "launch", func() { called = true })
	if !errors.Is(err, ErrServerShutdown) || called {
		t.Fatalf("launch after shutdown = %v, called = %t, want refusal without start", err, called)
	}
}

//nolint:gocyclo // Keep admission, refusal and reservation ordering in one lifecycle assertion.
func TestManagerShutdownWaitsForGatedStart(t *testing.T) {
	store := newStore(t)
	var finished atomic.Int64
	manager := New(func() { finished.Add(1) }, 0)
	handle, err := store.Begin(runstore.Meta{TaskID: "test:sleep"})
	if err != nil {
		t.Fatal(err)
	}
	launchCtx, cancelLaunch := context.WithCancelCause(context.Background())
	defer cancelLaunch(nil)
	if reserveErr := manager.Reserve(handle.Meta.RunID, cancelLaunch); reserveErr != nil {
		t.Fatal(reserveErr)
	}
	defer manager.Release(handle.Meta.RunID)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	started := make(chan error, 1)
	var run *executor.Run
	go func() {
		var startErr error
		gateErr := manager.WithLaunchGate(t.Context(), handle.Meta.RunID, func() {
			close(entered)
			select {
			case <-proceed:
			case <-ctx.Done():
				startErr = ctx.Err()
				return
			}
			// #nosec G204,G702 -- fixed test binary and helper selector.
			cmd := exec.CommandContext(
				context.Background(),
				os.Args[0],
				"-test.run=TestManagerHelperProcess",
			)
			cmd.Env = append(os.Environ(), "JMW_RUNMANAGER_HELPER=sleep")
			run, startErr = executor.Start(cmd, handle, executor.Config{
				Timeout: time.Minute,
				Grace:   10 * time.Millisecond,
			})
			if startErr == nil {
				startErr = manager.Start(run)
			}
		})
		started <- errors.Join(gateErr, startErr)
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("start did not enter launch gate")
	}
	done := make(chan struct{})
	go func() {
		manager.Shutdown(ctx)
		close(done)
	}()
	select {
	case <-launchCtx.Done():
	case <-ctx.Done():
		t.Fatal("shutdown did not cancel gated launch reservation")
	}
	select {
	case <-done:
		t.Error("Shutdown returned while an admitted start held its reservation")
	case <-time.After(50 * time.Millisecond):
	}
	close(proceed)
	select {
	case startErr := <-started:
		defer stop(t, run)
		if !errors.Is(startErr, ErrServerShutdown) {
			t.Fatalf("gated process start = %v, want server shutdown", startErr)
		}
	case <-ctx.Done():
		t.Fatal("gated process start did not finish")
	}
	if _, tracked := manager.Get(handle.Meta.RunID); tracked {
		t.Fatal("refused run must not be tracked")
	}
	resolved, reserved, cancelErr := manager.CancelLaunch(handle.Meta.RunID, ErrServerShutdown)
	if cancelErr != nil || !reserved {
		t.Fatalf("cancel refused reservation = %t, %v", reserved, cancelErr)
	}
	select {
	case <-resolved:
		t.Fatal("refused launch resolved before finalization")
	case <-done:
		t.Fatal("Shutdown returned before refused run was stopped")
	default:
	}
	if stopErr := run.StopWithReason(ErrServerShutdown.Error()); stopErr != nil {
		t.Fatal(stopErr)
	}
	if startErr := manager.Start(run); startErr != nil {
		t.Fatal(startErr)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("Shutdown did not stop gated process start")
	}
	assertShutdownRun(t, store, manager, handle.Meta.RunID)
	if got := finished.Load(); got != 0 {
		t.Fatalf("completion callbacks = %d, want none for a refused run", got)
	}
}

func TestManagerStartRefusesWhenShutdownBeginsInsideGate(t *testing.T) {
	store := newStore(t)
	manager := New(nil, 0)
	expired, expire := context.WithCancel(context.Background())
	expire()
	var run *executor.Run
	var runID string
	var startErr error
	gateErr := manager.WithLaunchGate(t.Context(), "launch", func() {
		manager.Shutdown(expired)
		run, runID = startHelper(t, store, "sleep")
		startErr = manager.Start(run)
	})
	if run != nil {
		defer stop(t, run)
	}
	if gateErr != nil {
		t.Fatalf("launch gate = %v, want admitted before shutdown", gateErr)
	}
	if !errors.Is(startErr, ErrServerShutdown) {
		t.Fatalf("start inside closing gate = %v, want server shutdown", startErr)
	}
	if _, tracked := manager.Get(runID); tracked {
		t.Fatal("refused run must not be tracked")
	}
	if stopErr := run.StopWithReason(ErrServerShutdown.Error()); stopErr != nil {
		t.Fatal(stopErr)
	}
	assertShutdownRun(t, store, manager, runID)
}

func TestManagerShutdownStopsLiveRunWhileLaunchGateBlocked(t *testing.T) {
	store := newStore(t)
	manager := New(nil, 0)
	run, runID := startHelper(t, store, "sleep")
	defer stop(t, run)
	if err := manager.Start(run); err != nil {
		t.Fatal(err)
	}
	launchCtx, cancelLaunch := context.WithCancelCause(context.Background())
	defer cancelLaunch(nil)
	const launchID = "blocked-start"
	if err := manager.Reserve(launchID, cancelLaunch); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	started := make(chan error, 1)
	go func() {
		started <- manager.WithLaunchGate(t.Context(), launchID, func() {
			close(entered)
			<-release
			manager.Release(launchID)
		})
	}()
	defer func() {
		close(release)
		if err := <-started; err != nil {
			t.Error(err)
		}
	}()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		manager.Shutdown(ctx)
		close(done)
	}()
	select {
	case <-run.Done():
	case <-ctx.Done():
		t.Fatal("Shutdown did not stop live run while an admitted start was blocked")
	}
	waitFor(t, func() bool {
		_, live := manager.Get(runID)
		return !live
	}, "stopped live run released")
	assertShutdownRun(t, store, manager, runID)
	select {
	case <-launchCtx.Done():
		if !errors.Is(context.Cause(launchCtx), ErrServerShutdown) {
			t.Fatalf("launch cause = %v, want server shutdown", context.Cause(launchCtx))
		}
	case <-ctx.Done():
		t.Fatal("Shutdown did not cancel blocked launch")
	}
	select {
	case <-done:
		if ctx.Err() == nil {
			t.Fatal("Shutdown returned before context expired with an admitted start blocked")
		}
	case <-ctx.Done():
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Shutdown did not return at context expiry with an admitted start blocked")
	}
}

func TestManagerShutdownReturnsWhenReservationUnresolved(t *testing.T) {
	manager := New(nil, 0)
	launchCtx, cancelLaunch := context.WithCancelCause(context.Background())
	defer cancelLaunch(nil)
	if err := manager.Reserve("unresolved", cancelLaunch); err != nil {
		t.Fatal(err)
	}
	defer manager.Release("unresolved")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		manager.Shutdown(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return with an unresolved reservation after context expiry")
	}
	if ctx.Err() == nil {
		t.Fatal("Shutdown returned before context expiry with an unresolved reservation")
	}
	if cause := context.Cause(launchCtx); !errors.Is(cause, ErrServerShutdown) {
		t.Fatalf("unresolved launch cause = %v, want server shutdown", cause)
	}
}

func TestManagerShutdownReturnsWhenContextExpires(t *testing.T) {
	store := newStore(t)
	manager := New(nil, 0)
	run, _ := startHelper(t, store, "sleep")
	if err := manager.Start(run); err != nil {
		t.Fatal(err)
	}
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		manager.Shutdown(expired)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return for an expired context")
	}
	select {
	case <-run.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not stop its live run after returning")
	}
}

func newStore(t *testing.T) *runstore.Store {
	t.Helper()
	root := t.TempDir()
	store, err := runstore.NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func startHelper(t *testing.T, store *runstore.Store, mode string) (*executor.Run, string) {
	t.Helper()
	handle, err := store.Begin(runstore.Meta{TaskID: "test:" + mode})
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G204,G702 -- fixed test binary and helper selector.
	cmd := exec.CommandContext(
		context.Background(),
		os.Args[0],
		"-test.run=TestManagerHelperProcess",
	)
	cmd.Env = append(os.Environ(), "JMW_RUNMANAGER_HELPER="+mode)
	run, err := executor.Start(
		cmd,
		handle,
		executor.Config{Timeout: time.Minute, Grace: 10 * time.Millisecond},
	)
	if err != nil {
		t.Fatal(err)
	}
	return run, handle.Meta.RunID
}

func stop(t *testing.T, run *executor.Run) {
	t.Helper()
	if err := run.Stop(); err != nil {
		t.Fatalf("stop run: %v", err)
	}
}

func shutdown(t *testing.T, manager *Manager) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	manager.Shutdown(ctx)
}

func waitFor(t *testing.T, condition func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestManagerHelperProcess(_ *testing.T) {
	switch os.Getenv("JMW_RUNMANAGER_HELPER") {
	case "exit":
		return
	case "sleep":
		for {
			time.Sleep(time.Hour)
		}
	}
}
