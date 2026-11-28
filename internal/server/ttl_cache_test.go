package server

import (
	"testing"
	"time"
)

func TestTTLCacheGetSetExpireAndBound(t *testing.T) {
	c := newTTLCache[string, int](2)
	if _, ok := c.Get("missing"); ok {
		t.Fatal("expected miss on empty cache")
	}

	c.Set("a", 1, 50*time.Millisecond)
	c.Set("b", 2, 50*time.Millisecond)
	if v, ok := c.Get("a"); !ok || v != 1 {
		t.Fatalf("expected hit a=1, got %d (ok=%v)", v, ok)
	}

	// Exceeding maxSize evicts cleanly when nothing has expired yet.
	c.Set("c", 3, 50*time.Millisecond)
	if v, ok := c.Get("c"); !ok || v != 3 {
		t.Fatalf("expected hit c=3, got %d (ok=%v)", v, ok)
	}

	// Expired entry returns miss.
	c.Set("short", 99, 10*time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	if _, ok := c.Get("short"); ok {
		t.Fatal("expected expired entry to miss")
	}
}
