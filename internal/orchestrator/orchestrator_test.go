package orchestrator

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/autumnsgrove/outpost/internal/config"
	"github.com/autumnsgrove/outpost/internal/hetzner"
	"github.com/autumnsgrove/outpost/internal/r2"
	"github.com/autumnsgrove/outpost/internal/rcon"
	"github.com/autumnsgrove/outpost/internal/store"
)

// --- fakes -----------------------------------------------------------------

type fakeServers struct {
	mu      sync.Mutex
	nextID  int64
	servers map[string]*hetzner.Server

	// unavailable counts how many create attempts of a type should fail with
	// ErrUnavailable, the way a sold-out plan answers.
	unavailable map[string]int
	// createErr fails Create outright, for errors that must not be retried.
	createErr error
	// created records every server type asked for, in order.
	created []string
	// userData is the cloud-config of every create, so a test can read what the
	// boot was told to install.
	userData []string
	// lostReply creates the server and then reports an error anyway, the way a
	// timed-out HTTP call does when Hetzner placed the order.
	lostReply bool
	// deleteLeavesDeleting makes Delete leave the server listed as "deleting" for
	// this many Gets, like Hetzner's asynchronous delete.
	deleteLeavesDeleting int
}

func newFakeServers() *fakeServers {
	return &fakeServers{servers: map[string]*hetzner.Server{}}
}

func (f *fakeServers) Create(_ context.Context, spec hetzner.CreateRequest) (*hetzner.Server, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.created = append(f.created, spec.ServerType)
	f.userData = append(f.userData, spec.UserData)
	if f.createErr != nil {
		return nil, f.createErr
	}
	if f.unavailable[spec.ServerType] > 0 {
		f.unavailable[spec.ServerType]--
		return nil, hetzner.ErrUnavailable
	}

	f.nextID++
	s := &hetzner.Server{ID: f.nextID, Name: spec.Name, Status: "running"}
	s.PublicNet.IPv4.IP = "203.0.113.10"
	f.servers[strconv.FormatInt(f.nextID, 10)] = s
	if f.lostReply {
		return nil, errors.New("post /servers: context deadline exceeded")
	}
	return s, nil
}

func (f *fakeServers) Get(_ context.Context, id string) (*hetzner.Server, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.servers[id]
	if !ok {
		return nil, hetzner.ErrNotFound
	}
	if s.Status == "deleting" {
		if f.deleteLeavesDeleting > 0 {
			f.deleteLeavesDeleting--
		} else {
			delete(f.servers, id)
			return nil, hetzner.ErrNotFound
		}
	}
	return s, nil
}

func (f *fakeServers) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteLeavesDeleting > 0 {
		if s, ok := f.servers[id]; ok {
			s.Status = "deleting"
		}
		return nil
	}
	delete(f.servers, id)
	return nil
}

func (f *fakeServers) List(context.Context) ([]hetzner.Server, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]hetzner.Server, 0, len(f.servers))
	for _, s := range f.servers {
		out = append(out, *s)
	}
	return out, nil
}

func (f *fakeServers) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.servers)
}

type fakeDNS struct {
	last string
	err  error
}

func (d *fakeDNS) SetA(_ context.Context, ip string) error {
	d.last = ip
	return d.err
}

// fakeAssets answers the one question Start asks of the asset bucket. The
// "default" profile is installed unless a test says otherwise.
type fakeAssets struct {
	objects map[string]bool
	// files holds the contents of the small objects Get is used for, which is the
	// profile's pack.json.
	files map[string]string
}

func newFakeAssets() *fakeAssets {
	return &fakeAssets{
		objects: map[string]bool{
			"mc-assets/profiles/default/server/fabric-server-launch.jar": true,
		},
		files: map[string]string{},
	}
}

func (f *fakeAssets) Get(_ context.Context, bucket, key string) ([]byte, error) {
	if body, ok := f.files[bucket+"/"+key]; ok {
		return []byte(body), nil
	}
	return nil, r2.ErrNotFound
}

func (f *fakeAssets) Stat(_ context.Context, bucket, key string) (r2.Info, error) {
	if f.objects[bucket+"/"+key] {
		return r2.Info{Size: 1}, nil
	}
	return r2.Info{}, r2.ErrNotFound
}

type fakeRemote struct {
	out string
	err error
	// failMatching fails only commands containing this text.
	failMatching string
	// calls records the commands, so tests can assert the world was archived.
	calls []string
}

func (r *fakeRemote) Run(_ context.Context, _ string, cmd string) (string, error) {
	r.calls = append(r.calls, cmd)
	if r.err != nil {
		return "", r.err
	}
	if r.failMatching != "" && strings.Contains(cmd, r.failMatching) {
		return "", errors.New("remote: command failed")
	}
	return r.out, nil
}

func (r *fakeRemote) savedWorld() bool {
	for _, c := range r.calls {
		if strings.Contains(c, "rclone copyto") {
			return true
		}
	}
	return false
}

// --- harness ---------------------------------------------------------------

func testConfig() *config.Config {
	return &config.Config{
		Listen:   "127.0.0.1:0",
		Database: "test.db",
		Server: config.Server{
			AssetBucket:      "mc-assets",
			WorldBucket:      "mc-worlds",
			MCPort:           25565,
			IdleGrace:        config.Duration(10 * time.Minute),
			IdleTimeout:      config.Duration(20 * time.Minute),
			ProvisionTimeout: config.Duration(15 * time.Minute),
			TickInterval:     config.Duration(time.Second),
		},
		Regions: map[string]config.Region{
			// 10 an hour keeps the cost arithmetic easy to read in assertions.
			"eu": {Location: "nbg1", ServerType: "cx23"},
		},
		Cloudflare: config.Cloudflare{ZoneID: "zone", RecordName: "mc.test"},
		Hetzner: config.Hetzner{
			Image:          "ubuntu-24.04",
			SSHKeyID:       1,
			SSHUser:        "root",
			SSHPrivateKey:  "/dev/null",
			ServerNameBase: "outpost",
		},
		R2:        config.R2{AccountID: "account"},
		Tailscale: config.Tailscale{Tags: []string{"tag:outpost"}},
		Secrets: config.Secrets{
			HetznerToken:     "hetzner",
			CloudflareToken:  "cloudflare",
			TailscaleAuthKey: "tskey-test",
			R2AccessKey:      "key",
			R2SecretKey:      "secret",
			APIToken:         "api",
		},
	}
}

type harness struct {
	o       *Orchestrator
	store   *store.Store
	servers *fakeServers
	dns     *fakeDNS
	remote  *fakeRemote
	assets  *fakeAssets

	clock time.Time

	// probe answers the RCON question. Tests set it per scenario.
	players  int
	probeErr error

	// probeAddr records where the last probe was pointed.
	probeAddr string

	// resolveIP/resolveErr control what the tailnet lookup answers.
	resolveIP  string
	resolveErr error
}

func newHarness(t *testing.T) *harness {
	t.Helper()

	st, err := store.Open(t.TempDir() + "/outpost.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	h := &harness{
		store:   st,
		servers: newFakeServers(),
		dns:     &fakeDNS{},
		remote:  &fakeRemote{out: "SIZE=4096\n"},
		assets:  newFakeAssets(),
		clock:   time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC),
		// Loopback so the real rcon.Dial inside persistWorld refuses instantly
		// instead of waiting out a 5s connect timeout on a fake address.
		resolveIP: "127.0.0.1",
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h.o = NewWith(testConfig(), st, log, Deps{
		Servers: h.servers,
		DNS:     h.dns,
		Remote:  h.remote,
		Assets:  h.assets,
		Now:     func() time.Time { return h.clock },
		Probe: func(_ context.Context, addr, _ string) (rcon.Players, error) {
			h.probeAddr = addr
			return rcon.Players{Online: h.players, Max: 20}, h.probeErr
		},
		Resolve: func(context.Context, string) (string, error) {
			return h.resolveIP, h.resolveErr
		},
	})
	return h
}

func (h *harness) mustState(t *testing.T) store.State {
	t.Helper()
	st, err := h.store.GetState()
	if err != nil {
		t.Fatalf("get state: %v", err)
	}
	return st.State
}

func (h *harness) tick(t *testing.T) {
	t.Helper()
	if err := h.o.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
}

// --- tests -----------------------------------------------------------------

func TestFullLifecycleStartsIdlesAndCleansUp(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	if _, err := h.o.Start(ctx, "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	if got := h.mustState(t); got != store.Provisioning {
		t.Fatalf("state after start = %s, want PROVISIONING", got)
	}
	if h.servers.count() != 1 {
		t.Fatalf("expected one server, got %d", h.servers.count())
	}

	// Still booting: RCON is not answering yet.
	h.probeErr = errors.New("connection refused")
	h.tick(t)
	if got := h.mustState(t); got != store.Provisioning {
		t.Fatalf("state while booting = %s, want PROVISIONING", got)
	}

	// RCON answers with nobody on.
	h.probeErr = nil
	h.players = 0
	h.tick(t)
	if got := h.mustState(t); got != store.Running {
		t.Fatalf("state when ready = %s, want RUNNING", got)
	}
	if h.dns.last != "203.0.113.10" {
		t.Fatalf("dns not pointed at the vps: %q", h.dns.last)
	}

	// Five minutes empty is still RUNNING with the clock running.
	h.clock = h.clock.Add(5 * time.Minute)
	h.tick(t)
	if got := h.mustState(t); got != store.Running {
		t.Fatalf("state at 5m empty = %s, want RUNNING", got)
	}

	// Past the grace period: IDLE, still alive.
	h.clock = h.clock.Add(6 * time.Minute)
	h.tick(t)
	if got := h.mustState(t); got != store.Idle {
		t.Fatalf("state at 11m empty = %s, want IDLE", got)
	}

	// Someone comes back before the limit. Clock resets.
	h.players = 2
	h.tick(t)
	if got := h.mustState(t); got != store.Running {
		t.Fatalf("state after rejoining = %s, want RUNNING", got)
	}
	st, _ := h.store.GetState()
	if !st.IdleSince.IsZero() {
		t.Fatalf("idle clock should be cleared, got %s", st.IdleSince)
	}

	// Everybody leaves again and stays gone past grace + timeout.
	h.players = 0
	h.tick(t) // starts the clock
	h.clock = h.clock.Add(31 * time.Minute)
	h.tick(t)
	if got := h.mustState(t); got != store.Terminating {
		t.Fatalf("state past limit = %s, want TERMINATING", got)
	}

	// The shutdown pass archives the world and deletes the server.
	h.tick(t)
	if !h.remote.savedWorld() {
		t.Fatal("world was never archived before deletion")
	}
	if h.servers.count() != 0 {
		t.Fatalf("server still exists after shutdown: %d", h.servers.count())
	}
	if got := h.mustState(t); got != store.Offline {
		t.Fatalf("state after shutdown = %s, want OFFLINE", got)
	}

	// The books are closed. Billed time is start to shutdown: 42 minutes at
	// $10/hr = $7.00, which also proves the clock reset when players rejoined.
	sess, err := h.store.CurrentSession()
	if err != nil || sess == nil {
		t.Fatalf("session: %v", err)
	}
	if sess.EndedAt.IsZero() {
		t.Fatal("session was not closed")
	}
	if got, want := sess.DurationSeconds, int64(42*60); got != want {
		t.Fatalf("billed seconds = %d, want %d", got, want)
	}
	// The cost is the rate the box was rented at, times the time it existed. The
	// rate comes from the plan table, so this stays true when a price changes.
	rate, ok := hetzner.Rate("cx23")
	if !ok {
		t.Fatal("cx23 is not in the plan table")
	}
	if want := rate * 42 * 60 / 3600; math.Abs(sess.CostUSD-want) > 1e-9 {
		t.Fatalf("session cost = %.6f, want %.6f from the plan's rate", sess.CostUSD, want)
	}
	if len(sess.VPSID) == 0 {
		t.Fatal("session lost its server id")
	}

	backups, err := h.store.RecentBackups(5)
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected one backup, got %d (%v)", len(backups), err)
	}
	if backups[0].SizeBytes != 4096 {
		t.Fatalf("backup size = %d, want 4096", backups[0].SizeBytes)
	}
}

func TestExtendKeepsTheServerUpAfterTheLastPlayerLeaves(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	h.players = 2
	if _, err := h.o.Start(ctx, "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	h.tick(t) // RCON answers, so this pass lands in RUNNING with people on
	if got := h.mustState(t); got != store.Running {
		t.Fatalf("state = %s, want RUNNING", got)
	}

	// Pressing it while people are still playing is the point: the plan is to log
	// off afterwards, and the button is for before you go.
	if err := h.o.Extend(ctx, 6*time.Hour); err != nil {
		t.Fatalf("extend: %v", err)
	}
	st, _ := h.store.GetState()
	if want := int64((6 * time.Hour).Seconds()); st.IdleExtensionSec != want {
		t.Fatalf("extension = %ds, want %ds", st.IdleExtensionSec, want)
	}
	if !st.IdleSince.IsZero() {
		t.Fatalf("extending must not start or reset the idle clock, got %s", st.IdleSince)
	}
	// Before the last player leaves there is no deadline to show, only a promise.
	if ext, err := h.o.ExtendInfo(); err != nil || ext.Until != "" {
		t.Fatalf("deadline while people are on = %q (%v), want empty", ext.Until, err)
	}

	// Everybody leaves.
	h.players = 0
	h.tick(t)
	if ext, _ := h.o.ExtendInfo(); ext.Until == "" {
		t.Fatal("the extended clock is running and there is no deadline to show")
	}

	// Half an hour in, the usual clock would have taken it down. It is still up.
	h.clock = h.clock.Add(31 * time.Minute)
	h.tick(t)
	if got := h.mustState(t); got != store.Idle {
		t.Fatalf("state 31m after the last logout = %s, want IDLE", got)
	}

	// Nearly six hours in, still up.
	h.clock = h.clock.Add(5 * time.Hour)
	h.tick(t)
	if got := h.mustState(t); got != store.Idle {
		t.Fatalf("state 5h31m after the last logout = %s, want IDLE", got)
	}

	// Past six hours: the extension expires into the normal path, which saves the
	// world and deletes the server.
	h.clock = h.clock.Add(31 * time.Minute)
	h.tick(t)
	if got := h.mustState(t); got != store.Terminating {
		t.Fatalf("state past the extension = %s, want TERMINATING", got)
	}
	h.tick(t)
	if got := h.mustState(t); got != store.Offline {
		t.Fatalf("state after shutdown = %s, want OFFLINE", got)
	}
	if !h.remote.savedWorld() {
		t.Fatal("a held server must still save its world before it is deleted")
	}

	// Not sticky: the row that outlived the session carries no extension, so the
	// next start is back to the configured clock.
	st, _ = h.store.GetState()
	if st.IdleExtensionSec != 0 {
		t.Fatalf("the extension survived the session: %ds", st.IdleExtensionSec)
	}
}

func TestExtendRefusesWhatItCannotDoAndCancels(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// Nothing rented, nothing to keep up.
	if err := h.o.Extend(ctx, time.Hour); err == nil {
		t.Fatal("extending an offline server should be refused")
	}

	h.players = 1
	if _, err := h.o.Start(ctx, "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	h.tick(t)

	// The cap is the cap, and a refusal names it rather than being mysterious.
	if err := h.o.Extend(ctx, 13*time.Hour); err == nil || !strings.Contains(err.Error(), "12h") {
		t.Fatalf("a 13h request should be refused naming the 12h cap, got %v", err)
	}

	// A second press replaces the first rather than adding to it.
	if err := h.o.Extend(ctx, 2*time.Hour); err != nil {
		t.Fatalf("extend 2h: %v", err)
	}
	if err := h.o.Extend(ctx, 6*time.Hour); err != nil {
		t.Fatalf("extend 6h: %v", err)
	}
	if st, _ := h.store.GetState(); st.IdleExtensionSec != int64((6 * time.Hour).Seconds()) {
		t.Fatalf("extension = %ds, want 6h: two presses added up", st.IdleExtensionSec)
	}

	// Nobody is on, and the extended clock has been running for five hours.
	h.players = 0
	h.tick(t)
	h.clock = h.clock.Add(5 * time.Hour)
	h.tick(t)

	// Asking for less than has already elapsed would end the session on the very
	// next tick, so it is refused rather than obeyed.
	if err := h.o.Extend(ctx, 4*time.Hour); err == nil {
		t.Fatal("an extension shorter than the empty time already run should be refused")
	}
	if err := h.o.Extend(ctx, 7*time.Hour); err != nil {
		t.Fatalf("extend past what has already elapsed: %v", err)
	}
	if st, _ := h.store.GetState(); st.IdleExtensionSec != int64((7 * time.Hour).Seconds()) {
		t.Fatalf("extension = %ds, want 7h", st.IdleExtensionSec)
	}

	// Off hands back to the configured clock, which this session is long past.
	if err := h.o.Extend(ctx, 0); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if st, _ := h.store.GetState(); st.IdleExtensionSec != 0 {
		t.Fatalf("cancel left %ds behind", st.IdleExtensionSec)
	}
	h.tick(t)
	if got := h.mustState(t); got != store.Terminating {
		t.Fatalf("state after cancelling a hold already past the usual limit = %s, want TERMINATING", got)
	}
}

func TestWorldSaveFailureKeepsTheServerAlive(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	if _, err := h.o.Start(ctx, "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	h.probeErr = nil
	h.tick(t)

	if err := h.o.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}
	h.remote.err = errors.New("rclone: 403")

	for i := 0; i < maxWorldSaveAttempts; i++ {
		if err := h.o.Tick(ctx); err != nil {
			t.Fatalf("tick %d: %v", i, err)
		}
	}

	if got := h.mustState(t); got != store.Error {
		t.Fatalf("state = %s, want ERROR", got)
	}
	if h.servers.count() != 1 {
		t.Fatal("server was deleted even though the world was never saved")
	}
	st, _ := h.store.GetState()
	if !strings.Contains(st.LastError, "world save failed") {
		t.Fatalf("state should explain itself, got %q", st.LastError)
	}
}

func TestRetrySucceedsAfterOneFailure(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	if _, err := h.o.Start(ctx, "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	h.tick(t) // running

	if err := h.o.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}

	h.remote.err = errors.New("transient")
	if err := h.o.Tick(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if got := h.mustState(t); got != store.Terminating {
		t.Fatalf("a single failure should keep retrying, state = %s", got)
	}

	h.remote.err = nil
	h.tick(t)
	if got := h.mustState(t); got != store.Offline {
		t.Fatalf("state = %s, want OFFLINE", got)
	}
}

func TestProvisioningTimeoutTearsTheServerDown(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	if _, err := h.o.Start(ctx, "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.probeErr = errors.New("never comes up")
	h.clock = h.clock.Add(16 * time.Minute)
	h.tick(t) // notices the timeout, moves to TERMINATING

	if got := h.mustState(t); got != store.Terminating {
		t.Fatalf("state = %s, want TERMINATING", got)
	}

	h.tick(t) // tears down
	if h.servers.count() != 0 {
		t.Fatal("timed-out server was not deleted")
	}
	if got := h.mustState(t); got != store.Offline {
		t.Fatalf("state = %s, want OFFLINE", got)
	}
}

func TestVanishedServerReturnsToOffline(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	if _, err := h.o.Start(ctx, "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	st, _ := h.store.GetState()
	if err := h.servers.Delete(ctx, st.VPSID); err != nil {
		t.Fatalf("delete: %v", err)
	}

	h.tick(t)
	if got := h.mustState(t); got != store.Offline {
		t.Fatalf("state = %s, want OFFLINE", got)
	}
	sess, _ := h.store.CurrentSession()
	if sess == nil || sess.EndedAt.IsZero() {
		t.Fatal("session should be closed when the server disappears")
	}
}

func TestStartRefusesWhenAlreadyRunning(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	if _, err := h.o.Start(ctx, "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := h.o.Start(ctx, "eu", ""); err == nil {
		t.Fatal("second start should be refused")
	}
}

func TestTickIsIdempotentWhenOffline(t *testing.T) {
	h := newHarness(t)

	for i := 0; i < 5; i++ {
		h.tick(t)
	}
	if got := h.mustState(t); got != store.Offline {
		t.Fatalf("state = %s, want OFFLINE", got)
	}
	if h.servers.count() != 0 {
		t.Fatal("ticking offline should not create anything")
	}
}

func TestStartRefusesWhenTheVPSNeverCameUpHardlyMatters(t *testing.T) {
	// The provisioning timeout must not try to archive a world that was never
	// generated: v1's failure mode was backing up on every death, this is the
	// mirror of it.
	h := newHarness(t)
	if _, err := h.o.Start(context.Background(), "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.probeErr = errors.New("never comes up")
	h.clock = h.clock.Add(16 * time.Minute)
	h.tick(t) // -> TERMINATING
	h.tick(t) // -> OFFLINE

	if h.remote.savedWorld() {
		t.Fatal("a server that never ran should not attempt a world save")
	}
	if got := h.mustState(t); got != store.Offline {
		t.Fatalf("state = %s, want OFFLINE", got)
	}
	if h.servers.count() != 0 {
		t.Fatal("timed-out server was not deleted")
	}
}

func TestStartRefusesFromErrorWithALiveVPS(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	if _, err := h.o.Start(ctx, "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	h.tick(t) // RUNNING
	if err := h.o.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}

	// The world never uploads, so the machine lands in ERROR with the VPS alive.
	h.remote.err = errors.New("rclone: 403")
	for i := 0; i < maxWorldSaveAttempts; i++ {
		h.tick(t)
	}
	if got := h.mustState(t); got != store.Error {
		t.Fatalf("state = %s, want ERROR", got)
	}

	if _, err := h.o.Start(ctx, "eu", ""); err == nil {
		t.Fatal("starting from ERROR with a live server should be refused")
	} else if !strings.Contains(err.Error(), "reset") {
		t.Fatalf("error should say what to do: %v", err)
	}
	if h.servers.count() != 1 {
		t.Fatalf("a second server was rented; %d exist", h.servers.count())
	}
}

func TestStartRefusesWhenHetznerHasAStrayServer(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// SQLite says OFFLINE, Hetzner says otherwise: a lost or restored outpost.db.
	if _, err := h.servers.Create(ctx, hetzner.CreateRequest{Name: "outpost-eu-old"}); err != nil {
		t.Fatalf("seed stray: %v", err)
	}

	if _, err := h.o.Start(ctx, "eu", ""); err == nil {
		t.Fatal("start should be refused while a labelled server exists")
	} else if !strings.Contains(err.Error(), "already exist") {
		t.Fatalf("error should name the problem: %v", err)
	}
	if h.servers.count() != 1 {
		t.Fatalf("a second server was rented; %d exist", h.servers.count())
	}
}

func TestStartIsRefusedWhileAnotherProcessHoldsTheLock(t *testing.T) {
	h := newHarness(t)

	release, ok, err := h.store.TryLock()
	if err != nil || !ok {
		t.Fatalf("lock: %v ok=%v", err, ok)
	}
	defer release()

	if _, err := h.o.Start(context.Background(), "eu", ""); err == nil {
		t.Fatal("start should be refused while another process is renting")
	}
	if h.servers.count() != 0 {
		t.Fatal("a server was rented despite the lock")
	}
}

func TestRCONFailureLimitIsConfigurable(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	h.o.cfg.Server.RCONFailureLimit = 2
	if _, err := h.o.Start(ctx, "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	h.tick(t) // RUNNING

	h.probeErr = errors.New("timed out")
	h.tick(t)
	if got := h.mustState(t); got != store.Running {
		t.Fatalf("one failed probe should not end the session, state = %s", got)
	}
	h.tick(t)
	if got := h.mustState(t); got != store.Terminating {
		t.Fatalf("state at the limit = %s, want TERMINATING", got)
	}
}

func TestStartFallsBackWhenThePreferredSizeIsSoldOut(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	h.servers.unavailable = map[string]int{"cx23": 1}
	h.o.cfg.Regions["eu"] = config.Region{
		Location:      "nbg1",
		ServerType:    "cx23",
		FallbackTypes: []string{"cx33"},
	}

	st, err := h.o.Start(ctx, "eu", "")
	if err != nil {
		t.Fatalf("start should fall back, got %v", err)
	}
	if st.ServerType != "cx33" {
		t.Fatalf("server type = %q, want the fallback", st.ServerType)
	}
	if len(h.servers.created) != 2 || h.servers.created[0] != "cx23" || h.servers.created[1] != "cx33" {
		t.Fatalf("create order = %v", h.servers.created)
	}
	// The session records the rate of the box that was actually rented, not the one
	// that was asked for.
	sess, err := h.store.CurrentSession()
	if err != nil || sess == nil {
		t.Fatalf("session: %v", err)
	}
	if rate, _ := hetzner.Rate("cx33"); sess.HourlyRate != rate {
		t.Fatalf("session rate = %v, want cx33's %v", sess.HourlyRate, rate)
	}
	if got := h.mustState(t); got != store.Provisioning {
		t.Fatalf("state = %s", got)
	}
}

func TestStartDoesNotFallBackOnRealErrors(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	h.servers.createErr = errors.New("invalid token")
	h.o.cfg.Regions["eu"] = config.Region{
		Location: "nbg1", ServerType: "cx23",
		FallbackTypes: []string{"cx33", "cax21"},
	}

	if _, err := h.o.Start(ctx, "eu", ""); err == nil {
		t.Fatal("expected the error")
	}
	if len(h.servers.created) != 1 {
		t.Fatalf("kept trying after a real error: %v", h.servers.created)
	}
}

func TestStartReportsEverySizeItTried(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	h.servers.unavailable = map[string]int{"cx23": 1, "cx33": 1}
	h.o.cfg.Regions["eu"] = config.Region{
		Location: "nbg1", ServerType: "cx23",
		FallbackTypes: []string{"cx33", "cax21"},
	}

	st, err := h.o.Start(ctx, "eu", "")
	if err != nil {
		t.Fatalf("third size should succeed: %v", err)
	}
	if st.ServerType != "cax21" {
		t.Fatalf("type = %q", st.ServerType)
	}
	if len(h.servers.created) != 3 {
		t.Fatalf("tried %v", h.servers.created)
	}
}

func TestProbeUsesTheTailnetAddressNotTheName(t *testing.T) {
	h := newHarness(t)
	h.resolveIP = "100.64.0.5"
	if _, err := h.o.Start(context.Background(), "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	h.tick(t)

	// MagicDNS can answer NXDOMAIN for minutes after a node joins; the probe
	// must not depend on it.
	if h.probeAddr != "100.64.0.5:25575" {
		t.Fatalf("probe addr = %q, want the resolved tailnet IP", h.probeAddr)
	}
}

func TestProbeFallsBackToTheNameWhenTheTailnetCannotAnswer(t *testing.T) {
	h := newHarness(t)
	h.resolveErr = errors.New("no tailscale here")

	if _, err := h.o.Start(context.Background(), "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	st, _ := h.store.GetState()
	h.tick(t)

	if want := st.TailnetHost + ":25575"; h.probeAddr != want {
		t.Fatalf("probe addr = %q, want %q", h.probeAddr, want)
	}
	if got := h.mustState(t); got != store.Running {
		t.Fatalf("state = %s, want RUNNING", got)
	}
}

func TestTickSkipsWhileAnotherProcessHoldsTheLock(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	if _, err := h.o.Start(ctx, "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := h.o.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}

	// Something else (a second `outpost` process) is mid-pass.
	release, ok, err := h.store.TryLock()
	if err != nil || !ok {
		t.Fatalf("lock: %v ok=%v", err, ok)
	}

	if err := h.o.Tick(ctx); err != nil {
		t.Fatalf("tick should be a no-op while locked, got %v", err)
	}
	if h.remote.savedWorld() {
		t.Fatal("a second process saved the world while the first held the lock")
	}
	if got := h.mustState(t); got != store.Terminating {
		t.Fatalf("state = %s, want TERMINATING (untouched)", got)
	}

	release()
	h.tick(t)
	if got := h.mustState(t); got != store.Offline {
		t.Fatalf("state after the lock is free = %s, want OFFLINE", got)
	}
}

// --- review-pass regressions ----------------------------------------------

// runningHarness gets a harness to RUNNING with nobody on.
func runningHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	if _, err := h.o.Start(context.Background(), "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	h.tick(t)
	if got := h.mustState(t); got != store.Running {
		t.Fatalf("state = %s, want RUNNING", got)
	}
	return h
}

// A Stop that lands while a tick is mid-pass used to be overwritten: the tick
// writes back the row it read before Stop ran, and the button press vanished.
func TestStopDuringATickIsNotLost(t *testing.T) {
	h := runningHarness(t)
	ctx := context.Background()

	stopDone := make(chan error, 1)
	inProbe := h.o.deps.Probe
	h.o.deps.Probe = func(c context.Context, addr, pw string) (rcon.Players, error) {
		go func() { stopDone <- h.o.Stop(ctx) }()
		time.Sleep(150 * time.Millisecond) // long enough for Stop to try to land
		return inProbe(c, addr, pw)
	}

	h.tick(t)
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop never returned")
	}
	if got := h.mustState(t); got != store.Terminating {
		t.Fatalf("state = %s, want TERMINATING: the stop was overwritten by the tick", got)
	}
}

func TestResetRefusesToDeleteAnUnsavedWorld(t *testing.T) {
	h := runningHarness(t)
	ctx := context.Background()

	err := h.o.Reset(ctx, false)
	if !errors.Is(err, ErrUnsavedWorld) {
		t.Fatalf("reset of a live, unsaved server = %v, want ErrUnsavedWorld", err)
	}
	if h.servers.count() != 1 {
		t.Fatal("the server was deleted despite the refusal")
	}

	if err := h.o.Reset(ctx, true); err != nil {
		t.Fatalf("forced reset: %v", err)
	}
	if h.servers.count() != 0 || h.mustState(t) != store.Offline {
		t.Fatal("forced reset did not clean up")
	}
}

func TestResetRefusesUntrackedServersWithoutForce(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.servers.Create(ctx, hetzner.CreateRequest{Name: "outpost-eu-old"}); err != nil {
		t.Fatal(err)
	}
	if err := h.o.Reset(ctx, false); err == nil {
		t.Fatal("reset deleted a server this database was not tracking")
	}
	if h.servers.count() != 1 {
		t.Fatal("untracked server was deleted")
	}
}

func TestResetAfterTheWorldIsSavedNeedsNoForce(t *testing.T) {
	h := runningHarness(t)
	ctx := context.Background()
	if err := h.o.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	// The save succeeds but the delete is slow: the world is safe, so reset is.
	h.servers.deleteLeavesDeleting = 99
	h.tick(t)
	if err := h.o.Reset(ctx, false); err != nil {
		t.Fatalf("reset after a saved world: %v", err)
	}
}

// Leaving ERROR must be a fresh attempt, not one try and straight back.
func TestStopFromErrorGetsAFullSetOfSaveAttempts(t *testing.T) {
	h := runningHarness(t)
	ctx := context.Background()

	if err := h.o.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	h.remote.err = errors.New("rclone: 403")
	for i := 0; i < maxWorldSaveAttempts; i++ {
		h.tick(t)
	}
	if got := h.mustState(t); got != store.Error {
		t.Fatalf("state = %s, want ERROR", got)
	}

	h.remote.err = nil
	if err := h.o.Stop(ctx); err != nil {
		t.Fatalf("stop from ERROR: %v", err)
	}
	h.remote.err = errors.New("rclone: still 403")
	h.tick(t) // one failure must not be enough to land back in ERROR
	if got := h.mustState(t); got != store.Terminating {
		t.Fatalf("state = %s after one failed retry, want TERMINATING", got)
	}
}

func TestDNSFailureIsRetriedWhileTheServerIsUp(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.dns.err = errors.New("cloudflare: 500")

	if _, err := h.o.Start(ctx, "eu", ""); err != nil {
		t.Fatal(err)
	}
	h.tick(t) // RUNNING, but the record did not take
	if st, _ := h.store.GetState(); st.DNSValue != "" {
		t.Fatalf("dns_value = %q after a failed update", st.DNSValue)
	}

	h.dns.err = nil
	h.tick(t)
	st, _ := h.store.GetState()
	if st.DNSValue != st.VPSIP || st.VPSIP == "" {
		t.Fatalf("dns_value = %q, want %q: the record was never retried", st.DNSValue, st.VPSIP)
	}
}

func TestStartAdoptsAServerWhoseCreateReplyWasLost(t *testing.T) {
	h := newHarness(t)
	h.servers.lostReply = true

	st, err := h.o.Start(context.Background(), "eu", "")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if h.servers.count() != 1 || st.VPSID == "" {
		t.Fatalf("the server exists in Hetzner (%d) but is not tracked (id %q)", h.servers.count(), st.VPSID)
	}
	if got := h.mustState(t); got != store.Provisioning {
		t.Fatalf("state = %s, want PROVISIONING", got)
	}
}

func TestADeletingServerIsNotAFailure(t *testing.T) {
	h := runningHarness(t)
	ctx := context.Background()
	if err := h.o.Stop(ctx); err != nil {
		t.Fatal(err)
	}

	h.servers.deleteLeavesDeleting = 2
	h.tick(t) // saves, asks Hetzner to delete, sees "deleting": no error
	if got := h.mustState(t); got != store.Terminating {
		t.Fatalf("state = %s, want TERMINATING while Hetzner finishes", got)
	}
	for i := 0; i < 4 && h.mustState(t) != store.Offline; i++ {
		h.tick(t)
	}
	if got := h.mustState(t); got != store.Offline {
		t.Fatalf("state = %s, want OFFLINE once the server is gone", got)
	}
}

// If Minecraft is still running when the wait ends, archiving would upload a
// torn world over the only good copy.
func TestAServerThatWillNotStopIsNotArchived(t *testing.T) {
	h := runningHarness(t)
	ctx := context.Background()
	if err := h.o.Stop(ctx); err != nil {
		t.Fatal(err)
	}

	h.remote.failMatching = "systemctl is-active"
	h.tick(t)
	if h.remote.savedWorld() {
		t.Fatal("the world was archived while Minecraft was still running")
	}
	if h.servers.count() != 1 {
		t.Fatal("the server was deleted without a save")
	}

	h.remote.failMatching = ""
	h.tick(t)
	if !h.remote.savedWorld() || h.servers.count() != 0 {
		t.Fatal("once the server stopped, the save and delete should go through")
	}
}

// Every Deps field a production path calls has to be filled by New().
//
// The console, the roster and the CLI all go through deps.Exec, and the tests
// replace it with a fake, so a missing default is a nil call in the one build
// nobody tests: `outpost console`, `outpost player` and the page's console
// panel all panicked while `go test ./...` stayed green.
func TestNewWiresEveryDependency(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/outpost.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	o := New(&config.Config{}, st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for name, missing := range map[string]bool{
		"Servers": o.deps.Servers == nil,
		"DNS":     o.deps.DNS == nil,
		"Remote":  o.deps.Remote == nil,
		"Probe":   o.deps.Probe == nil,
		"Exec":    o.deps.Exec == nil,
		"Now":     o.deps.Now == nil,
		"Resolve": o.deps.Resolve == nil,
	} {
		if missing {
			t.Errorf("New() left Deps.%s nil; the production path that calls it will panic", name)
		}
	}
}

// --- profiles --------------------------------------------------------------

func TestStartRefusesAProfileWithNothingInstalled(t *testing.T) {
	h := newHarness(t)
	h.assets.objects = map[string]bool{}

	_, err := h.o.Start(context.Background(), "eu", "")
	if err == nil || !strings.Contains(err.Error(), "no server installed") {
		t.Fatalf("want a refusal naming the empty profile, got %v", err)
	}
	if len(h.servers.created) != 0 {
		t.Fatal("a server was rented for a profile with no assets")
	}
}

func TestTheWorldIsFiledUnderTheProfileTheSessionBooted(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	h.assets.objects["mc-assets/profiles/homestead/server/fabric-server-launch.jar"] = true
	if err := h.store.MetaSet(metaProfile, "homestead"); err != nil {
		t.Fatal(err)
	}

	if _, err := h.o.Start(ctx, "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	st, _ := h.store.GetState()
	if st.Profile != "homestead" {
		t.Fatalf("session profile = %q, want homestead", st.Profile)
	}

	// Switching mid-session is refused, and even if the active profile changed
	// underneath it, the save follows the session.
	if err := h.o.SetActiveProfile("cobblemon"); err == nil {
		t.Fatal("switching profiles while a server is rented was allowed")
	}
	if err := h.store.MetaSet(metaProfile, "cobblemon"); err != nil {
		t.Fatal(err)
	}

	h.tick(t) // PROVISIONING -> RUNNING
	h.players = 0
	h.clock = h.clock.Add(2 * time.Hour)
	h.tick(t) // idle -> TERMINATING
	h.tick(t) // save and delete

	var saved string
	for _, c := range h.remote.calls {
		if strings.Contains(c, "rclone copyto") {
			saved = c
		}
	}
	if !strings.Contains(saved, "mc-worlds/profiles/homestead/world.tar.gz") {
		t.Fatalf("the world was not filed under the booted profile:\n%s", saved)
	}
	if strings.Contains(saved, "cobblemon") {
		t.Fatalf("the world followed the switched-to profile instead of the session:\n%s", saved)
	}
}

func TestSetActiveProfileRefusesAProfileNameThatIsNotOne(t *testing.T) {
	h := newHarness(t)
	if err := h.o.SetActiveProfile("../etc"); err == nil {
		t.Fatal("a path was accepted as a profile name")
	}
	if err := h.o.SetActiveProfile("homestead"); err != nil {
		t.Fatalf("a plain name was refused: %v", err)
	}
	if p, _ := h.o.ActiveProfile(); p != "homestead" {
		t.Fatalf("active profile = %q", p)
	}
}

func TestStartRefusesAPlanTooSmallForTheActivePack(t *testing.T) {
	h := newHarness(t)
	// The profile's manifest says the pack wants 8 GB.
	h.assets.files["mc-assets/profiles/default/pack.json"] = `{"slug":"cobblemon","name":"Cobblemon","memoryGB":8}`

	_, err := h.o.Start(context.Background(), "eu", "cx23")
	if err == nil {
		t.Fatal("a 4 GB plan was rented for an 8 GB pack")
	}
	// The refusal names the plan that would work, so it is actionable.
	if !strings.Contains(err.Error(), "cx23 has 4 GB") || !strings.Contains(err.Error(), "cx33") {
		t.Fatalf("error = %q", err)
	}
	if len(h.servers.created) != 0 {
		t.Fatalf("a refusal rented %v", h.servers.created)
	}
}

// The JDK on the VPS follows the profile's own pack.json, because the wrong one
// is a stack trace at boot, a provisioning timeout and a deleted VPS.
func TestStartInstallsTheJDKTheProfileNeeds(t *testing.T) {
	h := newHarness(t)
	// A 1.21.1 pack says so in its manifest. Java 21 is what opens it; 17 answers
	// "Unsupported class file major version 65" and looks like a broken modpack.
	h.assets.files["mc-assets/profiles/default/pack.json"] = `{"slug":"cobblemon","mc":"1.21.1","memoryGB":4}`

	if _, err := h.o.Start(context.Background(), "eu", "cx33"); err != nil {
		t.Fatalf("start: %v", err)
	}
	if len(h.servers.userData) != 1 {
		t.Fatalf("%d creates recorded", len(h.servers.userData))
	}
	if !strings.Contains(h.servers.userData[0], "openjdk-21-jdk-headless") {
		t.Fatal("a 1.21.1 pack was rented without Java 21")
	}
	if strings.Contains(h.servers.userData[0], "openjdk-17-jdk-headless") {
		t.Fatal("two JDKs were installed for a pack that needs one")
	}
}

func TestStartAssumesTheDefaultJavaWhenTheManifestSaysNothing(t *testing.T) {
	h := newHarness(t)
	// A hand-rolled profile from before manifests had a Minecraft version, or one
	// that never had a manifest at all: the boot must not be the thing that fails.
	h.assets.files["mc-assets/profiles/default/pack.json"] = `{"slug":"cobblemon","memoryGB":4}`

	if _, err := h.o.Start(context.Background(), "eu", "cx33"); err != nil {
		t.Fatalf("start: %v", err)
	}
	if !strings.Contains(h.servers.userData[0], "openjdk-17-jdk-headless") {
		t.Fatal("a manifest with no Minecraft version did not fall back to Java 17")
	}
}

func TestStartRemembersTheChosenPlanAndItsRate(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	st, err := h.o.Start(ctx, "eu", "cx33")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if st.ServerType != "cx33" {
		t.Fatalf("server type = %q", st.ServerType)
	}
	if got, _ := h.store.MetaGet(metaServerType); got != "cx33" {
		t.Fatalf("remembered plan = %q", got)
	}

	// The rate travels with the session, not with config: that is what keeps a
	// past session's cost from changing when a plan is repriced.
	sess, err := h.store.CurrentSession()
	if err != nil || sess == nil {
		t.Fatalf("session: %v", err)
	}
	if rate, _ := hetzner.Rate("cx33"); sess.HourlyRate != rate {
		t.Fatalf("session rate = %v, want %v", sess.HourlyRate, rate)
	}

	// And the choice is what the next start uses when nobody names one.
	if got := h.o.SelectedServerType(); got != "cx33" {
		t.Fatalf("selected type = %q", got)
	}
}

func TestStartFallsBackToTheConfiguredPlanWhenNothingIsChosen(t *testing.T) {
	h := newHarness(t)
	if _, err := h.o.Start(context.Background(), "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	if len(h.servers.created) != 1 || h.servers.created[0] != "cx23" {
		t.Fatalf("created = %v, want the region's default", h.servers.created)
	}
}

func TestTheSaveScriptShipsTheConfigHomeToItsOwnPrefix(t *testing.T) {
	h := newHarness(t)
	script := h.o.saveScript("fabulously-optimized-26-3")

	// The world is what cannot be replaced, so it is the arm that must not depend
	// on anything else: uploaded first, and its size echoed last.
	if !strings.Contains(script, "r2:mc-worlds/profiles/fabulously-optimized-26-3/world.tar.gz") {
		t.Fatalf("the world is not archived:\n%s", script)
	}
	// The configs go to the live layer, in the asset bucket, and never over the
	// pack's own root/ or config/ keys.
	want := "rclone copy config/ r2:mc-assets/profiles/fabulously-optimized-26-3/live/config/"
	if !strings.Contains(script, want) {
		t.Fatalf("the config is not uploaded to the live layer:\n%s", script)
	}
	// `copy`, not `sync`: sync would delete the pack's configs from R2 when the
	// boot failed to pull them down.
	if strings.Contains(script, "rclone sync") {
		t.Fatalf("the config upload can delete:\n%s", script)
	}
	if !strings.Contains(script, "echo SIZE=$SIZE") {
		t.Fatalf("the size is no longer the last thing printed:\n%s", script)
	}
}

func TestASaveReportsWhetherTheConfigsMadeItUp(t *testing.T) {
	cases := []struct {
		name   string
		out    string
		size   int64
		config bool
	}{
		{"both", "SIZE=4096\nCONFIG=1\n", 4096, true},
		{"config failed", "SIZE=4096\nCONFIG=0\n", 4096, false},
		{"not reported", "SIZE=4096\n", 4096, false},
		{"size after", "CONFIG=1\nSIZE=2048\n", 2048, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			size, config := parseSaveOutput(c.out)
			if size != c.size || config != c.config {
				t.Fatalf("parseSaveOutput(%q) = %d, %v; want %d, %v", c.out, size, config, c.size, c.config)
			}
		})
	}
}

func TestAFailedConfigUploadStillSavesTheWorld(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.remote.out = "SIZE=4096\nCONFIG=0\n"

	if _, err := h.o.Start(ctx, "eu", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	h.players = 0
	h.probeErr = nil
	h.tick(t) // PROVISIONING -> RUNNING
	h.clock = h.clock.Add(30 * time.Minute)
	h.tick(t) // idle -> TERMINATING
	h.tick(t) // archived, finalized

	if got := h.mustState(t); got != store.Offline {
		t.Fatalf("state = %s, want OFFLINE: a config upload is not the world", got)
	}
	if !h.remote.savedWorld() {
		t.Fatal("the world was not archived")
	}
}
