package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A rescan that fails (a category gone: say, a drive unmounted) keeps the
// previous library, logs once, retries on every check, and recovers when the
// problem is fixed.
func TestRescanFailureKeepsLibrary(t *testing.T) {
	cat, _ := testLibrary(t)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	before := cat.current()

	manga := filepath.Join(cat.cfg.root, "manga")
	if err := os.Rename(manga, manga+".away"); err != nil {
		t.Fatal(err)
	}
	cat.checkForChanges()
	cat.checkForChanges() // retried, not logged again
	if cat.current() != before {
		t.Error("failed rescan replaced the library")
	}
	if n := strings.Count(logs.String(), "rescan failed"); n != 1 || !strings.Contains(logs.String(), "category does not exist") {
		t.Errorf("log: %q; want one rescan failure naming the category", logs.String())
	}

	// Fixed, and a new series added meanwhile: picked up, recovery logged.
	if err := os.Rename(manga+".away", manga); err != nil {
		t.Fatal(err)
	}
	writeZip(t, filepath.Join(cat.cfg.root, "comics", "New", "c1.cbz"), "p.png", "x")
	touchLater(t, filepath.Join(cat.cfg.root, "comics"))
	cat.checkForChanges()
	if cat.current() == before || cat.lastError != "" || !strings.Contains(logs.String(), "problem resolved") {
		t.Errorf("not recovered: lastError %q, log %q", cat.lastError, logs.String())
	}
	if seriesNamed(cat, "New") == nil {
		t.Error("series added while the rescan was failing not picked up")
	}
}

// A series name collision skips only the newcomer: the rest of the library
// is updated.
func TestRescanCollisionSkipsOnlyThatSeries(t *testing.T) {
	cat, _ := testLibrary(t)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	other := seriesNamed(cat, "Other") // in manga

	// "Other" now also in comics, which comes first; and a new series.
	dup := filepath.Join(cat.cfg.root, "comics", "Other")
	writeZip(t, filepath.Join(dup, "c1.cbz"), "p.png", "x")
	writeZip(t, filepath.Join(cat.cfg.root, "comics", "New", "c1.cbz"), "p.png", "x")
	touchLater(t, filepath.Join(cat.cfg.root, "comics"))
	cat.checkForChanges()
	cat.checkForChanges() // retried, not logged again
	if got := seriesNamed(cat, "Other"); got != other {
		t.Errorf("Other: %+v, want the series already in the library (%s)", got, other.Dir)
	}
	if seriesNamed(cat, "New") == nil {
		t.Error("new series not picked up beside the collision")
	}
	if n := strings.Count(logs.String(), "collision"); n != 1 || !strings.Contains(logs.String(), "skipping\n    "+dup) {
		t.Errorf("log: %q; want the collision once, skipping %s", logs.String(), dup)
	}

	os.RemoveAll(dup)
	touchLater(t, filepath.Join(cat.cfg.root, "comics"))
	cat.checkForChanges()
	if cat.lastError != "" || !strings.Contains(logs.String(), "problem resolved") {
		t.Errorf("not resolved: lastError %q, log %q", cat.lastError, logs.String())
	}
}

// A series folder that can't be read keeps its previous version, or is
// skipped if new; it is retried on every check and picked up once readable,
// though fixing it changes no mtime watched.
func TestRescanUnreadableSeries(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads any folder")
	}
	cat, _ := testLibrary(t)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	zipSeries := seriesNamed(cat, "Zip Series")

	locked := []string{zipSeries.Dir, filepath.Join(cat.cfg.root, "comics", "Locked")}
	writeZip(t, filepath.Join(locked[1], "c1.cbz"), "p.png", "x")
	writeZip(t, filepath.Join(cat.cfg.root, "comics", "New", "c1.cbz"), "p.png", "x")
	for _, d := range locked {
		touchLater(t, d) // changed, so rescanned
		if err := os.Chmod(d, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(d, 0o755) })
	}
	touchLater(t, filepath.Join(cat.cfg.root, "comics"))
	cat.checkForChanges()
	cat.checkForChanges()
	if got := seriesNamed(cat, "Zip Series"); got != zipSeries {
		t.Error("unreadable series not kept as it was")
	}
	if seriesNamed(cat, "Locked") != nil || seriesNamed(cat, "New") == nil {
		t.Error("want the unreadable new series skipped and the readable one added")
	}
	if l := logs.String(); strings.Count(l, "could not be used") != 1 ||
		!strings.Contains(l, `series "Zip Series" kept as it was`) || !strings.Contains(l, `skipping series "Locked"`) {
		t.Errorf("log: %q; want both series named, once", l)
	}

	for _, d := range locked {
		os.Chmod(d, 0o755)
	}
	cat.checkForChanges()
	if seriesNamed(cat, "Locked") == nil || seriesNamed(cat, "Zip Series") == zipSeries || cat.lastError != "" {
		t.Errorf("not picked up once readable; lastError %q", cat.lastError)
	}
}

func seriesNamed(cat *Catalog, name string) *Series {
	for _, s := range cat.current().series {
		if s.Name == name {
			return s
		}
	}
	return nil
}

// touchLater moves a folder's mtime forward, so a change is seen even on
// file systems with coarse timestamps.
func touchLater(t *testing.T, p string) {
	t.Helper()
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
}
