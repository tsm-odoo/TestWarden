// Daemon: one long-lived process per user that keeps a warm Chrome and an Odoo session per
// server, and lends browser contexts to engine runs within a shared budget of worker slots.
// Each run gets a Chrome of its own, as a run without the daemon would: pages of two runs
// never take the focus from each other. A run holds its contexts as long as its connection to
// the daemon stays open: they are disposed and their slots freed as soon as it closes, even
// when the run crashes, and its Chrome goes back as a spare.
//
// Warm pages: a run may hand back pages that hold the test suite loaded and parked (see
// browser/warm.js). The daemon keeps up to WarmPages of them, with their contexts, in the
// Chrome of that run, and lends that Chrome and its pages to the next run with the same page
// key. Each idle Chrome with warm pages stays, so that two runs at the same time both keep
// theirs, plus one idle Chrome per touch mode.

package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"

	"test-warden/internal/auth"
	"test-warden/internal/browser"
)

// SocketPath is where the daemon listens: in $WARDEN_DAEMON_DIR when set (a writable folder of
// its own, e.g. in a container whose ~/.cache/warden is read-only), else in ~/.cache/warden.
func SocketPath() (string, error) {
	if dir := os.Getenv("WARDEN_DAEMON_DIR"); dir != "" {
		return filepath.Join(dir, "daemon.sock"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".cache", "warden", "daemon.sock"), nil
}

// Version identifies the engine binary: a run only uses a daemon of the same binary.
func Version() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	info, err := os.Stat(exe)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d-%d", info.Size(), info.ModTime().UnixNano())
}

type request struct {
	Op      string `json:"op"` // "claim", "status", "resize" or "stop"
	Version string `json:"version,omitempty"`
	Server  string `json:"server,omitempty"`
	Workers int    `json:"workers,omitempty"`
	Touch   bool   `json:"touch,omitempty"`
	Slots   int    `json:"slots,omitempty"`
	Warm    string `json:"warm,omitempty"` // page key of a run that can reuse warm pages
}

// WarmPage is a parked page and its context.
type WarmPage struct {
	Context proto.BrowserBrowserContextID `json:"context"`
	Target  proto.TargetTargetID          `json:"target"`
}

// Sent by a run before its release: the pages it leaves parked, for the next run.
type keepMessage struct {
	Keep []WarmPage `json:"keep"`
}

type claimReply struct {
	Error    string                          `json:"error,omitempty"`
	WSURL    string                          `json:"wsURL,omitempty"`
	Contexts []proto.BrowserBrowserContextID `json:"contexts,omitempty"`
	DB       string                          `json:"db,omitempty"`
	Cookie   *auth.Cookie                    `json:"cookie,omitempty"`
	// The warm page of each context, by index, "" for a new context.
	Warm []proto.TargetTargetID `json:"warm,omitempty"`
	// The daemon keeps the pages the run leaves parked (--warm-pages is not 0).
	KeepWarm bool `json:"keepWarm,omitempty"`
}

// Status is what `status` reports, also read by the leak checks.
type Status struct {
	PID        int            `json:"pid"`
	Version    string         `json:"version"`
	UptimeS    int            `json:"uptimeS"`
	Slots      int            `json:"slots"`
	Free       int            `json:"free"`
	Queued     int            `json:"queued"`
	Claims     int            `json:"claims"`
	Chromes    []ChromeStatus `json:"chromes"`
	Sessions   int            `json:"sessions"`
	WarmPages  int            `json:"warmPages"` // the cap (--warm-pages)
	Warm       int            `json:"warm"`      // pages kept warm now
	Goroutines int            `json:"goroutines"`
	FDs        int            `json:"fds"`
}

type ChromeStatus struct {
	Touch    bool `json:"touch"`
	InUse    bool `json:"inUse"`
	Warm     int  `json:"warm"`
	Contexts int  `json:"contexts"`
	Targets  int  `json:"targets"`
}

// Config of a daemon process.
type Config struct {
	ChromePath  string
	Slots       int
	IdleTimeout time.Duration
	WarmPages   int // warm pages kept between runs, all Chromes together; 0 disables them
}

type chrome struct {
	browser *rod.Browser
	wsURL   string
	kill    func()
	touch   bool
	warm    []*warmPage // guarded by server.mu
}

type warmPage struct {
	WarmPage
	key  string
	used time.Time
}

// Asks Chrome to quit, then waits for it (killing it if it hangs) and removes its profile.
// Not through c.browser's context, which ends with the daemon.
func (c *chrome) close() {
	_ = c.browser.Context(context.Background()).Timeout(2 * time.Second).Close()
	c.kill()
}

type server struct {
	cfg      Config
	version  string
	started  time.Time
	slots    *slots
	ctx      context.Context
	shutdown context.CancelFunc

	mu         sync.Mutex
	chromes    map[*chrome]bool // every running Chrome: true when lent, false when a spare
	sessions   map[string]*auth.Cookie
	claims     int
	lastActive time.Time
}

// Serve runs the daemon until `stop`, a signal, or IdleTimeout without any claim.
func Serve(cfg Config) error {
	socketPath, err := SocketPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o755); err != nil {
		return err
	}
	if conn, err := net.Dial("unix", socketPath); err == nil {
		conn.Close()
		return errors.New("a daemon is already running")
	}
	os.Remove(socketPath) // left by a daemon that died
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	s := &server{
		cfg:        cfg,
		version:    Version(),
		started:    time.Now(),
		slots:      newSlots(cfg.Slots),
		ctx:        ctx,
		shutdown:   stop,
		chromes:    map[*chrome]bool{},
		sessions:   map[string]*auth.Cookie{},
		lastActive: time.Now(),
	}
	go func() {
		<-ctx.Done()
		listener.Close()
	}()
	// A first spare, so that the first run finds Chrome up and `start` fails if it can't run.
	c, err := s.launch(false)
	if err != nil {
		listener.Close()
		stop()
		return fmt.Errorf("chrome: %w", err)
	}
	s.giveBack(c)
	go s.watchIdle()
	for {
		conn, err := listener.Accept()
		if err != nil {
			break
		}
		go s.handle(conn)
	}
	// The contexts lent go with Chrome.
	s.mu.Lock()
	for c := range s.chromes {
		c.close()
	}
	s.mu.Unlock()
	os.Remove(socketPath)
	return nil
}

func (s *server) watchIdle() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.mu.Lock()
			idle := s.claims == 0 && time.Since(s.lastActive) > s.cfg.IdleTimeout
			s.mu.Unlock()
			if idle && s.cfg.IdleTimeout > 0 {
				s.shutdown()
				return
			}
		}
	}
}

func (s *server) handle(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	var req request
	if err := json.NewDecoder(reader).Decode(&req); err != nil {
		return
	}
	switch req.Op {
	case "status":
		json.NewEncoder(conn).Encode(s.status())
	case "resize":
		if req.Slots > 0 {
			s.slots.resize(req.Slots)
		}
		json.NewEncoder(conn).Encode(s.status())
	case "stop":
		json.NewEncoder(conn).Encode(map[string]bool{"ok": true})
		s.shutdown()
	case "claim":
		s.claim(conn, reader, req)
	}
}

// Lends req.Workers contexts until the connection closes.
func (s *server) claim(conn net.Conn, reader *bufio.Reader, req request) {
	reply := json.NewEncoder(conn)
	if req.Version != s.version {
		reply.Encode(claimReply{Error: "the daemon runs another engine binary: restart it (stop, then start)"})
		return
	}
	// Any read ends when the run closes its side (or dies): that is the release. Before it, the
	// run may send the pages it leaves warm.
	runCtx, release := context.WithCancel(s.ctx)
	defer release()
	var keepMu sync.Mutex
	keep := map[proto.BrowserBrowserContextID]proto.TargetTargetID{}
	go func() {
		decoder := json.NewDecoder(reader)
		for {
			var msg keepMessage
			if decoder.Decode(&msg) != nil {
				break
			}
			keepMu.Lock()
			for _, page := range msg.Keep {
				keep[page.Context] = page.Target
			}
			keepMu.Unlock()
		}
		release()
	}()

	s.mu.Lock()
	s.claims++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.claims--
		s.lastActive = time.Now()
		s.mu.Unlock()
	}()

	count, err := s.slots.acquire(runCtx, req.Workers)
	if err != nil {
		return
	}
	defer s.slots.release(count)

	db, cookie, err := s.session(req.Server)
	if err != nil {
		reply.Encode(claimReply{Error: err.Error()})
		return
	}
	warmKey := ""
	if req.Warm != "" && s.cfg.WarmPages > 0 {
		warmKey = req.Warm + "\x00" + db + "\x00" + cookie.Value
	}
	c, err := s.take(req.Touch, warmKey)
	if err != nil {
		reply.Encode(claimReply{Error: "chrome: " + err.Error()})
		return
	}
	defer s.giveBack(c)
	contexts := make([]proto.BrowserBrowserContextID, 0, count)
	var warmTargets []proto.TargetTargetID
	for _, page := range s.takeWarm(c, warmKey, count) {
		contexts = append(contexts, page.Context)
		warmTargets = append(warmTargets, page.Target)
	}
	defer func() {
		keepMu.Lock()
		defer keepMu.Unlock()
		var kept []WarmPage
		for _, id := range contexts {
			if target, ok := keep[id]; ok && warmKey != "" && s.ctx.Err() == nil {
				kept = append(kept, WarmPage{Context: id, Target: target})
				continue
			}
			_ = proto.TargetDisposeBrowserContext{BrowserContextID: id}.Call(c.browser)
		}
		s.keepWarm(c, warmKey, kept)
	}()
	for len(contexts) < count {
		res, err := proto.TargetCreateBrowserContext{}.Call(c.browser)
		if err != nil {
			reply.Encode(claimReply{Error: "create context: " + err.Error()})
			return
		}
		contexts = append(contexts, res.BrowserContextID)
	}
	if reply.Encode(claimReply{WSURL: c.wsURL, Contexts: contexts, DB: db, Cookie: cookie, Warm: warmTargets, KeepWarm: warmKey != ""}) != nil {
		return
	}
	<-runCtx.Done()
}

// Takes from c up to count warm pages of key, the most recently used first.
func (s *server) takeWarm(c *chrome, key string, count int) []*warmPage {
	if key == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var taken, left []*warmPage
	for i := len(c.warm) - 1; i >= 0; i-- {
		if page := c.warm[i]; page.key == key && len(taken) < count {
			taken = append(taken, page)
		} else {
			left = append([]*warmPage{page}, left...)
		}
	}
	c.warm = left
	return taken
}

// Adds the pages a run left parked to c, then disposes the least recently used warm pages of
// all Chromes beyond the cap.
func (s *server) keepWarm(c *chrome, key string, pages []WarmPage) {
	s.mu.Lock()
	now := time.Now()
	for _, page := range pages {
		c.warm = append(c.warm, &warmPage{WarmPage: page, key: key, used: now})
	}
	type owned struct {
		chrome *chrome
		page   *warmPage
	}
	var all []owned
	for each := range s.chromes {
		for _, page := range each.warm {
			all = append(all, owned{each, page})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].page.used.Before(all[j].page.used) })
	evicted := all[:max(len(all)-s.cfg.WarmPages, 0)]
	for _, victim := range evicted {
		victim.chrome.warm = slices.DeleteFunc(victim.chrome.warm, func(page *warmPage) bool { return page == victim.page })
	}
	s.mu.Unlock()
	for _, victim := range evicted {
		_ = proto.TargetDisposeBrowserContext{BrowserContextID: victim.page.Context}.Call(victim.chrome.browser)
	}
}

// Returns a Chrome for a run: the spare with the most warm pages of key, else the one with the
// fewest warm pages of other keys, else a new one.
func (s *server) take(touch bool, key string) (*chrome, error) {
	for {
		s.mu.Lock()
		var c *chrome
		best := 0
		for each, lent := range s.chromes {
			if lent || each.touch != touch {
				continue
			}
			matching := 0
			for _, page := range each.warm {
				if key != "" && page.key == key {
					matching++
				}
			}
			// Matching pages first, then fewer pages of other keys, held while lent.
			score := matching*1000 - (len(each.warm) - matching)
			if c == nil || score > best {
				c, best = each, score
			}
		}
		if c != nil {
			s.chromes[c] = true
		}
		s.mu.Unlock()
		if c == nil {
			break
		}
		if _, err := (proto.BrowserGetVersion{}).Call(c.browser.Timeout(2 * time.Second)); err == nil {
			return c, nil
		}
		s.discard(c)
	}
	c, err := s.launch(touch)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.chromes[c] = true
	s.mu.Unlock()
	return c, nil
}

func (s *server) launch(touch bool) (*chrome, error) {
	wsURL, kill, err := browser.Launch(s.ctx, s.cfg.ChromePath, false, touch)
	if err != nil {
		return nil, err
	}
	rodBrowser := rod.New().ControlURL(wsURL).Context(s.ctx)
	if err := rodBrowser.Connect(); err != nil {
		kill()
		return nil, err
	}
	return &chrome{browser: rodBrowser, wsURL: wsURL, kill: kill, touch: touch}, nil
}

// Makes c, its lent contexts disposed, a spare again, then closes the spares that are not
// needed: those without warm pages, but one per touch mode.
func (s *server) giveBack(c *chrome) {
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		s.discard(c)
		return
	}
	s.chromes[c] = false
	var drop []*chrome
	for _, touch := range []bool{false, true} {
		var empty []*chrome
		spares := 0
		for each, lent := range s.chromes {
			if lent || each.touch != touch {
				continue
			}
			spares++
			if len(each.warm) == 0 {
				empty = append(empty, each)
			}
		}
		if len(empty) == spares && len(empty) > 0 {
			empty = empty[1:]
		}
		drop = append(drop, empty...)
	}
	for _, each := range drop {
		delete(s.chromes, each)
	}
	s.mu.Unlock()
	for _, each := range drop {
		each.close()
	}
}

func (s *server) discard(c *chrome) {
	s.mu.Lock()
	delete(s.chromes, c)
	s.mu.Unlock()
	c.close()
}

// Returns the database of serverURL and a live session on it, logging in again only when the
// kept one expired (a new database, a restarted server without its sessions).
func (s *server) session(serverURL string) (string, *auth.Cookie, error) {
	db, err := auth.GetDatabase(serverURL)
	if err != nil {
		return "", nil, err
	}
	key := serverURL + "\x00" + db
	s.mu.Lock()
	cookie := s.sessions[key]
	s.mu.Unlock()
	if cookie != nil && sessionAlive(serverURL, cookie) {
		return db, cookie, nil
	}
	cookie, err = auth.Authenticate(serverURL, db, "admin", "admin")
	if err != nil {
		return "", nil, err
	}
	s.mu.Lock()
	s.sessions[key] = cookie
	s.mu.Unlock()
	return db, cookie, nil
}

func sessionAlive(serverURL string, cookie *auth.Cookie) bool {
	body := []byte(`{"jsonrpc":"2.0","method":"call","params":{}}`)
	req, err := http.NewRequest("POST", serverURL+"/web/session/get_session_info", bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var rpc struct {
		Result *struct {
			UID any `json:"uid"`
		} `json:"result"`
	}
	if json.NewDecoder(resp.Body).Decode(&rpc) != nil || rpc.Result == nil {
		return false
	}
	uid, ok := rpc.Result.UID.(float64)
	return ok && uid > 0
}

func (s *server) status() Status {
	total, free, queued := s.slots.state()
	s.mu.Lock()
	defer s.mu.Unlock()
	status := Status{
		PID:        os.Getpid(),
		Version:    s.version,
		UptimeS:    int(time.Since(s.started).Seconds()),
		Slots:      total,
		Free:       free,
		Queued:     queued,
		Claims:     s.claims,
		Sessions:   len(s.sessions),
		WarmPages:  s.cfg.WarmPages,
		Goroutines: runtime.NumGoroutine(),
	}
	if entries, err := os.ReadDir("/proc/self/fd"); err == nil {
		status.FDs = len(entries)
	}
	for c, inUse := range s.chromes {
		chromeStatus := ChromeStatus{Touch: c.touch, InUse: inUse, Warm: len(c.warm)}
		status.Warm += len(c.warm)
		if res, err := (proto.TargetGetBrowserContexts{}).Call(c.browser); err == nil {
			chromeStatus.Contexts = len(res.BrowserContextIDs)
		}
		if res, err := (proto.TargetGetTargets{}).Call(c.browser); err == nil {
			chromeStatus.Targets = len(res.TargetInfos)
		}
		status.Chromes = append(status.Chromes, chromeStatus)
	}
	return status
}
