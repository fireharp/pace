// Package secret holds the one heuristic for names that look like they
// carry a credential (a flag such as --password, a variable such as
// PGPASSWORD). The brief's redactor and the policy's job key derivation
// both use it. The redactor takes the broad Flag (over-redacting is safe);
// the key derivation skips only the values of ValueFlag, a subset of Flag,
// so a value DeriveKey skips is always one the brief removes.
package secret

import (
	"regexp"
	"strings"
)

// Name matches a name part that looks like it carries a secret (a regexp
// fragment, case-insensitive with (?i)).
const Name = `(?:pass(?:word|wd|phrase)?|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|auth|credential|cookie|session[_-]?id|client[_-]?secret)`

// EnvName matches an environment variable name that looks like it carries
// a secret (FOO_TOKEN, PGPASSWORD, AWS_SECRET_ACCESS_KEY).
const EnvName = `[A-Z0-9_]*(?:PASS(?:WORD|WD)?|SECRET|TOKEN|API_?KEY|ACCESS_?KEY|PRIVATE_?KEY|AUTH|CREDENTIALS?|COOKIE)[A-Z0-9_]*`

var (
	flagRe   = regexp.MustCompile(`(?i)^--?[a-z0-9_.-]*` + Name + `[a-z0-9_.-]*$`)
	assignRe = regexp.MustCompile(`^` + EnvName + `=`)
	// valueRe: a secret word that is a word of the (lowercased) flag name
	// on its own. The long words may end a word (--dbpassword, --authToken);
	// the short ones, which are parts of ordinary words (bypass, anyauth,
	// author), must be the whole word.
	valueRe = regexp.MustCompile(`(?:^|[-_.])(?:[a-z0-9]*(?:password|passwd|passphrase|secret|token|credentials?|cookie|apikey|accesskey|privatekey|sessionid)|pass|passin|passout|auth|bearer|(?:api|access|private)[-_.]key|session[-_.]id)(?:$|[-_.])`)
)

// Flag reports whether the argv element a is a flag named like a secret
// with no "=value" in it (--password, -token, --api-key): its value is the
// next element.
func Flag(a string) bool { return flagRe.MatchString(a) }

// EnvAssign reports whether the argv element a is a NAME=value assignment
// of a variable named like a secret (PGPASSWORD=x, as `env` takes it).
func EnvAssign(a string) bool { return assignRe.MatchString(a) }

// ValueFlag reports whether the argv element a is a secret flag (Flag) that
// takes the next element as its value. It is narrower than Flag: the secret
// word must be a word of the name on its own (--password, --db-pass,
// --api-key, --authToken, -passin; not --dangerously-bypass-approvals,
// --anyauth, --author, --passWithNoTests), and the switches --no-*, --ask-*,
// --prompt-* and *-stdin (--no-password, --ask-pass, --password-stdin) take
// no value.
func ValueFlag(a string) bool {
	if !Flag(a) {
		return false
	}
	name := strings.ToLower(strings.TrimLeft(a, "-"))
	words := strings.FieldsFunc(name, func(r rune) bool { return r == '-' || r == '_' || r == '.' })
	if len(words) == 0 {
		return false
	}
	switch words[0] {
	case "no", "ask", "prompt":
		return false
	}
	for _, w := range words {
		if w == "stdin" {
			return false
		}
	}
	return valueRe.MatchString(name)
}
