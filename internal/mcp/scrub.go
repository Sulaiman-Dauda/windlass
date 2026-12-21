package mcp

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

const redacted = "[redacted]"

// minSecretLen is the shortest env value scrubbed. Shorter ones (1, true,
// 8080) would blank ordinary words and numbers all through the logs.
// Under a key that names a secret the floor is minNamedSecretLen, since a
// short password is still a password; three characters or fewer would
// blank too much text even there.
const (
	minSecretLen      = 6
	minNamedSecretLen = 4
)

// secretKeyRE matches a variable name that says it holds a secret.
var secretKeyRE = regexp.MustCompile(`(?i)(pass|pwd|secret|token|private|credential|api_?key|(^|_)key$)`)

// notSecret lists the values a secret-named key often holds that are
// settings, not secrets (TOKEN_AUTH=true).
var notSecret = map[string]bool{"true": true, "false": true, "yes": true, "no": true, "on": true, "off": true}

// minLenFor is the shortest value scrubbed under key. A key from
// Config.EnvValues may carry a prefix ending in a colon; the name is what
// follows the last one.
func minLenFor(key string) int {
	if i := strings.LastIndexByte(key, ':'); i >= 0 {
		key = key[i+1:]
	}
	if secretKeyRE.MatchString(key) {
		return minNamedSecretLen
	}
	return minSecretLen
}

// tokenRE matches a Windlass API token: wl_pat_, a 12-hex public id, a
// 40-hex secret and an 8-hex checksum.
var tokenRE = regexp.MustCompile(`wl_pat_[0-9a-f]{60}`)

func scrubTokens(s string) string {
	if !strings.Contains(s, tokenPrefix) {
		return s
	}
	return tokenRE.ReplaceAllString(s, redacted)
}

// scrubber replaces a project's env values and API tokens in text. One
// that withholds stands in when the env values could not be read: it
// replaces any non-empty text whole.
type scrubber struct {
	env      *strings.Replacer
	withhold bool
}

const withheldText = "[withheld: Windlass could not read this project's env values to scrub this text]"

func withholdingScrubber() *scrubber { return &scrubber{withhold: true} }

// scrubberOrWithhold is scrubberFor for fields that can be blanked rather
// than failing the whole tool.
func (s *Server) scrubberOrWithhold(t *toolCtx, projects ...string) *scrubber {
	sc, err := s.scrubberFor(t.r.Context(), projects...)
	if err != nil {
		return withholdingScrubber()
	}
	return sc
}

// errNoScrub withholds output when the env values to scrub it with cannot
// be read. Failing closed is the point: a log is never worth a leaked key.
var errNoScrub = errors.New("output withheld: Windlass could not read this project's env values to scrub them from it")

// scrubberFor reads the env values of the projects a text can come from
// through Config.EnvValues. Call it only after an API call for them has
// succeeded, so the caller is known to be allowed to see them. Two projects
// share one scrubber, not one after the other, so that a value of one cannot
// break up a longer value of the other.
func (s *Server) scrubberFor(ctx context.Context, projects ...string) (*scrubber, error) {
	if s.cfg.EnvValues == nil {
		return nil, errNoScrub
	}
	values := map[string]string{}
	for _, project := range projects {
		env, err := s.cfg.EnvValues(ctx, project)
		if err != nil {
			return nil, errNoScrub
		}
		for k, v := range env {
			values[project+":"+k] = v
		}
	}
	return newScrubber(values), nil
}

// stringEdgeRE matches what opens or ends a terminal control string, ESC or C1.
var stringEdgeRE = regexp.MustCompile(`\x1b[\]PX^_\\]|[\x07\x{90}\x{98}\x{9c}-\x{9f}]`)

func newScrubber(values map[string]string) *scrubber {
	seen := map[string]bool{}
	var secrets []string
	// Text is stripped of control characters before it is scrubbed, so each
	// value is matched in its stripped form too.
	add := func(v string, minLen int) {
		v = strings.TrimSpace(stripControl(v))
		if len(v) >= minLen && !seen[v] && !notSecret[strings.ToLower(v)] {
			seen[v] = true
			secrets = append(secrets, v)
		}
	}
	for k, v := range values {
		minLen := minLenFor(k)
		// Text arrives as JSON, which holds U+FFFD for a byte that is not UTF-8.
		v = string([]rune(v))
		add(v, minLen)
		// A multi-line value (a PEM key) reaches a log a line at a time.
		for _, line := range strings.FieldsFunc(v, func(r rune) bool { return r == '\n' || r == '\r' }) {
			add(line, minLen)
			// Stripping drops what follows an opener left open, up to an end
			// the value itself can hold, so each side of both is matched too.
			for _, part := range stringEdgeRE.Split(line, -1) {
				add(part, minLen)
			}
		}
	}
	if len(secrets) == 0 {
		return &scrubber{}
	}
	// Longest first, so a value containing another is replaced whole.
	sort.Slice(secrets, func(i, j int) bool {
		if len(secrets[i]) != len(secrets[j]) {
			return len(secrets[i]) > len(secrets[j])
		}
		return secrets[i] < secrets[j]
	})
	pairs := make([]string, 0, 2*len(secrets))
	for _, v := range secrets {
		pairs = append(pairs, v, redacted)
	}
	return &scrubber{env: strings.NewReplacer(pairs...)}
}

// scrub strips terminal escapes and hidden characters from text an app,
// container or repository wrote, then replaces secrets in it. Stripping
// goes first so that an escape sequence printed inside a secret cannot
// split it past the match; the env values are matched in stripped form
// (newScrubber), so a value that holds a control character still matches.
func (sc *scrubber) scrub(s string) string {
	if sc != nil && sc.withhold {
		if s == "" {
			return s
		}
		return withheldText
	}
	s = stripControl(s)
	if sc != nil && sc.env != nil {
		s = sc.env.Replace(s)
	}
	return scrubTokens(s)
}

// stripControl removes ANSI escape sequences and every hidden character
// (isHidden), and turns a carriage return into a newline (CRLF
// into one), so progress frames stay on lines of their own. The 8-bit C1
// forms of CSI, OSC, DCS, SOS, PM and APC are removed with what follows
// them, as their ESC forms are. A terminal escape in tool output can hide
// text from a person reading it while a model still reads it, and it is
// noise to both.
func stripControl(s string) string {
	if !hasControl(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == 0x1b:
			i += escapeLen(s[i:])
			continue
		case r == 0x9b:
			i += size + csiLen(s[i+size:])
			continue
		case r == 0x90 || r == 0x98 || r == 0x9d || r == 0x9e || r == 0x9f:
			i += size + stringLen(s[i+size:])
			continue
		case r == '\r':
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
				continue
			}
			b.WriteByte('\n')
			i += size
			continue
		case r == '\n' || r == '\t':
		case r == utf8.RuneError && size == 1:
			// Not UTF-8: left for the JSON encoder to replace.
		case isHidden(r):
			i += size
			continue
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

func hasControl(s string) bool {
	return strings.ContainsFunc(s, isHidden)
}

// isHidden reports whether r is a control character other than newline and
// tab, or a Unicode format character: the bidirectional overrides,
// zero-width characters and tags that show a person one text and a model
// another. U+E0000 to U+E0FFF go whole, since the 240 variation selectors
// there can carry any bytes unseen. The zero-width joiner and
// non-joiner stay, since emoji, Persian and Indic text need them, as do the
// format characters that are drawn, such as the Arabic number sign.
func isHidden(r rune) bool {
	if r < utf8.RuneSelf {
		return r != '\n' && r != '\t' && unicode.IsControl(r)
	}
	return unicode.IsControl(r) || r >= 0xe0000 && r <= 0xe0fff || unicode.Is(unicode.Cf, r) &&
		r != '\u200c' && r != '\u200d' && !unicode.Is(unicode.Prepended_Concatenation_Mark, r)
}

// escapeLen is the length of the escape sequence at the start of s, which
// begins with ESC: a CSI (ESC [ ... final), a control string (OSC ESC ],
// DCS ESC P, SOS ESC X, PM ESC ^, APC ESC _), an nF sequence such as
// ESC ( B, or a two-byte ESC sequence.
func escapeLen(s string) int {
	if len(s) < 2 {
		return len(s)
	}
	switch c := s[1]; {
	case c == '[':
		return 2 + csiLen(s[2:])
	case c == ']' || c == 'P' || c == 'X' || c == '^' || c == '_':
		return 2 + stringLen(s[2:])
	case c >= 0x20 && c <= 0x2f:
		i := 2
		for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
			i++
		}
		if i < len(s) && s[i] >= 0x30 && s[i] <= 0x7e {
			i++
		}
		return i
	case c >= 0x30 && c <= 0x7e:
		return 2
	default:
		// ESC before a byte that starts no sequence: drop the ESC alone.
		return 1
	}
}

// csiLen is the length of a CSI's parameter, intermediate and final bytes
// at the start of s, after its introducer.
func csiLen(s string) int {
	i := 0
	for i < len(s) && s[i] >= 0x30 && s[i] <= 0x3f {
		i++
	}
	for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
		i++
	}
	if i < len(s) && s[i] >= 0x40 && s[i] <= 0x7e {
		i++
	}
	return i
}

// stringLen is the length of a control string's body and terminator at the
// start of s: up to BEL, ESC \ or the 8-bit ST. A string left open ends at
// the next newline, so one stray ESC ] cannot swallow the rest of a log.
func stringLen(s string) int {
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == 0x07:
			return i + 1
		case s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\':
			return i + 2
		case s[i] == 0xc2 && i+1 < len(s) && s[i+1] == 0x9c:
			return i + 2
		case s[i] == '\n' || s[i] == '\r':
			return i
		}
	}
	return len(s)
}

// tailLines keeps the newest lines that fit in maxLines and maxBytes,
// counting a newline after each. It reports whether anything was cut. A
// single line longer than maxBytes keeps its end, cut on a rune boundary.
func tailLines(lines []string, maxLines, maxBytes int) ([]string, bool) {
	cut := false
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
		cut = true
	}
	total := 0
	start := len(lines)
	for start > 0 {
		n := len(lines[start-1]) + 1
		if total+n > maxBytes {
			break
		}
		total += n
		start--
	}
	if start == len(lines) && len(lines) > 0 {
		// Not even the newest line fits: keep its end.
		return []string{keepEnd(lines[len(lines)-1], maxBytes-1)}, true
	}
	if start > 0 {
		cut = true
	}
	return lines[start:], cut
}

// keepEnd returns the last max bytes of s at most, cut on a rune boundary.
func keepEnd(s string, max int) string {
	if len(s) <= max {
		return s
	}
	keep := s[len(s)-max:]
	for len(keep) > 0 && !utf8.RuneStart(keep[0]) {
		keep = keep[1:]
	}
	return keep
}

// stripURLCredentials removes a user:password@ part from a URL, in case
// someone put a Git token in a repository address.
func stripURLCredentials(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		// git@host:org/repo has no scheme and only a user name. Anything
		// else that will not parse but has an @ could hide a password.
		if strings.Contains(raw, "://") && strings.Contains(raw, "@") {
			return redacted
		}
		return raw
	}
	if u.User == nil {
		return raw
	}
	if _, hasPassword := u.User.Password(); !hasPassword && u.Scheme != "http" && u.Scheme != "https" {
		// ssh://git@host: a user name, not a credential.
		return raw
	}
	u.User = url.User(redacted)
	return strings.Replace(u.String(), url.PathEscape(redacted), redacted, 1)
}
