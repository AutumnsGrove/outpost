package api

// The pack panel: which profiles exist, what a link contains, and the two
// actions that take minutes. All of it lives here rather than in the handlers
// because the refusal rules are the interesting part — nothing while a server is
// rented, one job at a time — and they should be readable in one place.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/autumnsgrove/outpost/internal/pack"
	"github.com/autumnsgrove/outpost/internal/publish"
	"github.com/autumnsgrove/outpost/internal/store"
	"github.com/autumnsgrove/outpost/internal/world"
)

// packOverview is what GET /api/pack answers.
type packOverview struct {
	// Active is the profile the next `start` boots.
	Active   string         `json:"active"`
	Profiles []pack.Profile `json:"profiles"`
	// Job is the install or preview in flight, if any. The page polls while it sees
	// one.
	Job *pack.Job `json:"job,omitempty"`
	// Editable is false while a server is rented: installing a pack or switching
	// profiles underneath a live server would file its world in the wrong drawer.
	Editable bool   `json:"editable"`
	State    string `json:"state"`
	// SupportedMC is the Minecraft version `Install Vanilla` writes when the page
	// names none, so the panel can offer a default without hardcoding a version
	// number in the page. It is the default row of publish.Minecrafts, not the only
	// version the image boots: Minecrafts is the rest of the answer.
	SupportedMC string `json:"supportedMc"`
	// Minecrafts is what the vanilla picker offers, oldest first, each row marked
	// with whether a real rent has booted it. It is a shortlist, not the limit:
	// publish.JavaRanges decides what is bootable, so `--mc 1.19.4` works without a
	// button, and adding a button should need no edit here or in the page.
	Minecrafts []publish.Minecraft `json:"minecrafts"`
	// VanillaProfile is the profile `Install Vanilla` writes when the page names
	// none. The panel needs it to open the version select on the version that
	// profile already holds: reinstalling vanilla is common, and defaulting a select
	// to a different Minecraft version is how a reinstall turns into a world
	// replacement.
	VanillaProfile string `json:"vanillaProfile"`
	// Detail explains why the panel is read-only, when it is.
	Detail string `json:"detail,omitempty"`
}

// packHandler is the shared guard: the panel needs R2, which this daemon may have
// been started without.
func (s *Server) packHandler(next func(w http.ResponseWriter, r *http.Request, raw []byte)) http.HandlerFunc {
	wrapped := func(w http.ResponseWriter, r *http.Request, raw []byte) {
		if s.packs == nil {
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "the modpack panel needs R2 credentials, which this daemon was started without"})
			return
		}
		next(w, r, raw)
	}
	return s.page(wrapped)
}

func (s *Server) packGet(w http.ResponseWriter, r *http.Request) {
	out := packOverview{State: string(store.Offline)}

	active, err := s.orch.ActiveProfile()
	if err != nil {
		s.fail(w, err)
		return
	}
	out.Active = active

	st, err := s.store.GetState()
	if err != nil {
		s.fail(w, err)
		return
	}
	out.State = string(st.State)
	out.SupportedMC = publish.SupportedMC
	out.Minecrafts = publish.Minecrafts
	vanilla := publish.VanillaPack("")
	out.VanillaProfile = publish.ProfileFromSlug(vanilla.Slug)
	out.Editable = st.State == store.Offline
	if !out.Editable {
		out.Detail = "the server is " + string(st.State) + ": installing or switching a pack now would file its world in the wrong profile"
	}

	if s.packs != nil {
		profiles, err := s.packs.Profiles(r.Context(), active)
		if err != nil {
			s.fail(w, err)
			return
		}
		out.Profiles = profiles
		out.Job = s.packs.Job()
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) packPreview(w http.ResponseWriter, r *http.Request, raw []byte) {
	var body pack.PreviewRequest
	if err := json.Unmarshal(raw, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}

	job, err := s.packs.Preview(r.Context(), body)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

// uploadTokenHeader carries the form token on a multipart upload, where there is
// no JSON body to put it in. A header also keeps the request out of the browser's
// "simple request" class, so another page cannot post an upload silently.
const uploadTokenHeader = "X-Outpost-Token"

// packUpload receives an .mrpack from the panel and stores it on the box so
// preview and install can read it without the browser sending it a second time.
//
// Multipart rather than JSON because a pack archive is the one thing here
// measured in megabytes, and streamed rather than parsed into a form: a 300 MB
// archive through ParseMultipartForm would land in /tmp first, and on the Potato
// /tmp is tmpfs — RAM the box does not have to spare. The bytes go straight to
// packs/_uploads/ and only the refusals and the source path come back.
//
// A profile can be named in the query string (?profile=), which is how a file
// called something other than the profile is aimed at an existing one; without it
// the file's own name decides, the same rule a pasted link follows.
func (s *Server) packUpload(w http.ResponseWriter, r *http.Request) {
	if s.packs == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "the modpack panel needs R2 credentials, which this daemon was started without"})
		return
	}
	if !s.bearerOK(r) && !checkToken(r.Header.Get(uploadTokenHeader), s.formToken) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "stale page: reload and try again"})
		return
	}
	if err := s.offlineOnly(w); err != nil {
		return
	}

	// Stop reading a body past the cap before it reaches the disk. The headroom
	// is the multipart framing around the file, not more archive.
	r.Body = http.MaxBytesReader(w, r.Body, s.packs.UploadLimit()+(1<<20))
	mr, err := r.MultipartReader()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "send the .mrpack as multipart/form-data"})
		return
	}

	var (
		upload  pack.Upload
		gotFile bool
	)
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			s.uploadError(w, err)
			return
		}
		if part.FormName() != "file" {
			part.Close()
			continue
		}
		upload, err = s.packs.ReceiveUpload(pack.UploadRequest{
			Profile:  r.URL.Query().Get("profile"),
			Filename: part.FileName(),
			Body:     part,
		})
		part.Close()
		if err != nil {
			s.uploadError(w, err)
			return
		}
		gotFile = true
		break
	}
	if !gotFile {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no .mrpack in the upload"})
		return
	}

	_ = s.store.Log("pack", "uploaded a .mrpack for profile %s (%s, by page)", upload.Profile, humanBytes(upload.Bytes))
	writeJSON(w, http.StatusCreated, upload)
}

// uploadError turns an upload's failure into the status the page should see:
// too big is its own answer, not a bad request.
func (s *Server) uploadError(w http.ResponseWriter, err error) {
	var tooBig *http.MaxBytesError
	switch {
	case errors.Is(err, pack.ErrUploadTooLarge):
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": err.Error()})
	case errors.As(err, &tooBig):
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
			"error": fmt.Sprintf("upload too large: the .mrpack is over %s", humanBytes(s.packs.UploadLimit())),
		})
	case errors.Is(err, pack.ErrBusy):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
}

// packVersions lists a pack's versions so the panel can offer them. One API call
// and no download, so unlike preview and install it answers inline.
func (s *Server) packVersions(w http.ResponseWriter, r *http.Request, raw []byte) {
	var body struct {
		Source string `json:"source"`
		// Profile is the row the list is about; empty derives it from the source.
		// A profile published as --profile potato is not named after its pack, so
		// deriving would answer about a different profile.
		Profile string `json:"profile"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}
	versions, err := s.packs.Versions(r.Context(), body.Source, body.Profile)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, versions)
}

func (s *Server) packInstall(w http.ResponseWriter, r *http.Request, raw []byte) {
	var body pack.InstallRequest
	if err := json.Unmarshal(raw, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}

	st, err := s.store.GetState()
	if err != nil {
		s.fail(w, err)
		return
	}
	if st.State != store.Offline {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "the server is " + string(st.State) + "; save and stop it before installing a pack",
		})
		return
	}

	job, err := s.packs.Install(r.Context(), body)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	_ = s.store.Log("pack", "installing %s into profile %s", body.Source, job.Profile)
	s.profilesCache.invalidate()
	writeJSON(w, http.StatusAccepted, job)
}

// packVanilla publishes a server with no mods: a pack.json that says source
// "outpost", an empty mods/, and the launcher fetched for the Minecraft version
// the body names (1.20.1 when it names none). The panel's "Install Vanilla"
// button is the only caller, and it is a job because the launcher download and
// the upload take as long as any other install.
func (s *Server) packVanilla(w http.ResponseWriter, r *http.Request, raw []byte) {
	var body pack.VanillaRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
			return
		}
	}

	st, err := s.store.GetState()
	if err != nil {
		s.fail(w, err)
		return
	}
	if st.State != store.Offline {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "the server is " + string(st.State) + "; save and stop it before installing a pack",
		})
		return
	}

	job, err := s.packs.InstallVanilla(r.Context(), body)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	_ = s.store.Log("pack", "installing vanilla into profile %s", job.Profile)
	s.profilesCache.invalidate()
	writeJSON(w, http.StatusAccepted, job)
}

func (s *Server) packUse(w http.ResponseWriter, r *http.Request, raw []byte) {
	var body struct {
		Profile string `json:"profile"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}

	if err := s.orch.SetActiveProfile(body.Profile); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	_ = s.store.Log("pack", "profile %s is now the active one (by page)", body.Profile)
	s.profilesCache.invalidate()
	writeJSON(w, http.StatusOK, map[string]string{"active": body.Profile})
}

// packWorldDelete moves one profile's world to the trash.
//
// Inline rather than a job: it is a server-side copy and two key operations, and
// a page that has to poll for a delete is a page that makes deleting feel bigger
// than it is. The world is recoverable for two weeks either way.
func (s *Server) packWorldDelete(w http.ResponseWriter, r *http.Request, raw []byte) {
	var body struct {
		Profile string `json:"profile"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}
	if err := s.offlineOnly(w); err != nil {
		return
	}

	res, err := world.Delete(r.Context(), s.packs.Store, world.DeleteOptions{
		WorldBucket: s.packs.WorldBucket,
		Profile:     body.Profile,
	})
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if res.Missing {
		writeJSON(w, http.StatusOK, map[string]string{"message": body.Profile + " had no world saved"})
		return
	}
	_ = s.store.Log("pack", "world of profile %s trashed to %s (%d bytes, by page)", body.Profile, res.Trash, res.Bytes)
	s.profilesCache.invalidate()
	writeJSON(w, http.StatusOK, map[string]string{
		"message": fmt.Sprintf("world of %s (%s) moved to %s — recoverable until %s",
			body.Profile, humanBytes(res.Bytes), res.Trash, res.Expires.Format("2 Jan 15:04")),
	})
}

// packDelete removes a whole profile. It refuses the active one: the caller knows
// which that is, and deleting what Start boots is a confusing way to find out.
func (s *Server) packDelete(w http.ResponseWriter, r *http.Request, raw []byte) {
	var body struct {
		Profile string `json:"profile"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}
	if err := s.offlineOnly(w); err != nil {
		return
	}

	active, err := s.orch.ActiveProfile()
	if err != nil {
		s.fail(w, err)
		return
	}
	if body.Profile == active {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "wrong? " + body.Profile + " is the profile Start boots; switch to another one first, or delete just its world",
		})
		return
	}

	res, err := s.packs.DeleteProfile(r.Context(), body.Profile, active, nil)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	_ = s.store.Log("pack", "profile %s deleted (by page): %d asset key(s), world trashed to %s", body.Profile, res.Assets, res.World.Trash)
	s.profilesCache.invalidate()

	msg := "profile " + body.Profile + " is gone"
	if res.Trashed {
		msg += fmt.Sprintf("; its world (%s) is in %s until %s",
			humanBytes(res.World.Bytes), res.World.Trash, res.World.Expires.Format("2 Jan 15:04"))
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": msg})
}

// offlineOnly is the guard every destructive pack action shares.
func (s *Server) offlineOnly(w http.ResponseWriter) error {
	st, err := s.store.GetState()
	if err != nil {
		s.fail(w, err)
		return err
	}
	if st.State != store.Offline {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "the server is " + string(st.State) + "; save and stop it first — a live session uploads over its own profile's world",
		})
		return errors.New("not offline")
	}
	return nil
}

// humanBytes is a one-decimal size for a sentence. publish has the CLI's version;
// this one is for messages and does not need to agree to the byte.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KB", "MB", "GB", "TB"}
	size := float64(n)
	for _, u := range units {
		size /= unit
		if size < unit {
			return fmt.Sprintf("%.1f %s", size, u)
		}
	}
	return fmt.Sprintf("%.1f PB", size)
}
