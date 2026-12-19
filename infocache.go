package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Chapter metadata is needed for every chapter of a series before its chapter
// list can be sent, and reading it can be slow (see comicinfo.go), longer than
// clients wait. So it is kept in memory and in <data>/chapters.json, read
// again only for chapters whose file changed, and what is missing at startup
// is read in the background (see warmInfos).

// infoVersion is saved in chapters.json. Raise it when the same file would
// give a different chapterMeta (parsing, or the struct's fields), so
// metadata saved by an older shelf is read again.
const infoVersion = 1

// infoSaveInterval is how often chapters.json is saved during warmInfos, so
// that a restart doesn't lose all of a long run. Each save writes the whole
// file (14 MB for 50,000 chapters), so more often would mean gigabytes an
// hour written to an SD card during a first start.
const infoSaveInterval = time.Minute

// infoSaveDelay is how long saveSoon waits before saving, so the chapters
// read during a library update (a chapter list per series, in a row) are
// saved together. A variable for tests.
var infoSaveDelay = 5 * time.Second

type cachedInfo struct {
	ModTime time.Time    `json:"modTime"`
	Size    int64        `json:"size"`
	Info    *chapterMeta `json:"info"` // nil: chapter has no (readable) ComicInfo
	failed  bool         // reading failed: not saved, so tried again after a restart
}

// chapterMeta is what is kept of a chapter's ComicInfo (or EPUB metadata):
// what its chapter list entry shows. The series fields Mihon and Suwayomi
// write into every chapter (summary, genres and so on) are not kept: they
// were most of chapters.json and of the memory it takes, and the series
// gets them from its own ComicInfo.xml or the copy (see Series.loadMeta).
// The JSON names are those of comicInfo's fields, so a chapters.json that
// still has them loads as is, and is saved without them.
type chapterMeta struct {
	Title       string      `json:",omitempty"`
	Number      string      `json:",omitempty"`
	Authors     []authorDTO `json:",omitempty"` // creators (not translators)
	Translators []string    `json:",omitempty"`
	ReleaseDate string      `json:",omitempty"` // YYYY-MM-DD or ""
}

func chapterMetaOf(ci *comicInfo) *chapterMeta {
	if ci == nil {
		return nil
	}
	return &chapterMeta{Title: ci.Title, Number: ci.Number, Authors: ci.Authors,
		Translators: ci.Translators, ReleaseDate: ci.ReleaseDate}
}

type infoCache struct {
	file string // <data>/chapters.json; "" = memory only

	mu         sync.Mutex
	m          map[string]*cachedInfo // by book ID; entries are never modified
	dirty      bool                   // m has entries the file doesn't
	saveQueued bool                   // saveSoon has a save waiting

	reading keyedMutex     // one read per chapter; others wanting it wait for the result
	saveMu  sync.Mutex     // one save at a time
	failing bool           // the last save failed (logged once); under saveMu
	pending sync.WaitGroup // saves started by saveSoon (tests wait for them)
}

// infoFile is the content of chapters.json.
type infoFile struct {
	Version  int                    `json:"version"`
	Chapters map[string]*cachedInfo `json:"chapters"`
}

// load reads the saved metadata. An unusable file only means reading the
// chapters again.
func (ic *infoCache) load() {
	if ic.file == "" {
		return
	}
	data, err := os.ReadFile(ic.file)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var saved infoFile
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil {
		log.Printf("WARN: ignoring unreadable chapter metadata file %s: %v", ic.file, err)
		return
	}
	if saved.Version != infoVersion {
		return
	}
	ic.mu.Lock()
	defer ic.mu.Unlock()
	for id, e := range saved.Chapters {
		if e != nil {
			ic.m[id] = e
		}
	}
}

// save writes the metadata to the file if there is anything new.
func (ic *infoCache) save() {
	if ic.file == "" {
		return
	}
	ic.saveMu.Lock()
	defer ic.saveMu.Unlock()

	ic.mu.Lock()
	if !ic.dirty {
		ic.mu.Unlock()
		return
	}
	ic.dirty = false
	out := infoFile{Version: infoVersion, Chapters: make(map[string]*cachedInfo, len(ic.m))}
	for id, e := range ic.m {
		if !e.failed {
			out.Chapters[id] = e
		}
	}
	ic.mu.Unlock()

	data, err := json.Marshal(out)
	if err == nil {
		err = writeAtomic(filepath.Dir(ic.file), filepath.Base(ic.file), bytes.NewReader(data))
	}
	if err != nil {
		// Still to save: tried again with the next chapter list, the next
		// background save, and on stopping.
		ic.mu.Lock()
		ic.dirty = true
		ic.mu.Unlock()
		if !ic.failing { // the error names a new temporary file every time
			log.Printf("WARN: could not save chapter metadata (retried, not logged again until it works): %v", err)
			ic.failing = true
		}
		return
	}
	if ic.failing {
		log.Printf("chapter metadata saved again")
		ic.failing = false
	}
}

// saveSoon saves in the background after infoSaveDelay, unless a save is
// already waiting, so a request never waits for one: saving 50,000
// chapters takes a tenth of a second on a desktop CPU, several times that
// on a small board.
func (ic *infoCache) saveSoon() {
	if ic.file == "" {
		return
	}
	ic.mu.Lock()
	defer ic.mu.Unlock()
	if !ic.dirty || ic.saveQueued {
		return
	}
	ic.saveQueued = true
	ic.pending.Add(1)
	delay := infoSaveDelay
	go func() {
		defer ic.pending.Done()
		time.Sleep(delay)
		ic.mu.Lock()
		ic.saveQueued = false
		ic.mu.Unlock()
		ic.save()
	}()
}

// get returns b's metadata if it was read from the file with this mtime and
// size, else nil.
func (ic *infoCache) get(b *Book, mod time.Time, size int64) *cachedInfo {
	ic.mu.Lock()
	defer ic.mu.Unlock()
	if e := ic.m[b.ID]; e != nil && e.ModTime.Equal(mod) && e.Size == size {
		return e
	}
	return nil
}

// infoStamp returns the mtime and size of the file b's metadata comes from;
// zero if there is none.
func infoStamp(b *Book) (mod time.Time, size int64) {
	if fi, err := os.Stat(comicInfoSource(b)); err == nil {
		mod, size = fi.ModTime(), fi.Size()
	}
	return mod, size
}

// chapterInfo returns what is kept of a chapter's ComicInfo (or nil if it
// has none), re-reading it only when its source file changed. If it is
// already being read, it waits for that.
func (c *Catalog) chapterInfo(b *Book) *chapterMeta {
	mod, size := infoStamp(b)
	if e := c.infos.get(b, mod, size); e != nil {
		return e.Info
	}
	defer c.infos.reading.lock(b.ID)()
	mod, size = infoStamp(b) // it may have changed while waiting
	if e := c.infos.get(b, mod, size); e != nil {
		return e.Info
	}

	e := &cachedInfo{ModTime: mod, Size: size}
	if !mod.IsZero() {
		info, err := readBookComicInfo(b)
		if err != nil {
			log.Printf("WARN: ignoring unreadable ComicInfo in %s: %v", b.Path, err)
			e.failed = true
		} else {
			e.Info = chapterMetaOf(info)
		}
	}
	c.infos.mu.Lock()
	c.infos.m[b.ID] = e
	c.infos.dirty = c.infos.dirty || !e.failed
	c.infos.mu.Unlock()
	return e.Info
}

// pruneInfos forgets the metadata of chapters no longer in the library. The
// cache has no size cap otherwise: it holds at most one small entry per
// chapter, and a library update reads every chapter, so a cap smaller than
// the library would make each update read every archive again.
func (c *Catalog) pruneInfos(books map[string]*Book) {
	c.infos.mu.Lock()
	defer c.infos.mu.Unlock()
	for id := range c.infos.m {
		if books[id] == nil {
			delete(c.infos.m, id)
		}
	}
}

// warmInfos reads the metadata of every chapter that has none cached, so
// opening a series doesn't have to. It reads one chapter at a time, and none
// while a client waits for a chapter list, to leave the disk to the client.
func (c *Catalog) warmInfos() {
	var missing []*Book
	for _, s := range c.current().series {
		if s.IgnoreChapterMeta {
			continue
		}
		for _, b := range s.Books {
			if mod, size := infoStamp(b); c.infos.get(b, mod, size) == nil {
				missing = append(missing, b)
			}
		}
	}
	if len(missing) == 0 {
		c.infos.save() // what the scan read, e.g. a new series' chapters
		return
	}
	log.Printf("metadata: reading %d new or changed chapters in the background", len(missing))
	start, saved := time.Now(), time.Now()
	for _, b := range missing {
		for c.listing.Load() > 0 {
			time.Sleep(100 * time.Millisecond)
		}
		c.chapterInfo(b)
		if time.Since(saved) > infoSaveInterval {
			c.infos.save()
			saved = time.Now()
		}
	}
	c.infos.save()
	log.Printf("metadata: done in %s", time.Since(start).Round(time.Second))
}
