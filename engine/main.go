// Command-line entry point of the engine: parses flags and settings.json, optionally
// re-executes itself under a systemd memory-capped scope, then hands over to the runner.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"test-warden/internal/daemon"
	"test-warden/internal/log"
	"test-warden/internal/runner"
)

// stringSlice is a flag.Value that accumulates comma-separated or repeated values.
type stringSlice []string

func (slice *stringSlice) String() string { return strings.Join(*slice, ",") }
func (slice *stringSlice) Set(value string) error {
	for _, part := range strings.Split(value, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			*slice = append(*slice, trimmed)
		}
	}
	return nil
}

// Mirrors the relevant fields of settings.json.
type settings struct {
	Suites      map[string]string `json:"suites"`
	Chrome      string            `json:"chrome"`
	MinLoad     int               `json:"minLoad"`
	MemoryLimit string            `json:"memoryLimit"`
	Workers     int               `json:"workers"`
}

// Suites resolvable by name without any settings.json entry. Entries from the settings
// suites map are added on top and win on conflict.
var defaultSuites = map[string]string{
	"hoot":     "/web/tests",
	"livechat": "/web/tests/livechat",
}

func loadSettings(path string) (settings, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return settings{}, err
	}
	var loaded settings
	if err := json.Unmarshal(data, &loaded); err != nil {
		return settings{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return loaded, nil
}

const interruptGracePeriod = 5 * time.Second

// Marks a process as already running inside the systemd-run scope created
// by reexecInCgroupScope, so it doesn't try to pivot again.
const inSystemdScopeEnv = "IN_SYSTEMD_SCOPE"

// The fd on which the engine in the scope tells its parent that it started: systemd-run
// exits with an error, and runs nothing, when it cannot create the scope (no user bus, as in
// a container).
const scopeStartedFDEnv = "WARDEN_SCOPE_STARTED_FD"

// On Linux, re-executes the current binary under `systemd-run --user --scope` with a soft
// MemoryHigh cap so the engine and every Chrome instance it spawns share a bounded memory
// budget. When systemd-run cannot create the scope, warns and runs here, without the cap.
func reexecInCgroupScope(limit string) {
	if runtime.GOOS != "linux" || limit == "" {
		return
	}
	if os.Getenv(inSystemdScopeEnv) == "true" {
		if os.Getenv(scopeStartedFDEnv) == "3" {
			started := os.NewFile(3, "scope-started")
			started.Write([]byte{1})
			// Closed, so that no Chrome inherits it and the parent sees its end.
			started.Close()
			os.Unsetenv(scopeStartedFDEnv)
			log.LogLine("info", fmt.Sprintf("ℹ RAM limited by cgroup to %s", log.Dyn(limit)))
		}
		return
	}
	systemdRun, err := exec.LookPath("systemd-run")
	if err != nil {
		return
	}
	self, err := os.Executable()
	if err != nil {
		return
	}
	args := append([]string{
		"--user", "--scope", "--quiet",
		"--unit=" + fmt.Sprintf("WardenEngine-%d", os.Getpid()),
		"-p", "MemoryHigh=" + limit,
		"--", self,
	}, os.Args[1:]...)
	startedRead, startedWrite, err := os.Pipe()
	if err != nil {
		return
	}
	defer startedRead.Close()
	cmd := exec.Command(systemdRun, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{startedWrite} // fd 3 in the child
	cmd.Env = append(os.Environ(), inSystemdScopeEnv+"=true", scopeStartedFDEnv+"=3")

	err = cmd.Start()
	startedWrite.Close()
	if err != nil {
		return
	}
	startedCh := make(chan bool, 1)
	go func() {
		buf := make([]byte, 1)
		n, _ := startedRead.Read(buf)
		startedCh <- n > 0
	}()
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	go func() {
		for sig := range sigChan {
			cmd.Process.Signal(sig)
		}
	}()
	waitErr := cmd.Wait()
	signal.Stop(sigChan)
	close(sigChan)
	if !<-startedCh {
		// The engine never ran in the scope: systemd-run printed its reason on stderr.
		log.Warn("memory_limit", "err", fmt.Sprintf("systemd-run could not apply memoryLimit %s", limit),
			"hint", "running without the RAM cap; IN_SYSTEMD_SCOPE=true skips the scope (containers)")
		return
	}
	var exitErr *exec.ExitError
	switch {
	case waitErr == nil:
		os.Exit(0)
	case errors.As(waitErr, &exitErr):
		os.Exit(childExitCode(exitErr))
	default:
		os.Exit(1)
	}
}

func main() {
	appSettings, _ := loadSettings("settings.json")
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "start", "stop", "status":
			// They start no Chrome: no scope, and one JSON line. start launches the daemon
			// process, which goes through the scope itself.
			os.Exit(daemonCommand(os.Args[1], os.Args[2:], appSettings))
		}
	}
	reexecInCgroupScope(appSettings.MemoryLimit)
	if len(os.Args) > 1 && os.Args[1] == "daemon" {
		os.Exit(daemonCommand(os.Args[1], os.Args[2:], appSettings))
	}

	cfg := runner.Config{}
	var suiteNames stringSlice
	var suite string

	flag.StringVar(&cfg.ServerURL, "server", "http://localhost:8069", "Odoo server URL")
	flag.StringVar(&cfg.SuitePath, "suite-path", "", "URL path of the test suite (overrides --suite lookup)")
	flag.StringVar(&suite, "suite", "hoot", "Suite name (hoot, livechat…); resolved via the built-in suites and settings.json suites map")
	flag.Var(&suiteNames, "suite-names", "Suite names to run, comma-separated")
	flag.StringVar(&cfg.TestID, "test", "", "Run a single test by ID or name")
	defaultWorkers := 4
	if appSettings.Workers > 0 {
		defaultWorkers = appSettings.Workers
	}
	flag.IntVar(&cfg.Workers, "workers", defaultWorkers, "Number of parallel browser contexts")
	flag.IntVar(&cfg.CPUThrottling, "cpu-throttling", 0, "CPU throttling factor (0-100)")
	flag.BoolVar(&cfg.FailFast, "fail-fast", false, "Stop on first failure (bail=1)")
	flag.BoolVar(&cfg.RunUntilFail, "run-until-fail", false, "Re-run tests until a failure is found")
	flag.IntVar(&cfg.FlakyRuns, "flaky-check", 0, "Repeat a single test N times total (split across workers) without stopping on failure, then report a pass/fail ratio (requires --test)")
	flag.BoolVar(&cfg.Visible, "visible", false, "Run in visible browser with devtools and full-screen window")
	flag.BoolVar(&cfg.PauseBeforeExit, "pause-before-exit", false, "Keep browser open after failure; press any key to quit")
	flag.BoolVar(&cfg.Debug, "debug", false, "Pause for interactive debugging on a single test (implies --pause-before-exit --workers 1)")
	flag.BoolVar(&cfg.Console, "console", false, "Forward the browser console lines Hoot doesn't emit itself, attributed to the running test")
	var workerTimeout int
	flag.IntVar(&workerTimeout, "worker-timeout", 60, "Fail a worker whose page shows no test progress for this many seconds (0 disables; ignored with --debug)")

	hidden := map[string]bool{"rod": true}
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: warden [flags]\n       warden start|stop|status [--slots N] [--warm-pages N] [--idle-timeout 30m]\n\nFlags:\n")
		flag.VisitAll(func(flagEntry *flag.Flag) {
			if !hidden[flagEntry.Name] {
				fmt.Fprintf(os.Stderr, "  -%s\n    \t%s\n", flagEntry.Name, flagEntry.Usage)
				if flagEntry.DefValue != "" && flagEntry.DefValue != "false" {
					fmt.Fprintf(os.Stderr, "    \t(default %q)\n", flagEntry.DefValue)
				}
			}
		})
		fmt.Fprintf(os.Stderr, "\nExamples:\n")
		fmt.Fprintf(os.Stderr, "  warden --workers 4\n")
		fmt.Fprintf(os.Stderr, "  warden --suite livechat --workers 2\n")
		fmt.Fprintf(os.Stderr, "  warden --test \"Form view renders correctly\"\n")
		fmt.Fprintf(os.Stderr, "  warden --fail-fast --workers 2\n")
		fmt.Fprintf(os.Stderr, "  warden --test \"Form view renders correctly\" --debug\n")
		fmt.Fprintf(os.Stderr, "  warden --test \"Form view renders correctly\" --flaky-check 50\n")
	}
	flag.Parse()

	cfg.SuiteNames = suiteNames
	cfg.WorkerTimeout = time.Duration(workerTimeout) * time.Second

	if cfg.Visible || (!cfg.RunUntilFail && cfg.TestID != "" && cfg.FlakyRuns == 0) {
		cfg.Workers = 1
	}

	if cfg.SuitePath == "" {
		suites := make(map[string]string, len(defaultSuites)+len(appSettings.Suites))
		for name, path := range defaultSuites {
			suites[name] = path
		}
		for name, path := range appSettings.Suites {
			suites[name] = path
		}
		path, ok := suites[suite]
		if !ok {
			names := make([]string, 0, len(suites))
			for name := range suites {
				names = append(names, name)
			}
			sort.Strings(names)
			log.Error("suite_resolve", "err", fmt.Sprintf(
				"unknown suite %q (known: %s); add it to the suites map in settings.json or pass --suite-path",
				suite, strings.Join(names, ", ")))
			os.Exit(2)
		}
		cfg.SuitePath = path
	}
	if appSettings.Chrome != "" {
		cfg.ChromePath = appSettings.Chrome
	}
	cfg.MinLoad = appSettings.MinLoad
	if cfg.MinLoad == 0 {
		cfg.MinLoad = 15
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// Run normally returns soon after cancellation, once its deferred cleanup has closed
	// the pages and killed Chrome. Only force the exit if that cleanup hangs.
	go func() {
		<-ctx.Done()
		time.Sleep(interruptGracePeriod)
		os.Exit(runner.ExitInterrupted)
	}()

	os.Exit(runner.Run(ctx, cfg))
}

// Runs a daemon subcommand and prints its outcome as one JSON line: start (in the background,
// a no-op if one runs), stop, status, or daemon (the daemon process itself, in the foreground).
func daemonCommand(command string, args []string, appSettings settings) int {
	flags := flag.NewFlagSet(command, flag.ExitOnError)
	slots := flags.Int("slots", daemon.DefaultSlots(), "Worker slots shared by all runs (start, daemon); start on a running daemon resizes it")
	warmPages := flags.Int("warm-pages", 0, "Test pages kept loaded between runs, about 300 MB of RAM each, 0 disables (start, daemon)")
	idleTimeout := flags.Duration("idle-timeout", 30*time.Minute, "Quit after this long without any run, 0 never (start, daemon)")
	flags.Parse(args)
	report := func(state string, status *daemon.Status, err error) int {
		line := map[string]any{"type": "daemon", "state": state}
		if status != nil {
			line["status"] = status
		}
		if err != nil {
			line["state"], line["error"] = "error", err.Error()
		}
		json.NewEncoder(os.Stdout).Encode(line)
		if err != nil {
			return 2
		}
		return 0
	}
	switch command {
	case "daemon":
		err := daemon.Serve(daemon.Config{ChromePath: appSettings.Chrome, Slots: max(*slots, 1), IdleTimeout: *idleTimeout, WarmPages: max(*warmPages, 0)})
		return report("stopped", nil, err)
	case "start":
		// --slots on a running daemon resizes it: runs keep their workers, new ones wait.
		slotsGiven := false
		flags.Visit(func(f *flag.Flag) { slotsGiven = slotsGiven || f.Name == "slots" })
		if slotsGiven {
			if status, err := daemon.Resize(max(*slots, 1)); status != nil || err != nil {
				return report("running", status, err)
			}
		}
		status, err := daemon.Start(max(*slots, 1), max(*warmPages, 0), *idleTimeout)
		return report("running", status, err)
	case "stop":
		running, err := daemon.Stop()
		if !running && err == nil {
			return report("not_running", nil, nil)
		}
		return report("stopped", nil, err)
	default:
		status, err := daemon.GetStatus()
		if status == nil && err == nil {
			return report("not_running", nil, nil)
		}
		return report("running", status, err)
	}
}

// childExitCode follows the shell convention of 128 + signal number for a child killed by
// a signal, where ExitCode reports -1.
func childExitCode(exitErr *exec.ExitError) int {
	if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return exitErr.ExitCode()
}
