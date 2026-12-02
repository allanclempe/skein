// Package redact scrubs credentials from text before skein writes it
// anywhere it may be synced or shown (ADR 0020): provider API keys,
// bearer tokens, credential assignments, URL user info, PEM blocks and
// other high-entropy tokens. Git SHAs, UUIDs, ULIDs, ticket keys and file
// paths are kept.
package redact

import (
	"math"
	"regexp"
	"strings"
	"unicode"
)

// Mask replaces what Text removes.
const Mask = "[REDACTED]"

var (
	// pemBlock is a PEM block, or its start when the end was cut off.
	pemBlock = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+-----(?s:.*?)(?:-----END [A-Z0-9 ]+-----|\z)`)

	// providerKeys are API keys and tokens with a known shape.
	providerKeys = regexp.MustCompile(`\b(?:` + strings.Join([]string{
		`sk-ant-[A-Za-z0-9_-]{8,}`,                                   // Anthropic
		`sk-(?:proj-|svcacct-|admin-)?[A-Za-z0-9_-]{16,}`,            // OpenAI
		`gh[pousr]_[A-Za-z0-9]{16,}`,                                 // GitHub tokens
		`github_pat_[A-Za-z0-9_]{16,}`,                               // GitHub fine-grained tokens
		`glpat-[A-Za-z0-9_-]{16,}`,                                   // GitLab
		`xox[abposr]-[A-Za-z0-9-]{8,}`,                               // Slack
		`(?:AKIA|ASIA)[0-9A-Z]{16}`,                                  // AWS access key ids
		`AIza[0-9A-Za-z_-]{30,}`,                                     // Google API keys
		`(?:sk|rk|pk)_(?:live|test)_[A-Za-z0-9]{16,}`,                // Stripe
		`npm_[A-Za-z0-9]{30,}`,                                       // npm
		`lin_(?:api|oauth)_[A-Za-z0-9]{16,}`,                         // Linear
		`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`, // JWTs
	}, "|") + `)`)

	// bearer is an Authorization header's credentials.
	bearer = regexp.MustCompile(`(?i)\b(bearer|basic|token)(\s+)[A-Za-z0-9._~+/=-]{8,}`)

	// assignment is a credential assigned in code, config or a command
	// line: password=..., "api_key": "...", --token ...; group 1 is the
	// name and separator, group 2 the value.
	assignment = regexp.MustCompile(`(?i)((?:\b|-)[A-Za-z0-9_.-]*(?:password|passwd|passphrase|secret|token|api[_-]?key|apikey|access[_-]?key|private[_-]?key|credentials?|auth)[A-Za-z0-9_.-]*["']?\s*(?:[:=]|\s)\s*)("[^"\n]*"|'[^'\n]*'|[^\s,;"'` + "`" + `)\]}]+)`)

	// userinfo is the user and password of a URL.
	userinfo = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/\s:@]+:[^/\s@]+@`)

	// candidate is a token that may be a secret: 20 or more characters of
	// the alphabets secrets are written in.
	candidate = regexp.MustCompile(`[A-Za-z0-9_+/=.~-]{20,}`)

	sha  = regexp.MustCompile(`^(?:[0-9a-f]{7,12}|[0-9a-f]{40}|[0-9a-f]{64})$`)
	uuid = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	ulid = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}$`)
	// fileExt ends a file name.
	fileExt = regexp.MustCompile(`\.[A-Za-z][A-Za-z0-9]{0,7}$`)
)

// Text returns text with every credential it recognises replaced by Mask
// (a PEM block by "[REDACTED PEM]"). It is idempotent.
func Text(text string) string {
	text = pemBlock.ReplaceAllString(text, "[REDACTED PEM]")
	text = providerKeys.ReplaceAllString(text, Mask)
	text = userinfo.ReplaceAllString(text, "${1}"+Mask+"@")
	text = bearer.ReplaceAllStringFunc(text, func(m string) string {
		sub := bearer.FindStringSubmatch(m)
		if !strings.EqualFold(sub[1], "bearer") && !secretLike(m[len(sub[1])+len(sub[2]):]) {
			// "basic" and "token" are also words: only a value that
			// looks like a secret is one.
			return m
		}
		return sub[1] + sub[2] + Mask
	})
	text = assignment.ReplaceAllStringFunc(text, func(m string) string {
		sub := assignment.FindStringSubmatch(m)
		value := strings.Trim(sub[2], `"'`)
		if !credentialValue(sub[1], value) {
			return m
		}
		return sub[1] + Mask
	})
	return candidate.ReplaceAllStringFunc(text, func(tok string) string {
		if isSecret(tok) {
			return Mask
		}
		return tok
	})
}

// credentialValue reports whether value, assigned to name, is a
// credential rather than prose ("the token is", "auth flow") or a count
// (max_tokens=4096).
func credentialValue(name, value string) bool {
	if value == "" || value == Mask || strings.HasPrefix(value, "[REDACTED") || strings.HasPrefix(value, "$") {
		return false
	}
	if strings.TrimFunc(value, unicode.IsDigit) == "" {
		return false
	}
	switch strings.ToLower(value) {
	case "bearer", "basic", "token":
		// "Authorization: Bearer <token>": the scheme, which the bearer
		// rule handles.
		return false
	}
	// Separated by a space only ("token expired"), the value must look
	// like a secret; after ':' or '=' any value is one.
	if !strings.ContainsAny(name, ":=") {
		return secretLike(value)
	}
	// "path: internal/auth/token.go" names a file, not a secret.
	return !pathLike(value) || secretLike(value)
}

// secretLike reports whether s has the mix of characters of a generated
// secret: at least 8 characters with letters and digits, or 16 of mixed
// case.
func secretLike(s string) bool {
	if len(s) < 8 || pathLike(s) {
		return false
	}
	var lower, upper, digit bool
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
			lower = true
		case r >= 'A' && r <= 'Z':
			upper = true
		case r >= '0' && r <= '9':
			digit = true
		}
	}
	return (digit && (lower || upper)) || (len(s) >= 16 && lower && upper)
}

// isSecret reports whether tok, a candidate token, is a high-entropy
// secret and not something skein keeps: a git SHA, UUID, ULID, ticket key
// or file path.
func isSecret(tok string) bool {
	if allowed(tok) {
		return false
	}
	// A long run of letters and digits mixed is what a key looks like;
	// words, numbers and the parts of names and paths are shorter or not
	// mixed.
	for _, run := range strings.FieldsFunc(tok, func(r rune) bool { return !isAlnum(r) }) {
		if len(run) >= 20 && !allowed(run) && mixed(run) && entropy(run) >= 3.3 {
			return true
		}
	}
	// Base64 secrets split into short runs by '+' and '/'.
	if pathLike(tok) {
		return false
	}
	t := strings.TrimRight(tok, "=")
	return len(t) >= 30 && hasUpperLowerDigit(t) && entropy(t) >= 4.2
}

// allowed reports whether tok is an identifier skein keeps.
func allowed(tok string) bool {
	return sha.MatchString(tok) || uuid.MatchString(tok) || ulid.MatchString(tok)
}

// pathLike reports whether tok reads as a file path or name: it starts at
// a root or home, or ends in a file extension.
func pathLike(tok string) bool {
	return strings.HasPrefix(tok, "/") || strings.HasPrefix(tok, "./") || strings.HasPrefix(tok, "../") ||
		strings.HasPrefix(tok, "~/") || fileExt.MatchString(tok)
}

func isAlnum(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

// mixed reports whether run holds both letters and digits.
func mixed(run string) bool {
	return strings.ContainsAny(run, "0123456789") && strings.IndexFunc(run, unicode.IsLetter) >= 0
}

func hasUpperLowerDigit(s string) bool {
	return strings.IndexFunc(s, unicode.IsUpper) >= 0 && strings.IndexFunc(s, unicode.IsLower) >= 0 &&
		strings.ContainsAny(s, "0123456789")
}

// entropy is the Shannon entropy of s, in bits per character.
func entropy(s string) float64 {
	counts := map[rune]int{}
	n := 0
	for _, r := range s {
		counts[r]++
		n++
	}
	var h float64
	for _, c := range counts {
		p := float64(c) / float64(n)
		h -= p * math.Log2(p)
	}
	return h
}
