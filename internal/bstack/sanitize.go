package bstack

import (
	"github.com/lightwebinc/bcommon/sanitize"
	"github.com/lightwebinc/bcommon/termsafe"
)

// SanitizeText filters untrusted remote marketplace text (handles, offer descriptions,
// want questions, peer labels) using Lightweb's pinned Unicode 15.1 bcommon/sanitize.Filter
// to strip bidi spoofing, zero-width characters, ANSI escapes, and invalid UTF-8.
func SanitizeText(s string) string {
	return sanitize.Filter(s)
}

// SanitizeTerminal applies bcommon/sanitize.Filter followed by bcommon/termsafe.Text
// for safe terminal rendering of untrusted remote strings.
func SanitizeTerminal(s string) string {
	return termsafe.Text(sanitize.Filter(s))
}
