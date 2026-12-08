// Command outpost runs an on-demand Minecraft server on Hetzner.
//
// The short version: `outpost start` rents a VPS, restores the world from R2 and
// points DNS at it. `outpost serve` keeps a loop running that notices when
// everybody has logged off, saves the world, and deletes the server.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/autumnsgrove/outpost/internal/api"
	"github.com/autumnsgrove/outpost/internal/config"
	"github.com/autumnsgrove/outpost/internal/orchestrator"
	"github.com/autumnsgrove/outpost/internal/store"
	"github.com/autumnsgrove/outpost/internal/updatesignal"
)

func main() {
	if err := rootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "outpost:", err)
		os.Exit(1)
	}
}

// requiresCloud marks what a command needs before it can run: "all" for the
// Hetzner, Cloudflare, Tailscale and R2 credentials, "r2" for publishing only.
// `outpost status` carries neither, because reading the database should work on
// a box where nothing has been exported yet.
const requiresCloud = "github.com/autumnsgrove/outpost/requires-cloud"

// noConfig marks a command that needs no config.yaml and no database at all.
// `outpost pack fetch` is the only one: it downloads a modpack and writes files,
// and it should work on a fresh clone where nothing has been set up.
const noConfig = "github.com/autumnsgrove/outpost/no-config"

type app struct {
	cfgPath string
	verbose bool

	cfg   *config.Config
	store *store.Store
	orch  *orchestrator.Orchestrator
	log   *slog.Logger
}

func rootCmd() *cobra.Command {
	a := &app{}

	root := &cobra.Command{
		Use:   "outpost",
		Short: "On-demand Minecraft servers on Hetzner",
		Long: "Outpost rents a Minecraft server when you want to play, saves the world\n" +
			"to R2, and deletes the server once everyone has logged off.",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			return a.setup(cmd)
		},
	}
	// OUTPOST_CONFIG is the default so that the container (and the host wrapper
	// that execs into it) does not have to repeat the path on every command: the
	// image's WORKDIR is the data directory, where config.yaml sits beside
	// outpost.db and packs/.
	root.PersistentFlags().StringVarP(&a.cfgPath, "config", "c", defaultConfigPath(), "path to config.yaml")
	root.PersistentFlags().BoolVarP(&a.verbose, "verbose", "v", false, "debug logging")

	root.AddCommand(
		a.serveCmd(),
		a.startCmd(),
		a.scheduleCmd(),
		a.stopCmd(),
		a.extendCmd(),
		a.statusCmd(),
		a.tickCmd(),
		a.resetCmd(),
		a.publishCmd(),
		a.updateCmd(),
		a.consoleCmd(),
		a.playerCmd(),
		a.packCmd(),
		a.worldCmd(),
		a.snapshotCmd(),
		a.healthcheckCmd(),
	)
	return root
}

// defaultConfigPath is -c's default: the environment's answer when it has one.
func defaultConfigPath() string {
	if p := os.Getenv("OUTPOST_CONFIG"); p != "" {
		return p
	}
	return "config.yaml"
}

func (a *app) setup(cmd *cobra.Command) error {
	level := slog.LevelInfo
	if a.verbose {
		level = slog.LevelDebug
	}
	a.log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	if cmd.Annotations[noConfig] == "true" {
		return nil
	}

	cfg, err := config.Load(a.cfgPath)
	if err != nil {
		return err
	}
	switch cmd.Annotations[requiresCloud] {
	case "all":
		if err := cfg.Validate(); err != nil {
			return err
		}
	case "r2":
		if err := cfg.ValidateR2(); err != nil {
			return err
		}
	}
	a.cfg = cfg

	st, err := store.Open(cfg.Database)
	if err != nil {
		return err
	}
	a.store = st
	a.orch = orchestrator.New(cfg, st, a.log)
	return nil
}

func (a *app) serveCmd() *cobra.Command {
	// --listen exists for the container, where the config's 127.0.0.1 would make
	// the published port unreachable: docker forwards to the container's network
	// interface, not to its loopback. The loopback restriction lives in compose's
	// port mapping in that deployment, which is a better place for it — it is the
	// host's exposure being decided, not the daemon's.
	var listen string
	cmd := &cobra.Command{
		Use:         "serve",
		Short:       "Run the reconcile loop and the HTTP API",
		Annotations: map[string]string{requiresCloud: "all"},
		RunE: func(cmd *cobra.Command, args []string) error {
			defer a.store.Close()
			if listen != "" {
				a.cfg.Listen = listen
			}

			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			rost, err := a.rosterFor()
			if err != nil {
				return err
			}
			packs, err := a.packManager(rost)
			if err != nil {
				return err
			}
			opts := api.Options{
				Token: a.cfg.Secrets.APIToken,
				// The mailbox the host update watcher watches. Empty config means no
				// watcher: the page hides the button rather than writing a request
				// nobody reads.
				Updates: updatesignal.Mailbox{Dir: a.cfg.UpdateSignalDir},
				Roster:  rost,
				Packs:   packs,
				Log:     a.log,
			}
			handler := api.New(a.orch, a.store, opts)
			srv := &http.Server{
				Addr:              a.cfg.Listen,
				Handler:           handler,
				ReadHeaderTimeout: 10 * time.Second,
			}

			errs := make(chan error, 1)
			go func() {
				a.log.Info("listening", "addr", a.cfg.Listen)
				if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
					errs <- err
				}
			}()

			loopDone := make(chan struct{})
			go func() {
				defer close(loopDone)
				a.orch.Run(ctx)
			}()
			// The loop owns the database. Closing it under a tick that is mid-save
			// turns a clean shutdown into a half-recorded one.
			defer func() { <-loopDone }()

			select {
			case err := <-errs:
				stop()
				return err
			case <-ctx.Done():
				a.log.Info("shutting down")
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				return srv.Shutdown(shutdownCtx)
			}
		},
	}
	cmd.Flags().StringVar(&listen, "listen", "", "address to listen on (overrides the config's `listen`)")
	return cmd
}

func (a *app) startCmd() *cobra.Command {
	var plan string

	cmd := &cobra.Command{
		Use:   "start [region]",
		Short: "Rent a server and start provisioning it",
		Long: "Rents a server and starts provisioning it. The plan is the one --type\n" +
			"names, else the one last chosen (from here or the page), else the region's\n" +
			"configured default. A plan too small for the active pack is refused before\n" +
			"anything is rented.",
		Args:        cobra.MaximumNArgs(1),
		Annotations: map[string]string{requiresCloud: "all"},
		RunE: func(cmd *cobra.Command, args []string) error {
			defer a.store.Close()

			region := a.cfg.DefaultRegion()
			if len(args) == 1 {
				region = args[0]
			}

			st, err := a.orch.Start(cmd.Context(), region, plan)
			if err != nil {
				return err
			}
			fmt.Printf("provisioning %s in %s (%s)\n", st.TailnetHost, st.Region, st.ServerType)
			fmt.Println("watch it with: outpost status   (or leave `outpost serve` running)")
			return nil
		},
	}

	cmd.Flags().StringVar(&plan, "type", "", "the Hetzner plan to rent (e.g. cx33); empty uses the last choice")
	return cmd
}

func (a *app) stopCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "stop",
		Short:       "Save the world, then delete the server",
		Annotations: map[string]string{requiresCloud: "all"},
		RunE: func(cmd *cobra.Command, args []string) error {
			defer a.store.Close()

			st, err := a.store.GetState()
			if err != nil {
				return err
			}
			if st.State == store.Offline {
				fmt.Println("already offline")
				return nil
			}

			// Stop is idempotent (already TERMINATING is fine) and waits for any
			// tick in flight, so the order is: mark it, then do one pass of the
			// work. `outpost serve` keeps retrying a failed save on its own.
			if err := a.orch.Stop(cmd.Context()); err != nil {
				return err
			}
			fmt.Println("saving the world and deleting the server...")
			if err := a.orch.Tick(cmd.Context()); err != nil {
				return err
			}
			after, err := a.store.GetState()
			if err != nil {
				return err
			}
			switch after.State {
			case store.Offline:
				fmt.Println("offline")
			case store.Error:
				return fmt.Errorf("the world could not be saved: %s", after.LastError)
			default:
				fmt.Printf("still %s; `outpost serve` will finish it, or run `outpost stop` again\n", after.State)
			}
			return nil
		},
	}
}

// extendCmd is the page's button from a shell. It is here because every other
// verb is: a control that exists only in a browser tab is a control you cannot
// reach from the machine that is actually running the thing.
func (a *app) extendCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "extend <duration|off>",
		Short: "Keep the server up with nobody on it, this session only",
		Long: "Keeps the current session alive with nobody playing for the given duration\n" +
			"(6h, 90m), measured from the last player leaving. `off` goes back to the\n" +
			"configured idle clock. It is not sticky: the next start is normal again.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			defer a.store.Close()

			var d time.Duration
			switch strings.ToLower(args[0]) {
			case "off", "none", "0":
			default:
				parsed, err := time.ParseDuration(args[0])
				if err != nil {
					return fmt.Errorf("read %q as a duration: %w (try 6h, 90m, or off)", args[0], err)
				}
				d = parsed
			}

			if err := a.orch.Extend(cmd.Context(), d); err != nil {
				return err
			}
			if d <= 0 {
				fmt.Println("back to the usual idle clock")
				return nil
			}
			fmt.Printf("kept up for %s after the last player leaves\n", d.Round(time.Minute))
			return nil
		},
	}
}

// scheduleCmd plans a start, and cancels one.
//
// It exists for the same reason extend does: the page's control is for the hour
// you are at the page, and the whole point of a plan is that you will not be.
func (a *app) scheduleCmd() *cobra.Command {
	var keep string

	cmd := &cobra.Command{
		Use:   "schedule <when|off>",
		Short: "Rent a server at a clock time, whether or not anyone is awake",
		Long: "Plans the next start. <when> is a clock time in this machine's zone (16:00,\n" +
			"today if it is still ahead and tomorrow if not), a date and time\n" +
			"(2026-12-06T16:00), or an offset from now (+90m). `off` cancels.\n" +
			"--keep holds the session up that long after the last player leaves, which is\n" +
			"the point of planning a start for somebody who may join late.",
		Args: cobra.ExactArgs(1),
		// No credentials: a plan is a row in SQLite, and the rent that reads it is
		// Tick's job (or `outpost start`'s). Planning works on a box with nothing
		// exported yet, the same way `status` and `extend` do.
		RunE: func(cmd *cobra.Command, args []string) error {
			defer a.store.Close()

			switch strings.ToLower(args[0]) {
			case "off", "none", "cancel":
				if err := a.orch.CancelSchedule(cmd.Context()); err != nil {
					return err
				}
				fmt.Println("the planned start is cancelled")
				return nil
			}

			hold, err := parseHold(keep)
			if err != nil {
				return err
			}
			at, err := parseWhen(args[0], time.Now())
			if err != nil {
				return err
			}
			if err := a.orch.ScheduleStart(cmd.Context(), at, hold); err != nil {
				return err
			}
			fmt.Printf("planned: rent at %s", at.Local().Format("Mon 02 Jan 15:04"))
			if hold > 0 {
				fmt.Printf(", kept up %s after the last player leaves", hold.Round(time.Minute))
			}
			fmt.Println()
			return nil
		},
	}
	cmd.Flags().StringVar(&keep, "keep", "", "how long to keep the server up after the last player leaves (6h); empty is the usual clock")
	return cmd
}

// parseWhen reads the shell's idea of "when" as one instant: a clock time, a
// date and time, or an offset from now. The no-zone forms are in this machine's
// zone, which is the only one the person typing them can mean.
func parseWhen(arg string, now time.Time) (time.Time, error) {
	arg = strings.TrimSpace(arg)
	if strings.HasPrefix(arg, "+") {
		d, err := time.ParseDuration(arg[1:])
		if err != nil {
			return time.Time{}, fmt.Errorf("read %q as a duration: %w (try +90m, or 16:00)", arg, err)
		}
		return now.Add(d), nil
	}
	if d, err := time.ParseDuration(arg); err == nil {
		return now.Add(d), nil
	}
	for _, layout := range []string{"2006-01-02T15:04", "2006-01-02 15:04", "2006-01-02T15:04:05"} {
		if at, err := time.ParseInLocation(layout, arg, time.Local); err == nil {
			return at, nil
		}
	}
	if at, err := time.Parse(time.RFC3339, arg); err == nil {
		return at, nil
	}
	// A clock time means the next time that clock reads: today when it is still
	// ahead, tomorrow when it is not. "Start it at 4" said at 6pm is tomorrow,
	// and a schedule in the past is only ever a mistake.
	for _, layout := range []string{"15:04", "15:04:05"} {
		clock, err := time.ParseInLocation(layout, arg, time.Local)
		if err != nil {
			continue
		}
		at := time.Date(now.Year(), now.Month(), now.Day(), clock.Hour(), clock.Minute(), clock.Second(), 0, time.Local)
		if !at.After(now) {
			at = at.AddDate(0, 0, 1)
		}
		return at, nil
	}
	return time.Time{}, fmt.Errorf("read %q as a time: try 16:00, 2026-12-06T16:00, or +90m", arg)
}

// parseHold reads --keep. Empty is the configured idle clock, which is zero.
func parseHold(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("read --keep %q as a duration: %w (try 6h)", s, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("--keep cannot be negative")
	}
	return d, nil
}

func (a *app) statusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show what the server is doing",
		RunE: func(cmd *cobra.Command, args []string) error {
			defer a.store.Close()

			st, err := a.orch.Status(cmd.Context())
			if err != nil {
				return err
			}

			fmt.Printf("state       %s\n", st.State)
			if st.Region != "" {
				fmt.Printf("region      %s (%s, €%.4f/hr)\n", st.Region, st.ServerType, st.HourlyRate)
			}
			if st.Hostname != "" {
				fmt.Printf("host        %s\n", st.Hostname)
			}
			if st.ServerIP != "" {
				fmt.Printf("address     %s\n", st.ServerIP)
			}
			fmt.Printf("players     %d\n", st.Players)
			if st.UptimeSec > 0 {
				fmt.Printf("uptime      %s\n", (time.Duration(st.UptimeSec) * time.Second).Round(time.Second))
				fmt.Printf("session     €%.4f\n", st.SessionCost)
			}
			if st.TTLSec > 0 {
				fmt.Printf("shuts down  in %s\n", (time.Duration(st.TTLSec) * time.Second).Round(time.Second))
			}
			if ext, err := a.orch.ExtendInfo(); err == nil && ext.Seconds > 0 {
				fmt.Printf("kept up     %s after the last player leaves (most allowed %s)\n",
					(time.Duration(ext.Seconds) * time.Second).Round(time.Minute),
					(time.Duration(ext.CapSeconds) * time.Second).Round(time.Minute))
				if ext.Until != "" {
					fmt.Printf("until       %s\n", ext.Until)
				}
			}
			if plan, ok, err := a.orch.ScheduleInfo(); err == nil && ok {
				fmt.Printf("planned     start at %s", plan.At.Local().Format("Mon 02 Jan 15:04"))
				if plan.HoldSeconds > 0 {
					fmt.Printf(", kept up %s", (time.Duration(plan.HoldSeconds) * time.Second).Round(time.Minute))
				}
				fmt.Println()
			}
			if st.LastError != "" {
				fmt.Printf("last error  %s\n", st.LastError)
			}
			fmt.Printf("lifetime    %.2f h, €%.4f\n", st.TotalHours, st.TotalCost)
			return nil
		},
	}
}

func (a *app) tickCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "tick",
		Short:       "Run one reconcile pass (for cron)",
		Annotations: map[string]string{requiresCloud: "all"},
		RunE: func(cmd *cobra.Command, args []string) error {
			defer a.store.Close()
			return a.orch.Tick(cmd.Context())
		},
	}
}

func (a *app) resetCmd() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "reset",
		Short: "Delete every Outpost server and go back to OFFLINE",
		Long: "Deletes every Outpost server and returns to OFFLINE. It refuses when that would\n" +
			"throw away a world that was never saved to R2, or servers this database is not\n" +
			"tracking; `outpost stop` retries the save, and --force overrides the refusal.",
		Annotations: map[string]string{requiresCloud: "all"},
		RunE: func(cmd *cobra.Command, args []string) error {
			defer a.store.Close()

			fmt.Println("deleting any Outpost server that still exists...")
			if err := a.orch.Reset(cmd.Context(), force); err != nil {
				return err
			}
			fmt.Println("offline")
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "delete even if the world was never saved, or the server is untracked")
	return cmd
}
