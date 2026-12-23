package orchestrator

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/autumnsgrove/outpost/internal/store"
)

// The daemon's whole view of a broken server is "RCON did not answer", and that is
// the same observation for a mod crash, a missing JDK, a full disk, a Fabric
// mod-resolution failure and a typo in cloud-init. Everything that actually says
// what happened is in a log on a box that gets deleted minutes later.
//
// So when a server stops answering, ask it once. The log is reachable: the daemon
// already speaks SSH to this VPS to save the world.

const (
	// whyAfterFailures is how many consecutive missed probes mean "this is not a
	// hiccup". Two ticks is forty seconds — long enough that a GC pause or a save
	// stall is not reported as a crash, short enough to be before the terminal
	// failure count.
	whyAfterFailures = 3

	// whyCooldown is the least time between two log reads for the same box and
	// phase. Time, not ticks, because the caller's tick interval is configurable and
	// because a large pack can load for four minutes before its crash line is
	// written: reading every tick spent all three tries by minute 3 and left a 15-
	// minute provisioning sitting on "Building" with the cause already on the box.
	whyCooldown = time.Minute

	// whyTries is how many times one VPS is asked at most, per phase of its life.
	// A ceiling for a box with a long configured provisioning timeout, not the
	// pacing rule: twenty one-minute reads cover the default 15-minute window from
	// the two-minute trigger onward.
	whyTries = 20

	// whyLines is how much log is asked for, and whyKeep how much of the distilled
	// wreckage is stored. The event trail is a phone screen, not a log viewer.
	whyLines = 120
	whyKeep  = 1500
)

// logLine is one line of a Minecraft log, split into the part that says how bad it
// is and the part that says what happened.
var logLine = regexp.MustCompile(`^\[(?:[^\]]*)\]\s*\[[^\]]*/([A-Z]+)\]:?\s*(.*)$`)

// exceptionLine is an exception's own line: "java.lang.NoSuchMethodError: …". It
// outranks even an ERROR, because Minecraft's error line is a headline ("Encountered
// an unexpected exception") and this is the news underneath it.
var exceptionLine = regexp.MustCompile(`^([A-Za-z_$][\w$]*\.)*[A-Za-z0-9_$]*(Exception|Error)\b`)

// severity ranks a line: an exception outranks an ERROR, which outranks any number of
// warnings, and a line with no recognisable level sits between the two — it might be
// a stack frame of the error above it, or it might be noise.
func severity(line string) (rank int) {
	// A line with a level is ranked by that level and nothing else. Mixin's
	// "[main/WARN]: Error loading class: …" starts with the word "Error" and would
	// otherwise look like an exception and outrank the real one below it.
	if m := logLine.FindStringSubmatch(line); m != nil {
		switch strings.ToUpper(m[1]) {
		case "FATAL", "ERROR":
			return 3
		case "WARN", "WARNING":
			return 1
		default:
			return 0
		}
	}
	// No level: a stack frame or an exception's own line.
	if exceptionLine.MatchString(line) {
		return 4
	}
	switch {
	case loadBearing.MatchString(line):
		return 2
	default:
		return 0
	}
}

// withoutLevel strips the "[12:34:56] [main/ERROR]: " prefix: it is the same on every
// line, and the message is the point.
func withoutLevel(line string) string {
	if m := logLine.FindStringSubmatch(line); m != nil && m[2] != "" {
		return strings.TrimSpace(m[2])
	}
	if i := strings.Index(line, "]: "); strings.HasPrefix(line, "[") && i > 0 && i < 60 {
		return strings.TrimSpace(line[i+3:])
	}
	return line
}

// loadBearing is the line that answers "why" by itself: an exception class, a mod
// resolution failure, a refusal. The first of these is the summary, because
// "Encountered an unexpected exception" is a headline and the next line is the news.
var loadBearing = regexp.MustCompile(`(?i)` +
	`(java\.[a-z0-9_.]*(exception|error):|nosuchmethod|noclassdef|unsupported class file|` +
	`mod resolution failed|incompatible mods found|requires version|no candidate|` +
	`out of memory|no installation candidate|no space left|caused by:)`)

// interesting is the part of a Minecraft/Fabric log that answers "why". Everything
// else — the mod list, the recipe loading, the "Preparing spawn area" progress — is
// noise at this moment.
var interesting = regexp.MustCompile(`(?i)` +
	`(exception|error|fatal|crash|incompatible|requires version|no candidate|` +
	`nosuchmethod|noclassdef|unsupported class file|could not|failed to|` +
	`out of memory|no installation candidate|permission denied|no space left|` +
	`^\s*at (knot|net\.minecraft|java\.)|caused by:|mod resolution)`)

// whyCommand is what to run on the VPS. One round trip: the tail of the log, and
// the head of the newest crash report when Minecraft wrote one. `exit 0` because a
// missing log or a missing crash-reports directory is not an SSH failure.
var whyCommand = fmt.Sprintf(`tail -n %[1]d /opt/minecraft/logs/latest.log 2>/dev/null; `+
	`f=$(ls -t /opt/minecraft/crash-reports/*.txt 2>/dev/null | head -1); `+
	`[ -n "$f" ] && { echo "=== crash report: $(basename "$f") ==="; head -n 40 "$f"; }; `+
	`exit 0`, whyLines)

// reportWhy records what a dying server is complaining about, once per VPS.
//
// Once, because the caller is a loop: a crash loop would otherwise write the same
// forty lines every twenty seconds, and the event trail exists to be readable.
// It returns the one-line reason, so a caller that is about to write its own
// lastError can keep both ("provisioning timed out after 15m0s: Mod resolution
// failed") instead of overwriting the answer with the symptom.
func (o *Orchestrator) reportWhy(ctx context.Context, st store.ServerState, why string, crash bool) string {
	// "crash" is reserved for the terminal path — the timeout, the dead-RCON
	// transition — because a server that is merely slow boots twenty seconds after a
	// slow-boot report and the panel should not have said it died. Everything earlier
	// is a `why`: what the log is saying while we wait.
	kind := "why"
	if crash {
		kind = "crash"
	}
	if o.deps.Remote == nil || st.VPSID == "" {
		return ""
	}
	// Once per VPS, keyed on the id: a new rent is a new box and deserves its own
	// question. A counter would drift across sessions — the misses from the last
	// one carry into the next and the threshold is never hit at the same value again.
	// Asked once per box *per phase*: a box that was slow to boot and then crashed is
	// two different questions, and the answer to the first says nothing about the
	// second. Keying on the state also keeps the provisioning budget from being spent
	// by the time the server is up.
	key := phaseKey(st) + "@" + kind
	if seen, _ := o.store.MetaGet("why_reported"); seen == key {
		// Already asked on this box. Answer from what was learned then, so a caller
		// that reports a later symptom (the timeout) can still carry the cause.
		summary, _ := o.store.MetaGet("why_summary")
		if summary == "" {
			return ""
		}
		return summary
	}

	// A failed or quiet attempt does not spend the question; only the clock spaces
	// it. A read can land before the box can answer (SSH still coming up, the log
	// not written) or before the failure has happened at all, and neither may be
	// the last word on the session. The tries budget is a ceiling for a loop; the
	// cooldown is what keeps an early quiet read from consuming it.
	tries, _ := o.store.MetaInt("why_tries")
	if forKey, _ := o.store.MetaGet("why_tries_for"); forKey != key {
		tries = 0
		_ = o.store.MetaSet("why_tries_for", key)
	}
	if tries >= whyTries {
		return o.knownCause(st)
	}
	if lastFor, _ := o.store.MetaGet("why_last_ask_for"); lastFor == key {
		if at, _ := o.store.MetaGet("why_last_ask"); at != "" {
			if t, err := time.Parse(time.RFC3339, at); err == nil && o.now().Sub(t) < whyCooldown {
				return o.knownCause(st)
			}
		}
	}
	_ = o.store.MetaSet("why_tries", fmt.Sprint(tries+1))
	_ = o.store.MetaSet("why_last_ask", o.now().UTC().Format(time.RFC3339))
	_ = o.store.MetaSet("why_last_ask_for", key)

	out, err := o.deps.Remote.Run(ctx, o.dialHost(ctx, st), whyCommand)
	if err != nil {
		o.log.Warn("could not read the server's log", "host", st.TailnetHost, "err", err)
		event := "why"
		if crash {
			// The death is known even when the log is not: an OOM-killed box answers
			// no SSH. The kind should follow what we know, not what we could fetch.
			event = "crash"
		}
		_ = o.store.Log(event, "%s; the log could not be read over SSH: %v", why, err)
		// A failed read does not discard what this box already said. The terminal path
		// asks with a different key, and it must not lose a cause we already have.
		return o.knownCause(st)
	}
	summary, detail := distill(out)
	if summary == "" {
		// A log with nothing interesting in it is not an answer, it is a log taken too
		// early: say so, and leave the question for the next attempt. If this box has
		// already told us why (a slow boot before the timeout), that answer stands.
		//
		// Nothing is written to the trail for a `why`: a boot that is merely slow is
		// the normal case, and a row per attempt turns the timeline into a boot log.
		// The terminal paths always report, so a boot that never comes up still ends
		// with its reason on the panel.
		if crash {
			_ = o.store.Log("crash", "%s; the server's log says nothing about a failure yet", why)
		}
		return o.knownCause(st)
	}
	_ = o.store.MetaSet("why_reported", key)

	if crash {
		o.log.Error("the server says why", "host", st.TailnetHost, "why", summary)
	} else {
		o.log.Warn("the server's log says", "host", st.TailnetHost, "why", summary)
	}
	_ = o.store.Log(kind, "%s: %s\n%s", why, summary, detail)
	_ = o.store.MetaSet("why_summary", summary)
	_ = o.store.MetaSet("why_summary_key", phaseKey(st))
	return summary
}

// phaseKey is what a remembered cause belongs to: one box, in one phase of its life.
// A cause found while booting says nothing about what killed the same box hours later.
func phaseKey(st store.ServerState) string {
	return st.VPSID + "@" + string(st.State)
}

// knownCause is the last thing this box said about itself, if it was this box.
//
// The per-kind key means a later question (the timeout after a slow boot, the death
// after a stall) starts fresh — correctly, because the log has moved on — but a fresh
// read that fails must not throw away an answer we already have about the same VPS.
func (o *Orchestrator) knownCause(st store.ServerState) string {
	if key, _ := o.store.MetaGet("why_summary_key"); key != phaseKey(st) {
		return ""
	}
	summary, _ := o.store.MetaGet("why_summary")
	return summary
}

// forgetCause drops everything remembered about a server that was not answering, and
// hands it a fresh question. Called on every answered probe: a box that is up has no
// pending question, and a stall that recovered cannot be blamed for a death an hour
// later — nor can it spend the budget for a stall that comes after it.
func (o *Orchestrator) forgetCause() {
	for _, key := range []string{
		"why_summary", "why_summary_key", "why_reported", "why_tries_for",
		"why_last_ask", "why_last_ask_for",
	} {
		if v, err := o.store.MetaGet(key); err == nil && v != "" {
			_ = o.store.MetaSet(key, "")
		}
	}
	if v, err := o.store.MetaInt("why_tries"); err == nil && v != 0 {
		_ = o.store.MetaSet("why_tries", "0")
	}
}

// distill turns a log tail into one line and a short excerpt.
//
// The summary is only ever a line that stood out — an exception, an ERROR, or a
// load-bearing line that is not merely a warning. A log whose worst complaint is
// "Mod x isn't compatible with Loader's extended semantic version format" has not
// answered "why", and saying it did is how a healthy three-minute boot filled the
// trail with forty lines of mod noise and then came up twenty seconds later.
//
// The excerpt is still returned when nothing stood out, because the crash path may
// want it; the summary is what the caller decides on.
func distill(raw string) (summary, detail string) {
	var kept []string
	best, bestRank := "", 0
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || !interesting.MatchString(line) {
			continue
		}
		rank := severity(line)
		trimmed = withoutLevel(trimmed)
		// The summary is the most severe line, not the first one that matched a word:
		// a benign "Mod x isn't compatible with Loader's extended semantic version
		// format" warning must not outrank the ERROR with the stack trace in it, and a
		// warning is not a reason to report a crash at all.
		if rank > bestRank && (rank >= 3 || (rank == 2 && loadBearing.MatchString(trimmed))) {
			best, bestRank = trimmed, rank
		}
		kept = append(kept, trimmed)
	}
	summary = best
	if len(kept) == 0 {
		return "", ""
	}
	detail = truncate(strings.Join(kept, "\n"), whyKeep)
	return summary, detail
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
