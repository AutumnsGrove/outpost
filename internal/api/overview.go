package api

import (
	"context"
	"errors"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/autumnsgrove/outpost/internal/hetzner"
	"github.com/autumnsgrove/outpost/internal/orchestrator"
	"github.com/autumnsgrove/outpost/internal/pack"
	"github.com/autumnsgrove/outpost/internal/roster"
	"github.com/autumnsgrove/outpost/internal/store"
	"github.com/autumnsgrove/outpost/internal/updatesignal"
)

// The DTOs exist because store's types carry no JSON tags: encoded directly they
// came out as {"At": ..., "Kind": ...}, which is not what the page reads, and
// the page's "Recent" list rendered blank rows. Naming the wire shape here keeps
// the database's field names out of the contract.

type eventDTO struct {
	ID      int64  `json:"id"`
	At      string `json:"at"`
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

type sessionDTO struct {
	ID              int64  `json:"id"`
	StartedAt       string `json:"startedAt"`
	EndedAt         string `json:"endedAt"`
	DurationSeconds int64  `json:"durationSeconds"`
	// Cost is in euros: the only currency Hetzner bills in. The column is still
	// called cost_usd from before that was noticed.
	Cost       float64 `json:"cost"`
	MaxPlayers int     `json:"maxPlayers"`
	Region     string  `json:"region"`
	ServerType string  `json:"serverType"`
}

type backupDTO struct {
	ID        int64  `json:"id"`
	At        string `json:"at"`
	SizeBytes int64  `json:"sizeBytes"`
	Kind      string `json:"kind"`
}

type totalsDTO struct {
	Hours    float64 `json:"hours"`
	Cost     float64 `json:"cost"`
	Sessions int     `json:"sessions"`
}

type buildDTO struct {
	Commit   string `json:"commit"`
	Built    string `json:"built"`
	Modified bool   `json:"modified"`
}

// dnsDTO answers "can people find the server?". State is one of:
//
//	ok       the record points at the live server
//	pending  a server is up and the record has not caught up (retried every pass)
//	idle     no server; the record still points at the last one, which is intended
//	unset    nothing has ever been published
type dnsDTO struct {
	Name     string `json:"name"`
	Points   string `json:"pointsAt"`
	ServerIP string `json:"serverIp"`
	State    string `json:"state"`
}

type playersDTO struct {
	Online []string `json:"online"`
	// Roster is whether the whitelist could be read at all. When false the page
	// hides the controls rather than offering buttons that cannot work.
	Roster    bool     `json:"roster"`
	Whitelist []string `json:"whitelist"`
	Ops       []string `json:"ops"`
	// RosterError is set when R2 answered badly, so "nobody is whitelisted" is
	// never shown for "could not read the whitelist".
	RosterError string `json:"rosterError,omitempty"`
}

// planDTO is one rentable size, with the price the page shows beside it.
type planDTO struct {
	Type  string `json:"type"`
	VCPU  int    `json:"vcpu"`
	RAMGB int    `json:"ramGb"`
	// HourlyRate is EUR per hour, list price including the IPv4 a server needs.
	HourlyRate float64 `json:"hourlyRate"`
	ARM        bool    `json:"arm"`
	// Fits is false when the active pack asks for more RAM than this plan has:
	// the page greys it out with the reason rather than letting Start refuse it.
	Fits bool `json:"fits"`
	// Known is false for a configured plan this build's table does not price.
	Known bool `json:"known"`
}

// updateCheckAge is how stale the watcher's answer may be before a page load asks
// it to look again. The page polls every few seconds; the registry does not need to
// be asked that often, and the watcher's own tick covers the rest.
const updateCheckAge = 6 * time.Hour

type overviewResponse struct {
	Status   statusResponse      `json:"status"`
	Health   orchestrator.Health `json:"health"`
	Events   []eventDTO          `json:"events"`
	Sessions []sessionDTO        `json:"sessions"`
	Totals   totalsDTO           `json:"totals"`
	Backups  []backupDTO         `json:"backups"`
	DNS      dnsDTO              `json:"dns"`
	Players  playersDTO          `json:"players"`
	Build    buildDTO            `json:"build"`
	// CanUpdate is whether a host update watcher is installed, so the page may
	// offer the Update button at all.
	CanUpdate bool `json:"canUpdate"`
	// Update is what the watcher last said: whether a newer image exists, and what
	// the last update did. Nil when there is no watcher.
	Update *updatesignal.Status `json:"update,omitempty"`
	// Plans is what Start can rent, smallest first, and SelectedType is the one
	// the picker opens on.
	Plans        []planDTO `json:"plans"`
	SelectedType string    `json:"selectedType"`
	// PackMemoryGB is what the active pack asks for, so the page can say why a
	// plan is greyed out.
	PackMemoryGB int `json:"packMemoryGb"`
	// Profiles is each profile's pack and world size, so the sidebar can say what
	// a world weighs beside the pack it belongs to. Absent when the daemon has no
	// R2 credentials.
	Profiles []pack.Profile `json:"profiles,omitempty"`
	// Extend is this session's hold: what the hero's keep-it-up control shows,
	// and what it is allowed to ask for.
	Extend orchestrator.Extend `json:"extend"`
	// Schedule is the pending planned start, absent when there is none. It is a
	// pointer so "no plan" is distinguishable from "a plan at the zero time".
	Schedule *orchestrator.Schedule `json:"schedule,omitempty"`
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func eventDTOs(in []store.Event) []eventDTO {
	out := make([]eventDTO, 0, len(in))
	for _, e := range in {
		out = append(out, eventDTO{ID: e.ID, At: stamp(e.At), Kind: e.Kind, Message: e.Message})
	}
	return out
}

func sessionDTOs(in []store.Session) []sessionDTO {
	out := make([]sessionDTO, 0, len(in))
	for _, s := range in {
		out = append(out, sessionDTO{
			ID: s.ID, StartedAt: stamp(s.StartedAt), EndedAt: stamp(s.EndedAt),
			DurationSeconds: s.DurationSeconds, Cost: s.CostUSD, MaxPlayers: s.MaxPlayers,
			Region: s.Region, ServerType: s.ServerType,
		})
	}
	return out
}

func backupDTOs(in []store.Backup) []backupDTO {
	out := make([]backupDTO, 0, len(in))
	for _, b := range in {
		out = append(out, backupDTO{ID: b.ID, At: stamp(b.At), SizeBytes: b.SizeBytes, Kind: b.Kind})
	}
	return out
}

// buildInfo reads the commit the binary was built from out of the Go toolchain's
// own stamp, which `go build` inside a git checkout adds for free — and the
// Potato builds inside one. "Did my update land?" then needs no ldflags.
// buildVersion is the commit the image was built from, injected by the image build
// (`-ldflags -X github.com/autumnsgrove/outpost/internal/api.buildVersion=<sha>`).
//
// debug.ReadBuildInfo below reads Go's VCS stamping, which is what a host build
// gets from its own checkout — and what a container build cannot get, because the
// image has no .git. Without this every deployed build would call itself "dev",
// which is exactly the number a page showing "which build is running" must not
// invent.
var buildVersion = ""

func buildInfo() buildDTO {
	if buildVersion != "" {
		commit := buildVersion
		if len(commit) > 7 && !strings.Contains(commit, ".") {
			commit = commit[:7]
		}
		return buildDTO{Commit: commit}
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return buildDTO{Commit: "unknown"}
	}
	out := buildDTO{Commit: "dev"}
	for _, kv := range info.Settings {
		switch kv.Key {
		case "vcs.revision":
			if len(kv.Value) > 7 {
				out.Commit = kv.Value[:7]
			} else if kv.Value != "" {
				out.Commit = kv.Value
			}
		case "vcs.time":
			out.Built = kv.Value
		case "vcs.modified":
			out.Modified = kv.Value == "true"
		}
	}
	return out
}

// profileCache keeps the page's five-second poll from listing both R2 buckets on
// every request, for the same reason rosterCache exists: these sizes change when
// a pack is written or a session uploads a world, not between two polls.
//
// The newest backup row is part of the key rather than a timer alone: a world
// upload always records one, so the sidebar shows the new size on the next poll
// instead of whenever a TTL happened to expire. A pack write in this process
// invalidates outright (see pack.go); the TTL is only the backstop for changes
// another process made, like a CLI install on the box.
type profileCache struct {
	mu       sync.Mutex
	at       time.Time
	active   string
	backupID int64
	list     []pack.Profile
	err      error
}

const profileTTL = 30 * time.Second

// profileReadTimeout is the cache's own deadline for one listing, like
// rosterReadTimeout: a poll that hangs must not become every other poll's
// problem. A variable so a test can shorten it.
var profileReadTimeout = 10 * time.Second

func (c *profileCache) invalidate() {
	c.mu.Lock()
	c.at = time.Time{}
	c.mu.Unlock()
}

func (c *profileCache) get(ctx context.Context, m *pack.Manager, active string, backupID int64) ([]pack.Profile, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && c.active == active && c.backupID == backupID && time.Since(c.at) < profileTTL {
		return c.list, c.err
	}

	read, cancel := context.WithTimeout(context.WithoutCancel(ctx), profileReadTimeout)
	defer cancel()

	list, err := m.Profiles(read, active)
	if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		// Nothing was learned: do not cache a timeout for the next poll to inherit.
		return nil, err
	}
	c.list, c.err, c.active, c.backupID, c.at = list, err, active, backupID, time.Now()
	return c.list, c.err
}

// rosterCache keeps the page's 5-second poll from becoming a 5-second R2 read.
// Writes invalidate it, so a change shows on the very next refresh.
type rosterCache struct {
	mu   sync.Mutex
	at   time.Time
	snap roster.Snapshot
	err  error
}

const rosterTTL = 30 * time.Second

// rosterReadTimeout is the cache's own deadline for one read from R2. It is not
// the page's: see get. A variable so the test can make it short.
var rosterReadTimeout = 10 * time.Second

func (c *rosterCache) invalidate() {
	c.mu.Lock()
	c.at = time.Time{}
	c.mu.Unlock()
}

func (c *rosterCache) get(ctx context.Context, r *roster.Roster) (roster.Snapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && time.Since(c.at) < rosterTTL {
		return c.snap, c.err
	}

	// The answer is shared, so it must not die with whoever asked first. Tying the
	// read to the request meant a phone that closed the page mid-poll canceled the
	// read, and the cached error — "context canceled" — was then served to every
	// poll for the next thirty seconds, which the page drew as "Could not read the
	// whitelist from R2" while R2 was fine. One deadline of the cache's own, and
	// the caller's cancellation is only the caller's problem.
	read, cancel := context.WithTimeout(context.WithoutCancel(ctx), rosterReadTimeout)
	defer cancel()

	snap, err := r.List(read)
	if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		// Nothing was learned, so nothing is cached: a read that ran out of time is
		// not an answer, and the next poll should try again rather than inherit it.
		return roster.Snapshot{}, err
	}
	c.snap, c.err, c.at = snap, err, time.Now()
	return c.snap, c.err
}

// How much of each list the overview carries. These are sized to what the page
// draws rather than to what the database has: seven events, five finished
// sessions, one current backup and three older ones. The multiple is slack for a
// shutdown in progress (the hero reads the event log to tell whether the save
// landed) so a poll every five seconds stays a small, bounded response instead of
// a history dump — it is a phone on a tailnet that may be relayed, not a dashboard
// on a LAN.
const (
	overviewEvents   = 20
	overviewSessions = 6
	overviewBackups  = 4
)

// overview is everything the page shows, in one request.
func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	status, err := s.orch.Status(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	state, err := s.store.GetState()
	if err != nil {
		s.fail(w, err)
		return
	}
	events, err := s.store.RecentEvents(overviewEvents)
	if err != nil {
		s.fail(w, err)
		return
	}
	sessions, err := s.store.RecentSessions(overviewSessions)
	if err != nil {
		s.fail(w, err)
		return
	}
	backups, err := s.store.RecentBackups(overviewBackups)
	if err != nil {
		s.fail(w, err)
		return
	}
	hours, cost, count, err := s.store.Totals()
	if err != nil {
		s.fail(w, err)
		return
	}

	health := s.orch.Health()
	extend, err := s.orch.ExtendInfo()
	if err != nil {
		s.fail(w, err)
		return
	}
	schedule, planned, err := s.orch.ScheduleInfo()
	if err != nil {
		// A plan this build cannot read back is not a reason to 500 the page: the
		// next tick forgets it (tickSchedule never lets it stop the state machine),
		// and until then there is simply no plan to show.
		s.log.Warn("could not read the planned start", "err", err)
		schedule, planned = orchestrator.Schedule{}, false
	}
	out := overviewResponse{
		Status:    statusResponse{Status: status, FormToken: s.formToken},
		Health:    health,
		Events:    eventDTOs(events),
		Sessions:  sessionDTOs(sessions),
		Totals:    totalsDTO{Hours: hours, Cost: cost, Sessions: count},
		Backups:   backupDTOs(backups),
		DNS:       dnsState(status.DNSName, state, health.LastDNS),
		Players:   s.playersState(ctx),
		Build:     buildInfo(),
		CanUpdate: s.updates.Configured(),
		Extend:    extend,
	}
	if planned {
		out.Schedule = &schedule
	}
	if s.packs != nil {
		// The sidebar's storage readout. A failure here is not a reason to 500 the
		// page: the panel is empty and the next poll tries again.
		if active, err := s.orch.ActiveProfile(); err != nil {
			s.log.Warn("could not read the active profile for the storage panel", "err", err)
		} else {
			var newest int64
			if len(backups) > 0 {
				newest = backups[0].ID
			}
			if profiles, err := s.profilesCache.get(ctx, s.packs, active, newest); err != nil {
				s.log.Warn("could not list profiles for the storage panel", "err", err)
			} else {
				out.Profiles = profiles
			}
		}
	}
	if s.updates.Configured() {
		// This is also the once-a-page-load "is there anything new" question: it
		// writes the check signal only when the watcher's answer is stale, so a
		// five-second poll does not become a registry lookup every five seconds.
		s.updates.MaybeCheck(time.Now(), updateCheckAge)
		if st, err := s.updates.Status(); err == nil {
			out.Update = &st
		}
	}
	out.Plans, out.SelectedType, out.PackMemoryGB = planChoices(ctx, s.orch)
	writeJSON(w, http.StatusOK, out)
}

func dnsState(name string, st store.ServerState, last string) dnsDTO {
	d := dnsDTO{Name: name, ServerIP: st.VPSIP, Points: last}
	if st.DNSValue != "" {
		d.Points = st.DNSValue
	}
	live := st.State == store.Running || st.State == store.Idle
	switch {
	case live && st.DNSValue != "" && st.DNSValue == st.VPSIP:
		d.State = "ok"
	case live:
		d.State = "pending"
	case d.Points != "":
		d.State = "idle"
	default:
		d.State = "unset"
	}
	return d
}

func (s *Server) playersState(ctx context.Context) playersDTO {
	p := playersDTO{Online: s.orch.OnlineNames(), Whitelist: []string{}, Ops: []string{}}
	if p.Online == nil {
		p.Online = []string{}
	}
	if s.roster == nil {
		return p
	}
	snap, err := s.cache.get(ctx, s.roster)
	if err != nil {
		p.RosterError = err.Error()
		return p
	}
	p.Roster = true
	p.Whitelist, p.Ops = snap.Whitelist, snap.Ops
	return p
}

// planChoices answers the picker: every plan this build can price, plus the
// selected one when the table does not know it, each marked with whether the
// active pack fits.
//
// The selected plan falls back to the cheapest one that holds the pack, because a
// picker that opens on a plan Start would refuse is a trap: someone presses the
// big button, and the refusal reads like a bug rather than like a choice.
func planChoices(ctx context.Context, orch *orchestrator.Orchestrator) ([]planDTO, string, int) {
	want, _ := orch.PackMemoryGB(ctx)
	fits := func(gb int) bool { return want == 0 || gb >= want }

	var out []planDTO
	for _, p := range hetzner.Plans() {
		out = append(out, planDTO{
			Type: p.Type, VCPU: p.VCPU, RAMGB: p.RAMGB, HourlyRate: p.HourlyEUR,
			ARM: p.ARM, Fits: fits(p.RAMGB), Known: true,
		})
	}

	selected := orch.SelectedServerType()
	if sel, known := hetzner.Lookup(selected); !known {
		// A configured plan the table cannot price is still rentable. Offering it
		// with the price left out beats making the picker disagree with config.
		out = append(out, planDTO{Type: selected, Fits: true})
	} else if !fits(sel.RAMGB) {
		if best, ok := hetzner.SmallestFit(want); ok {
			selected = best.Type
		}
	}
	return out, selected, want
}
