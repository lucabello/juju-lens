package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lucabello/juju-lens/internal/synth"
)

// Synthesizing and indexing a recording takes seconds under -race, and many
// tests start from the same one. A recording is built once per test binary,
// into a directory of its own that no test touches, and each test gets a
// copy: the tests mutate theirs (exports, index rebuilds, manifest edits).
var fixtures = struct {
	mu   sync.Mutex
	root string
	byID map[string]*fixture
}{byID: map[string]*fixture{}}

type fixture struct {
	once sync.Once
	dir  string
	err  error
}

// copyOfFixture builds the recording named key with build the first time any
// test asks for it, and copies it to dst, which must not exist yet.
func copyOfFixture(t *testing.T, dst, key string, build func(dir string) error) {
	t.Helper()
	fixtures.mu.Lock()
	if fixtures.root == "" {
		root, err := os.MkdirTemp("", "juju-lens-fixtures-")
		if err != nil {
			fixtures.mu.Unlock()
			t.Fatal(err)
		}
		fixtures.root = root
	}
	f := fixtures.byID[key]
	if f == nil {
		f = &fixture{dir: filepath.Join(fixtures.root, fmt.Sprint(len(fixtures.byID)))}
		fixtures.byID[key] = f
	}
	fixtures.mu.Unlock()

	f.once.Do(func() { f.err = build(f.dir) })
	if f.err != nil {
		t.Fatalf("building the %s recording: %v", key, f.err)
	}
	if err := os.CopyFS(dst, os.DirFS(f.dir)); err != nil {
		t.Fatal(err)
	}
}

// removeFixtures deletes the shared recordings once the tests are done.
func removeFixtures() {
	if fixtures.root != "" {
		_ = os.RemoveAll(fixtures.root)
	}
}

// synthRecording is a synthetic recording of the scenario, indexed, as
// `juju-lens synth` leaves it, in a directory of the test's own. start is
// synth's --start, empty for the scenario's default.
func synthRecording(t *testing.T, sc synth.Scenario, start string) string {
	t.Helper()
	dir := t.TempDir()
	synthRecordingAt(t, dir, sc, start)
	return dir
}

// synthRecordingAt is synthRecording into dst, which must not exist yet, for
// a test that cares what the directory is called.
func synthRecordingAt(t *testing.T, dst string, sc synth.Scenario, start string) {
	t.Helper()
	copyOfFixture(t, dst, "synth/"+string(sc)+"/"+start, func(dir string) error {
		return runSynth(context.Background(), sc, synthFlags{output: dir, model: "default", startTime: start})
	})
}
