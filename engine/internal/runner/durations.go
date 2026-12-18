// Test durations of earlier runs, kept per suite page to balance the next split.

package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Durations (ms) measured in a run, by test name, filled by every worker's page.
type durationLog struct {
	mu     sync.Mutex
	byName map[string]int
}

func newDurationLog() *durationLog {
	return &durationLog{byName: map[string]int{}}
}

func (d *durationLog) add(name string, elapsed time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.byName[name] = int(elapsed.Milliseconds())
}

// The measured durations by test id.
func (d *durationLog) byID(idByName map[string]string) map[string]int {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]int, len(d.byName))
	for name, ms := range d.byName {
		if id, ok := idByName[name]; ok {
			out[id] = ms
		}
	}
	return out
}

func durationsPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".cache", "warden", "durations.json"), nil
}

// All the recorded durations: by suite page, then ms by test id. Empty when none were.
func readDurations() map[string]map[string]int {
	all := map[string]map[string]int{}
	path, err := durationsPath()
	if err != nil {
		return all
	}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &all)
	}
	return all
}

func loadDurations(suitePath string) map[string]int {
	return readDurations()[suitePath]
}

// Records measured over the durations of suitePath. Written to a temporary file then renamed,
// so a concurrent run never reads half a file; it may lose the other run's update.
func saveDurations(suitePath string, measured map[string]int) {
	if len(measured) == 0 {
		return
	}
	path, err := durationsPath()
	if err != nil {
		return
	}
	all := readDurations()
	if all[suitePath] == nil {
		all[suitePath] = map[string]int{}
	}
	for id, ms := range measured {
		all[suitePath][id] = ms
	}
	data, err := json.Marshal(all)
	if err != nil || os.MkdirAll(filepath.Dir(path), 0o755) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "durations-*.json")
	if err != nil {
		return
	}
	_, writeErr := tmp.Write(data)
	closeErr := tmp.Close()
	if writeErr != nil || closeErr != nil || os.Rename(tmp.Name(), path) != nil {
		os.Remove(tmp.Name())
	}
}
