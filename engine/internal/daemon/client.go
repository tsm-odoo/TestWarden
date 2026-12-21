// Client side of the daemon: runs claim browser contexts, the start/stop/status commands
// drive the daemon process.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/go-rod/rod/lib/proto"

	"test-warden/internal/auth"
)

// Lease of browser contexts, held until Release or the end of the process.
type Lease struct {
	conn     net.Conn
	WSURL    string
	Contexts []proto.BrowserBrowserContextID
	DB       string
	Cookie   *auth.Cookie
	Warm     []proto.TargetTargetID // the warm page of each context, by index, "" for none
	KeepWarm bool                   // the daemon keeps the pages left parked
}

// Keep tells the daemon which pages stay parked for the next run, before the release.
func (lease *Lease) Keep(pages []WarmPage) error {
	return json.NewEncoder(lease.conn).Encode(keepMessage{Keep: pages})
}

func (lease *Lease) Release() {
	lease.conn.Close()
}

// Claim asks the running daemon for up to workers contexts on a Chrome with or without touch
// events, waiting for free slots. warmKey, when set, asks for the warm pages of that key. A nil
// lease with a nil error means no daemon runs.
func Claim(ctx context.Context, serverURL string, workers int, touch bool, warmKey string) (*Lease, error) {
	conn, err := dial()
	if err != nil {
		return nil, nil
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	req := request{Op: "claim", Version: Version(), Server: serverURL, Workers: workers, Touch: touch, Warm: warmKey}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		conn.Close()
		return nil, err
	}
	var reply claimReply
	if err := json.NewDecoder(conn).Decode(&reply); err != nil {
		conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("daemon: %w", err)
	}
	if reply.Error != "" {
		conn.Close()
		return nil, errors.New(reply.Error)
	}
	return &Lease{conn: conn, WSURL: reply.WSURL, Contexts: reply.Contexts, DB: reply.DB, Cookie: reply.Cookie, Warm: reply.Warm, KeepWarm: reply.KeepWarm}, nil
}

func dial() (net.Conn, error) {
	socketPath, err := SocketPath()
	if err != nil {
		return nil, err
	}
	return net.Dial("unix", socketPath)
}

// Sends a one-shot request and decodes its reply into out. ok is false when no daemon runs.
func ask(req request, out any) (ok bool, err error) {
	conn, err := dial()
	if err != nil {
		return false, nil
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return true, err
	}
	return true, json.NewDecoder(conn).Decode(out)
}

// GetStatus returns the status of the running daemon, nil when none runs.
func GetStatus() (*Status, error) {
	var status Status
	ok, err := ask(request{Op: "status"}, &status)
	if !ok || err != nil {
		return nil, err
	}
	return &status, nil
}

// Start launches a daemon in the background, unless one runs already, and waits for it to
// answer. Its output goes to daemon.log next to the socket.
func Start(slots, warmPages int, idleTimeout time.Duration) (*Status, error) {
	if status, err := GetStatus(); status != nil || err != nil {
		return status, err
	}
	socketPath, err := SocketPath()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o755); err != nil {
		return nil, err
	}
	logFile, err := os.OpenFile(filepath.Join(filepath.Dir(socketPath), "daemon.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, "daemon", "--slots", strconv.Itoa(slots), "--idle-timeout", idleTimeout.String(), "--warm-pages", strconv.Itoa(warmPages))
	cmd.Stdout, cmd.Stderr = logFile, logFile
	// Its own session: the terminal's Ctrl+C or the end of the caller doesn't reach it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.After(15 * time.Second)
	for {
		if status, err := GetStatus(); status != nil || err != nil {
			return status, err
		}
		select {
		case err := <-exited:
			return nil, fmt.Errorf("daemon exited (%v), see %s", err, filepath.Join(filepath.Dir(socketPath), "daemon.log"))
		case <-deadline:
			return nil, errors.New("daemon did not answer within 15s")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Resize sets the slots of the running daemon, nil when none runs.
func Resize(slots int) (*Status, error) {
	var status Status
	ok, err := ask(request{Op: "resize", Slots: slots}, &status)
	if !ok || err != nil {
		return nil, err
	}
	return &status, nil
}

// Stop asks the running daemon to quit and waits until its process, which waits for Chrome,
// is gone. false when none was running.
func Stop() (bool, error) {
	status, err := GetStatus()
	if status == nil || err != nil {
		return false, err
	}
	var reply map[string]bool
	if _, err := ask(request{Op: "stop"}, &reply); err != nil {
		return true, err
	}
	for range 300 {
		if syscall.Kill(status.PID, 0) != nil {
			return true, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return true, errors.New("daemon did not quit within 15s")
}

// DefaultSlots is the number of cores the process may use: the CPUs it sees, capped by the
// cgroup v2 quota of a container (/sys/fs/cgroup/cpu.max, "<quota> <period>" or "max ...").
func DefaultSlots() int {
	cpus := runtime.NumCPU()
	data, err := os.ReadFile("/sys/fs/cgroup/cpu.max")
	if err != nil {
		return cpus
	}
	var quota, period int
	if _, err := fmt.Sscanf(string(data), "%d %d", &quota, &period); err != nil || quota <= 0 || period <= 0 {
		return cpus
	}
	return max(min(cpus, quota/period), 1)
}
