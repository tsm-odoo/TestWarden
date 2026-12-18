// Daemon: one long-lived process per user that keeps a warm Chrome and an Odoo session per
// server, and lends browser contexts to engine runs within a shared budget of worker slots.
// Each run gets a Chrome of its own, as a run without the daemon would: pages of two runs
// never take the focus from each other. A run holds its contexts as long as its connection to
// the daemon stays open: they are disposed and their slots freed as soon as it closes, even
// when the run crashes, and its Chrome goes back as the spare.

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
	"sync"
	"syscall"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"

	"test-warden/internal/auth"
	"test-warden/internal/browser"
)

// SocketPath is where the daemon listens.
func SocketPath() (string, error) {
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
}

type claimReply struct {
	Error    string                          `json:"error,omitempty"`
	WSURL    string                          `json:"wsURL,omitempty"`
	Contexts []proto.BrowserBrowserContextID `json:"contexts,omitempty"`
	DB       string                          `json:"db,omitempty"`
	Cookie   *auth.Cookie                    `json:"cookie,omitempty"`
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
	Goroutines int            `json:"goroutines"`
	FDs        int            `json:"fds"`
}

type ChromeStatus struct {
	Touch    bool `json:"touch"`
	InUse    bool `json:"inUse"`
	Contexts int  `json:"contexts"`
	Targets  int  `json:"targets"`
}

// Config of a daemon process.
type Config struct {
	ChromePath  string
	Slots       int
	IdleTimeout time.Duration
}

type chrome struct {
	browser *rod.Browser
	wsURL   string
	kill    func()
	touch   bool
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
	chromes    map[*chrome]bool // every running Chrome: true when lent
	spares     map[bool]*chrome // the idle Chrome kept warm, by touch events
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
		spares:     map[bool]*chrome{},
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
	// Any read ends when the run closes its side (or dies): that is the release.
	runCtx, release := context.WithCancel(s.ctx)
	defer release()
	go func() {
		reader.WriteTo(discard{})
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

	c, err := s.take(req.Touch)
	if err != nil {
		reply.Encode(claimReply{Error: "chrome: " + err.Error()})
		return
	}
	defer s.giveBack(c)
	db, cookie, err := s.session(req.Server)
	if err != nil {
		reply.Encode(claimReply{Error: err.Error()})
		return
	}
	contexts := make([]proto.BrowserBrowserContextID, 0, count)
	defer func() {
		for _, id := range contexts {
			_ = proto.TargetDisposeBrowserContext{BrowserContextID: id}.Call(c.browser)
		}
	}()
	for range count {
		res, err := proto.TargetCreateBrowserContext{}.Call(c.browser)
		if err != nil {
			reply.Encode(claimReply{Error: "create context: " + err.Error()})
			return
		}
		contexts = append(contexts, res.BrowserContextID)
	}
	if reply.Encode(claimReply{WSURL: c.wsURL, Contexts: contexts, DB: db, Cookie: cookie}) != nil {
		return
	}
	<-runCtx.Done()
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// Returns a Chrome for a run: the spare when it is still alive, a new one otherwise.
func (s *server) take(touch bool) (*chrome, error) {
	s.mu.Lock()
	c := s.spares[touch]
	delete(s.spares, touch)
	if c != nil {
		s.chromes[c] = true
	}
	s.mu.Unlock()
	if c != nil {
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
	c := &chrome{browser: rodBrowser, wsURL: wsURL, kill: kill, touch: touch}
	s.mu.Lock()
	s.chromes[c] = false
	s.mu.Unlock()
	return c, nil
}

// Keeps c, its contexts disposed, as the spare of its kind, or closes it if there is one.
func (s *server) giveBack(c *chrome) {
	s.mu.Lock()
	if s.spares[c.touch] == nil && s.ctx.Err() == nil {
		s.spares[c.touch] = c
		s.chromes[c] = false
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	s.discard(c)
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
		Goroutines: runtime.NumGoroutine(),
	}
	if entries, err := os.ReadDir("/proc/self/fd"); err == nil {
		status.FDs = len(entries)
	}
	for c, inUse := range s.chromes {
		chromeStatus := ChromeStatus{Touch: c.touch, InUse: inUse}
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
