package policy

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"regexp"
	"strings"
	"sync"

	"github.com/tyler-smith/go-bip39"
	"github.com/zricethezav/gitleaks/v8/detect"
)

// ScrubVerdict classifies whether a candidate fragment may cross from private working memory
// into a sellable market-* shard. Fail-closed: any unabstractable secret yields ScrubBlocked.
type ScrubVerdict string

const (
	ScrubClean            ScrubVerdict = "clean"
	ScrubRedacted         ScrubVerdict = "redacted"
	ScrubBlocked          ScrubVerdict = "blocked"
	ScrubDroppedLowSignal ScrubVerdict = "dropped_low_signal"
)

// ScrubResult is the deterministic output of the fail-closed PII & Secret Gate.
// Note: secret plaintext is NEVER echoed into Reason or Rules so quarantine logs stay secret-free.
type ScrubResult struct {
	Verdict        ScrubVerdict `json:"verdict"`
	SanitizedText  string       `json:"sanitizedText,omitempty"`
	BlockedRules   []string     `json:"blockedRules,omitempty"`
	Redactions     []string     `json:"redactions,omitempty"`
	ContentHashHex string       `json:"contentHashHex"`
	Reason         string       `json:"reason,omitempty"`
}

var (
	glOnce sync.Once
	glDet  *detect.Detector
	glErr  error

	bip39WordSetOnce sync.Once
	bip39WordSet     map[string]struct{}
)

func getBIP39WordSet() map[string]struct{} {
	bip39WordSetOnce.Do(func() {
		wl := bip39.GetWordList()
		m := make(map[string]struct{}, len(wl))
		for _, w := range wl {
			m[w] = struct{}{}
		}
		bip39WordSet = m
	})
	return bip39WordSet
}

func getGitleaksDetector() (*detect.Detector, error) {
	glOnce.Do(func() {
		d, err := detect.NewDetectorDefaultConfig()
		if err != nil {
			glErr = err
			return
		}
		// Never let untrusted fragment text bypass scanning via `# gitleaks:allow` comments!
		d.IgnoreGitleaksAllow = true
		glDet = d
	})
	return glDet, glErr
}

type hardSecretRule struct {
	id string
	re *regexp.Regexp
}

var hardSecretRules = []hardSecretRule{
	{id: "bitcoin-wif", re: regexp.MustCompile(`\b[5KL9c][1-9A-HJ-NP-Za-km-z]{50,51}\b`)},
	{id: "bitcoin-xprv", re: regexp.MustCompile(`\b(?:xprv|yprv|zprv|tprv)[1-9A-HJ-NP-Za-km-z]{70,115}\b`)},
	{id: "nostr-nsec", re: regexp.MustCompile(`\bnsec1[02-9ac-hj-np-z]{58}\b`)},
	{id: "pem-private-key", re: regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)},
	{id: "openai-api-key", re: regexp.MustCompile(`\bsk-(?:proj-|live-|test-)?[A-Za-z0-9_-]{20,}\b`)},
	{id: "anthropic-api-key", re: regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}\b`)},
	{id: "github-token", re: regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b|\bgithub_pat_[A-Za-z0-9_]{22,}\b`)},
	{id: "aws-access-key", re: regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{id: "nektar-proxy-cred", re: regexp.MustCompile(`\bnkt:[^\s:]{4,}:[^\s]{6,}\b`)},
	{id: "jwt-token", re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`)},
	{id: "bearer-secret", re: regexp.MustCompile(`(?i)\bauthorization\s*[:=]\s*bearer\s+[A-Za-z0-9._~+/=-]{16,}`)},
	{id: "db-uri-password", re: regexp.MustCompile(`(?i)\b(?:postgres(?:ql)?|mysql|mongodb(?:\+srv)?|redis|amqp)://[^/\s:@]{1,64}:[^/\s@]{4,128}@`)},
	{id: "hex-private-key-assign", re: regexp.MustCompile(`(?i)\b(?:priv(?:ate)?[_-]?key|wif|secret[_-]?key|api[_-]?key|access[_-]?token|master[_-]?key|mnemonic|seed[_-]?phrase)["']?\s*[:=]\s*["']?[0-9a-fA-F]{32,}["']?`)},
}

var secretAssignRe = regexp.MustCompile(`(?i)\b(?:secret|token|apikey|api_key|password|passwd|pwd|private_key|privkey|auth_token|client_secret)["']?\s*[:=]\s*["']?([A-Za-z0-9+/=._-]{16,128})["']?`)

var (
	publicNektarTokenRe = regexp.MustCompile(`\bnektar(?:r|x|dr|rep|fault|counter)[12]\.[A-Za-z0-9_-]{16,}\b`)
	standaloneHexRe     = regexp.MustCompile(`\b(?:0x)?[0-9a-fA-F]{64,66}\b`)
	secretContextWordRe = regexp.MustCompile(`(?i)(?:priv|secret|wif|seed|mnemonic|key|token|pass|auth)["']?\s*[:=]?\s*["']?$`)
)

type piiRule struct {
	id          string
	re          *regexp.Regexp
	replacement string
}

var piiScrubRules = []piiRule{
	{id: "email", re: regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}\b`), replacement: "<redacted-email>"},
	{id: "ssn", re: regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`), replacement: "<redacted-ssn>"},
	{id: "iban", re: regexp.MustCompile(`\b[A-Z]{2}\d{2}[A-Z0-9]{11,30}\b`), replacement: "<redacted-iban>"},
	{id: "win-user-path", re: regexp.MustCompile(`(?i)[A-Z]:\\Users\\[^\\\s"'` + "`" + `]+(?:\\[^\s"'` + "`" + `]+)*`), replacement: "<local-path>"},
	{id: "unix-home-path", re: regexp.MustCompile(`(?:/Users/|/home/)[^\s"'` + "`" + `]+`), replacement: "<local-path>"},
	{id: "rfc1918-ip", re: regexp.MustCompile(`\b(?:10\.\d{1,3}\.\d{1,3}\.\d{1,3}|192\.168\.\d{1,3}\.\d{1,3}|172\.(?:1[6-9]|2\d|3[0-1])\.\d{1,3}\.\d{1,3})\b`), replacement: "<private-ip>"},
	{id: "internal-host", re: regexp.MustCompile(`\b[a-zA-Z0-9][a-zA-Z0-9.-]*\.(?:internal|corp|local|lan|home\.arpa)\b`), replacement: "<internal-host>"},
	{id: "git-ssh-remote", re: regexp.MustCompile(`\bgit@[A-Za-z0-9._-]+:[A-Za-z0-9._/-]+(?:\.git)?\b`), replacement: "<git-remote>"},
}

var ephemeralChatterRe = regexp.MustCompile(`(?i)^(?:(?:ran tests?|failed on line \d+|fixed typo|retry(?:ing)?|ok|done|wip|checkpoint|todo|testing)[\s.!?:,-]*)+$`)

// Scrub executes the fail-closed secret & PII gate.
func Scrub(text string) ScrubResult {
	sum := sha256.Sum256([]byte(text))
	hashHex := hex.EncodeToString(sum[:])

	trimmed := strings.TrimSpace(text)
	if len(trimmed) < 12 || ephemeralChatterRe.MatchString(trimmed) {
		return ScrubResult{
			Verdict:        ScrubDroppedLowSignal,
			ContentHashHex: hashHex,
			Reason:         "fragment too short or ephemeral session chatter",
		}
	}

	var blocked []string
	seenBlock := make(map[string]bool)
	addBlock := func(ruleID string) {
		if !seenBlock[ruleID] {
			seenBlock[ruleID] = true
			blocked = append(blocked, ruleID)
		}
	}

	for _, r := range hardSecretRules {
		if r.re.MatchString(text) {
			addBlock(r.id)
		}
	}
	if hasBIP39SeedRun(text) {
		addBlock("bip39-mnemonic")
	}
	for _, m := range secretAssignRe.FindAllStringSubmatch(text, -1) {
		if len(m) >= 2 && shannonEntropy(m[1]) >= 4.2 && !isPlaceholder(m[1]) {
			addBlock("high-entropy-secret")
		}
	}
	if det, err := getGitleaksDetector(); err == nil && det != nil {
		scanInput := maskSafePublicHex(text)
		for _, f := range det.DetectString(scanInput) {
			id := strings.TrimSpace(f.RuleID)
			if id == "" {
				id = "gitleaks-secret"
			}
			addBlock("gitleaks:" + id)
		}
	} else {
		addBlock("gitleaks-init-error")
	}

	if len(blocked) > 0 {
		return ScrubResult{
			Verdict:        ScrubBlocked,
			BlockedRules:   blocked,
			ContentHashHex: hashHex,
			Reason:         "blocked by fail-closed secret gate (" + strings.Join(blocked, ", ") + ")",
		}
	}

	sanitized := trimmed
	var redactions []string
	for _, r := range piiScrubRules {
		if r.re.MatchString(sanitized) {
			sanitized = r.re.ReplaceAllString(sanitized, r.replacement)
			redactions = append(redactions, r.id)
		}
	}

	origWords := countMeaningfulWords(trimmed)
	remWords := countMeaningfulWords(sanitized)
	if remWords < 3 || (origWords > 0 && remWords*2 < origWords) {
		return ScrubResult{
			Verdict:        ScrubDroppedLowSignal,
			Redactions:     redactions,
			ContentHashHex: hashHex,
			Reason:         "insufficient generalized signal remaining after PII/path redaction",
		}
	}

	verdict := ScrubClean
	if len(redactions) > 0 {
		verdict = ScrubRedacted
	}
	return ScrubResult{
		Verdict:        verdict,
		SanitizedText:  sanitized,
		Redactions:     redactions,
		ContentHashHex: hashHex,
	}
}

func maskSafePublicHex(text string) string {
	s := publicNektarTokenRe.ReplaceAllString(text, "<nektar-public-token>")
	locs := standaloneHexRe.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		prefixStart := max(start-32, 0)
		prefix := s[prefixStart:start]
		if secretContextWordRe.MatchString(prefix) {
			continue
		}
		b.WriteString(s[last:start])
		b.WriteString("<bsv-public-hex>")
		last = end
	}
	b.WriteString(s[last:])
	return b.String()
}

// hasBIP39SeedRun scans consecutive runs of official BIP-39 words (loaded from go-bip39's
// 2048-word dictionary) and fails closed on any valid BIP-39 mnemonic or >=12-word seed run.
func hasBIP39SeedRun(text string) bool {
	wl := getBIP39WordSet()
	var run []string
	checkRun := func() bool {
		if len(run) < 12 {
			return false
		}
		for _, n := range []int{24, 21, 18, 15, 12} {
			if len(run) < n {
				continue
			}
			for i := 0; i <= len(run)-n; i++ {
				if bip39.IsMnemonicValid(strings.Join(run[i:i+n], " ")) {
					return true
				}
			}
		}
		// Fail closed on >=12 consecutive BIP-39 words even if checksum word is mistyped/partial.
		return true
	}
	for raw := range strings.FieldsSeq(text) {
		w := strings.ToLower(strings.Trim(raw, `"'.,;:()[]{}0123456789-`))
		if w == "" {
			continue
		}
		if _, ok := wl[w]; ok {
			run = append(run, w)
			continue
		}
		if checkRun() {
			return true
		}
		run = run[:0]
	}
	return checkRun()
}

func shannonEntropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	var counts [256]int
	for i := 0; i < len(s); i++ {
		counts[s[i]]++
	}
	n := float64(len(s))
	var ent float64
	for _, c := range counts {
		if c == 0 {
			continue
		}
		p := float64(c) / n
		ent -= p * math.Log2(p)
	}
	return ent
}

func isPlaceholder(v string) bool {
	low := strings.ToLower(strings.TrimSpace(v))
	return strings.Contains(low, "example") || strings.Contains(low, "placeholder") ||
		strings.Contains(low, "changeme") || strings.HasPrefix(low, "xxx") ||
		strings.HasPrefix(low, "<redacted")
}

func countMeaningfulWords(s string) int {
	n := 0
	for f := range strings.FieldsSeq(s) {
		if strings.HasPrefix(f, "<") && strings.HasSuffix(f, ">") {
			continue
		}
		if len(strings.Trim(f, ".,;:!?()[]{}\"'`")) >= 2 {
			n++
		}
	}
	return n
}
