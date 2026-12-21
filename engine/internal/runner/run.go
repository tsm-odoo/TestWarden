// Top-level run: sets up the browser, auth and metadata, splits the tests in phases of
// parallel chunks, and loops over runs until the exit condition is met.

package runner

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"

	"test-warden/internal/auth"
	"test-warden/internal/browser"
	"test-warden/internal/daemon"
	"test-warden/internal/hoot"
	"test-warden/internal/log"
)

type Config struct {
	ServerURL       string
	SuitePath       string
	SuiteNames      []string
	TestID          string
	Workers         int
	MinLoad         int
	CPUThrottling   int
	ChromePath      string
	FailFast        bool
	RunUntilFail    bool
	FlakyRuns       int
	Visible         bool
	PauseBeforeExit bool
	Debug           bool
	Console         bool
	WorkerTimeout   time.Duration
}

// Arbitrary high value to pass to `test.multi` when running single tests bail=1 (forced
// in execPage) makes Hoot stop as soon as the test fails.
const multiRunBatch = 200_000

// ExitInterrupted is the exit code of a run stopped by SIGINT or SIGTERM.
const ExitInterrupted = 130

// Run returns the process exit code: ExitInterrupted whenever it stopped because ctx was
// cancelled, whatever step it was at.
func Run(ctx context.Context, cfg Config) int {
	return exitCode(ctx, run(ctx, cfg))
}

func exitCode(ctx context.Context, code int) int {
	if ctx.Err() != nil {
		return ExitInterrupted
	}
	return code
}

func run(ctx context.Context, cfg Config) int {
	mobile := hoot.IsMobilePreset(cfg.SuitePath)
	// A run with nothing to show borrows Chrome, its session and its browser contexts from the
	// daemon when one runs. The contexts go back when the lease is released or the process ends.
	var lease *daemon.Lease
	if !cfg.Visible && !cfg.Debug && !cfg.PauseBeforeExit {
		claimStart := time.Now()
		var err error
		lease, err = daemon.Claim(ctx, cfg.ServerURL, cfg.Workers, mobile, warmKey(cfg))
		if ctx.Err() != nil {
			return ExitInterrupted
		}
		if err != nil {
			log.Warn("daemon", "err", err, "hint", "running without the daemon")
		}
		if lease != nil {
			defer lease.Release()
			cfg.Workers = len(lease.Contexts)
			warm := 0
			for _, target := range lease.Warm {
				if target != "" {
					warm++
				}
			}
			log.LogLine("info", fmt.Sprintf("ℹ Using the daemon: %s workers (%s warm), after %s",
				log.Dyn(fmt.Sprintf("%d", cfg.Workers)), log.Dyn(fmt.Sprintf("%d", warm)),
				log.Dyn(time.Since(claimStart).Round(time.Millisecond).String())))
		}
	}

	var wsURL, dbName string
	var cookie *auth.Cookie
	if lease != nil {
		wsURL, dbName, cookie = lease.WSURL, lease.DB, lease.Cookie
	} else {
		done := log.Step("chrome_launch")
		var killChrome func()
		var err error
		wsURL, killChrome, err = browser.Launch(ctx, cfg.ChromePath, cfg.Visible, mobile)
		if err != nil {
			log.Error("chrome_launch", "err", err)
			return 2
		}
		defer killChrome()
		done()
	}
	rodBrowser := rod.New().ControlURL(wsURL).Context(ctx)
	if err := rodBrowser.Connect(); err != nil {
		if ctx.Err() != nil {
			return ExitInterrupted
		}
		log.Error("chrome_connect", "err", err)
		return 2
	}
	// Closing the browser would close the daemon's Chrome: a lease only closes its pages.
	if lease == nil {
		defer rodBrowser.Close()

		done := log.Step("db_fetch")
		var err error
		dbName, err = auth.GetDatabase(cfg.ServerURL)
		if err != nil {
			log.Error("db_fetch", "err", err)
			return 2
		}
		done()

		done = log.StepLabel("auth", fmt.Sprintf("Authenticating to %s", log.Dyn(dbName)))
		cookie, err = auth.Authenticate(cfg.ServerURL, dbName, "admin", "admin")
		if err != nil {
			log.Error("auth", "err", err)
			return 2
		}
		done()
	}

	// multiBail controls whether Hoot stops early on the first failed repetition: true for
	// --run-until-fail (hunting for a failure, so stop as soon as one turns up) and false for
	// --flaky-check (every repetition must run so the final ratio reflects all of them).
	multiBail := cfg.TestID != "" && cfg.RunUntilFail && !cfg.Debug
	wcfg := workerConfig{
		serverURL:     cfg.ServerURL,
		suitePath:     cfg.SuitePath,
		cookie:        cookie,
		failFast:      cfg.FailFast,
		browserWsURL:  wsURL,
		debugTest:     cfg.Debug || (cfg.Visible && cfg.TestID != ""),
		debugLogs:     cfg.Debug || cfg.Visible,
		cpuThrottling: cfg.CPUThrottling,
		multiBail:     multiBail,
		mobile:        mobile,
		contexts:      leaseContexts(lease),
		warm:          lease != nil && lease.KeepWarm,
		console:       cfg.Console,
		workerTimeout: cfg.WorkerTimeout,
	}
	// Kicked off right after auth: worker 0's page loads the suite with the ids the filters
	// most likely resolve to. Besides reading the test metadata, its navigation warms the
	// shared response cache, so workers don't all race each other to fetch the bundle.
	preloadIDs := PreloadIDs(cfg.SuiteNames, cfg.TestID)
	if wcfg.warm {
		wcfg.warmTargets = lease.Warm
	}
	warmCh := startCacheWarm(ctx, rodBrowser, wcfg, preloadIDs)

	if cfg.FlakyRuns > 0 {
		if cfg.TestID == "" {
			log.Error("tests_resolve", "err", "--flaky-check requires a single test (use --test to select it)")
			return 2
		}
		if cfg.RunUntilFail || cfg.FailFast || cfg.Debug {
			log.Error("tests_resolve", "err", "--flaky-check cannot be combined with --run-until-fail, --fail-fast, or --debug")
			return 2
		}
	}

	page0, meta, err := waitCacheWarm(ctx, warmCh)
	// The worker pages, page0 first, closed at the end but for those left parked for the next
	// run, which the daemon keeps.
	pages := []*rod.Page{page0}
	launched := 0 // the workers of the run, once their pages are set up
	defer func() {
		kept := map[*rod.Page]bool{}
		if wcfg.warm && ctx.Err() == nil {
			kept = keepWarmPages(lease, pages, launched, cfg.MinLoad)
		}
		for _, page := range pages {
			if page != nil && !kept[page] {
				page.Close()
			}
		}
	}()
	if ctx.Err() != nil {
		return ExitInterrupted
	}
	if err != nil {
		log.Error("meta_fetch", "err", err)
		return 2
	}
	testIDs, err := FilterIDs(meta, cfg.SuiteNames, cfg.TestID, mobile)
	if err != nil {
		log.Error("tests_resolve", "err", err)
		return 2
	}
	if len(testIDs) == 0 {
		log.Error("tests_resolve", "err", "no tests matched")
		return 3
	}
	if cfg.Debug && len(testIDs) != 1 {
		log.Error("tests_resolve", "err", "--debug requires exactly one test (use --test to select a single test, not --suite-names)")
		return 2
	}
	// Single tests are not bound to `MinLoad` as it would much likely result in a single
	// worker, which would be much slower.
	singleTestWorkers := max(cfg.Workers, 1)
	// Focus emulation is per page, but parallel pages still take the real focus from each
	// other, so a test that needs it only passes reliably when no other page runs alongside.
	if cfg.TestID != "" && singleTestWorkers > 1 && requiresFocus(meta, testIDs[0]) {
		log.Warn("tests_resolve", "hint", "test requires focus, running it on a single worker")
		singleTestWorkers = 1
	}
	multiCount := 0
	switch {
	case multiBail:
		multiCount = multiRunBatch
	case cfg.FlakyRuns > 0:
		// Every worker runs its own multiCount repetitions of the same test, so split the
		// requested total across workers: --flaky-check N means N repetitions overall, not N per
		// worker (rounded up, so the actual total can be slightly above N).
		multiCount = (cfg.FlakyRuns + singleTestWorkers - 1) / singleTestWorkers
	}
	wcfg.meta = meta
	wcfg.multiCount = multiCount
	// Repetitions of one test (multi) tell nothing about the split of the next run.
	durations := loadDurations(cfg.SuitePath)
	if multiCount == 0 {
		wcfg.durations = newDurationLog()
	}
	if cfg.TestID != "" {
		testName := cfg.TestID
		if test, ok := meta.TestByID[testIDs[0]]; ok {
			testName = test.Name
		}
		log.LogLine("info", fmt.Sprintf("ℹ Running test: %s. (from %s)", log.Dyn(testName), log.Dyn(cfg.SuitePath)))
	} else if len(cfg.SuiteNames) > 0 {
		log.LogLine("info", fmt.Sprintf("ℹ Running suites: %s. (from %s)", log.Dyn(strings.Join(cfg.SuiteNames, ", ")), log.Dyn(cfg.SuitePath)))
	} else {
		log.LogLine("info", fmt.Sprintf("ℹ Running all tests. (from %s)", log.Dyn(cfg.SuitePath)))
	}
	// Each phase runs its chunks in parallel, one per page, and phases run one after the
	// other within a run. Usually a single phase, plus a trailing single-worker one for tests
	// that require focus whenever the rest is split across several workers.
	var phases [][][]string
	if cfg.TestID != "" {
		chunks := make([][]string, singleTestWorkers)
		for i := range chunks {
			chunks[i] = testIDs
		}
		phases = [][][]string{chunks}
	} else if chunks := SplitTests(testIDs, cfg.Workers, cfg.MinLoad, durations); len(chunks) > 1 {
		focusIDs, otherIDs := partitionFocusRequired(meta, testIDs)
		if len(focusIDs) > 0 {
			log.LogLine("info", fmt.Sprintf("ℹ %s tests require focus, they run on a single worker after the others",
				log.Dyn(fmt.Sprintf("%d", len(focusIDs)))))
			chunks = SplitTests(otherIDs, cfg.Workers, cfg.MinLoad, durations)
		}
		if len(chunks) > 0 {
			phases = append(phases, chunks)
		}
		if len(focusIDs) > 0 {
			phases = append(phases, [][]string{focusIDs})
		}
	} else {
		phases = [][][]string{chunks}
	}
	workerCount := 0
	totalRuns := 0
	for _, chunks := range phases {
		workerCount = max(workerCount, len(chunks))
		for _, chunk := range chunks {
			totalRuns += len(chunk)
		}
	}
	log.LogLine("info", fmt.Sprintf("ℹ %s tests across %s workers",
		log.Dyn(fmt.Sprintf("%d", len(testIDs))), log.Dyn(fmt.Sprintf("%d", workerCount))))

	// In single test mode every worker runs the same test each iteration, so one
	// iteration accounts for workerCount runs of that test, not just one. When multi is
	// active, each worker also repeats it multiCount times before the next iteration
	// reloads, so that factors into the increment too.
	runIncrement := 1
	if cfg.TestID != "" {
		runIncrement = workerCount
		if wcfg.multiCount > 0 {
			runIncrement *= wcfg.multiCount
		}
	}

	// Worker 0 runs its first chunk on the page it loaded the metadata with, without loading
	// it again, when the ids it loaded with select that very chunk.
	preloaded := !wcfg.warm && preloadMatches(meta, preloadIDs, phases[0][0])

	// Create the other browser pages once (workers_launch). Pages are reused across runs and
	// phases.
	done := log.Step("workers_launch")
	pages = append(pages, make([]*rod.Page, workerCount-1)...)
	setupOK := make([]bool, workerCount)
	navReady := make(chan struct{}, workerCount)
	setupOK[0] = true
	navReady <- struct{}{}

	for i := 1; i < workerCount; i++ {
		go func(id int) {
			page, err := newWorkerPage(ctx, rodBrowser, id, wcfg)
			if err != nil {
				log.Error("worker_error", "worker", id, "err", err.Error())
				navReady <- struct{}{}
				return
			}
			pages[id] = page
			setupOK[id] = true
			navReady <- struct{}{}
		}(i)
	}
	for range workerCount {
		select {
		case <-navReady:
		case <-ctx.Done():
			done()
			return ExitInterrupted
		}
	}
	done()

	for i := range workerCount {
		if !setupOK[i] {
			return 2
		}
	}
	launched = workerCount

	// With bail active, every worker already stops on its first failure. A worker running
	// a different page has no way to know about it otherwise: stopAll asks every page's
	// runner to stop as soon as any one of them reports a failure.
	bail := cfg.FailFast || wcfg.multiBail
	// Run loop: navigate (or reload) each page and collect results.
	for runNum := 1; ; runNum += runIncrement {
		log.RunStart(runNum, totalRuns, wcfg.multiCount > 0)

		onFailure := func() {}
		if bail {
			var stopOnce sync.Once
			onFailure = func() {
				stopOnce.Do(func() {
					for _, p := range pages {
						if p != nil {
							go stopHootRunner(p)
						}
					}
				})
			}
		}
		passed, failed := 0, 0
		for phaseIndex, chunks := range phases {
			if phaseIndex > 0 {
				if bail && failed > 0 {
					break
				}
				// Every page took the focus in turn during setup; hand it back to the one
				// about to run alone.
				_, _ = pages[0].Activate()
			}
			phasePassed, phaseFailed := runPhase(ctx, chunks, pages, preloaded, wcfg, onFailure)
			preloaded = false
			passed += phasePassed
			failed += phaseFailed
		}
		if ctx.Err() != nil {
			return ExitInterrupted
		}
		if wcfg.durations != nil {
			saveDurations(cfg.SuitePath, wcfg.durations.byID(idByName(meta)))
		}
		log.RunDone(runNum, passed, failed, passed+failed, cfg.RunUntilFail && failed == 0)
		if cfg.FlakyRuns > 0 {
			log.FlakyResult(passed, failed, passed+failed)
		}
		if failed > 0 {
			if cfg.PauseBeforeExit {
				fmt.Fprintf(os.Stderr, "\nBrowser paused after failure. Open devtools URLs from the log above.\nPress any key to quit.\n")
				log.RunWaitPrompt()
				waitForQuit(ctx)
			}
			return 1
		}
		if !cfg.RunUntilFail {
			return 0
		}
	}
}

// Runs each chunk on the page with the same index, all in parallel, and returns the
// combined tally once every one of them is done. preloaded: page 0 already holds chunk 0.
func runPhase(ctx context.Context, chunks [][]string, pages []*rod.Page, preloaded bool, wcfg workerConfig, onFailure func()) (passed, failed int) {
	out := make(chan event, 256)
	var runWg sync.WaitGroup
	for i, chunk := range chunks {
		runWg.Add(1)
		go func(id int, ids []string, page *rod.Page) {
			defer runWg.Done()
			err := execPage(ctx, page, id, ids, preloaded && id == 0, wcfg, out)
			if err != nil && ctx.Err() == nil {
				out <- event{kind: kindError, worker: id, stack: err.Error()}
			}
		}(i, chunk, pages[i])
	}
	go func() {
		runWg.Wait()
		close(out)
	}()
	return drain(out, onFailure)
}

// Blocks until the user presses a key (any input on stdin) or the context is cancelled
// (e.g. Ctrl+C).
func waitForQuit(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		bufio.NewScanner(os.Stdin).Scan()
		close(done)
	}()
	select {
	case <-ctx.Done():
	case <-done:
	}
}

// Result of the background page load kicked off by startCacheWarm.
type metaFetchResult struct {
	page *rod.Page // worker 0's, also set on a failed load for the caller to close
	meta *hoot.Metadata
	err  error
}

// Sets up worker 0's page as soon as we have a cookie and loads the suite in it with
// preloadIDs. It reads the test metadata and, through its navigation, warms the shared
// response cache in the background while the remaining setup runs.
func startCacheWarm(ctx context.Context, rodBrowser *rod.Browser, wcfg workerConfig, preloadIDs []string) <-chan metaFetchResult {
	resultCh := make(chan metaFetchResult, 1)
	go func() {
		page, err := newWorkerPage(ctx, rodBrowser, 0, wcfg)
		if err != nil {
			resultCh <- metaFetchResult{err: err}
			return
		}
		if wcfg.warm {
			meta, err := loadWarm(ctx, page, wcfg)
			resultCh <- metaFetchResult{page: page, meta: meta, err: err}
			return
		}
		removeIDs, err := injectTestIDs(page, preloadIDs)
		if err != nil {
			resultCh <- metaFetchResult{page: page, err: fmt.Errorf("inject test ids: %w", err)}
			return
		}
		meta, err := hoot.Load(ctx, page, workerURL(wcfg))
		removeIDs()
		resultCh <- metaFetchResult{page: page, meta: meta, err: err}
	}()
	return resultCh
}

// Waits for the page load started by startCacheWarm, under a labeled step. The page is
// returned even with an error, for the caller to close; nil when the wait was cancelled.
func waitCacheWarm(ctx context.Context, warmCh <-chan metaFetchResult) (*rod.Page, *hoot.Metadata, error) {
	done := log.Step("meta_fetch")
	defer done()
	select {
	case result := <-warmCh:
		return result.page, result.meta, result.err
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
}

func idByName(meta *hoot.Metadata) map[string]string {
	out := make(map[string]string, len(meta.TestByID))
	for id, test := range meta.TestByID {
		out[test.Name] = id
	}
	return out
}

func leaseContexts(lease *daemon.Lease) []proto.BrowserBrowserContextID {
	if lease == nil {
		return nil
	}
	return lease.Contexts
}

func drain(out <-chan event, onFailure func()) (passed, failed int) {
	for workerEvent := range out {
		switch workerEvent.kind {
		case kindFailure:
			log.TestFail(workerEvent.worker, workerEvent.id, workerEvent.name, workerEvent.url, workerEvent.stack)
			onFailure()

		case kindDone:
			log.Info("worker_done", "worker", workerEvent.worker, "passed", workerEvent.passed, "failed", workerEvent.failed)
			passed += workerEvent.passed
			failed += workerEvent.failed
			if workerEvent.failed > 0 {
				onFailure()
			}

		case kindPartial:
			passed += workerEvent.passed
			failed += workerEvent.failed
			if len(workerEvent.notRun) > 0 {
				log.TestsNotRun(workerEvent.worker, workerEvent.notRun)
			}

		case kindError:
			log.Error("worker_error", "worker", workerEvent.worker, "err", workerEvent.stack)
			failed++
		}
	}
	return passed, failed
}
