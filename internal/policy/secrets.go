package policy

import (
	"fmt"
	"regexp"
	"strings"
)

// secretFormat is one provider's key format: a fixed prefix and the length
// and alphabet of what follows, as the provider issues them. Anything
// looser would warn about ordinary strings.
type secretFormat struct {
	kind     string
	prefixes []string
	re       *regexp.Regexp
}

var secretFormats = []secretFormat{
	// AKIA is a long-term key, ASIA a temporary one from STS.
	{"an AWS access key ID", []string{"AKIA", "ASIA"}, regexp.MustCompile(`A[KS]IA[0-9A-Z]{16}`)},
	{"a GitHub token", []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_"},
		regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{36}`)},
	{"a GitHub fine-grained token", []string{"github_pat_"},
		regexp.MustCompile(`github_pat_[A-Za-z0-9]{22}_[A-Za-z0-9]{59}`)},
	{"a Slack token", []string{"xoxb-", "xoxp-"},
		regexp.MustCompile(`xoxb-[0-9]{10,13}-[0-9]{10,13}-[A-Za-z0-9]{24}|xoxp-[0-9]{10,13}-[0-9]{10,13}-[0-9]{10,13}-[a-f0-9]{32}`)},
	// App-level tokens: a version digit, the app ID, a number and 64 hex.
	{"a Slack app token", []string{"xapp-"},
		regexp.MustCompile(`xapp-[0-9]-A[0-9A-Z]{8,12}-[0-9]{10,13}-[a-f0-9]{64}`)},
	{"a Stripe live key", []string{"sk_live_", "rk_live_"},
		regexp.MustCompile(`[sr]k_live_[A-Za-z0-9]{24,247}`)},
	// Anthropic before OpenAI: both start sk-.
	{"an Anthropic API key", []string{"sk-ant-api03-", "sk-ant-admin01-"},
		regexp.MustCompile(`sk-ant-(?:api03|admin01)-[A-Za-z0-9_-]{93}AA`)},
	// Every OpenAI key format carries T3BlbkFJ, "openai" in base64.
	{"an OpenAI API key", []string{"sk-proj-", "sk-svcacct-", "sk-admin-", "sk-"},
		regexp.MustCompile(`sk-(?:proj-|svcacct-|admin-)?[A-Za-z0-9_-]{20,}T3BlbkFJ[A-Za-z0-9_-]{20,}`)},
}

type secretMatch struct {
	kind string
	// mask names the prefix and the length, never the rest.
	mask string
}

// tokenChar is a character a key could continue with. A match with one on
// either side is part of a longer string, not a key.
func tokenChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

// defaultOpener matches the start of a Compose interpolation whose default
// or error text follows: ${NAME:-, ${NAME-, ${NAME:? or ${NAME?.
var defaultOpener = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*:?[-?]$`)

// interpolationDefault reports whether before, the text ahead of a match,
// ends by opening an interpolation default, so the "-" before the key is
// Compose syntax and not part of a longer string.
func interpolationDefault(before string) bool {
	return defaultOpener.MatchString(before)
}

// findSecrets finds the keys in text. A placeholder such as
// AKIAIOSFODNN7EXAMPLE, AWS's documentation key, or a run of x's after a
// real prefix is not a key.
func findSecrets(text string) []secretMatch {
	var out []secretMatch
	var taken [][2]int
	for _, f := range secretFormats {
		for _, loc := range f.re.FindAllStringIndex(text, -1) {
			start, end := loc[0], loc[1]
			if start > 0 && tokenChar(text[start-1]) && !interpolationDefault(text[:start]) ||
				end < len(text) && tokenChar(text[end]) {
				continue
			}
			overlaps := false
			for _, t := range taken {
				if start < t[1] && t[0] < end {
					overlaps = true
				}
			}
			if overlaps {
				continue
			}
			key := text[start:end]
			prefix := ""
			for _, p := range f.prefixes {
				if strings.HasPrefix(key, p) {
					prefix = p
					break
				}
			}
			if placeholder(key[len(prefix):]) {
				continue
			}
			taken = append(taken, [2]int{start, end})
			out = append(out, secretMatch{kind: f.kind,
				mask: fmt.Sprintf("%s then %d more characters", prefix, len(key)-len(prefix))})
		}
	}
	return out
}

// placeholder reports whether the part of a key after its prefix is too
// regular to be random: AWS's EXAMPLE keys, or a few characters repeated.
func placeholder(body string) bool {
	if strings.HasSuffix(body, "EXAMPLE") {
		return true
	}
	distinct := map[rune]bool{}
	for _, r := range body {
		distinct[r] = true
	}
	return len(distinct) < 6
}
