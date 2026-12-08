package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/autumnsgrove/outpost/internal/store"
)

// A plan that has come due rents the server, with no button pressed and nobody
// awake. That is the whole feature.
func TestAPlannedStartRentsWhenItsTimeComes(t *testing.T) {
	h := newHarness(t)
	at := h.clock.Add(2 * time.Hour)
	if err := h.o.ScheduleStart(context.Background(), at, 0); err != nil {
		t.Fatalf("schedule: %v", err)
	}

	// Still an hour and a half to go: nothing is rented, and nothing should be.
	h.clock = h.clock.Add(30 * time.Minute)
	h.tick(t)
	if got := h.mustState(t); got != store.Offline {
		t.Fatalf("state before the planned hour = %s, want OFFLINE", got)
	}
	if h.servers.count() != 0 {
		t.Fatalf("rented %d server(s) early", h.servers.count())
	}

	// The hour arrives.
	h.clock = h.clock.Add(90 * time.Minute)
	h.tick(t)
	if got := h.mustState(t); got != store.Provisioning {
		t.Fatalf("state at the planned hour = %s, want PROVISIONING", got)
	}
	if h.servers.count() != 1 {
		t.Fatalf("expected one rent, got %d", h.servers.count())
	}
	if _, ok, err := h.o.ScheduleInfo(); err != nil || ok {
		t.Fatalf("the plan survived the rent (ok=%v, err=%v)", ok, err)
	}
	if says := eventsOfKind(t, h, "schedule"); len(says) == 0 || !strings.Contains(says[0], "renting now") {
		t.Fatalf("the trail does not say the plan fired: %v", says)
	}
}

// The hold travels with the start. Without it the plan would be worth little:
// the server comes up at the hour somebody said they would join, then deletes
// itself thirty minutes before they actually do.
func TestAPlannedStartCarriesItsHold(t *testing.T) {
	h := newHarness(t)
	if err := h.o.ScheduleStart(context.Background(), h.clock.Add(time.Hour), 6*time.Hour); err != nil {
		t.Fatalf("schedule: %v", err)
	}

	h.clock = h.clock.Add(time.Hour)
	h.tick(t)
	if got := h.mustState(t); got != store.Provisioning {
		t.Fatalf("state = %s, want PROVISIONING", got)
	}
	st, err := h.store.GetState()
	if err != nil {
		t.Fatal(err)
	}
	if st.IdleExtensionSec != int64(6*time.Hour/time.Second) {
		t.Fatalf("hold = %ds, want 6h on the row the rent wrote", st.IdleExtensionSec)
	}

	// And it is the clock Tick enforces, not a number in a log line.
	h.probeErr = nil
	h.players = 0
	h.tick(t) // RUNNING with nobody on: the idle clock starts
	h.clock = h.clock.Add(2 * time.Hour)
	h.tick(t)
	// Idle after the grace period, but alive: the usual clock would have deleted
	// this server an hour and a half ago.
	if got := h.mustState(t); got != store.Idle {
		t.Fatalf("state two hours into a six-hour hold = %s, want IDLE", got)
	}
	h.clock = h.clock.Add(4*time.Hour + time.Minute)
	h.tick(t)
	if got := h.mustState(t); got != store.Terminating {
		t.Fatalf("state past the hold = %s, want TERMINATING", got)
	}
}

// A plan that fires while the server is already up is not a second rent. The
// hold, though, is exactly what still matters: somebody planned to be reachable
// at that hour, and they are asleep.
func TestAPlanThatFiresOnALiveServerAppliesItsHoldAndStops(t *testing.T) {
	h := newHarness(t)
	h.live(t)

	if err := h.o.ScheduleStart(context.Background(), h.clock.Add(time.Hour), 5*time.Hour); err != nil {
		t.Fatalf("schedule: %v", err)
	}
	// Scheduling while live is allowed on purpose, and it is the common case:
	// what is being planned is a start, and there is already a server.
	if h.servers.count() != 1 {
		t.Fatalf("servers = %d, want the one already running", h.servers.count())
	}

	h.clock = h.clock.Add(time.Hour)
	h.tick(t)
	if h.servers.count() != 1 {
		t.Fatalf("a plan on a live server rented another one: %d", h.servers.count())
	}
	st, err := h.store.GetState()
	if err != nil {
		t.Fatal(err)
	}
	if st.IdleExtensionSec != int64(5*time.Hour/time.Second) {
		t.Fatalf("hold = %ds, want 5h", st.IdleExtensionSec)
	}
	if _, ok, err := h.o.ScheduleInfo(); err != nil || ok {
		t.Fatalf("the plan survived (ok=%v, err=%v)", ok, err)
	}
}

// A daemon that was not running at the hour does not rent the next time it
// wakes. An hour of slack covers a restart or an update; a day does not.
func TestAPlannedStartIsNotHonouredHoursLate(t *testing.T) {
	h := newHarness(t)
	at := h.clock.Add(time.Hour)
	if err := h.o.ScheduleStart(context.Background(), at, 0); err != nil {
		t.Fatalf("schedule: %v", err)
	}

	h.clock = h.clock.Add(6 * time.Hour)
	h.tick(t)
	if got := h.mustState(t); got != store.Offline {
		t.Fatalf("state = %s, want OFFLINE: a plan four hours late is not the plan", got)
	}
	if h.servers.count() != 0 {
		t.Fatalf("rented %d server(s) hours late", h.servers.count())
	}
	if _, ok, err := h.o.ScheduleInfo(); err != nil || ok {
		t.Fatalf("the missed plan is still pending (ok=%v, err=%v)", ok, err)
	}
	if says := eventsOfKind(t, h, "schedule"); len(says) == 0 || !strings.Contains(says[0], "missed") {
		t.Fatalf("the trail does not say the plan was missed: %v", says)
	}
}

// A failed rent spends the plan. Retrying every twenty seconds is a coin flip on
// somebody's bill, not a thing that was asked for.
func TestAFailedPlannedStartIsReportedAndDoesNotRetry(t *testing.T) {
	h := newHarness(t)
	if err := h.o.ScheduleStart(context.Background(), h.clock.Add(time.Hour), 0); err != nil {
		t.Fatalf("schedule: %v", err)
	}
	h.servers.createErr = context.DeadlineExceeded

	h.clock = h.clock.Add(time.Hour)
	h.tick(t)
	if errors := eventsOfKind(t, h, "error"); len(errors) == 0 || !strings.Contains(errors[0], "planned start") {
		t.Fatalf("a failed planned start said nothing: %v", errors)
	}
	if h.servers.count() != 0 {
		t.Fatalf("a failed rent left %d server(s)", h.servers.count())
	}
	// A second pass must not rent again, even though nothing is rented.
	h.servers.createErr = nil
	h.clock = h.clock.Add(time.Minute)
	h.tick(t)
	if h.servers.count() != 0 {
		t.Fatalf("a spent plan rented on a later pass: %d", h.servers.count())
	}
}

// ERROR with a server on it is the one state a plan cannot help: the world is
// not saved, and renting a second server would orphan the first.
func TestSchedulingIsRefusedWhenAWorldStillNeedsSaving(t *testing.T) {
	h := newHarness(t)
	if err := h.store.SetState(store.ServerState{State: store.Error, VPSID: "9"}); err != nil {
		t.Fatal(err)
	}

	err := h.o.ScheduleStart(context.Background(), h.clock.Add(time.Hour), 0)
	if err == nil || !strings.Contains(err.Error(), "outpost stop") {
		t.Fatalf("schedule in ERROR = %v, want a refusal naming the cure", err)
	}
}

// A plan in the past is a typo, and a zero-length hold is the usual clock.
func TestSchedulingRefusesThePastAndTheAbsurd(t *testing.T) {
	h := newHarness(t)
	if err := h.o.ScheduleStart(context.Background(), h.clock.Add(-time.Minute), 0); err == nil {
		t.Fatal("scheduled a start in the past")
	}
	if err := h.o.ScheduleStart(context.Background(), h.clock.Add(time.Hour), 13*time.Hour); err == nil {
		t.Fatal("scheduled a hold past server.max_extend")
	}
	if _, ok, _ := h.o.ScheduleInfo(); ok {
		t.Fatal("a refused schedule was stored anyway")
	}
}

// Cancelling clears the plan and says so once.
func TestCancellingAPlanForgetsIt(t *testing.T) {
	h := newHarness(t)
	if err := h.o.ScheduleStart(context.Background(), h.clock.Add(time.Hour), 3*time.Hour); err != nil {
		t.Fatalf("schedule: %v", err)
	}
	if err := h.o.CancelSchedule(context.Background()); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if _, ok, _ := h.o.ScheduleInfo(); ok {
		t.Fatal("the plan survived the cancel")
	}
	h.clock = h.clock.Add(2 * time.Hour)
	h.tick(t)
	if h.servers.count() != 0 {
		t.Fatal("a cancelled plan rented a server")
	}
	if err := h.o.CancelSchedule(context.Background()); err == nil {
		t.Fatal("cancelling nothing was reported as success")
	}
}

// The page's plan and the shell's share one reading, which is what keeps the
// countdown honest.
func TestScheduleInfoReadsWhatWasWritten(t *testing.T) {
	h := newHarness(t)
	at := h.clock.Add(90 * time.Minute).Truncate(time.Second)
	if err := h.o.ScheduleStart(context.Background(), at, 4*time.Hour); err != nil {
		t.Fatalf("schedule: %v", err)
	}
	got, ok, err := h.o.ScheduleInfo()
	if err != nil || !ok {
		t.Fatalf("info: ok=%v err=%v", ok, err)
	}
	if !got.At.Equal(at) {
		t.Fatalf("at = %s, want %s", got.At, at)
	}
	if got.HoldSeconds != int64(4*time.Hour/time.Second) {
		t.Fatalf("hold = %d, want 4h", got.HoldSeconds)
	}
	if got.CapSeconds != int64(12*time.Hour/time.Second) {
		t.Fatalf("cap = %d, want 12h", got.CapSeconds)
	}
}

// A plan this build cannot read back must not stop the loop. Tick returns before
// the state switch, so a propagated error here would leave a rented server with no
// idle shutdown and no world save — the worst failure this daemon has.
func TestAnUnreadablePlanIsForgottenInsteadOfStoppingTheLoop(t *testing.T) {
	h := newHarness(t)
	h.live(t)
	if err := h.store.MetaSet(metaScheduleAt, "not-a-time"); err != nil {
		t.Fatal(err)
	}

	// h.tick fails the test on an error, which is the first half of the assertion.
	h.tick(t)
	if _, ok, err := h.o.ScheduleInfo(); err != nil || ok {
		t.Fatalf("the unreadable plan was not forgotten (ok=%v, err=%v)", ok, err)
	}
	if errors := eventsOfKind(t, h, "error"); len(errors) == 0 || !strings.Contains(errors[0], "could not be read back") {
		t.Fatalf("the trail does not say the plan was dropped: %v", errors)
	}

	// And the machine still runs: the idle clock ends the session as usual.
	h.clock = h.clock.Add(31 * time.Minute)
	h.tick(t)
	if got := h.mustState(t); got != store.Terminating {
		t.Fatalf("state past the idle limit = %s, want TERMINATING: the loop was wedged", got)
	}
	if err := h.o.CancelSchedule(context.Background()); err == nil {
		t.Fatal("cancelling nothing was reported as success")
	}
}

// A plan that comes due while a rent is in flight is a start that is happening.
// Its hold, though, was not written by whoever pressed Start, and dropping it
// would put the session on the usual clock — the shutdown the plan exists to
// prevent.
func TestAPlanDueDuringProvisioningKeepsItsHold(t *testing.T) {
	h := newHarness(t)
	if _, err := h.o.Start(context.Background(), "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	// Pressed at 12:00, plan for 12:10 with a 6h hold: the rent is still building,
	// and the plan lands before the 15-minute provisioning timeout.
	if err := h.o.ScheduleStart(context.Background(), h.clock.Add(10*time.Minute), 6*time.Hour); err != nil {
		t.Fatalf("schedule: %v", err)
	}
	h.probeErr = errors.New("still loading")

	h.clock = h.clock.Add(10 * time.Minute)
	h.tick(t)
	if got := h.mustState(t); got != store.Provisioning {
		t.Fatalf("state = %s, want PROVISIONING", got)
	}
	st, err := h.store.GetState()
	if err != nil {
		t.Fatal(err)
	}
	if st.IdleExtensionSec != int64(6*time.Hour/time.Second) {
		t.Fatalf("hold = %ds, want 6h written onto the rent in flight", st.IdleExtensionSec)
	}
	if _, ok, err := h.o.ScheduleInfo(); err != nil || ok {
		t.Fatalf("the plan survived (ok=%v, err=%v)", ok, err)
	}

	// It comes up, and the hold is what the idle clock enforces.
	h.probeErr = nil
	h.players = 0
	h.tick(t)
	if got := h.mustState(t); got != store.Running {
		t.Fatalf("state = %s, want RUNNING", got)
	}
	h.clock = h.clock.Add(2 * time.Hour)
	h.tick(t)
	if got := h.mustState(t); got != store.Idle {
		t.Fatalf("state two hours into a six-hour hold = %s, want IDLE", got)
	}
}

// `outpost schedule off` is the cure for a row that cannot be read back; refusing
// to clear it would leave editing SQLite as the only way out.
func TestCancellingAnUnreadablePlanWorks(t *testing.T) {
	h := newHarness(t)
	if err := h.store.MetaSet(metaScheduleAt, "2026-13-45T99:99"); err != nil {
		t.Fatal(err)
	}
	if err := h.o.CancelSchedule(context.Background()); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if at, _ := h.store.MetaGet(metaScheduleAt); at != "" {
		t.Fatalf("the unreadable plan is still there: %q", at)
	}
}
