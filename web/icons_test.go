package web

import (
	"encoding/json"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The house rule for installable apps (homelab project-start §2.16, issue #73):
// every icon the manifest names exists at the size it claims, maskable art has
// its own entries rather than one file marked "any maskable", and the one file
// iOS reads for the Home Screen is linked from the head and opaque.
//
// This lives in Go rather than a frontend test runner because web/ has none
// (docs/TESTING.md), and `go test` is what CI already runs. The files are read
// from web/static and design/icon, not from the embedded build, so the test
// pins the sources a person edits.

type manifestIcon struct {
	Src     string `json:"src"`
	Sizes   string `json:"sizes"`
	Type    string `json:"type"`
	Purpose string `json:"purpose"`
}

func readManifest(t *testing.T) []manifestIcon {
	t.Helper()
	raw, err := os.ReadFile("static/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Icons []manifestIcon `json:"icons"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("manifest.json: %v", err)
	}
	return m.Icons
}

// pngSize reads a static PNG's real dimensions from its header.
func pngSize(t *testing.T, src string) string {
	t.Helper()
	f, err := os.Open(filepath.Join("static", src))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cfg, err := png.DecodeConfig(f)
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	return fmt.Sprintf("%dx%d", cfg.Width, cfg.Height)
}

func TestManifestIconsExistAtTheSizeTheyClaim(t *testing.T) {
	for _, icon := range readManifest(t) {
		if _, err := os.Stat(filepath.Join("static", icon.Src)); err != nil {
			t.Errorf("%s: listed in the manifest but %v", icon.Src, err)
			continue
		}
		if icon.Type == "image/png" {
			if got := pngSize(t, icon.Src); got != icon.Sizes {
				t.Errorf("%s: manifest says %s, the file is %s", icon.Src, icon.Sizes, got)
			}
		}
	}
}

func TestManifestKeepsAnyAndMaskableApart(t *testing.T) {
	sizes := map[string][]string{}
	for _, icon := range readManifest(t) {
		purpose := icon.Purpose
		if purpose == "" {
			purpose = "any"
		}
		// "any maskable" on one file lets Android's mask crop the art meant to fill the frame.
		if purpose != "any" && purpose != "maskable" {
			t.Errorf("%s: purpose %q; it must be exactly any or maskable", icon.Src, icon.Purpose)
		}
		if icon.Type == "image/png" {
			sizes[purpose] = append(sizes[purpose], icon.Sizes)
		}
	}
	for _, purpose := range []string{"any", "maskable"} {
		for _, want := range []string{"192x192", "512x512"} {
			if !strings.Contains(strings.Join(sizes[purpose], " "), want) {
				t.Errorf("no %s PNG at %s (have %v)", purpose, want, sizes[purpose])
			}
		}
	}
}

func TestTheShellLinksTheIconsAndTheManifest(t *testing.T) {
	raw, err := os.ReadFile("src/app.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(raw)
	for _, link := range []string{
		`<link rel="apple-touch-icon" href="/apple-touch-icon.png"`,
		`<link rel="icon" href="/favicon.svg" type="image/svg+xml"`,
		`<link rel="icon" href="/favicon-32.png" sizes="32x32"`,
		`<link rel="manifest" href="/manifest.json"`,
	} {
		if !strings.Contains(html, link) {
			t.Errorf("app.html is missing %s", link)
		}
	}
}

func TestTheTouchIconIs180AndOpaque(t *testing.T) {
	// iOS reads nothing else for the Home Screen, masks the corners itself and
	// paints whatever it likes behind a transparent pixel.
	if got := pngSize(t, "apple-touch-icon.png"); got != "180x180" {
		t.Fatalf("apple-touch-icon.png is %s, want 180x180", got)
	}
	f, err := os.Open("static/apple-touch-icon.png")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if _, _, _, a := img.At(x, y).RGBA(); a != 0xffff {
				t.Fatalf("apple-touch-icon.png has a transparent pixel at %d,%d", x, y)
			}
		}
	}
}

func TestTheWholeHouseIconSetIsThere(t *testing.T) {
	for _, file := range []string{
		"favicon.svg", "favicon-32.png", "apple-touch-icon.png",
		"icon-192.png", "icon-512.png", "maskable-192.png", "maskable-512.png",
	} {
		if _, err := os.Stat(filepath.Join("static", file)); err != nil {
			t.Errorf("%s: %v", file, err)
		}
	}
	if got := pngSize(t, "favicon-32.png"); got != "32x32" {
		t.Errorf("favicon-32.png is %s", got)
	}
}

func TestTheMastersDifferOnlyInTheirFraming(t *testing.T) {
	// The maskable master is the same drawing framed tighter, so the tower, the
	// flag and the moon sit inside the central 80% circle. Anything else that
	// differs is the two drifting apart, and favicon.svg is the master itself.
	read := func(path string) string {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	master := read("../design/icon/outpost.svg")
	maskable := read("../design/icon/outpost-maskable.svg")

	frame := regexp.MustCompile(`<g id="frame" transform="[^"]*">`)
	if len(frame.FindAllString(master, -1)) != 1 {
		t.Fatal(`the master needs exactly one <g id="frame" transform="...">`)
	}
	if maskable == master {
		t.Error("the maskable master is identical to the master, so its framing was never changed")
	}
	unframed := func(svg string) string { return frame.ReplaceAllString(svg, `<g id="frame">`) }
	if unframed(maskable) != unframed(master) {
		t.Error("outpost-maskable.svg differs from outpost.svg in more than the #frame transform")
	}
	if read("static/favicon.svg") != master {
		t.Error("static/favicon.svg is not a copy of design/icon/outpost.svg; rerun make_icons.sh")
	}
}
