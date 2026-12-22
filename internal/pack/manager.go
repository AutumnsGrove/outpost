// The manager is the daemon's half of the pack panel: which profiles exist, what
// is in each one, and the two long actions — resolving a link and installing it.
//
// Both actions move hundreds of megabytes and take minutes, so they run on their
// own goroutine and the page polls for progress. One at a time: two installs
// writing into the same profile is not a merge anybody wants.
package pack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/autumnsgrove/outpost/internal/config"
	"github.com/autumnsgrove/outpost/internal/publish"
	"github.com/autumnsgrove/outpost/internal/world"
)

// ErrBusy is returned when an install or a preview is already running.
var ErrBusy = errors.New("another pack job is already running")

// BucketStore is what the manager needs of R2. It is publish's surface entire,
// including the server-side copy that puts a world in the trash before a delete
// or a discard removes it — one interface, because two that drift would be two
// answers to "can this store trash a world".
type BucketStore = publish.Store

// Manager does the pack work the page asks for.
type Manager struct {
	AssetBucket string
	WorldBucket string

	// Dir is where pack directories live, one per profile, with the .mrpack cache
	// beside them. Re-installing a profile reuses both.
	Dir string

	// Store is R2. Manager never touches SQLite: the active profile is the
	// orchestrator's business.
	Store BucketStore

	// Regions are the plans a session can be rented on, so the RAM guard runs at
	// install time rather than at start time.
	Regions map[string]config.Region

	// MaxUpload is the largest .mrpack the panel accepts, in bytes. Zero means
	// MaxUploadBytes; a test sets a smaller one rather than writing a gigabyte.
	MaxUpload int64

	Log *slog.Logger

	// Activate switches the active profile after a successful install.
	Activate func(ctx context.Context, profile string) error

	mu  sync.Mutex
	job *Job
	// leased is true while a synchronous profile change (a delete) owns the same
	// single slot the jobs use. Jobs and leases exclude each other: a delete that
	// interleaved with an install would race it for the same keys.
	leased bool
}

// Profile is one pack+world pair as the page sees it.
type Profile struct {
	ID       string        `json:"id"`
	Active   bool          `json:"active"`
	Pack     *publish.Pack `json:"pack,omitempty"`
	Mods     int           `json:"mods"`
	Bytes    int64         `json:"bytes"`
	HasWorld bool          `json:"hasWorld"`
	// WorldBytes is how big the saved world is, so a page can say what it is
	// about to delete instead of asking someone to trust a profile id.
	WorldBytes int64 `json:"worldBytes,omitempty"`
	// WorldPack is the pack the saved world was made by, when the marker says so.
	WorldPack *publish.Pack `json:"worldPack,omitempty"`
}

// Job is one preview or install in flight.
type Job struct {
	Kind      string     `json:"kind"` // preview | install
	Phase     string     `json:"phase"`
	Source    string     `json:"source"`
	Profile   string     `json:"profile"`
	Done      int        `json:"done"`
	Total     int        `json:"total"`
	Error     string     `json:"error,omitempty"`
	StartedAt string     `json:"startedAt"`
	EndedAt   string     `json:"endedAt,omitempty"`
	Result    *JobResult `json:"result,omitempty"`

	running bool
	// touch refreshes the install marker. Set by run, called from progress.
	touch func()
}

// JobResult is what a finished job has to say.
type JobResult struct {
	Pack       publish.Pack  `json:"pack"`
	Profile    string        `json:"profile"`
	Mods       []PlannedFile `json:"mods"`
	Files      int           `json:"files"`
	Bytes      int64         `json:"bytes"`
	ClientOnly []string      `json:"clientOnly,omitempty"`
	Warnings   []string      `json:"warnings,omitempty"`
	// WorldPack is what made the profile's saved world, when it is not the pack
	// being installed.
	WorldPack *publish.Pack `json:"worldPack,omitempty"`
}

// PreviewRequest is "tell me what is in this link".
type PreviewRequest struct {
	Source string `json:"source"`
	// Version pins a pack version by id or number. Empty takes the newest one this
	// server can run, which is what the panel does when nobody has chosen.
	Version      string `json:"version"`
	Profile      string `json:"profile"`
	MemoryGB     int    `json:"memoryGB"`
	SkipOptional bool   `json:"skipOptional"`
}

// InstallRequest is "make this the profile".
type InstallRequest struct {
	Source string `json:"source"`
	// Version pins the version, so the install lands on the one that was previewed
	// rather than on whatever is newest by the time it starts.
	Version      string `json:"version"`
	Profile      string `json:"profile"`
	MemoryGB     int    `json:"memoryGB"`
	SkipOptional bool   `json:"skipOptional"`
	NewWorld     bool   `json:"newWorld"`
	KeepWorld    bool   `json:"keepWorld"`
	Activate     bool   `json:"activate"`
}

// VanillaRequest is "give me a plain server": no Modrinth project, no mods.
type VanillaRequest struct {
	// MC is the Minecraft version to write, and empty is publish.SupportedMC. It
	// is the one thing a plain server still has to choose: the image boots every
	// row of publish.Minecrafts, and a Fabric server with no mods is for whichever
	// of them the world is. Refused here, before a job starts, when the table has
	// no such row — that refusal is the same sentence a fetched pack gets.
	MC string `json:"mc"`
	// Profile is where it lands. Empty is the pack's own slug, which is the same
	// rule a fetched pack follows, so the default is "vanilla".
	Profile  string `json:"profile"`
	Activate bool   `json:"activate"`
	// NewWorld and KeepWorld answer the world question the preview checkbox answers
	// for a fetched pack. Vanilla skips the preview, so without these the button
	// dead-ends on a CLI flag nobody on the page can pass.
	NewWorld  bool `json:"newWorld"`
	KeepWorld bool `json:"keepWorld"`
}

// Profiles lists what is installed in both buckets, with the active one marked.
func (m *Manager) Profiles(ctx context.Context, active string) ([]Profile, error) {
	ids := map[string]bool{}
	for _, bucket := range []string{m.AssetBucket, m.WorldBucket} {
		objs, err := m.Store.List(ctx, bucket, "profiles/")
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			rest := strings.TrimPrefix(o.Key, "profiles/")
			if id, _, ok := strings.Cut(rest, "/"); ok && id != "" {
				ids[id] = true
			}
		}
	}

	names := make([]string, 0, len(ids))
	for id := range ids {
		names = append(names, id)
	}
	sort.Strings(names)

	out := make([]Profile, 0, len(names))
	for _, id := range names {
		p := Profile{ID: id, Active: id == active}
		if raw, err := m.Store.Get(ctx, m.AssetBucket, "profiles/"+id+"/pack.json"); err == nil {
			var pk publish.Pack
			if json.Unmarshal(raw, &pk) == nil {
				p.Pack = &pk
			}
		}
		if mods, err := m.Store.List(ctx, m.AssetBucket, "profiles/"+id+"/mods/"); err == nil {
			p.Mods = len(mods)
			for _, o := range mods {
				p.Bytes += o.Size
			}
		}
		if info, err := m.Store.Stat(ctx, m.WorldBucket, "profiles/"+id+"/world.tar.gz"); err == nil {
			p.HasWorld = true
			p.WorldBytes = info.Size
			if raw, err := m.Store.Get(ctx, m.WorldBucket, "profiles/"+id+"/pack.json"); err == nil {
				var wp publish.Pack
				if json.Unmarshal(raw, &wp) == nil {
					p.WorldPack = &wp
				}
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// Job returns a copy of the current job, or nil.
func (m *Manager) Job() *Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.job == nil {
		return nil
	}
	cp := *m.job
	if cp.Result != nil {
		res := *cp.Result
		cp.Result = &res
	}
	return &cp
}

// Preview resolves a link and reports what it contains. Nothing is uploaded and
// no mod files are downloaded: only the .mrpack, which is cached for the install
// that usually follows.
func (m *Manager) Preview(ctx context.Context, req PreviewRequest) (*Job, error) {
	profile, err := m.profileFor(req.Source, req.Profile)
	if err != nil {
		return nil, err
	}
	job, err := m.begin("preview", req.Source, profile)
	if err != nil {
		return nil, err
	}

	opts := Options{
		Source:       req.Source,
		Version:      req.Version,
		Dir:          m.profileDir(profile),
		MemoryGB:     req.MemoryGB,
		SkipOptional: req.SkipOptional,
		PlanOnly:     true,
		CacheDir:     m.cacheDir(),
		Log:          m.Log,
		Progress:     m.progress(job),
	}
	// The cache grows by one archive per new pack version, and nothing else ever
	// looks at it. Sweeping here means it is pruned on the only path that adds to it.
	if freed, n := m.pruneCache(time.Now(), req.Source); n > 0 {
		m.Log.Info("pruned pack archives", "count", n, "bytes", freed)
	}

	m.run(ctx, job, func(ctx context.Context) (*JobResult, error) {
		res, err := Fetch(ctx, opts)
		if err != nil {
			return nil, err
		}
		// KeepWorld only silences the guard: nothing is uploaded, and the answer to
		// "is this a different pack" is reported, not acted on.
		pub := m.publishOptions(profile)
		pub.KeepWorld = true
		pf, err := publish.InspectPack(ctx, m.Store, pub, res.Pack)
		if err != nil {
			return nil, err
		}
		result := &JobResult{
			Pack:       res.Pack,
			Profile:    profile,
			Files:      len(res.Planned),
			Bytes:      res.Bytes,
			ClientOnly: res.Skipped,
			Warnings:   append(res.Warnings, pf.Warnings...),
			WorldPack:  pf.WorldPack,
		}
		for _, f := range res.Planned {
			if strings.HasPrefix(f.Path, "mods/") {
				result.Mods = append(result.Mods, f)
			}
		}
		return result, nil
	})
	// The job goroutine is already writing to that struct under the manager's
	// lock; the caller only ever gets a copy.
	return m.Job(), nil
}

// Install fetches a pack into a profile and publishes it to R2.
func (m *Manager) Install(ctx context.Context, req InstallRequest) (*Job, error) {
	profile, err := m.profileFor(req.Source, req.Profile)
	if err != nil {
		return nil, err
	}
	if req.NewWorld && req.KeepWorld {
		return nil, fmt.Errorf("newWorld and keepWorld ask for opposite things")
	}
	job, err := m.begin("install", req.Source, profile)
	if err != nil {
		return nil, err
	}

	opts := Options{
		Source:       req.Source,
		Version:      req.Version,
		Dir:          m.profileDir(profile),
		MemoryGB:     req.MemoryGB,
		SkipOptional: req.SkipOptional,
		Force:        true,
		CacheDir:     m.cacheDir(),
		Log:          m.Log,
		Progress:     m.progress(job),
	}

	// The cache grows by one archive per new pack version, and nothing else ever
	// looks at it. Sweeping here means it is pruned on the only path that adds to it.
	if freed, n := m.pruneCache(time.Now(), req.Source); n > 0 {
		m.Log.Info("pruned pack archives", "count", n, "bytes", freed)
	}

	m.run(ctx, job, func(ctx context.Context) (*JobResult, error) {
		// The cheapest refusal goes first: a roster with nobody in it is not worth
		// downloading 300 MB for. Missing and empty are the same answer — `[]` is
		// what removing the last player leaves behind, and either way the server
		// would refuse everybody.
		//
		// The list is reused as it is in R2 rather than re-resolved through Mojang:
		// the bucket is the authoritative copy, and Mojang rate-limits.
		players, err := publish.ReadPlayers(ctx, m.Store, m.AssetBucket)
		if err != nil && !errors.Is(err, publish.ErrNotFound) {
			return nil, err
		}
		if err != nil || players.AllowsNobody() {
			return nil, fmt.Errorf("the server-wide player list is empty; add someone on the page first, or the server would refuse everybody")
		}

		res, err := Fetch(ctx, opts)
		if err != nil {
			return nil, err
		}

		pub := m.publishOptions(profile)
		pub.Dir = opts.Dir
		pub.NewWorld = req.NewWorld
		pub.KeepWorld = req.KeepWorld
		pub.Progress = m.uploadProgress(job)
		pub.Players = players

		uploaded, err := publish.Run(ctx, m.Store, pub)
		if err != nil {
			return nil, err
		}

		// The uploaded archive was only here for this fetch and any retry before
		// it succeeded; the working copy is what the profile keeps. Deleting it
		// after the install rather than after the fetch means a publish that
		// failed can be retried without uploading 300 MB again.
		m.discardUpload(opts.Source)

		if req.Activate && m.Activate != nil {
			if err := m.Activate(ctx, profile); err != nil {
				return nil, err
			}
		}

		result := &JobResult{
			Pack:     res.Pack,
			Profile:  profile,
			Files:    res.Files,
			Bytes:    res.Bytes,
			Warnings: append(res.Warnings, uploaded.Warnings...),
		}
		for _, f := range res.Planned {
			if strings.HasPrefix(f.Path, "mods/") {
				result.Mods = append(result.Mods, f)
			}
		}
		return result, nil
	})
	return m.Job(), nil
}

// InstallVanilla publishes a server with no mods into a profile.
//
// It is the same publish a fetched pack gets, run from a directory holding
// nothing but a pack.json: the launcher is fetched by the same code, the player
// list is the same roster, the world guard reads the same marker, and `mods/` is
// emptied by the same prune. That is the point — vanilla is a pack with no mods,
// not a second way to build a server.
//
// The directory is the manager's own scratch, emptied first. It is deliberately
// not `packs/<profile>/`: that may still hold a pack fetched under the same
// name, and publishing it would send those jars up as "vanilla".
func (m *Manager) InstallVanilla(ctx context.Context, req VanillaRequest) (*Job, error) {
	pk := publish.VanillaPack(req.MC)
	// The version check belongs before the job slot is claimed, not inside the
	// goroutine: a version the image has no JDK for is a refusal the page can show
	// immediately, and the launcher fetch would otherwise fail on the VPS instead.
	if err := publish.CheckPack(pk); err != nil {
		return nil, err
	}
	profile := strings.TrimSpace(req.Profile)
	if profile == "" {
		profile = publish.ProfileFromSlug(pk.Slug)
	}
	if err := publish.ValidateProfile(profile); err != nil {
		return nil, err
	}

	job, err := m.begin("install", pk.Describe(), profile)
	if err != nil {
		return nil, err
	}

	// The cache grows by one archive per new pack version, and nothing else ever
	// looks at it. Sweeping here means it is pruned on the only path that adds to it.
	if freed, n := m.pruneCache(time.Now(), ""); n > 0 {
		m.Log.Info("pruned pack archives", "count", n, "bytes", freed)
	}

	m.run(ctx, job, func(ctx context.Context) (*JobResult, error) {
		dir := filepath.Join(m.Dir, "_vanilla")
		if err := os.RemoveAll(dir); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		if err := publish.WritePack(dir, pk); err != nil {
			return nil, err
		}

		// Same as a fetched install: the roster owns the whitelist, and resolving
		// names again through Mojang is slower and rate-limited.
		players, err := publish.ReadPlayers(ctx, m.Store, m.AssetBucket)
		if err != nil && !errors.Is(err, publish.ErrNotFound) {
			return nil, err
		}
		// Missing and empty are the same answer: a server nobody can join is not an
		// install worth making, and `[]` is what removing the last player leaves.
		if err != nil || players.AllowsNobody() {
			return nil, fmt.Errorf("the server-wide player list is empty; add someone on the page first, or the server would refuse everybody")
		}

		pub := m.publishOptions(profile)
		pub.Dir = dir
		pub.Players = players
		pub.NewWorld = req.NewWorld
		pub.KeepWorld = req.KeepWorld
		pub.Progress = m.uploadProgress(job)
		uploaded, err := publish.Run(ctx, m.Store, pub)
		if err != nil {
			return nil, err
		}

		if req.Activate && m.Activate != nil {
			if err := m.Activate(ctx, profile); err != nil {
				return nil, err
			}
		}
		return &JobResult{
			Pack:     pk,
			Profile:  profile,
			Files:    len(uploaded.Uploaded) + len(uploaded.Unchanged),
			Bytes:    uploaded.TotalSize,
			Warnings: uploaded.Warnings,
		}, nil
	})
	return m.Job(), nil
}

// publishOptions is the part of publish's options that comes from the manager.
func (m *Manager) publishOptions(profile string) publish.Options {
	return publish.Options{
		AssetBucket: m.AssetBucket,
		WorldBucket: m.WorldBucket,
		Profile:     profile,
		Regions:     m.Regions,
		Log:         m.Log,
	}
}

// ReceiveUpload stores an uploaded .mrpack so preview and install can read it
// from disk. It is the panel's door to the same Fetch `outpost pack fetch
// <path>` runs: same manifest reader, same side rules, same pack.json, same
// refusal of a Minecraft version the image has no JDK for.
//
// One archive per profile, replaced by the next upload: a preview held while a
// second export arrives would otherwise point at the old build. The archive is
// written to a temp file beside it and renamed only when complete, so a dropped
// connection never leaves a half-written .mrpack for a preview to trip on.
//
// An upload takes the same slot as a preview, an install and a profile delete:
// an install reads its archive at the start and discards that path when it
// succeeds, so a replacement arriving mid-install would be deleted by the older
// job, and an upload landing during a delete would write into a profile that is
// being removed.
func (m *Manager) ReceiveUpload(req UploadRequest) (Upload, error) {
	var out Upload
	profile, err := m.UploadProfile(req.Profile, req.Filename)
	if err != nil {
		return out, err
	}
	release, err := m.Lease()
	if err != nil {
		return out, err
	}
	defer release()

	dir := m.uploadsDir()
	if req.Body == nil {
		return out, fmt.Errorf("%s is empty, so there is no pack in it", req.Filename)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return out, err
	}
	tmp, err := os.CreateTemp(dir, ".upload-*.tmp")
	if err != nil {
		return out, err
	}
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}

	limit := m.UploadLimit()
	// Read one byte past the cap so an exactly-at-the-cap archive is accepted and
	// a larger one is refused rather than silently truncated.
	n, err := io.Copy(tmp, io.LimitReader(req.Body, limit+1))
	if err != nil {
		cleanup()
		return out, fmt.Errorf("receive %s: %w", req.Filename, err)
	}
	if n > limit {
		cleanup()
		return out, fmt.Errorf("%w: the .mrpack is over %s — a pack archive holds its index and overrides, not its mods",
			ErrUploadTooLarge, humanSize(limit))
	}
	if n == 0 {
		cleanup()
		return out, fmt.Errorf("%s is empty, so there is no pack in it", req.Filename)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return out, err
	}

	dest := m.uploadPath(profile)
	if err := os.Rename(tmp.Name(), dest); err != nil {
		_ = os.Remove(tmp.Name())
		return out, err
	}
	return Upload{Source: dest, Profile: profile, Bytes: n}, nil
}

// Upload is a received .mrpack. Source is what preview and install take as
// their source string; Profile is the one the upload is destined for.
type Upload struct {
	Source  string `json:"source"`
	Profile string `json:"profile"`
	Bytes   int64  `json:"bytes"`
}

// UploadRequest is one upload in flight. Filename is the name the browser sent,
// used to derive the profile the same way a local path does; Profile overrides it.
type UploadRequest struct {
	Profile  string
	Filename string
	Body     io.Reader
}

// ErrUploadTooLarge is returned when an upload is over MaxUploadBytes.
var ErrUploadTooLarge = errors.New("upload too large")

// MaxUploadBytes is the size cap for a .mrpack uploaded from the panel. A pack
// archive is its index plus overrides — the mods are URLs — so a real one is
// megabytes; the cap is what stops a mistaken file from filling the Potato's
// disk. The CLI's `pack fetch <path>` is not capped: that file is already somebody
// else's disk.
const MaxUploadBytes int64 = 1 << 30

// UploadLimit is the cap this manager enforces, exported so the HTTP handler can
// stop reading past it instead of receiving a body it will only refuse.
func (m *Manager) UploadLimit() int64 {
	if m.MaxUpload > 0 {
		return m.MaxUpload
	}
	return MaxUploadBytes
}

// UploadProfile is the profile an upload lands in: the name it gave, or one
// derived from the file's own name by the same rule a local .mrpack path follows.
// It is validated before a byte is written, because it becomes a directory name
// and an R2 prefix.
func (m *Manager) UploadProfile(profile, filename string) (string, error) {
	if p := strings.TrimSpace(profile); p != "" {
		if err := publish.ValidateProfile(p); err != nil {
			return "", err
		}
		return p, nil
	}

	base := path.Base(strings.ReplaceAll(filename, "\\", "/"))
	if !strings.EqualFold(path.Ext(base), ".mrpack") {
		return "", fmt.Errorf("upload a .mrpack (Prism exports one from any instance); %q is not one", base)
	}
	name := strings.TrimSuffix(base, path.Ext(base))
	if slugify(name) == "" {
		return "", fmt.Errorf("cannot derive a profile name from %q; rename the file or name a profile", base)
	}
	derived := publish.ProfileFromSlug(name)
	if err := publish.ValidateProfile(derived); err != nil {
		return "", err
	}
	return derived, nil
}

// profileFor is the profile a request lands in: the name it gave, or one derived
// from the link (the Modrinth slug), which is the whole "paste and go" promise.
func (m *Manager) profileFor(source, profile string) (string, error) {
	if strings.TrimSpace(profile) == "" {
		derived, err := SourceProfile(source)
		if err != nil {
			return "", err
		}
		profile = derived
	}
	if err := publish.ValidateProfile(profile); err != nil {
		return "", err
	}
	return profile, nil
}

func (m *Manager) profileDir(profile string) string { return filepath.Join(m.Dir, profile) }
func (m *Manager) cacheDir() string                 { return filepath.Join(m.Dir, "_cache") }

// begin claims the single job slot.
func (m *Manager) begin(kind, source, profile string) (*Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if (m.job != nil && m.job.running) || m.leased {
		return nil, ErrBusy
	}
	job := &Job{
		Kind:      kind,
		Phase:     "starting",
		Source:    source,
		Profile:   profile,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
		running:   true,
	}
	m.job = job
	return job, nil
}

// run executes the work and records how it ended.
func (m *Manager) run(ctx context.Context, job *Job, fn func(ctx context.Context) (*JobResult, error)) {
	go func() {
		// The request that asked for this may go away; the install does not. Same
		// rule as renting a server.
		ctx = context.WithoutCancel(ctx)

		// An install rewrites a profile's keys, so it says so for exactly as long as
		// it runs: a start that lands in the middle would rent a server that pulls a
		// half-written pack. The marker is refreshed by progress, so a slow install
		// stays marked and a dead daemon stops being trusted.
		if job.Kind == "install" {
			clear, touch, err := MarkInstalling(m.Dir, job.Profile)
			if err != nil {
				m.Log.Warn("could not mark the install in progress; a start may race it", "err", err)
			} else {
				defer clear()
				// Under the lock: Job() copies the whole struct, so an unlocked
				// write here races with every poll.
				m.mu.Lock()
				job.touch = touch
				m.mu.Unlock()
			}
		}

		result, err := fn(ctx)

		m.mu.Lock()
		defer m.mu.Unlock()
		job.running = false
		job.EndedAt = time.Now().UTC().Format(time.RFC3339)
		if err != nil {
			job.Phase = "failed"
			job.Error = err.Error()
			if m.Log != nil {
				m.Log.Error("pack job failed", "kind", job.Kind, "profile", job.Profile, "err", err)
			}
			return
		}
		if result == nil {
			result = &JobResult{Profile: job.Profile}
		}
		job.Phase = "done"
		job.Done, job.Total = 1, 1
		job.Result = result
		if m.Log != nil {
			m.Log.Info("pack job finished", "kind", job.Kind, "profile", job.Profile, "files", result.Files)
		}
	}()
}

// progress is the fetch half of the counters.
func (m *Manager) progress(job *Job) func(phase string, done, total int) {
	return func(phase string, done, total int) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.job != job {
			return
		}
		job.Phase = phase
		job.Done, job.Total = done, total
		if job.touch != nil {
			job.touch()
		}
	}
}

// uploadProgress is the publish half. It carries the same counters forward so the
// page shows one bar, not two.
func (m *Manager) uploadProgress(job *Job) func(done, total int) {
	return func(done, total int) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.job != job {
			return
		}
		job.Phase = "upload"
		job.Done, job.Total = done, total
		if job.touch != nil {
			job.touch()
		}
	}
}

// ProfileDelete is what removing a profile did.
type ProfileDelete struct {
	Profile string
	// World is the delete of the profile's live world, which goes to the trash
	// rather than away.
	World world.DeleteResult
	// Trashed is false when the profile held no world to trash.
	Trashed bool
	// Assets and Leftovers are how many keys were removed from each bucket: the
	// pack's files, and the world bucket's other things (the marker, the backups).
	Assets    int
	Leftovers int
	// LocalBytes is how much the potato's working copy of the pack was taking. It
	// exists so a page can say what was given back instead of only what left R2.
	LocalBytes int64
}

// DeleteProfile removes a profile: its world (through the trash), its backups,
// its marker and every asset under profiles/<id>/ in both buckets.
//
// It is the answer to "I typed the slug wrong" and to "I tried this pack once",
// and it exists because the alternative was rclone by hand — which does not even
// work on the Potato, whose rclone.conf carries a stale key.
//
// It refuses to remove the active profile. Switching away first is one command
// (`outpost pack use <other>`), and deleting the thing Start boots would leave
// the next session failing at "profile X has no server installed", which is a
// confusing way to learn what you did. `active` is passed in because the active
// profile is the orchestrator's business, and it is checked here rather than only
// at the call sites so a switch between reading it and deleting cannot slip past.
func (m *Manager) DeleteProfile(ctx context.Context, profile, active string, now func() time.Time) (ProfileDelete, error) {
	if err := publish.ValidateProfile(profile); err != nil {
		return ProfileDelete{}, err
	}
	// Checked here rather than only by the two callers: the page reads the active
	// profile and then deletes, and a switch in between would otherwise delete the
	// profile Start boots.
	if profile == active {
		return ProfileDelete{}, fmt.Errorf("profile %q is the active one; switch to another profile first, or delete just its world", profile)
	}
	release, err := m.Lease()
	if err != nil {
		return ProfileDelete{}, fmt.Errorf("cannot delete profile %s: %w", profile, err)
	}
	defer release()

	out := ProfileDelete{Profile: profile}

	// The world first, and through the trash: it is the only thing here that
	// cannot be regenerated from a link and a name.
	dres, err := world.Delete(ctx, m.Store, world.DeleteOptions{WorldBucket: m.WorldBucket, Profile: profile, Now: now})
	if err != nil {
		return out, err
	}
	out.World = dres
	out.Trashed = !dres.Missing

	// Then everything the profile owns in both buckets. The world's archives are
	// already gone (or were never there); what is left under the prefix is the
	// marker, the backups, and the assets themselves.
	for _, bucket := range []string{m.AssetBucket, m.WorldBucket} {
		prefix := publish.ProfilePrefix(profile)
		objects, err := m.Store.List(ctx, bucket, prefix)
		if err != nil {
			return out, err
		}
		for _, o := range objects {
			if err := m.Store.Remove(ctx, bucket, o.Key); err != nil {
				return out, err
			}
			if bucket == m.AssetBucket {
				out.Assets++
			} else {
				out.Leftovers++
			}
		}
	}

	// Then the potato's own copy. R2 is what the VPS boots from, so a directory under
	// the packs root stops being useful the moment the profile is gone — and it is
	// not small: a modpack directory is hundreds of megabytes on a box shared with
	// every other service. Deleting it is also the only way back to a clean disk
	// without an SSH session. The next install downloads it again; that is what the
	// archive cache is for.
	out.LocalBytes, err = m.removePackDir(profile)
	if err != nil {
		return out, err
	}
	return out, nil
}

// removePackDir deletes a profile's working copy and reports how much it held.
//
// Nothing happens when Dir is empty: that is a fetch into a hand-picked directory,
// or a test, and in neither case does this manager own the files.
func (m *Manager) removePackDir(profile string) (int64, error) {
	if m.Dir == "" || profile == "" {
		return 0, nil
	}
	var size int64
	// The uploaded archive, when one is still waiting to be installed: it belongs
	// to this profile and nothing else will ever read it once the profile is gone.
	if info, err := os.Stat(m.uploadPath(profile)); err == nil {
		size += info.Size()
		if err := os.Remove(m.uploadPath(profile)); err != nil {
			return size, fmt.Errorf("the profile is gone from R2, but its upload %s could not be removed: %w", m.uploadPath(profile), err)
		}
	}
	dir := m.profileDir(profile)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return size, nil
	}

	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // a file that vanished mid-walk is not a failed delete
		}
		if !d.IsDir() {
			if info, err := d.Info(); err == nil {
				size += info.Size()
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if err := os.RemoveAll(dir); err != nil {
		return size, fmt.Errorf("the profile is gone from R2, but %s could not be removed: %w", dir, err)
	}
	return size, nil
}

// cacheRetention is how long a downloaded .mrpack is kept. It matches the trash's
// retention: long enough that re-installing the same pack a fortnight later does not
// re-download a hundred megabytes, short enough that the cache is not a museum.
const cacheRetention = 14 * 24 * time.Hour

// uploadsDirName is where panel uploads wait, one archive per profile in a
// directory nothing else shares. Underscore-prefixed, like _cache and _vanilla,
// so no profile can collide with it.
const uploadsDirName = "_uploads"

func (m *Manager) uploadsDir() string { return filepath.Join(m.Dir, uploadsDirName) }
func (m *Manager) uploadPath(profile string) string {
	return filepath.Join(m.uploadsDir(), profile+".mrpack")
}

// discardUpload removes an archive this manager received, and nothing else: a
// source outside the upload directory is somebody's own .mrpack (the CLI's `pack
// fetch <path>`), and deleting that would be a surprise.
func (m *Manager) discardUpload(source string) {
	if m.Dir == "" || source == "" {
		return
	}
	abs, err := filepath.Abs(source)
	if err != nil {
		return
	}
	dir, err := filepath.Abs(m.uploadsDir())
	if err != nil {
		return
	}
	if filepath.Dir(abs) != dir || !strings.HasSuffix(abs, ".mrpack") {
		return
	}
	_ = os.Remove(abs)
}

// pruneCache drops archived .mrpack files past their retention — downloaded ones
// under _cache and panel uploads under _uploads — and reports what it freed.
// Age rather than "unreferenced", because one archive can belong to several
// profiles and the cache exists to save a download, not to be complete.
//
// keep is the source of the job this call is starting: a returning user pressing
// Install on a preview from a fortnight ago must not have its archive swept out
// from under the fetch.
func (m *Manager) pruneCache(now time.Time, keep string) (int64, int) {
	freed, count := pruneDir(m.cacheDir(), now, "")
	f, c := pruneDir(m.uploadsDir(), now, keep)
	return freed + f, count + c
}

func pruneDir(dir string, now time.Time, keep string) (int64, int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0
	}
	keepAbs, _ := filepath.Abs(keep)
	var (
		freed int64
		count int
	)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".mrpack") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if abs, err := filepath.Abs(path); err == nil && keep != "" && abs == keepAbs {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < cacheRetention {
			continue
		}
		if os.Remove(path) == nil {
			freed += info.Size()
			count++
		}
	}
	return freed, count
}

// humanSize is a one-decimal size for the refusals and the log.
func humanSize(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KB", "MB", "GB"}
	v := float64(n)
	for _, u := range units {
		v /= 1024
		if v < 1024 {
			return fmt.Sprintf("%.1f %s", v, u)
		}
	}
	return fmt.Sprintf("%.1f TB", v)
}

// Lease claims the single slot the jobs use, for work that is short enough to
// finish inside the request it belongs to. A delete is that work: it removes a
// profile's keys, and an install running at the same time would keep uploading
// under the prefix after the delete returned, leaving a profile that is half
// gone and reported as gone.
func (m *Manager) Lease() (release func(), err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if (m.job != nil && m.job.running) || m.leased {
		return nil, ErrBusy
	}
	m.leased = true
	return func() {
		m.mu.Lock()
		m.leased = false
		m.mu.Unlock()
	}, nil
}
