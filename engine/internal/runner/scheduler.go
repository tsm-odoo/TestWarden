// Test selection and scheduling: resolves the IDs to run and splits them across workers.

package runner

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"test-warden/internal/hoot"
)

// Resolves the set of test IDs to run from metadata, applying suite/test filters and the
// preset/skip tag rules.
func FilterIDs(meta *hoot.Metadata, suiteNames []string, testID string, mobile bool) ([]string, error) {
	if testID != "" {
		ref := hoot.ParseTestRef(testID)
		if !ref.IsName() {
			if _, ok := meta.TestByID[ref.ID()]; ok {
				return []string{ref.ID()}, nil
			}
			return nil, fmt.Errorf("test not found: %s", ref)
		}
		needle := strings.ToLower(ref.String())
		var matchID string
		var matchNames []string
		for id, test := range meta.TestByID {
			if strings.Contains(strings.ToLower(test.Name), needle) {
				matchID = id
				matchNames = append(matchNames, test.Name)
			}
		}
		switch len(matchNames) {
		case 0:
			return nil, fmt.Errorf("test not found: %s", ref)
		case 1:
			return []string{matchID}, nil
		default:
			return nil, fmt.Errorf("ambiguous test name %q matches multiple tests: %s", ref, strings.Join(matchNames, ", "))
		}
	}
	if len(suiteNames) > 0 {
		nameToID := make(map[string]string, len(meta.SuiteByID))
		for suiteID, suite := range meta.SuiteByID {
			nameToID[suite.Name] = suiteID
		}
		seen := make(map[string]bool)
		var ids []string
		for _, name := range suiteNames {
			suiteID, ok := nameToID[name]
			if !ok {
				return nil, fmt.Errorf("unknown suite: %q", name)
			}
			for _, test := range meta.TestsBySuiteID[suiteID] {
				if !seen[test.ID] && isRunnable(test.Tags, mobile) {
					seen[test.ID] = true
					ids = append(ids, test.ID)
				}
			}
		}
		return ids, nil
	}
	var ids []string
	for testID, test := range meta.TestByID {
		if isRunnable(test.Tags, mobile) {
			ids = append(ids, testID)
		}
	}
	return ids, nil
}

func isRunnable(tags []string, mobile bool) bool {
	otherPreset := "mobile"
	if mobile {
		otherPreset = "desktop"
	}
	for _, tag := range tags {
		if tag == "skip" || tag == otherPreset {
			return false
		}
	}
	return true
}

// Guesses, before any page has loaded, the ids FilterIDs will resolve: Hoot's ids are hashes of
// the full names, so a test given by its id or exact full name and suites given by name map
// to their ids. Nil selects the whole suite page.
func PreloadIDs(suiteNames []string, testID string) []string {
	if testID != "" {
		if ref := hoot.ParseTestRef(testID); !ref.IsName() {
			return []string{ref.ID()}
		}
		return []string{hoot.JobID(testID)}
	}
	ids := make([]string, len(suiteNames))
	for i, name := range suiteNames {
		ids[i] = hoot.JobID(name)
	}
	return ids
}

// Reports whether a page loaded with preloadIDs runs exactly chunk: every test of the
// preloaded tests and suites (the whole page for none), and nothing else. Hoot filters skip and
// preset tags its own way, so a selection holding a test FilterIDs left out never matches.
func preloadMatches(meta *hoot.Metadata, preloadIDs, chunk []string) bool {
	loaded := make(map[string]bool)
	if len(preloadIDs) == 0 {
		for id := range meta.TestByID {
			loaded[id] = true
		}
	}
	for _, id := range preloadIDs {
		if _, ok := meta.TestByID[id]; ok {
			loaded[id] = true
			continue
		}
		if _, ok := meta.SuiteByID[id]; !ok {
			return false
		}
		for _, test := range meta.TestsBySuiteID[id] {
			loaded[test.ID] = true
		}
	}
	if len(loaded) != len(chunk) {
		return false
	}
	for _, id := range chunk {
		if !loaded[id] {
			return false
		}
	}
	return true
}

// Hoot tag for tests that need the page to hold the real focus (tags set on a describe
// block are inherited by its tests).
const focusRequiredTag = "focus required"

func requiresFocus(meta *hoot.Metadata, testID string) bool {
	return slices.Contains(meta.TestByID[testID].Tags, focusRequiredTag)
}

// Splits ids into the tests tagged focusRequiredTag and the rest, keeping their order.
func partitionFocusRequired(meta *hoot.Metadata, ids []string) (focusIDs, otherIDs []string) {
	for _, id := range ids {
		if requiresFocus(meta, id) {
			focusIDs = append(focusIDs, id)
		} else {
			otherIDs = append(otherIDs, id)
		}
	}
	return focusIDs, otherIDs
}

// Splits ids into at most workers contiguous slices, each with at least minLoad items. With
// the durations (ms) of earlier runs, the cuts give the slices about the same total time, a
// test without one counting as the median; without any, the slices have the same size.
func SplitTests(ids []string, workers, minLoad int, durations map[string]int) [][]string {
	if len(ids) == 0 {
		return nil
	}
	workerCount := workers
	if minLoad > 0 && len(ids)/workerCount < minLoad {
		workerCount = len(ids) / minLoad
	}
	if workerCount < 1 {
		workerCount = 1
	}
	if weights := testWeights(ids, durations); weights != nil {
		return splitByWeight(ids, weights, workerCount)
	}
	size := (len(ids) + workerCount - 1) / workerCount
	var splits [][]string
	for i := 0; i < len(ids); i += size {
		end := i + size
		if end > len(ids) {
			end = len(ids)
		}
		splits = append(splits, ids[i:end])
	}
	return splits
}

// The duration of each id, the median of the known ones for the others. Nil if none is known.
func testWeights(ids []string, durations map[string]int) []int {
	var known []int
	for _, id := range ids {
		if ms, ok := durations[id]; ok {
			known = append(known, max(ms, 1))
		}
	}
	if len(known) == 0 {
		return nil
	}
	slices.Sort(known)
	median := known[len(known)/2]
	weights := make([]int, len(ids))
	for i, id := range ids {
		weights[i] = median
		if ms, ok := durations[id]; ok {
			weights[i] = max(ms, 1)
		}
	}
	return weights
}

// Cuts ids into count contiguous slices (fewer if there are fewer ids) of about the same
// total: each cut is at the boundary closest to a fair share of the weight left.
func splitByWeight(ids []string, weights []int, count int) [][]string {
	count = min(count, len(ids))
	remaining := 0
	for _, weight := range weights {
		remaining += weight
	}
	var splits [][]string
	start, total := 0, 0
	for i, weight := range weights {
		left := count - len(splits)
		share := float64(remaining) / float64(left)
		// Cut before i when that ends closer to the share, keeping one id per slice left.
		if i > start && left > 1 && len(ids)-i >= left-1 &&
			(math.Abs(float64(total+weight)-share) > math.Abs(float64(total)-share) || len(ids)-i == left-1) {
			splits = append(splits, ids[start:i])
			remaining -= total
			start, total = i, 0
		}
		total += weight
	}
	return append(splits, ids[start:])
}
