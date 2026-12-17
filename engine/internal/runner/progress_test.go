package runner

import (
	"reflect"
	"testing"

	"test-warden/internal/hoot"
)

func testMeta(names ...string) (*hoot.Metadata, []string) {
	meta := &hoot.Metadata{TestByID: map[string]hoot.TestMeta{}}
	ids := make([]string, 0, len(names))
	for i, name := range names {
		id := string(rune('a' + i))
		meta.TestByID[id] = hoot.TestMeta{Name: name}
		ids = append(ids, id)
	}
	return meta, ids
}

func TestProgressPartialStalled(t *testing.T) {
	meta, ids := testMeta("t1", "t2", "t3", "t4", "t5")
	p := &progress{failed: map[string]bool{}}
	p.start("t1")
	p.start("t2")
	p.fail("t2")
	p.start("t3") // frozen in t3
	got := p.partial(0, ids, meta)
	if got.passed != 1 || got.failed != 1 {
		t.Errorf("tally = %d passed / %d failed, want 1 / 1", got.passed, got.failed)
	}
	if want := []string{"d", "e"}; !reflect.DeepEqual(got.notRun, want) {
		t.Errorf("notRun = %v, want %v", got.notRun, want)
	}
}

func TestProgressPartialAfterSuiteEnd(t *testing.T) {
	meta, ids := testMeta("t1", "t2", "t3")
	p := &progress{failed: map[string]bool{}}
	p.start("t1")
	p.start("t2")
	p.suiteEnded() // t2 finished, the worker died between suites
	got := p.partial(0, ids, meta)
	if got.passed != 2 || got.failed != 0 {
		t.Errorf("tally = %d passed / %d failed, want 2 / 0", got.passed, got.failed)
	}
	if want := []string{"c"}; !reflect.DeepEqual(got.notRun, want) {
		t.Errorf("notRun = %v, want %v", got.notRun, want)
	}
}

func TestProgressPartialNothingStarted(t *testing.T) {
	meta, ids := testMeta("t1", "t2")
	p := &progress{failed: map[string]bool{}}
	got := p.partial(0, ids, meta)
	if got.passed != 0 || got.failed != 0 || !reflect.DeepEqual(got.notRun, ids) {
		t.Errorf("got %+v", got)
	}
}

// A shard page that dies loses its claimed file, which no other page runs: only the tests
// started by none of the pages are reported, and not by the page's own share.
func TestShardNotRun(t *testing.T) {
	meta, ids := testMeta("t1", "t2", "t3", "t4")
	started := newStartedSet()
	dead := &progress{failed: map[string]bool{}}
	dead.start("t1")
	started.add("t1")
	started.add("t3") // run by another page
	started.add("t4")
	got := dead.partial(0, nil, meta)
	if got.passed != 0 || got.failed != 0 || got.notRun != nil {
		t.Errorf("page partial = %+v, want an empty tally and no not run ids", got)
	}
	if notRun := started.notRun(ids, meta); !reflect.DeepEqual(notRun, []string{"b"}) {
		t.Errorf("not run = %v, want [b]", notRun)
	}
	// A skipped test never starts, and is not missing.
	skipped := meta.TestByID["b"]
	skipped.Skip = true
	meta.TestByID["b"] = skipped
	if notRun := started.notRun(ids, meta); notRun != nil {
		t.Errorf("not run = %v, want none once b is skipped", notRun)
	}
}
