package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Opening one archive doesn't hold up pages of others: a FIFO named like a
// chapter blocks its open until something writes to it.
func TestZipCacheOpenDoesNotBlockOthers(t *testing.T) {
	dir := t.TempDir()
	slow := filepath.Join(dir, "slow.cbz")
	if err := syscall.Mkfifo(slow, 0o600); err != nil {
		t.Skip("no FIFOs here:", err)
	}
	fast := filepath.Join(dir, "fast.cbz")
	writeZip(t, fast, "a.png", "x")
	var zc zipCache

	opened := make(chan error, 1)
	go func() {
		_, _, err := zc.acquire(&Book{ID: "SLOW", Path: slow})
		opened <- err
	}()
	time.Sleep(50 * time.Millisecond) // the slow open is under way

	done := make(chan error, 1)
	go func() {
		_, release, err := zc.acquire(&Book{ID: "FAST", Path: fast})
		if err == nil {
			release()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(2 * time.Second):
		t.Error("another archive waited for a slow open")
	}

	// Let the slow open finish (it fails: a FIFO isn't a zip).
	w, err := os.OpenFile(slow, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	if err := <-opened; err == nil {
		t.Error("a FIFO opened as a zip")
	}
}
