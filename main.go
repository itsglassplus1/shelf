// Command shelf is a minimal, read-only comic/manga server that speaks the
// subset of Komga's REST API used by the Mihon/Tachiyomi Komga extension, so
// Mihon and Suwayomi can read a local collection through that extension.
// See README.md for setup; the detailed behavior is documented in the code.
//
// Configuration (environment variables):
//
//	SHELF_CATEGORIES    category folders relative to /library,    (required)
//	                    separated by ":", e.g. "comics/marvel:manga"
//	SHELF_CACHE_MAX_MB  soft size cap of cache/, in MB            (default 2048)
//	SHELF_LISTEN        listen address                            (default :25600)
//	SHELF_AUTH          "off" to serve without a login            (default on)
//	SHELF_IGNORE_CHAPTER_METADATA
//	                    categories, or folders holding categories, whose
//	                    chapters' own metadata is ignored, separated by ":"
//	                    (see Series.IgnoreChapterMeta)                (default none)
//
// The container mounts the library at /library (never written to) and a
// writable folder at /data, which holds:
//
//	credentials             login (see auth.go)
//	cache/                  solid RAR chapters unpacked on first read
//	chapters.json           chapter metadata already read (see infocache.go)
//	series/<series name>/   cover and ComicInfo.xml copies
//
// By default every request needs the username and password from
// /data/credentials, created with a random password on first start; edit
// the file to change them. /healthz stays open. With SHELF_AUTH=off anyone
// who can reach the port can read the library: only for setups where
// nothing else can reach it, such as Suwayomi in the same pod.
//
// Every directory directly inside a category is a series; series folder names
// must be unique across categories (IDs derive from them). Inside a series,
// every .cbz/.zip/.cbr/.rar/.cbt/.tar/.epub file and every sub-directory of
// images is a chapter (EPUBs: see epub.go). Series and pages use natural
// order ("Chapter 2" < "Chapter 10"); chapter numbers are recognized like
// Mihon's (see chapternum.go). Metadata comes from ComicInfo.xml files (see
// comicinfo.go).
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type config struct {
	root        string
	dataDir     string
	categories  []string
	ignoreMeta  []string // SHELF_IGNORE_CHAPTER_METADATA entries
	listen      string
	cacheDir    string // <data>/cache
	seriesDir   string // <data>/series
	infoFile    string // <data>/chapters.json; "" = not saved
	credentials string // <data>/credentials; "" = no login (SHELF_AUTH=off)
	cacheMax    int64  // bytes
}

// Where the container mounts the library and shelf's own files.
const (
	libraryRoot = "/library"
	dataDir     = "/data"
)

// maxCacheMB keeps the cache cap in bytes within an int64 (8 EiB).
const maxCacheMB = math.MaxInt64 >> 20

// loadConfig reads the configuration from the environment variables getenv
// returns (os.Getenv; a map in tests).
func loadConfig(getenv func(string) string) (config, error) {
	envOr := func(key, def string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return def
	}

	cfg := config{
		root:        libraryRoot,
		dataDir:     dataDir,
		listen:      envOr("SHELF_LISTEN", ":25600"),
		cacheDir:    filepath.Join(dataDir, "cache"),
		seriesDir:   filepath.Join(dataDir, "series"),
		infoFile:    filepath.Join(dataDir, "chapters.json"),
		credentials: filepath.Join(dataDir, credentialsName),
	}
	mb, err := strconv.ParseInt(envOr("SHELF_CACHE_MAX_MB", "2048"), 10, 64)
	if err != nil || mb <= 0 || mb > maxCacheMB {
		return config{}, fmt.Errorf("SHELF_CACHE_MAX_MB must be a number of MB from 1 to %d, got %q", maxCacheMB, getenv("SHELF_CACHE_MAX_MB"))
	}
	cfg.cacheMax = mb << 20
	cfg.categories = splitFolders(getenv("SHELF_CATEGORIES"))
	if len(cfg.categories) == 0 {
		return config{}, errors.New("SHELF_CATEGORIES is empty; set it to e.g. \"comics/marvel:manga\"")
	}
	for _, e := range splitFolders(getenv("SHELF_IGNORE_CHAPTER_METADATA")) {
		matched := false
		for _, c := range cfg.categories {
			matched = matched || coversCategory(e, c)
		}
		if !matched {
			// A typo would otherwise silently ignore nothing.
			return config{}, fmt.Errorf("SHELF_IGNORE_CHAPTER_METADATA: %q is no category in SHELF_CATEGORIES nor a folder holding one", e)
		}
		cfg.ignoreMeta = append(cfg.ignoreMeta, e)
	}
	switch v := strings.ToLower(envOr("SHELF_AUTH", "on")); v {
	case "on":
	case "off":
		cfg.credentials = ""
	default:
		return config{}, fmt.Errorf("SHELF_AUTH must be \"on\" or \"off\", got %q", v)
	}
	return cfg, nil
}

// splitFolders splits a ":"-separated list of folders relative to /library,
// trimming spaces and slashes and dropping empty entries.
func splitFolders(v string) []string {
	var out []string
	for _, e := range strings.Split(v, ":") {
		if e = strings.Trim(strings.TrimSpace(e), "/"); e != "" {
			out = append(out, e)
		}
	}
	return out
}

// coversCategory reports whether entry is category cat or a folder holding
// it, by whole path parts: "comics" covers "comics/dc", not "comics-old".
func coversCategory(entry, cat string) bool {
	return cat == entry || strings.HasPrefix(cat, entry+"/")
}

// chapterMetaIgnored reports whether SHELF_IGNORE_CHAPTER_METADATA covers cat.
func (cfg config) chapterMetaIgnored(cat string) bool {
	for _, e := range cfg.ignoreMeta {
		if coversCategory(e, cat) {
			return true
		}
	}
	return false
}

func main() {
	log.SetFlags(0) // journald adds timestamps
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		log.Fatalf("ERROR: %v", err)
	}
	checkDataDir(cfg.dataDir)

	var auth *authenticator
	if cfg.credentials != "" {
		var err error
		if auth, err = newAuthenticator(cfg.credentials); err != nil {
			log.Fatalf("ERROR: login not usable, not starting: %v", err)
		}
	}

	cat := newCatalog(cfg)
	if err := cat.refresh(); err != nil {
		log.Fatalf("ERROR: initial scan failed, not starting:\n%v", err)
	}
	// Saved now: the first scan of a new library can read many chapters
	// (see Series.loadMeta), which a restart before warmInfos is done
	// shouldn't lose.
	cat.infos.save()
	idx := cat.current()
	books := 0
	for _, s := range idx.series {
		books += len(s.Books)
	}
	log.Printf("shelf: %d categories, %d series, %d chapters; listening on %s",
		len(idx.libs), len(idx.series), books, cfg.listen)
	if auth != nil {
		log.Printf("shelf: login required (user %q, from %s)", auth.user, cfg.credentials)
	} else {
		log.Printf("WARN: shelf: SHELF_AUTH=off: anyone who can reach %s can read the library", cfg.listen)
	}
	cat.logUnusedSeriesFolders()
	go func() {
		cat.warmInfos()
		cat.logChapterMetaUse()
	}()

	srv := &http.Server{
		Addr:              cfg.listen,
		Handler:           newServer(cat, auth),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	stop, unnotify := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer unnotify()
	go func() {
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	<-stop.Done()
	shutdown(srv, cat)
}

// shutdownGrace is how long requests in progress get to finish on a stop.
// Podman and Docker kill the container 10 s after asking it to stop.
const shutdownGrace = 5 * time.Second

// shutdown stops serving, lets requests in progress finish for up to
// shutdownGrace, and saves the chapter metadata read since the last save,
// so a stop (podman stop, systemctl stop) is a clean exit with status 0.
func shutdown(srv *http.Server, cat *Catalog) {
	log.Printf("shelf: stopping")
	ctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("WARN: requests still running after %s were cut off", shutdownGrace)
	}
	cat.infos.save()
}

// checkDataDir logs how to fix a data folder shelf can't write to, e.g. a
// bind-mounted folder owned by another user than the one shelf runs as
// (uid 1000 in the container image). What then fails (the login, solid RAR
// chapters, covers) is reported where it fails.
func checkDataDir(dir string) {
	err := os.MkdirAll(dir, 0o755)
	if err == nil {
		var f *os.File
		if f, err = os.CreateTemp(dir, ".write-test-"); err == nil {
			f.Close()
			os.Remove(f.Name())
			return
		}
	}
	log.Printf("ERROR: data folder %s is not writable by uid %d: %v\n"+
		"    give it to that user (chown -R %d:%d) or run shelf as its owner",
		dir, os.Getuid(), err, os.Getuid(), os.Getgid())
}
