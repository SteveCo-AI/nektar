package main

import (
	"os"
	"testing"
)

func TestParseServeFlagsPropagatesListenAndPublicURL(t *testing.T) {
	t.Setenv("NEKTAR_HTTP_LISTEN", "")
	t.Setenv("NEKTAR_LISTEN", "")
	t.Setenv("NEKTAR_PUBLIC_URL", "")

	opts, err := parseServeFlags([]string{"-listen", "127.0.0.1:18501", "-public-url", "http://127.0.0.1:18501"})
	if err != nil {
		t.Fatalf("parseServeFlags: %v", err)
	}
	if opts.addr != "127.0.0.1:18501" || opts.publicURL != "http://127.0.0.1:18501" {
		t.Fatalf("unexpected opts: %+v", opts)
	}
	if got := os.Getenv("NEKTAR_HTTP_LISTEN"); got != "127.0.0.1:18501" {
		t.Fatalf("expected NEKTAR_HTTP_LISTEN=127.0.0.1:18501, got %q", got)
	}
	if got := os.Getenv("NEKTAR_LISTEN"); got != "" {
		t.Fatalf("expected NEKTAR_LISTEN untouched (termsroute boundary), got %q", got)
	}
	if got := os.Getenv("NEKTAR_PUBLIC_URL"); got != "http://127.0.0.1:18501" {
		t.Fatalf("expected NEKTAR_PUBLIC_URL=http://127.0.0.1:18501, got %q", got)
	}
}
