package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := "database: " + filepath.Join(dir, "outpost.db") + "\n" +
		"cloudflare: {zone_id: z, record_name: mc.test}\n" +
		"hetzner: {ssh_key_id: 1}\n" +
		"r2: {account_id: a}\n"
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func clearSecrets(t *testing.T) {
	t.Helper()
	for _, k := range []string{"HETZNER_TOKEN", "CF_TOKEN", "TS_AUTHKEY", "R2_ACCESS_KEY", "R2_SECRET_KEY", "OUTPOST_TOKEN"} {
		t.Setenv(k, "")
	}
}

// requiresCloud once carried the value "true", which setup() does not act on, so
// every command that rents or deletes servers ran with no credential check and
// found out about a missing token at the first API call — after renting.
func TestEveryCommandThatTouchesTheCloudValidatesItsCredentials(t *testing.T) {
	clearSecrets(t)
	cfg := writeConfig(t)

	for _, name := range []string{"serve", "start", "stop", "tick", "reset"} {
		root := rootCmd()
		root.SetArgs([]string{name, "--config", cfg})
		err := root.Execute()
		if err == nil || !strings.Contains(err.Error(), "missing required environment variables") {
			t.Errorf("`outpost %s` with no credentials = %v, want a missing-credentials error", name, err)
		}
	}
}

func TestStatusNeedsNoCredentials(t *testing.T) {
	clearSecrets(t)
	root := rootCmd()
	root.SetArgs([]string{"status", "--config", writeConfig(t)})
	if err := root.Execute(); err != nil {
		t.Fatalf("status should work on a box with nothing exported: %v", err)
	}
}

func TestEveryCommandDeclaresAKnownCredentialRequirement(t *testing.T) {
	for _, c := range rootCmd().Commands() {
		if v, ok := c.Annotations[requiresCloud]; ok && v != "all" && v != "r2" {
			t.Errorf("`outpost %s` has requiresCloud=%q, which setup() ignores", c.Name(), v)
		}
	}
}

// "Start it at 4" said at 6pm means tomorrow at 4. A clock time that has already
// passed today is never the time somebody meant.
func TestParseWhenReadsTheWayPeopleSayIt(t *testing.T) {
	loc := time.Local
	now := time.Date(2026, 12, 5, 18, 30, 0, 0, loc)

	for _, tc := range []struct {
		arg  string
		want time.Time
	}{
		{"16:00", time.Date(2026, 12, 6, 16, 0, 0, 0, loc)},
		{"21:15", time.Date(2026, 12, 5, 21, 15, 0, 0, loc)},
		{"2026-12-06T16:00", time.Date(2026, 12, 6, 16, 0, 0, 0, loc)},
		{"+90m", now.Add(90 * time.Minute)},
		{"2h", now.Add(2 * time.Hour)},
		{"2026-12-06T16:00:00Z", time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC)},
	} {
		got, err := parseWhen(tc.arg, now)
		if err != nil {
			t.Errorf("parseWhen(%q): %v", tc.arg, err)
			continue
		}
		if !got.Equal(tc.want) {
			t.Errorf("parseWhen(%q) = %s, want %s", tc.arg, got, tc.want)
		}
	}

	if _, err := parseWhen("soonish", now); err == nil {
		t.Error("parseWhen(\"soonish\") was accepted")
	}
}
