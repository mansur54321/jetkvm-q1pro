package main

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestTailRingBufferBoundsAndConcurrency(t *testing.T) {
	r := newTailRingBuffer(16)
	_, _ = r.Write([]byte("0123456789"))
	if got := string(r.Bytes()); got != "0123456789" {
		t.Fatalf("got %q, want 0123456789", got)
	}
	_, _ = r.Write([]byte("abcdefghij"))
	if got := string(r.Bytes()); got != "456789abcdefghij" {
		t.Fatalf("after wrap got %q, want 456789abcdefghij", got)
	}
	_, _ = r.Write([]byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"))
	if got := string(r.Bytes()); got != "KLMNOPQRSTUVWXYZ" {
		t.Fatalf("after oversized write got %q, want KLMNOPQRSTUVWXYZ", got)
	}

	// Verify race safety under concurrent stdout/stderr writes.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			chunk := bytes.Repeat([]byte("x"), 7)
			for range 100 {
				_, _ = r.Write(chunk)
			}
		}()
	}
	wg.Wait()
	if len(r.Bytes()) != 16 {
		t.Fatalf("len = %d, want 16", len(r.Bytes()))
	}
}

func TestEnsureSymlinkAndPruneOldErrorDumps(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "jetkvm-20261129-100001.log")
	if err := os.WriteFile(target, []byte("panic"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "last-crash.log")
	if err := ensureSymlink(target, link); err != nil {
		t.Fatal(err)
	}
	if !isSymlinkTo(target, link) {
		t.Fatal("isSymlinkTo returned false for valid symlink")
	}

	names := []string{
		"jetkvm-20261129-100001.log",
		"jetkvm-20261129-100002.log",
		"jetkvm-20261129-100003.log",
		"jetkvm-20261129-100004.log",
		"jetkvm-20261129-100005.log",
		"jetkvm-20261129-100006.log",
		"jetkvm-20261129-100007.log",
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("log"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	pruneOldErrorDumps(dir, 5, "jetkvm-20261129-100001.log")
	// Protected freshly-written dump must survive even when RTC rolled back and
	// sorted it lexicographically before older dumps.
	if _, err := os.Stat(filepath.Join(dir, "jetkvm-20261129-100001.log")); err != nil {
		t.Fatalf("expected protected dump to survive RTC rollback pruning: %v", err)
	}
	for _, old := range names[1:3] {
		if _, err := os.Stat(filepath.Join(dir, old)); !os.IsNotExist(err) {
			t.Fatalf("expected old dump %s to be pruned", old)
		}
	}
	for _, kept := range names[3:] {
		if _, err := os.Stat(filepath.Join(dir, kept)); err != nil {
			t.Fatalf("expected recent dump %s to be kept: %v", kept, err)
		}
	}
}
