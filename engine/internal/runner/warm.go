// Warm pages: with the daemon, a worker page loads the suite once and parks after Hoot's dry
// run (browser/warm.js). It then runs its tests through window.__warden.run, without loading
// the page again, and the daemon keeps it for the next run with the same page key.

package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"

	wardenbrowser "test-warden/internal/browser"
	"test-warden/internal/daemon"
	"test-warden/internal/hoot"
	"test-warden/internal/log"
)

// A page runs at most this many times before the daemon drops it, which bounds what a page
// can leak from one run to the next.
const maxWarmRuns = 50

// The key of the pages a run can reuse: everything that a page keeps from its load. The daemon
// adds the database and the session.
func warmKey(cfg Config) string {
	if cfg.Visible || cfg.Debug || cfg.PauseBeforeExit || cfg.FlakyRuns > 0 ||
		(cfg.RunUntilFail && cfg.TestID != "") {
		return ""
	}
	return fmt.Sprintf("%s#throttling=%d", hoot.WorkerURL(cfg.ServerURL, cfg.SuitePath, nil, false, false, false), cfg.CPUThrottling)
}

// The URL a warm page loads: without bail, so that a page loaded by a --fail-fast run serves
// any run. Fail fast then goes through stopHootRunner alone, and the stopped pages load again.
func warmURL(cfg workerConfig) string {
	return hoot.WorkerURL(cfg.serverURL, cfg.suitePath, nil, false, false, false)
}

const parkedJS = `() => typeof window.__warden?.run === "function" && !window.__warden.busy && !window.__warden.stopped`

func isParked(page *rod.Page) bool {
	res, err := page.Eval(parkedJS)
	return err == nil && res.Value.Bool()
}

// Attaches to the warm page lent with the context of workerID. A page whose bundles changed on
// the server since it loaded is emptied, to load again.
func attachWarmPage(ctx context.Context, browser *rod.Browser, workerID int, cfg workerConfig) (*rod.Page, error) {
	page, err := browser.Context(ctx).PageFromTarget(cfg.warmTargets[workerID])
	if err != nil {
		return nil, err
	}
	if err := preparePage(page, workerID, cfg); err != nil {
		return nil, err
	}
	res, err := page.Eval(`() => window.__warden?.stamps ?? null`)
	var stamps map[string]string
	if err != nil || res.Value.Unmarshal(&stamps) != nil || !stampsFresh(stamps, cfg) {
		_ = proto.NetworkClearBrowserCache{}.Call(page)
		if err := page.Navigate("about:blank"); err != nil {
			return nil, err
		}
	}
	return page, nil
}

// The pages of one run share their stamps: checked once.
var freshStamps sync.Map

func stampsFresh(stamps map[string]string, cfg workerConfig) bool {
	key, _ := json.Marshal(stamps)
	if fresh, ok := freshStamps.Load(string(key)); ok {
		return fresh.(bool)
	}
	fresh := wardenbrowser.StampsFresh(stamps, cfg.cookie)
	if _, loaded := freshStamps.LoadOrStore(string(key), fresh); !loaded && !fresh && len(stamps) > 0 {
		log.LogLine("info", "ℹ The assets changed on the server: the warm pages load again")
	}
	return fresh
}

// Loads the worker URL in page with the warm flag, unless it is parked already, and tells
// whether it parked. false: this Odoo has no module_set.hoot to patch, the page loaded as usual
// (manual, with no test ids).
func parkPage(ctx context.Context, page *rod.Page, cfg workerConfig, pageErr <-chan string) (bool, error) {
	if isParked(page) {
		return true, nil
	}
	remove, err := addScript(page, wardenbrowser.WarmFlagJS)
	if err != nil {
		return false, err
	}
	defer remove()
	if err := page.Navigate(warmURL(cfg)); err != nil {
		return false, fmt.Errorf("navigate: %w", err)
	}
	return waitParked(ctx, page, pageErr)
}

// Waits for a page that loads with the warm flag to park, and stamps it with the bundles it
// loaded.
func waitParked(ctx context.Context, page *rod.Page, pageErr <-chan string) (bool, error) {
	deadline := time.Now().Add(60 * time.Second)
	for {
		res, err := page.Eval(`() => {
			if (typeof window.__warden?.run === "function") return "parked";
			const hoot = window.odoo?.loader?.modules?.get("@web/../lib/hoot/hoot");
			return hoot ? "loaded" : "";
		}`)
		if err == nil {
			switch res.Value.Str() {
			case "parked":
				_, err := page.Eval(`(stamps) => { window.__warden.stamps = stamps; }`, wardenbrowser.AssetStamps())
				return err == nil, err
			case "loaded":
				if !wardenbrowser.WarmPatched() {
					return false, nil
				}
			}
		}
		if time.Now().After(deadline) {
			return false, fmt.Errorf("timeout waiting for the warm page to park")
		}
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("cancelled")
		case msg := <-pageErr:
			return false, fmt.Errorf("uncaught page error: %s", msg)
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// Worker 0's metadata load on a warm page: read from the parked page, or from its first load.
func loadWarm(ctx context.Context, page *rod.Page, cfg workerConfig) (*hoot.Metadata, error) {
	if isParked(page) {
		return hoot.Read(page)
	}
	remove, err := addScript(page, wardenbrowser.WarmFlagJS)
	if err != nil {
		return nil, err
	}
	meta, err := hoot.Load(ctx, page, warmURL(cfg))
	remove()
	if err != nil {
		return nil, err
	}
	// Read again once parked: the dry run has registered every test then.
	if parked, err := waitParked(ctx, page, nil); err != nil || !parked {
		return meta, err
	}
	return hoot.Read(page)
}

// Runs testIDs on a parked page and sends its tally on done. Hoot logs each test as in a page
// load, but no final summary.
func runParked(ctx context.Context, page *rod.Page, testIDs []string, done chan<- hoot.DoneResult, reportPageErr func(string)) {
	res, err := page.Context(ctx).Eval(`(ids) => window.__warden.run(ids)`, testIDs)
	if err != nil {
		reportPageErr(fmt.Sprintf("warm run: %s", err))
		return
	}
	var tally struct {
		Ran    int `json:"ran"`
		Failed int `json:"failed"`
	}
	if err := res.Value.Unmarshal(&tally); err != nil {
		reportPageErr(fmt.Sprintf("warm run: %s", err))
		return
	}
	done <- hoot.DoneResult{Passed: tally.Ran - tally.Failed, Failed: tally.Failed}
}

// Hands the parked pages back to the daemon, for the next run, and returns them: the caller
// must not close them. A page in the middle of a run (an error ended it), stopped by a
// failure, or that ran too many times, is left to be disposed. Logs how many pages stay warm,
// and why the others do not.
func keepWarmPages(lease *daemon.Lease, pages []*rod.Page, launched, minLoad int) map[*rod.Page]bool {
	kept := map[*rod.Page]bool{}
	var keep []daemon.WarmPage
	var dropped []string
	for i, page := range pages {
		if page == nil || i >= len(lease.Contexts) {
			continue
		}
		res, err := page.Context(context.Background()).Timeout(2 * time.Second).Eval(
			`() => !window.__warden ? -1 : window.__warden.busy ? -2 : window.__warden.stopped ? -3 : window.__warden.runs`)
		reason := ""
		if err != nil {
			reason = err.Error()
		} else {
			switch runs := res.Value.Int(); {
			case runs == -1:
				reason = "not parked"
			case runs == -2:
				reason = "its run ended on an error"
			case runs == -3:
				reason = "stopped by a failure"
			case runs >= maxWarmRuns:
				reason = fmt.Sprintf("ran %d times", maxWarmRuns)
			}
		}
		if reason != "" {
			dropped = append(dropped, fmt.Sprintf("worker %d: %s", i, reason))
			continue
		}
		kept[page] = true
		keep = append(keep, daemon.WarmPage{Context: lease.Contexts[i], Target: page.TargetID})
	}
	if len(keep) > 0 && lease.Keep(keep) != nil {
		log.LogLine("info", "ℹ No page left warm: the daemon did not take them")
		return map[*rod.Page]bool{}
	}
	noun := "pages"
	if len(keep) == 1 {
		noun = "page"
	}
	text := fmt.Sprintf("ℹ %s %s left warm for the next run", log.Dyn(fmt.Sprintf("%d", len(keep))), noun)
	var why []string
	// The tests split over fewer workers than lent: the other contexts never got a page.
	if unused := len(lease.Contexts) - launched; launched > 0 && unused > 0 {
		why = append(why, fmt.Sprintf("%d of the %d workers lent had no page: too few tests to split (at least %d per worker)",
			unused, len(lease.Contexts), minLoad))
	}
	why = append(why, dropped...)
	if len(why) > 0 {
		text += " (" + strings.Join(why, "; ") + ")"
	}
	log.LogLine("info", text)
	return kept
}

func addScript(page *rod.Page, source string) (remove func(), err error) {
	res, err := proto.PageAddScriptToEvaluateOnNewDocument{Source: source}.Call(page)
	if err != nil {
		return nil, err
	}
	return func() {
		_ = proto.PageRemoveScriptToEvaluateOnNewDocument{Identifier: res.Identifier}.Call(page)
	}, nil
}
