package brief

import (
	"bytes"
	"encoding/json"
	"errors"
	"path"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/fireharp/pace/internal/dlog"
	"github.com/fireharp/pace/internal/policy"
	"github.com/fireharp/pace/internal/secret"
)

// Redacted replaces every secret the redactor removes.
const Redacted = "[REDACTED]"

// A rule either replaces its whole match (no groups) or, with groups
// (prefix)(value), only the value. They aim at what shows up in a process
// list: token formats with a known prefix, JWTs, URL credentials,
// Authorization headers, and flags, keys and environment assignments named
// like a secret. Hashes such as the decision log's "sha256:<hex>" are left
// alone (no secret-like name in front of them).
//
// The rules read plain text: a command line, a log line, one decoded JSON
// string. They never run over encoded JSON, where a quote inside a value is
// \" and the value classes below would stop at the backslash (redactor.json
// decodes first).
type rule struct {
	re *regexp.Regexp
	// skip leaves a value alone (e.g. the scheme word after Authorization:).
	skip func(v string) bool
}

// secretName and envName are the names that look like a secret (package
// secret: the job keys pace derives skip the values they name).
const (
	secretName = secret.Name
	envName    = secret.EnvName
)

// Values after a secret-like name: a double-quoted string (with \"
// escapes), a single-quoted one, else a bare word (which may start with an
// unclosed quote, as in a command line ps cut short).
const (
	quotedVal = `"(?:[^"\\]|\\.)*"|'[^']*'`
	assignVal = `(?:` + quotedVal + `|["']?[^\s"',})]+)`
	flagVal   = `(?:` + quotedVal + `|[^\s-]\S*)`
)

func authScheme(v string) bool {
	switch strings.ToLower(strings.Trim(v, `"'`)) {
	case "bearer", "basic", "token", "digest":
		return true
	}
	return false
}

var redactRules = []rule{
	// Known token formats (provider prefixes), wherever they appear.
	{re: regexp.MustCompile(`\b(?:sk-(?:ant-)?[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{16,}|xox[abprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|ASIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{30,}|ops_[A-Za-z0-9_-]{20,}|npm_[A-Za-z0-9]{30,}|pypi-[A-Za-z0-9_-]{30,})`)},
	// JSON web tokens.
	{re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)},
	// user:password@ in URLs.
	{re: regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^\s:/@]+:)([^\s@/]+)@`)},
	// Authorization: Bearer xyz (any length after an explicit scheme).
	{re: regexp.MustCompile(`(?i)(\bauthorization:?\s*(?:bearer|basic|token|digest)\s+)([^\s"']+)`), skip: authScheme},
	// Authorization: xyz / bearer xyz
	{re: regexp.MustCompile(`(?i)(\b(?:authorization:?\s*(?:bearer|basic|token|digest)?\s+|bearer\s+))([A-Za-z0-9._~+/=-]{8,})`), skip: authScheme},
	// --password=xyz, -token="x y", "password":"xyz", password: xyz
	{re: regexp.MustCompile(`(?i)((?:^|[\s"'(,{])-{0,2}[a-z0-9_.-]*` + secretName + `[a-z0-9_.-]*"?\s*[=:]\s*)(` + assignVal + `)`), skip: authScheme},
	// --password xyz, --api-key "x y"
	{re: regexp.MustCompile(`(?i)((?:^|\s)--?[a-z0-9_.-]*` + secretName + `[a-z0-9_.-]*\s+)(` + flagVal + `)`), skip: authScheme},
	// NAME=value environment assignments named like a secret (FOO_TOKEN=..., PGPASSWORD="...")
	{re: regexp.MustCompile(`\b(` + envName + `=)(` + quotedVal + `|["']?[^\s"']+)`)},
}

// A command line as ps prints it joins the argv with spaces and drops the
// quotes, so where a secret's value ends is unknown: `tool --password my
// secret phrase --check` came from a one-element value "my secret phrase".
// In such a line a secret's value runs from its first word to the next
// word that starts with '-' (the next flag), or to the end. This is
// conservative: the arguments after a one-word value go too (`mysql
// --password x db` keeps "mysql --password [REDACTED]").
const (
	psFlagVal   = `[^\s-]\S*(?:\s+[^\s-]\S*)*`
	psAssignVal = `\S+(?:\s+[^\s-]\S*)*`
)

// psScheme leaves a value that starts with an auth scheme word to the
// Authorization rules (`Authorization: Bearer x` loses only x).
func psScheme(v string) bool {
	w, _, _ := strings.Cut(v, " ")
	return authScheme(w)
}

var psRules = []rule{
	// --password=my secret, password: my secret
	{re: regexp.MustCompile(`(?i)((?:^|\s)-{0,2}[a-z0-9_.-]*` + secretName + `[a-z0-9_.-]*\s*[=:]\s*)(` + psAssignVal + `)`), skip: psScheme},
	// --password my secret
	{re: regexp.MustCompile(`(?i)((?:^|\s)--?[a-z0-9_.-]*` + secretName + `[a-z0-9_.-]*\s+)(` + psFlagVal + `)`), skip: psScheme},
	// PGPASSWORD=my secret
	{re: regexp.MustCompile(`\b(` + envName + `=)(` + psAssignVal + `)`)},
}

// Rules for one element of a JSON string array (an argv or an environment):
// the element is a whole word, so the value is everything after "=", and
// the element after a secret-named flag is that flag's value.
var (
	secretKey    = regexp.MustCompile(`(?i)^[a-z0-9_.-]*` + secretName + `[a-z0-9_.-]*$`)
	secretAssign = []*regexp.Regexp{
		regexp.MustCompile(`(?i)^(--?[a-z0-9_.-]*` + secretName + `[a-z0-9_.-]*=)(.+)$`),
		regexp.MustCompile(`^(` + envName + `=)(.+)$`),
	}
)

// isRedacted reports whether v (maybe quoted) is already a redaction.
func isRedacted(v string) bool {
	return strings.HasPrefix(strings.Trim(v, `"'`), Redacted)
}

// replacement keeps the quotes of a quoted value.
func replacement(v string) string {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[:1] + Redacted + v[:1]
	}
	return Redacted
}

// Redact removes credential-like substrings from the plain text s and
// reports how many it replaced. It is idempotent: redacting a redacted
// string changes nothing. It is not for encoded JSON (see redactor.json).
func Redact(s string) (string, int) {
	return apply(redactRules, s)
}

// RedactCmdline is Redact for a command line ps printed (unquoted): a
// secret's value there runs to the next word that starts with '-', or to
// the end (psRules).
func RedactCmdline(s string) (string, int) {
	s, n := apply(psRules, s)
	s, k := Redact(s)
	return s, n + k
}

func apply(rules []rule, s string) (string, int) {
	n := 0
	for _, r := range rules {
		idx := r.re.FindAllStringSubmatchIndex(s, -1)
		if len(idx) == 0 {
			continue
		}
		var b strings.Builder
		last := 0
		for _, m := range idx {
			vs, ve := m[0], m[1] // whole match
			if len(m) >= 6 && m[4] >= 0 {
				vs, ve = m[4], m[5] // the value group
			}
			v := s[vs:ve]
			if isRedacted(v) || (r.skip != nil && r.skip(v)) {
				continue
			}
			b.WriteString(s[last:vs])
			b.WriteString(replacement(v))
			last = ve
			n++
		}
		b.WriteString(s[last:])
		s = b.String()
	}
	return s, n
}

// Job keys. When the submitter gives no key, pace derives one from the
// argv (policy.DeriveKey: argv[0]'s base name and the first argument that
// does not start with "-"). DeriveKey skips a secret flag's value now, but
// pace before it did not: `mysql --password hunter2 db` keyed as "mysql
// hunter2", and such a key stays in every later record's state (the jobs,
// and the "key:" history for days). So the redactor rewrites such a key
// whole, to "mysql [REDACTED]", wherever it appears. It tells them apart
// by the argvs it is shown (every submit in the window, the status): a key
// "<base> <value>" for the value of any secret-named flag in any of them;
// a key with no argv in sight is rewritten when its argument looks like a
// credential (looksSecret). The argument alone is left in other text: it
// may be an ordinary word ("observe") or part of a path.

// legacyKey is the key pace derived from argv before DeriveKey skipped
// secrets: argv[0]'s base name and the first argument that does not start
// with "-", capped like DeriveKey's. ok is false when there is no argument.
func legacyKey(argv []string) (base, key string, ok bool) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return "", "", false
	}
	base = path.Base(strings.TrimSpace(argv[0]))
	for _, a := range argv[1:] {
		if a != "" && !strings.HasPrefix(a, "-") {
			return base, capKey(base + " " + a), true
		}
	}
	return base, "", false
}

// capKey cuts k to policy.MaxKeyLen bytes at a rune boundary, as pace does.
func capKey(k string) string {
	if len(k) <= policy.MaxKeyLen {
		return k
	}
	n := policy.MaxKeyLen
	for n > 0 && !utf8.RuneStart(k[n]) {
		n--
	}
	return k[:n]
}

// derivedSecret reports whether the argument legacyKey takes from argv is
// a secret (the rules elem applies to argv elements).
func derivedSecret(argv []string) bool {
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "" || strings.HasPrefix(a, "-") {
			continue
		}
		if prev := argv[i-1]; secret.Flag(prev) || strings.EqualFold(prev, "bearer") {
			return true
		}
		for _, re := range secretAssign {
			if re.MatchString(a) {
				return true
			}
		}
		return false
	}
	return false
}

// looksSecret reports whether w, a key's argument that no argv explains,
// reads like a credential rather than a subcommand or a path: one word of
// eight characters or more with letters and digits, and no '/' or '.'.
func looksSecret(w string) bool {
	if len(w) < 8 || strings.ContainsAny(w, "/. \t\n") {
		return false
	}
	letter, digit := false, false
	for _, c := range w {
		switch {
		case unicode.IsLetter(c):
			letter = true
		case unicode.IsDigit(c):
			digit = true
		}
	}
	return letter && digit
}

// histKey is the prefix of a command key's history entry (policy.History).
const histKey = "key:"

// redactor redacts everything one brief writes or delivers. It works on
// the decoded data: the strings of the Brief, and each string of the raw
// status and records JSON, decoded and encoded again (so the files stay
// valid JSON). Each string gets the rules (Redact), the argv rules when it
// is an element of an array (elem), and the job key rewrites (keys).
type redactor struct {
	keys   map[string]string // job key -> its redacted form
	safe   map[string]bool   // keys derived from a seen argv without a secret
	seen   map[string]bool   // job keys seen, for finish
	sorted []string          // keys' keys, longest first
	n      int
	dry    bool // read argvs and keys only: count nothing (the first pass)
}

func newRedactor() *redactor {
	return &redactor{keys: map[string]string{}, safe: map[string]bool{}, seen: map[string]bool{}}
}

// argv notes the keys pace derives, and derived before DeriveKey skipped
// secrets, from argv: with a secret (to rewrite) or without (safe from
// looksSecret). Every value of a secret-named flag in argv makes a key to
// rewrite, "<base> <value>", wherever the flag stands.
func (r *redactor) argv(argv []string) {
	if k := policy.DeriveKey(argv); strings.Contains(k, " ") {
		r.safe[k] = true
	}
	base, k, ok := legacyKey(argv)
	if !ok {
		return
	}
	if derivedSecret(argv) {
		r.keys[k] = base + " " + Redacted
	} else {
		r.safe[k] = true
	}
	for i := 2; i < len(argv); i++ {
		if v := argv[i]; v != "" && !strings.HasPrefix(v, "-") && secret.Flag(argv[i-1]) {
			r.keys[capKey(base+" "+v)] = base + " " + Redacted
		}
	}
}

// jobKey notes a job key (or a "key:" history key) seen in the material.
func (r *redactor) jobKey(k string) {
	if k = strings.TrimPrefix(k, histKey); strings.Contains(k, " ") && !strings.Contains(k, Redacted) {
		r.seen[k] = true
	}
}

// finish settles the keys to rewrite: the ones an argv showed to hold a
// secret, and the seen ones no argv explains whose argument looks secret.
func (r *redactor) finish() {
	for k := range r.seen {
		if _, ok := r.keys[k]; ok || r.safe[k] {
			continue
		}
		if sp := strings.IndexByte(k, ' '); looksSecret(k[sp+1:]) {
			r.keys[k] = k[:sp+1] + Redacted
		}
	}
	r.sorted = r.sorted[:0]
	for k := range r.keys {
		r.sorted = append(r.sorted, k)
	}
	// Longest first, so a key inside another one does not split it.
	sort.Slice(r.sorted, func(i, j int) bool {
		a, b := r.sorted[i], r.sorted[j]
		if len(a) != len(b) {
			return len(a) > len(b)
		}
		return a < b
	})
}

// learn reads docs (JSON) for argvs and job keys, then finishes.
func (r *redactor) learn(docs ...[]byte) {
	r.dry = true
	for _, d := range docs {
		if len(d) > 0 {
			_, _ = r.json(d)
		}
	}
	r.dry = false
	r.finish()
}

func (r *redactor) count(k int) {
	if !r.dry {
		r.n += k
	}
}

// secret removes the whole value v.
func (r *redactor) secret(string) string {
	r.count(1)
	return Redacted
}

// wordByte reports whether c continues a word (a key match must not).
func wordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// rewriteKeys rewrites every job key of r.keys in s that stands alone (not
// inside a longer word).
func (r *redactor) rewriteKeys(s string) string {
	for _, k := range r.sorted {
		if !strings.Contains(s, k) {
			continue
		}
		var b strings.Builder
		last, from := 0, 0
		for {
			i := strings.Index(s[from:], k)
			if i < 0 {
				break
			}
			i += from
			end := i + len(k)
			if (i > 0 && wordByte(s[i-1])) || (end < len(s) && wordByte(s[end])) {
				from = i + 1
				continue
			}
			b.WriteString(s[last:i])
			b.WriteString(r.keys[k])
			last, from = end, end
			r.count(1)
		}
		if last > 0 {
			b.WriteString(s[last:])
			s = b.String()
		}
	}
	return s
}

// text redacts a plain string: the job keys, then the rules.
func (r *redactor) text(s string) string {
	s = r.rewriteKeys(s)
	s, k := Redact(s)
	r.count(k)
	return s
}

// value redacts a JSON string under key: the whole value when the key is
// named like a secret ({"token":"..."}), else as text.
func (r *redactor) value(key, s string) string {
	if r.dry && key == "key" {
		r.jobKey(s)
	}
	if s != "" && secretKey.MatchString(key) && !isRedacted(s) && !authScheme(s) {
		return r.secret(s)
	}
	return r.text(s)
}

// elem redacts one string of a JSON array; prev is the string before it
// ("" when there is none or it was not a string).
func (r *redactor) elem(key, s, prev string) string {
	if s != "" && !isRedacted(s) {
		if (secret.Flag(prev) && !strings.HasPrefix(s, "-")) || strings.EqualFold(prev, "bearer") {
			return r.secret(s)
		}
		for _, re := range secretAssign {
			if m := re.FindStringSubmatch(s); m != nil && !isRedacted(m[2]) {
				r.count(1)
				return m[1] + Redacted
			}
		}
	}
	return r.value(key, s)
}

// json redacts the strings of one JSON document (keys too) and encodes it
// again, compact, with the members in their order.
func (r *redactor) json(data []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var w bytes.Buffer
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if err := r.jsonValue(dec, &w, tok, ""); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err == nil {
		return nil, errors.New("brief: data after the JSON value")
	}
	return w.Bytes(), nil
}

func (r *redactor) jsonValue(dec *json.Decoder, w *bytes.Buffer, tok json.Token, key string) error {
	str := func(s string) {
		b, _ := json.Marshal(s)
		w.Write(b)
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			w.WriteByte('{')
			for i := 0; dec.More(); i++ {
				kt, err := dec.Token()
				if err != nil {
					return err
				}
				k, _ := kt.(string)
				if i > 0 {
					w.WriteByte(',')
				}
				str(r.text(k))
				w.WriteByte(':')
				vt, err := dec.Token()
				if err != nil {
					return err
				}
				if err := r.jsonValue(dec, w, vt, k); err != nil {
					return err
				}
			}
			w.WriteByte('}')
		case '[':
			w.WriteByte('[')
			prev := ""
			var argv []string // the strings of an "argv" array, for the job keys
			argvOK := r.dry && key == "argv"
			for i := 0; dec.More(); i++ {
				et, err := dec.Token()
				if err != nil {
					return err
				}
				if i > 0 {
					w.WriteByte(',')
				}
				if s, ok := et.(string); ok {
					str(r.elem(key, s, prev))
					prev = s
					argv = append(argv, s)
					continue
				}
				prev, argvOK = "", false
				if err := r.jsonValue(dec, w, et, key); err != nil {
					return err
				}
			}
			if argvOK && len(argv) > 0 {
				r.argv(argv)
			}
			w.WriteByte(']')
		default:
			return errors.New("brief: unexpected " + t.String() + " in JSON")
		}
		_, err := dec.Token() // the closing delimiter
		return err
	case string:
		str(r.value(key, t))
	case json.Number:
		w.WriteString(t.String())
	case bool:
		if t {
			w.WriteString("true")
		} else {
			w.WriteString("false")
		}
	case nil:
		w.WriteString("null")
	}
	return nil
}

// fields redacts every exported string reachable from v (a pointer) in
// place.
func (r *redactor) fields(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			r.fields(v.Elem())
		}
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			if t.Field(i).IsExported() {
				r.fields(v.Field(i))
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			r.fields(v.Index(i))
		}
	case reflect.String:
		if v.CanSet() {
			v.SetString(r.text(v.String()))
		}
	}
}

// record keeps the recorded output and replaces a changed record's state
// hash with the hash of the redacted, verified post-step state.
func (r *redactor) record(raw []byte) ([]byte, error) {
	before := r.n
	clean, err := r.json(raw)
	if err != nil || r.n == before {
		return clean, err
	}
	var source dlog.Record
	if err := json.Unmarshal(raw, &source); err != nil {
		return nil, err
	}
	if source.StateHash == "" || source.Params == nil || source.State == nil || source.In == nil {
		return clean, nil
	}
	var exported dlog.Record
	if err := json.Unmarshal(clean, &exported); err != nil {
		return nil, err
	}
	exported.StateHash = r.redactedStateHash(source)
	return json.Marshal(exported)
}

func (r *redactor) redactedStateHash(source dlog.Record) (hash string) {
	// Keep an explicit replay mismatch when the source state cannot be
	// verified. Do not copy its unredacted digest into the export.
	const unverified = "unverified-original-state"
	count := r.n
	defer func() {
		r.n = count
		if recover() != nil {
			hash = unverified
		}
	}()
	next, _ := policy.Step(*source.Params, *source.State, *source.In)
	if dlog.StateHash(next) != source.StateHash {
		return unverified
	}
	data, err := json.Marshal(next)
	if err != nil {
		return unverified
	}
	clean, err := r.json(data)
	if err != nil {
		return unverified
	}
	var redacted policy.State
	if err := json.Unmarshal(clean, &redacted); err != nil {
		return unverified
	}
	return dlog.StateHash(redacted)
}

// redact redacts b: its strings and the raw status and records Save
// writes. The job keys to rewrite come first, from every argv and job key
// in the window (Collect) and in the raw status and records, so that a key
// goes from a record even when its argv is only in the status.
func (b *Brief) redact() {
	r := newRedactor()
	for _, a := range b.seenArgv {
		r.argv(a)
	}
	for _, k := range b.seenKeys {
		r.jobKey(k)
	}
	r.learn(append([][]byte{b.rawStatus}, b.rawRecords...)...)
	if len(b.rawStatus) > 0 {
		if j, err := r.json(b.rawStatus); err != nil {
			b.rawStatus = nil // never write what could not be redacted
		} else {
			b.rawStatus = j
		}
	}
	for i, raw := range b.rawRecords {
		if j, err := r.record(raw); err != nil {
			b.rawRecords[i] = nil
		} else {
			b.rawRecords[i] = j
		}
	}
	r.fields(reflect.ValueOf(b))
	b.red = r
	b.Redactions += r.n
	r.n = 0
}

// redactMarkdown redacts md outside its ```json blocks: those hold JSON
// made from the redacted records, and the text rules must not read JSON.
func (b *Brief) redactMarkdown(md string) string {
	r := b.red
	if r == nil {
		r = newRedactor()
	}
	const open, closing = "```json\n", "\n```"
	var out strings.Builder
	for {
		i := strings.Index(md, open)
		if i < 0 {
			break
		}
		j := strings.Index(md[i+len(open):], closing)
		if j < 0 {
			break
		}
		end := i + len(open) + j + len(closing)
		out.WriteString(r.text(md[:i]))
		out.WriteString(md[i:end])
		md = md[end:]
	}
	out.WriteString(r.text(md))
	// Count the last rendering only: Render runs again after a failed Save.
	b.Redactions += r.n - b.mdRed
	b.mdRed, r.n = r.n, 0
	return out.String()
}
