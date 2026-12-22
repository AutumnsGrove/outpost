package pack

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/autumnsgrove/outpost/internal/publish"
	"github.com/autumnsgrove/outpost/internal/r2"
)

// memStore is the slice of R2 the manager reads and writes, in memory.
type memStore struct{ objects map[string][]byte }

func newMemStore() *memStore { return &memStore{objects: map[string][]byte{}} }

func (m *memStore) Put(_ context.Context, _, key string, r io.Reader, _ int64, _ string) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.objects[key] = b
	return nil
}

func (m *memStore) Get(_ context.Context, _, key string) ([]byte, error) {
	b, ok := m.objects[key]
	if !ok {
		return nil, r2.ErrNotFound
	}
	return b, nil
}

func (m *memStore) Stat(_ context.Context, _, key string) (r2.Info, error) {
	b, ok := m.objects[key]
	if !ok {
		return r2.Info{}, r2.ErrNotFound
	}
	return r2.Info{Size: int64(len(b))}, nil
}

func (m *memStore) List(_ context.Context, _, prefix string) ([]r2.Object, error) {
	var out []r2.Object
	for k, v := range m.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, r2.Object{Key: k, Size: int64(len(v))})
		}
	}
	return out, nil
}

func (m *memStore) Copy(_ context.Context, _, srcKey, dstKey string) (int64, error) {
	b, ok := m.objects[srcKey]
	if !ok {
		return 0, r2.ErrNotFound
	}
	m.objects[dstKey] = append([]byte(nil), b...)
	return int64(len(b)), nil
}

func (m *memStore) Remove(_ context.Context, _, key string) error {
	delete(m.objects, key)
	return nil
}

func newManager(t *testing.T) (*Manager, *memStore) {
	t.Helper()
	store := newMemStore()
	return &Manager{
		AssetBucket: "mc-assets",
		WorldBucket: "mc-worlds",
		Dir:         t.TempDir(),
		Store:       store,
		Log:         testLogger(),
	}, store
}

func TestProfilesSeesBothBucketsAndTheActiveOne(t *testing.T) {
	m, store := newManager(t)
	store.objects["profiles/cobblemon/pack.json"] = []byte(`{"slug":"cobblemon","name":"Cobblemon","versionId":"v1"}`)
	store.objects["profiles/cobblemon/mods/a.jar"] = []byte("jar")
	store.objects["profiles/cobblemon/mods/b.jar"] = []byte("jar")
	store.objects["profiles/cobblemon/world.tar.gz"] = []byte("world")
	store.objects["profiles/cobblemon/pack.json"] = []byte(`{"slug":"cobblemon","name":"Cobblemon","versionId":"v1"}`)
	// A profile that only has a world (installed assets were removed by hand).
	store.objects["profiles/orphan/world.tar.gz"] = []byte("world")

	profiles, err := m.Profiles(context.Background(), "cobblemon")
	if err != nil {
		t.Fatalf("profiles: %v", err)
	}
	if len(profiles) != 2 {
		t.Fatalf("profiles = %+v", profiles)
	}

	byID := map[string]Profile{}
	for _, p := range profiles {
		byID[p.ID] = p
	}
	cob := byID["cobblemon"]
	if !cob.Active || cob.Mods != 2 || !cob.HasWorld || cob.Pack == nil || cob.Pack.Name != "Cobblemon" {
		t.Fatalf("cobblemon = %+v", cob)
	}
	if byID["orphan"].Active || byID["orphan"].Pack != nil || !byID["orphan"].HasWorld {
		t.Fatalf("orphan = %+v", byID["orphan"])
	}
}

func TestTheProfileComesFromTheLinkWhenNobodyNamesOne(t *testing.T) {
	m, _ := newManager(t)
	for src, want := range map[string]string{
		"https://modrinth.com/modpack/cobblemon-fabric": "cobblemon-fabric",
		"cobblemon-fabric": "cobblemon-fabric",
		"https://cdn.modrinth.com/data/x/versions/y/My Pack.mrpack": "my-pack",
	} {
		got, err := m.profileFor(src, "")
		if err != nil {
			t.Fatalf("profileFor(%q): %v", src, err)
		}
		if got != want {
			t.Errorf("profileFor(%q) = %q, want %q", src, got, want)
		}
	}

	// A name that is not one is refused before anything is downloaded.
	if _, err := m.profileFor("cobblemon-fabric", "../etc"); err == nil {
		t.Fatal("a path was accepted as a profile")
	}
}

func TestOneJobAtATime(t *testing.T) {
	m, _ := newManager(t)

	first, err := m.begin("preview", "cobblemon", "cobblemon")
	if err != nil {
		t.Fatalf("first job: %v", err)
	}
	if _, err := m.begin("install", "cobblemon", "cobblemon"); !errors.Is(err, ErrBusy) {
		t.Fatalf("second job = %v, want ErrBusy", err)
	}

	// Finishing it frees the slot.
	m.run(context.Background(), first, func(context.Context) (*JobResult, error) {
		return &JobResult{Profile: "cobblemon"}, nil
	})
	deadline := time.Now().Add(2 * time.Second)
	for m.Job().running && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := m.begin("preview", "again", "cobblemon"); err != nil {
		t.Fatalf("the slot was not freed: %v", err)
	}
}

func TestAFailedJobSaysWhy(t *testing.T) {
	m, _ := newManager(t)
	job, err := m.begin("install", "cobblemon", "cobblemon")
	if err != nil {
		t.Fatal(err)
	}
	m.run(context.Background(), job, func(context.Context) (*JobResult, error) {
		return nil, errors.New("modrinth has no such project")
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got := m.Job()
		if got.Phase == "failed" {
			if !strings.Contains(got.Error, "no such project") {
				t.Fatalf("error = %q", got.Error)
			}
			if got.EndedAt == "" {
				t.Fatal("a failed job should record when it ended")
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the job never reported a failure")
}

// testLogger is a quiet logger for the manager's own noise.
func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestTheInstallMarkerLivesExactlyAsLongAsTheJob(t *testing.T) {
	m, _ := newManager(t)

	if _, _, busy := InstallingNow(m.Dir); busy {
		t.Fatal("nothing is installing yet")
	}

	// run owns the marker for install jobs, so this exercises the same path the
	// page takes — deleting the marker logic leaves this failing.
	job, err := m.begin("install", "cobblemon", "cobblemon")
	if err != nil {
		t.Fatal(err)
	}

	var during string
	var busyDuring bool
	m.run(context.Background(), job, func(context.Context) (*JobResult, error) {
		during, _, busyDuring = InstallingNow(m.Dir)
		return &JobResult{}, nil
	})

	deadline := time.Now().Add(2 * time.Second)
	for m.Job().running && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !busyDuring || during != "cobblemon" {
		t.Fatalf("the marker was not there during the install: %q %v", during, busyDuring)
	}
	if _, _, busy := InstallingNow(m.Dir); busy {
		t.Fatal("the marker outlived the install")
	}
}

func TestAProgressTickKeepsTheMarkerFresh(t *testing.T) {
	m, _ := newManager(t)
	clear, touch, err := MarkInstalling(m.Dir, "cobblemon")
	if err != nil {
		t.Fatal(err)
	}
	defer clear()

	// Backdate it, then refresh: freshness is silence, not duration.
	old := time.Now().Add(-2 * staleInstall)
	path := filepath.Join(m.Dir, installMarker)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if _, _, busy := InstallingNow(m.Dir); busy {
		t.Fatal("a marker with no progress for two hours was trusted")
	}
	touch()
	if _, _, busy := InstallingNow(m.Dir); !busy {
		t.Fatal("a refreshed marker was not trusted")
	}
}

func TestAStaleInstallMarkerDoesNotBlockAStart(t *testing.T) {
	m, _ := newManager(t)
	if err := os.MkdirAll(m.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A daemon killed mid-install leaves the marker behind. Later it must not stop
	// a rental for ever.
	path := filepath.Join(m.Dir, installMarker)
	if err := os.WriteFile(path, []byte("cobblemon\n"+time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if _, _, busy := InstallingNow(m.Dir); busy {
		t.Fatal("a stale marker blocked a start")
	}
}

func TestProgressRefreshesTheInstallMarker(t *testing.T) {
	m, _ := newManager(t)
	job, err := m.begin("install", "cobblemon", "cobblemon")
	if err != nil {
		t.Fatal(err)
	}

	// Both halves of an install report progress, and each report has to keep the
	// marker fresh: that is what stops a slow install from dropping the guard that
	// keeps a rental from landing mid-rewrite. The assertions run inside the job
	// goroutine, so failures come back through a channel rather than t.Fatal.
	done := make(chan error, 1)
	m.run(context.Background(), job, func(context.Context) (*JobResult, error) {
		path := filepath.Join(m.Dir, installMarker)
		backdate := func() error {
			old := time.Now().Add(-2 * staleInstall)
			if err := os.Chtimes(path, old, old); err != nil {
				return err
			}
			if _, _, busy := InstallingNow(m.Dir); busy {
				return errors.New("a two-hour-old marker was trusted")
			}
			return nil
		}

		if err := backdate(); err != nil {
			return nil, err
		}
		m.progress(job)("files", 1, 2) // the fetch callback
		if _, _, busy := InstallingNow(m.Dir); !busy {
			return nil, errors.New("the fetch progress callback did not refresh the marker")
		}

		if err := backdate(); err != nil {
			return nil, err
		}
		m.uploadProgress(job)(1, 2) // the publish callback
		if _, _, busy := InstallingNow(m.Dir); !busy {
			return nil, errors.New("the upload progress callback did not refresh the marker")
		}
		return &JobResult{}, nil
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got := m.Job()
		if !got.running {
			if got.Error != "" {
				done <- errors.New(got.Error)
			} else {
				done <- nil
			}
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("the job never finished")
	}
}

func TestVersionsSaysWhatThisServerCanRun(t *testing.T) {
	m, store := newManager(t)

	// The fake Modrinth answers with four versions spanning three game versions.
	srv := newFakeModrinth(t, []Version{
		{ID: "v4", VersionNumber: "15.0.0-beta.4", VersionType: "beta", GameVersions: []string{"26.3"}, Loaders: []string{"fabric"}},
		// Between the 1.21.x and 26.x ranges: no JDK row, so not bootable.
		{ID: "v3", VersionNumber: "14.1.2", VersionType: "release", GameVersions: []string{"1.22.4"}, Loaders: []string{"fabric"}},
		{ID: "v2", VersionNumber: "5.4.1", VersionType: "alpha", GameVersions: []string{"1.20.1"}, Loaders: []string{"fabric"}},
		{ID: "v1", VersionNumber: "5.2.8", VersionType: "release", GameVersions: []string{"1.20.1"}, Loaders: []string{"fabric"}},
		{ID: "v0", VersionNumber: "0.9.0", VersionType: "release", GameVersions: []string{"1.20.1"}, Loaders: []string{"forge"}},
	})
	_ = srv
	store.objects["profiles/test-pack/pack.json"] = []byte(`{"slug":"test-pack","versionId":"v1"}`)

	out, err := m.Versions(context.Background(), "https://modrinth.com/modpack/test-pack", "")
	if err != nil {
		t.Fatalf("versions: %v", err)
	}
	if out.Total != 5 || len(out.Choices) != 5 {
		t.Fatalf("choices = %d of %d", len(out.Choices), out.Total)
	}
	if out.Installed != "v1" {
		t.Fatalf("installed = %q, want v1", out.Installed)
	}
	if out.Newer != "5.4.1" {
		t.Fatalf("newer = %q, want the newest bootable one that is not installed", out.Newer)
	}

	byNumber := map[string]VersionChoice{}
	for _, c := range out.Choices {
		byNumber[c.Number] = c
	}
	if !byNumber["5.2.8"].Bootable || !byNumber["5.2.8"].Installed {
		t.Fatalf("5.2.8 = %+v", byNumber["5.2.8"])
	}
	if !byNumber["5.4.1"].Bootable {
		t.Fatalf("an alpha for the supported Minecraft version is still runnable: %+v", byNumber["5.4.1"])
	}
	// The reason has to name the blocker, not just say no.
	if c := byNumber["14.1.2"]; c.Bootable || !strings.Contains(c.Reason, "Java 17") {
		t.Fatalf("14.1.2 = %+v", c)
	}
	// A version inside a range is bootable even though no button offers it, which is
	// the point of the ranges: 26.2 needs Java 25 and the image has a row for it.
	if c := byNumber["15.0.0-beta.4"]; !c.Bootable {
		t.Fatalf("26.3 is inside the 26.x range: %+v", c)
	}
	if c := byNumber["0.9.0"]; c.Bootable || !strings.Contains(c.Reason, "Fabric") {
		t.Fatalf("0.9.0 = %+v", c)
	}
}

func TestVersionsFindsTheRunnableOnesUnderHundredsOfNewerOnes(t *testing.T) {
	m, store := newManager(t)

	// Fabulously Optimized as it actually is: 300 versions for game versions this
	// server cannot run, then the Fabric/1.20.1 line. A plain "newest 40" window
	// would show forty grey rows and nothing selectable.
	var versions []Version
	for i := 0; i < 300; i++ {
		versions = append(versions, Version{
			ID: fmt.Sprintf("new-%d", i), VersionNumber: fmt.Sprintf("90.%d.0", 300-i),
			VersionType: "release", GameVersions: []string{"1.22.4"}, Loaders: []string{"fabric"},
		})
	}
	for i := 0; i < 5; i++ {
		versions = append(versions, Version{
			ID: fmt.Sprintf("old-%d", i), VersionNumber: fmt.Sprintf("5.%d.0", 5-i),
			VersionType: "release", GameVersions: []string{"1.20.1"}, Loaders: []string{"fabric"},
		})
	}
	newFakeModrinth(t, versions)
	store.objects["profiles/test-pack/pack.json"] = []byte(`{"slug":"test-pack","versionId":"old-1"}`)

	out, err := m.Versions(context.Background(), "test-pack", "")
	if err != nil {
		t.Fatalf("versions: %v", err)
	}

	runnable := 0
	for _, c := range out.Choices {
		if c.Bootable {
			runnable++
		}
	}
	if runnable != 5 {
		t.Fatalf("runnable rows = %d, want all five: %+v", runnable, out.Choices)
	}
	if out.Skipped != 300-1 {
		t.Fatalf("skipped = %d, want the unrunable ones beyond the newest per game version", out.Skipped)
	}
	// The installed one is 5.4.0 and the newest runnable is 5.5.0, so there is an
	// update; from the newest runnable itself there would not be.
	if out.Newer != "5.5.0" {
		t.Fatalf("newer = %q, want 5.5.0", out.Newer)
	}
}

func TestVersionsDoesNotCallAnOlderVersionAnUpdate(t *testing.T) {
	m, store := newManager(t)
	newFakeModrinth(t, []Version{
		{ID: "newest", VersionNumber: "5.5.0", VersionType: "release", GameVersions: []string{"1.20.1"}, Loaders: []string{"fabric"}},
		{ID: "older", VersionNumber: "5.4.0", VersionType: "release", GameVersions: []string{"1.20.1"}, Loaders: []string{"fabric"}},
	})
	// The profile already holds the newest runnable one.
	store.objects["profiles/test-pack/pack.json"] = []byte(`{"slug":"test-pack","versionId":"newest"}`)

	out, err := m.Versions(context.Background(), "test-pack", "")
	if err != nil {
		t.Fatalf("versions: %v", err)
	}
	if out.Newer != "" {
		t.Fatalf("newer = %q: an older version is a downgrade, not an update", out.Newer)
	}
}

func TestVersionsRefusesASourceThatNamesOneVersion(t *testing.T) {
	m, _ := newManager(t)
	_, err := m.Versions(context.Background(), "https://cdn.modrinth.com/data/x/versions/y/Pack.mrpack", "")
	if !errors.Is(err, ErrNoVersions) {
		t.Fatalf("err = %v, want ErrNoVersions", err)
	}
}

func TestEveryPathNamesAProfileByTheSameRule(t *testing.T) {
	m, _ := newManager(t)
	newFakeModrinth(t, []Version{
		{ID: "v1", VersionNumber: "1.0.0", VersionType: "release", GameVersions: []string{"1.20.1"}, Loaders: []string{"fabric"}},
	})

	// A slug with characters the two derivations used to disagree about, and one
	// long enough to need truncating.
	for _, slug := range []string{"cobblemon_fabric", strings.Repeat("a", 40)} {
		src := "https://modrinth.com/modpack/" + slug
		fromSource, err := m.profileFor(src, "")
		if err != nil {
			t.Fatalf("profileFor(%q): %v", src, err)
		}
		listed, err := m.Versions(context.Background(), src, "")
		if err != nil {
			t.Fatalf("versions(%q): %v", src, err)
		}
		if listed.Profile != fromSource {
			t.Errorf("slug %q: picker says %q, install says %q — one of them reads the wrong profile",
				slug, listed.Profile, fromSource)
		}
		if err := publish.ValidateProfile(listed.Profile); err != nil {
			t.Errorf("slug %q produced an invalid profile %q: %v", slug, listed.Profile, err)
		}
	}
}

func TestInstallVanillaLandsInTheVanillaProfile(t *testing.T) {
	m, store := newManager(t)
	// No player list in the bucket: the install must stop before it fetches a
	// launcher, because a server nobody can join is not worth renting.
	store.objects["profiles/other/mods/a.jar"] = []byte("jar")

	job, err := m.InstallVanilla(context.Background(), VanillaRequest{Activate: true})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if job.Profile != "vanilla" {
		t.Fatalf("profile = %q, want the pack's own slug", job.Profile)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got := m.Job()
		if got.Phase == "failed" {
			if !strings.Contains(got.Error, "player list is empty") {
				t.Fatalf("error = %q, want the roster refusal", got.Error)
			}
			if _, err := store.Get(context.Background(), "", "profiles/vanilla/pack.json"); err == nil {
				t.Fatal("a failed vanilla install still wrote a manifest")
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the job never reported a failure")
}

func TestInstallVanillaRefusesANameThatCouldNotBeAKey(t *testing.T) {
	m, _ := newManager(t)
	if _, err := m.InstallVanilla(context.Background(), VanillaRequest{Profile: "Vanilla World"}); err == nil {
		t.Fatal("want a bad-profile refusal")
	}
}

// The version has to reach the pack before the job starts: the job's own name is
// what the panel and the log show, and it is the only thing a test can check
// without fetching a launcher.
func TestInstallVanillaTakesTheVersionItWasAsked(t *testing.T) {
	m, store := newManager(t)
	// No roster, so the job fails before it fetches anything — the version is what
	// this test is about, not the install.
	job, err := m.InstallVanilla(context.Background(), VanillaRequest{MC: "1.21.1"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if !strings.Contains(job.Source, "1.21.1") {
		t.Fatalf("job = %q, want the version in its name", job.Source)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := m.Job(); got.Phase == "failed" {
			if !strings.Contains(got.Error, "player list is empty") {
				t.Fatalf("error = %q, want the roster refusal", got.Error)
			}
			if _, err := store.Get(context.Background(), "", "profiles/vanilla/pack.json"); err == nil {
				t.Fatal("a failed vanilla install still wrote a manifest")
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the job never reported a failure")
}

// A version with no JDK row is refused before the job slot is claimed, so the
// page gets a sentence instead of a rental that dies at boot. The refusal is
// publish's, not a second copy of it.
func TestInstallVanillaRefusesAVersionWithNoJDK(t *testing.T) {
	m, _ := newManager(t)

	_, err := m.InstallVanilla(context.Background(), VanillaRequest{MC: "1.16.5"})
	if err == nil || !strings.Contains(err.Error(), publish.MinecraftList()) {
		t.Fatalf("want a refusal naming the table, got %v", err)
	}
	if job := m.Job(); job != nil {
		t.Fatalf("a refused install claimed the job slot: %+v", job)
	}
}

func TestInstallRefusesAnEmptyRosterBeforeDownloading(t *testing.T) {
	m, store := newManager(t)
	// The roster exists but holds nobody: what removing the last player leaves.
	store.objects["server/whitelist.json"] = []byte("[]")
	store.objects["server/ops.json"] = []byte("[]")

	// No Modrinth fake is installed, so anything that reached the network would
	// fail differently: the roster refusal has to come first.
	if _, err := m.Install(context.Background(), InstallRequest{Source: "test-pack"}); err != nil {
		t.Fatalf("start: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		job := m.Job()
		if job.Phase == "failed" {
			if !strings.Contains(job.Error, "player list is empty") {
				t.Fatalf("error = %q, want the roster refusal", job.Error)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the job never reported a failure")
}

func TestInstallVanillaCanAnswerTheWorldQuestion(t *testing.T) {
	m, store := newManager(t)
	store.objects["server/whitelist.json"] = []byte(`[{"uuid":"x","name":"Notch"}]`)
	// The vanilla profile holds a world somebody else's pack made.
	store.objects["profiles/vanilla/world.tar.gz"] = []byte("world")
	store.objects["profiles/vanilla/pack.json"] = []byte(`{"source":"modrinth","slug":"cobblemon","versionId":"v1"}`)

	// Without an answer the job refuses, and the panel turns that into a button.
	if _, err := m.InstallVanilla(context.Background(), VanillaRequest{}); err != nil {
		t.Fatalf("start: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := m.Job(); got.Phase == "failed" {
			if !strings.Contains(got.Error, "--new-world") {
				t.Fatalf("error = %q, want the world question", got.Error)
			}
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// With NewWorld it is answerable from the page, which has no CLI flag to pass.
	if _, err := m.InstallVanilla(context.Background(), VanillaRequest{NewWorld: true}); err != nil {
		t.Fatalf("second start: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		job := m.Job()
		// The Fabric fetch is real, so a network failure is not this test's business;
		// what matters is that the world question no longer stops it.
		if strings.Contains(job.Error, "--new-world") {
			t.Fatalf("NewWorld did not answer the question: %s", job.Error)
		}
		if job.Phase == "failed" || (job.Phase == "done" && job.Kind == "install") {
			if !strings.Contains(job.Error, "--new-world") {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestDeleteProfileTrashesTheWorldAndRemovesTheRest(t *testing.T) {
	m, store := newManager(t)
	store.objects["profiles/typo/pack.json"] = []byte(`{"slug":"typo","name":"Tpyo"}`)
	store.objects["profiles/typo/mods/a.jar"] = []byte("jar")
	store.objects["profiles/typo/world.tar.gz"] = []byte("the world")
	store.objects["profiles/typo/backups/world-2026.tar.gz"] = []byte("older")
	store.objects["profiles/typo/trash/typo-20260101T000000Z.tar.gz"] = []byte("even older")
	// Another profile's things must survive untouched.
	store.objects["profiles/keep/mods/a.jar"] = []byte("jar")

	res, err := m.DeleteProfile(context.Background(), "typo", "default", func() time.Time {
		return time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !res.Trashed {
		t.Fatal("the profile held a world and it was not trashed")
	}
	if _, ok := store.objects["trash/typo-20261115T120000Z.tar.gz"]; !ok {
		t.Fatalf("no trash copy: %v", keysOf(store))
	}
	for key := range store.objects {
		if strings.HasPrefix(key, "profiles/typo/") {
			t.Fatalf("%s survived the profile delete", key)
		}
	}
	if _, ok := store.objects["profiles/keep/mods/a.jar"]; !ok {
		t.Fatal("deleting one profile removed another's files")
	}
	// memStore is not bucket-aware, so the split between the two counts is not
	// meaningful here; the total is everything the profile still owned.
	if res.Assets+res.Leftovers != 4 {
		t.Fatalf("removed %d assets + %d leftovers, want 4", res.Assets, res.Leftovers)
	}
}

func TestDeleteProfileWithNoWorldStillRemovesTheFiles(t *testing.T) {
	m, store := newManager(t)
	store.objects["profiles/half/mods/a.jar"] = []byte("jar")

	res, err := m.DeleteProfile(context.Background(), "half", "default", nil)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if res.Trashed {
		t.Fatal("nothing to trash, but it says it trashed something")
	}
	if _, ok := store.objects["profiles/half/mods/a.jar"]; ok {
		t.Fatal("the assets survived")
	}
}

func TestDeleteProfileRefusesANameThatCouldNotBeAKey(t *testing.T) {
	m, _ := newManager(t)
	if _, err := m.DeleteProfile(context.Background(), "Two Words", "default", nil); err == nil {
		t.Fatal("want a bad-profile refusal")
	}
}

func keysOf(m *memStore) []string {
	out := make([]string, 0, len(m.objects))
	for k := range m.objects {
		out = append(out, k)
	}
	return out
}

func TestDeleteProfileRefusesWhileAJobIsRunning(t *testing.T) {
	m, store := newManager(t)
	store.objects["profiles/typo/mods/a.jar"] = []byte("jar")

	job, err := m.begin("install", "cobblemon", "typo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.DeleteProfile(context.Background(), "typo", "default", nil); !errors.Is(err, ErrBusy) {
		t.Fatalf("delete during an install = %v, want ErrBusy", err)
	}
	if _, ok := store.objects["profiles/typo/mods/a.jar"]; !ok {
		t.Fatal("the refusal still removed files")
	}

	// Once the job is finished the slot is free again.
	m.mu.Lock()
	job.running = false
	m.mu.Unlock()
	if _, err := m.DeleteProfile(context.Background(), "typo", "default", nil); err != nil {
		t.Fatalf("delete after the job: %v", err)
	}
}

func TestDeleteProfileRefusesTheActiveProfileItself(t *testing.T) {
	m, store := newManager(t)
	store.objects["profiles/current/mods/a.jar"] = []byte("jar")

	// The caller passes the active profile, so a switch between reading it and
	// deleting cannot delete the one Start boots.
	if _, err := m.DeleteProfile(context.Background(), "current", "current", nil); err == nil {
		t.Fatal("the active profile was deleted")
	}
	if _, ok := store.objects["profiles/current/mods/a.jar"]; !ok {
		t.Fatal("the refusal still removed files")
	}
}

// With more than one runnable Minecraft version, "the newest runnable build" is no
// longer the same question as "an update for this world": a 1.21.1 build of the
// same pack is runnable, and installing it would replace the world, not update it.
func TestVersionsDoesNotCallAnotherMinecraftVersionAnUpdate(t *testing.T) {
	m, store := newManager(t)
	newFakeModrinth(t, []Version{
		{ID: "java21", VersionNumber: "6.0.0", VersionType: "release", GameVersions: []string{"1.21.1"}, Loaders: []string{"fabric"}},
		{ID: "newer", VersionNumber: "5.5.0", VersionType: "release", GameVersions: []string{"1.20.1"}, Loaders: []string{"fabric"}},
		{ID: "have", VersionNumber: "5.4.0", VersionType: "release", GameVersions: []string{"1.20.1"}, Loaders: []string{"fabric"}},
	})
	store.objects["profiles/test-pack/pack.json"] = []byte(`{"slug":"test-pack","versionId":"have","mc":"1.20.1"}`)

	out, err := m.Versions(context.Background(), "test-pack", "")
	if err != nil {
		t.Fatalf("versions: %v", err)
	}
	if out.Newer != "5.5.0" {
		t.Fatalf("newer = %q: 6.0.0 is a different game, not an update of a 1.20.1 world", out.Newer)
	}
	// It is still offered: the ceiling has to be visible, not hidden.
	for _, c := range out.Choices {
		if c.ID == "java21" && (!c.Bootable || c.Reason != "") {
			t.Fatalf("1.21.1 should be runnable now it has a JDK: %+v", c)
		}
	}
}

// The budget is per game version, not per list. A pack with a long 1.21.1 tail must
// not spend the forty row budget on builds a 1.20.1 profile cannot install and push
// the installed build — and its update — off the picker, which is the one thing the
// picker exists to show.
func TestVersionsSpendsTheBudgetOnTheVersionTheProfileCanInstall(t *testing.T) {
	m, store := newManager(t)
	versions := []Version{}
	// Forty-five newer 1.21.1 releases: runnable, and useless to a 1.20.1 profile.
	for i := 0; i < 45; i++ {
		versions = append(versions, Version{
			ID: fmt.Sprintf("new-%d", i), VersionNumber: fmt.Sprintf("20.%d.0", 45-i),
			VersionType: "release", GameVersions: []string{"1.21.1"}, Loaders: []string{"fabric"},
		})
	}
	versions = append(versions,
		Version{ID: "update", VersionNumber: "5.5.0", VersionType: "release", GameVersions: []string{"1.20.1"}, Loaders: []string{"fabric"}},
		Version{ID: "held", VersionNumber: "5.4.0", VersionType: "release", GameVersions: []string{"1.20.1"}, Loaders: []string{"fabric"}},
	)
	newFakeModrinth(t, versions)
	store.objects["profiles/test-pack/pack.json"] = []byte(`{"slug":"test-pack","versionId":"held","mc":"1.20.1"}`)

	out, err := m.Versions(context.Background(), "test-pack", "")
	if err != nil {
		t.Fatalf("versions: %v", err)
	}

	byID := map[string]VersionChoice{}
	for _, c := range out.Choices {
		byID[c.ID] = c
	}
	if !byID["held"].Installed {
		t.Fatal("the version the profile holds was pushed off the list")
	}
	if _, ok := byID["update"]; !ok {
		t.Fatal("the 1.20.1 update was pushed off the list by the 1.21.1 tail")
	}
	// The tail is still visible as one row, so nobody concludes the pack has no
	// 1.21.1 build at all.
	if !byID["new-0"].Bootable {
		t.Fatalf("the newest 1.21.1 build is not listed as runnable: %+v", byID["new-0"])
	}
	if _, ok := byID["new-1"]; ok {
		t.Fatal("every 1.21.1 release was listed; one row is the ceiling")
	}
	if out.Newer != "5.5.0" {
		t.Fatalf("newer = %q, want the 1.20.1 update", out.Newer)
	}
}

// A deleted profile leaves nothing behind: R2 is what the VPS boots from, and the
// working copy on the potato is hundreds of megabytes that nothing will ever read.
func TestDeletingAProfileRemovesItsLocalCopy(t *testing.T) {
	m, store := newManager(t)
	m.Dir = t.TempDir()
	m.Store = store

	profile := "test-pack"
	dir := m.profileDir(profile)
	if err := os.MkdirAll(filepath.Join(dir, "mods"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mods", "a.jar"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pack.json"), []byte(`{"slug":"test-pack"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	store.objects["profiles/test-pack/mods/a.jar"] = []byte("x")

	res, err := m.DeleteProfile(context.Background(), profile, "other", time.Now)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if res.LocalBytes < 4096 {
		t.Fatalf("LocalBytes = %d, want the size of what was removed", res.LocalBytes)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("the working copy survived the delete")
	}
}

// The archive cache ages out: one archive per pack version, forever, otherwise.
func TestTheArchiveCachePrunesWhatIsPastItsRetention(t *testing.T) {
	m, _ := newManager(t)
	m.Dir = t.TempDir()
	if err := os.MkdirAll(m.cacheDir(), 0o755); err != nil {
		t.Fatal(err)
	}

	old := filepath.Join(m.cacheDir(), "old-pack-abc123.mrpack")
	fresh := filepath.Join(m.cacheDir(), "fresh-pack-def456.mrpack")
	for _, p := range []string{old, fresh} {
		if err := os.WriteFile(p, make([]byte, 2048), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stale := time.Now().Add(-cacheRetention - time.Hour)
	if err := os.Chtimes(old, stale, stale); err != nil {
		t.Fatal(err)
	}

	freed, count := m.pruneCache(time.Now(), "")
	if count != 1 || freed != 2048 {
		t.Fatalf("pruned %d file(s), %d bytes; want the stale one only", count, freed)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("the stale archive survived")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("a fresh archive was pruned: %v", err)
	}
}

// --- an uploaded .mrpack ----------------------------------------------------

// waitJob blocks until the current job has finished, for the tests that drive a
// Manager job and assert on how it ended.
func waitJob(t *testing.T, m *Manager) *Job {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got := m.Job()
		if got != nil && (got.Phase == "done" || got.Phase == "failed") {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the job never finished")
	return nil
}

func TestReceiveUploadStoresTheArchiveWherePreviewReadsIt(t *testing.T) {
	api := newModrinth(t)
	api.stage(t)

	m, _ := newManager(t)
	up, err := m.ReceiveUpload(UploadRequest{
		Filename: "BecomingAutumn+Create.mrpack",
		Body:     bytes.NewReader(api.mrpack),
	})
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	if up.Profile != "becomingautumn-create" {
		t.Fatalf("profile = %q, want one derived from the file name", up.Profile)
	}
	want := filepath.Join(m.Dir, "_uploads", "becomingautumn-create.mrpack")
	if up.Source != want {
		t.Fatalf("source = %q, want %q", up.Source, want)
	}
	if up.Bytes != int64(len(api.mrpack)) {
		t.Fatalf("bytes = %d, want the archive's %d", up.Bytes, len(api.mrpack))
	}
	got, err := os.ReadFile(want)
	if err != nil || !bytes.Equal(got, api.mrpack) {
		t.Fatalf("stored archive does not match what was sent: %v", err)
	}
}

func TestAnUploadedPackPreviewsThroughTheSameFetch(t *testing.T) {
	api := newModrinth(t)
	api.stage(t)

	m, _ := newManager(t)
	up, err := m.ReceiveUpload(UploadRequest{
		Filename: "BecomingAutumn+Create.mrpack",
		Body:     bytes.NewReader(api.mrpack),
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := m.Preview(context.Background(), PreviewRequest{
		Source: up.Source, Profile: up.Profile, MemoryGB: 4,
	}); err != nil {
		t.Fatalf("preview: %v", err)
	}
	job := waitJob(t, m)
	if job.Phase != "done" {
		t.Fatalf("preview failed: %s", job.Error)
	}
	res := job.Result
	if res == nil {
		t.Fatal("a finished preview has no result")
	}
	if res.Pack.Source != "file" {
		t.Fatalf("source = %q, want the upload labelled file", res.Pack.Source)
	}
	if res.Pack.Name != "Test Pack" || res.Pack.Slug != "test-pack" {
		t.Fatalf("pack = %+v, want the manifest's name and slug", res.Pack)
	}
	if res.Profile != up.Profile {
		t.Fatalf("profile = %q, want %q", res.Profile, up.Profile)
	}
	if len(res.Mods) != 1 {
		t.Fatalf("mods = %d, want the one server mod after the client-only drop", len(res.Mods))
	}
	if api.apiCalls.Load() != 0 {
		t.Fatal("an uploaded pack made Modrinth API calls")
	}
}

func TestAnUploadOverTheCapLeavesNothingBehind(t *testing.T) {
	m, _ := newManager(t)
	m.MaxUpload = 64

	_, err := m.ReceiveUpload(UploadRequest{
		Filename: "big.mrpack",
		Body:     strings.NewReader(strings.Repeat("x", 65)),
	})
	if !errors.Is(err, ErrUploadTooLarge) {
		t.Fatalf("oversized upload = %v, want ErrUploadTooLarge", err)
	}
	if entries, _ := os.ReadDir(m.uploadsDir()); len(entries) != 0 {
		t.Fatalf("a refused upload left %d file(s) behind", len(entries))
	}

	// Zero bytes is not a pack either, and is refused before a preview would fail
	// on it.
	if _, err := m.ReceiveUpload(UploadRequest{Filename: "empty.mrpack"}); err == nil {
		t.Fatal("an empty upload was accepted")
	}

	// Exactly at the cap is allowed: it is a ceiling, not an exclusive one.
	up, err := m.ReceiveUpload(UploadRequest{
		Filename: "fits.mrpack",
		Body:     strings.NewReader(strings.Repeat("x", 64)),
	})
	if err != nil {
		t.Fatalf("upload at the cap: %v", err)
	}
	if up.Bytes != 64 {
		t.Fatalf("bytes = %d, want 64", up.Bytes)
	}
}

func TestAnUploadStaysInsideTheUploadDirectory(t *testing.T) {
	m, _ := newManager(t)

	// A browser filename is a path, and it is the base name that names the profile:
	// nothing a client sends can steer the write out of _uploads/.
	up, err := m.ReceiveUpload(UploadRequest{
		Filename: "../../etc/passwd.mrpack",
		Body:     strings.NewReader("archive"),
	})
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	if up.Profile != "passwd" {
		t.Fatalf("profile = %q, want the base name", up.Profile)
	}
	if filepath.Dir(up.Source) != m.uploadsDir() {
		t.Fatalf("source = %q, want a file directly under %q", up.Source, m.uploadsDir())
	}

	if _, err := m.ReceiveUpload(UploadRequest{Filename: "pack.zip", Body: strings.NewReader("x")}); err == nil ||
		!strings.Contains(err.Error(), ".mrpack") {
		t.Fatalf("a non-.mrpack upload = %v, want a refusal naming .mrpack", err)
	}
	if _, err := m.ReceiveUpload(UploadRequest{Profile: "../etc", Filename: "x.mrpack", Body: strings.NewReader("x")}); err == nil {
		t.Fatal("a traversal name was accepted as a profile")
	}
}

func TestASecondUploadReplacesTheFirstForTheSameProfile(t *testing.T) {
	m, _ := newManager(t)

	first, err := m.ReceiveUpload(UploadRequest{Filename: "Pack.mrpack", Body: strings.NewReader("first build")})
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.ReceiveUpload(UploadRequest{Filename: "Pack.mrpack", Body: strings.NewReader("second build, longer")})
	if err != nil {
		t.Fatal(err)
	}
	if first.Source != second.Source {
		t.Fatalf("a re-upload landed at %q, want the first upload's %q replaced", second.Source, first.Source)
	}
	got, err := os.ReadFile(second.Source)
	if err != nil || string(got) != "second build, longer" {
		t.Fatalf("stored archive = %q (%v), want the second build", got, err)
	}
	if entries, _ := os.ReadDir(m.uploadsDir()); len(entries) != 1 {
		t.Fatalf("uploads hold %d file(s), want one per profile", len(entries))
	}
}

func TestDeletingAProfileRemovesItsUpload(t *testing.T) {
	m, _ := newManager(t)
	up, err := m.ReceiveUpload(UploadRequest{Profile: "test-pack", Filename: "x.mrpack", Body: strings.NewReader("archive bytes")})
	if err != nil {
		t.Fatal(err)
	}

	res, err := m.DeleteProfile(context.Background(), "test-pack", "other", time.Now)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if res.LocalBytes != int64(len("archive bytes")) {
		t.Fatalf("LocalBytes = %d, want the upload's size reported", res.LocalBytes)
	}
	if _, err := os.Stat(up.Source); !os.IsNotExist(err) {
		t.Fatal("the uploaded archive survived its profile")
	}
}

func TestDiscardUploadLeavesFilesOutsideTheUploadDirectoryAlone(t *testing.T) {
	m, _ := newManager(t)
	up, err := m.ReceiveUpload(UploadRequest{Profile: "test-pack", Filename: "x.mrpack", Body: strings.NewReader("archive")})
	if err != nil {
		t.Fatal(err)
	}
	// Somebody's own .mrpack, the sort a CLI `pack fetch <path>` reads.
	mine := filepath.Join(m.Dir, "my-pack.mrpack")
	if err := os.WriteFile(mine, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}

	m.discardUpload(up.Source)
	m.discardUpload(mine)
	if _, err := os.Stat(up.Source); !os.IsNotExist(err) {
		t.Fatal("the received upload was not removed")
	}
	if _, err := os.Stat(mine); err != nil {
		t.Fatal("discardUpload deleted a file this manager never received")
	}
}

func TestPruningArchivesKeepsTheUploadAJobIsAboutToRead(t *testing.T) {
	m, _ := newManager(t)
	if err := os.MkdirAll(m.uploadsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	keep := m.uploadPath("kept")
	old := m.uploadPath("old")
	fresh := m.uploadPath("fresh")
	for _, p := range []string{keep, old, fresh} {
		if err := os.WriteFile(p, make([]byte, 100), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stale := time.Now().Add(-cacheRetention - time.Hour)
	for _, p := range []string{keep, old} {
		if err := os.Chtimes(p, stale, stale); err != nil {
			t.Fatal(err)
		}
	}

	freed, count := m.pruneCache(time.Now(), keep)
	if count != 1 || freed != 100 {
		t.Fatalf("pruned %d file(s), %d bytes; want only the stale upload", count, freed)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("the archive the job was about to read was swept: %v", err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("a stale upload survived the sweep")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("a fresh upload was swept: %v", err)
	}
}

func TestReceiveUploadIsRefusedWhileAJobOrDeleteOwnsTheSlot(t *testing.T) {
	m, _ := newManager(t)

	// A preview or install in flight: the archive an install reads must not be
	// replaced under it, or the older job's cleanup would delete the replacement.
	job, err := m.begin("install", "test-pack", "test-pack")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReceiveUpload(UploadRequest{Filename: "x.mrpack", Body: strings.NewReader("archive")}); !errors.Is(err, ErrBusy) {
		t.Fatalf("upload during a job = %v, want ErrBusy", err)
	}
	// Nothing was written while the slot was held.
	if _, err := os.Stat(m.uploadPath("x")); !os.IsNotExist(err) {
		t.Fatal("a refused upload wrote its archive anyway")
	}
	m.run(context.Background(), job, func(context.Context) (*JobResult, error) { return &JobResult{}, nil })
	waitJob(t, m)

	// A profile delete holds the same slot, so an upload cannot land in a profile
	// that is being removed.
	release, err := m.Lease()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReceiveUpload(UploadRequest{Filename: "x.mrpack", Body: strings.NewReader("archive")}); !errors.Is(err, ErrBusy) {
		t.Fatalf("upload during a delete = %v, want ErrBusy", err)
	}
	release()

	if _, err := m.ReceiveUpload(UploadRequest{Filename: "x.mrpack", Body: strings.NewReader("archive")}); err != nil {
		t.Fatalf("upload after the slot was freed: %v", err)
	}
}

func TestAFailedInstallKeepsTheUploadedArchiveForARetry(t *testing.T) {
	m, store := newManager(t)
	store.objects["server/whitelist.json"] = []byte(`[{"uuid":"x","name":"Notch"}]`)

	// Not a zip: the fetch fails, and the archive has to still be there so the
	// retry does not need a second 300 MB upload.
	up, err := m.ReceiveUpload(UploadRequest{Profile: "test-pack", Filename: "broken.mrpack", Body: strings.NewReader("not a zip")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Install(context.Background(), InstallRequest{Source: up.Source, Profile: up.Profile, MemoryGB: 4}); err != nil {
		t.Fatalf("install start: %v", err)
	}
	job := waitJob(t, m)
	if job.Phase != "failed" {
		t.Fatalf("install of a non-zip = %s, want failed", job.Phase)
	}
	if _, err := os.Stat(up.Source); err != nil {
		t.Fatalf("a failed install deleted the uploaded archive: %v", err)
	}
}
