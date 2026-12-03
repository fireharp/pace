package brief

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/fireharp/pace/internal/brief/brieftest"
	"github.com/fireharp/pace/internal/dlog"
	"github.com/fireharp/pace/internal/policy"
	"github.com/fireharp/pace/internal/proto"
)

func TestRedactQuoted(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`deploy --token "abc def" now`, `deploy --token "[REDACTED]" now`},
		{`x --password="zz secret" y`, `x --password="[REDACTED]" y`},
		{`PGPASSWORD="hunter2 secret" psql`, `PGPASSWORD="[REDACTED]" psql`},
		{`API_KEY="a\"b c" x`, `API_KEY="[REDACTED]" x`},
		{`TOKEN='x y' z`, `TOKEN='[REDACTED]' z`},
		{`curl -H "Authorization: Bearer x" u`, `curl -H "Authorization: Bearer [REDACTED]" u`},
		{`curl -d {"token":"a \"b\" c"}`, `curl -d {"token":"[REDACTED]"}`},
	} {
		got, n := Redact(c.in)
		if got != c.want || n == 0 {
			t.Errorf("Redact(%q) = %q (%d), want %q", c.in, got, n, c.want)
		}
		if again, n2 := Redact(got); again != got || n2 != 0 {
			t.Errorf("Redact not idempotent on %q: %q (%d)", got, again, n2)
		}
	}
}

// The JSON redactor works on decoded strings: argv arrays (a flag's value
// in the next element, NAME=value elements), secret-named keys, and the
// job key pace derives from a secret argv; the result stays valid JSON.
func TestRedactJSON(t *testing.T) {
	in, _ := json.Marshal(map[string]any{
		"argv": brieftest.SecretArgv,
		"key":  "deploy abc def S3CRETONE",
		"n":    int64(1) << 60,
		"nest": []any{map[string]any{"password": "S3CRETNINE", "ok": true, "x": nil}},
	})
	r := newRedactor()
	r.learn(in)
	out, err := r.json(in)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(out) {
		t.Fatalf("invalid JSON: %s", out)
	}
	for _, s := range append(brieftest.SecretValues, "S3CRETNINE") {
		if bytes.Contains(out, []byte(s)) || bytes.Contains(out, []byte(jsonText(s))) {
			t.Errorf("%q left in %s", s, out)
		}
	}
	var got struct {
		Argv []string `json:"argv"`
		Key  string   `json:"key"`
		N    int64    `json:"n"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got.N != 1<<60 || got.Key != "deploy "+Redacted || len(got.Argv) != len(brieftest.SecretArgv) || got.Argv[0] != "deploy" || got.Argv[2] != Redacted || got.Argv[4] != "-H" {
		t.Errorf("redacted = %+v", got)
	}
	// Members keep their order.
	if !bytes.HasPrefix(out, []byte(`{"argv":[`)) {
		t.Errorf("order: %s", out)
	}
}

// jsonText is s as it reads inside an encoded JSON string.
func jsonText(s string) string {
	b, _ := json.Marshal(s)
	return string(b[1 : len(b)-1])
}

// Secrets in a job's argv (status, a submit record) and in a live command
// line go from every output: the Markdown, --json, the saved files and both
// deep link prompts. Every JSON output stays valid.
func TestRedactEveryOutput(t *testing.T) {
	inc := incident(t, dlog.Options{})
	if err := brieftest.InjectSubmit(inc.Dir, inc.AnchorSeq, brieftest.SecretArgv); err != nil {
		t.Fatal(err)
	}
	st, _ := json.Marshal(proto.Status{V: 1, TS: 1, Mode: "observe", Pressure: "warn",
		Running: []proto.JobStatus{{ID: "j-secret", Class: "default", State: "running", Argv: brieftest.SecretArgv}},
		Queued:  []proto.JobStatus{{ID: "j-q", Class: "default", State: "queued", Argv: []string{"mysql", "--password", "S3CRETONE"}}},
	})
	b := collect(t, Options{LogDir: inc.Dir, Seq: inc.AnchorSeq, StatusJSON: st, Cmdlines: func([]int) map[int]Cmdline {
		return map[int]Cmdline{4489: {Comm: "python3.12", Args: brieftest.SecretCmdline}}
	}})
	b.SetPaths(filepath.Join(inc.Dir, "briefs"))
	md := Render(b)
	if err := b.Save(md); err != nil {
		t.Fatal(err)
	}
	if b.Redactions == 0 {
		t.Error("no redactions counted")
	}
	outputs := map[string][]byte{"markdown": []byte(md), "json": b.JSON()}
	for _, p := range []string{b.Path, b.RecordsPath, b.StatusPath} {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		outputs[filepath.Base(p)] = data
	}
	pointer, _ := Prompt(b, md, 3000)
	saved := *b
	saved.Path, saved.RecordsPath, saved.StatusPath = "", "", ""
	embedded, _ := Prompt(&saved, md, 3000)
	outputs["prompt"], outputs["prompt (not saved)"] = []byte(pointer), []byte(embedded)
	for name, data := range outputs {
		for _, s := range brieftest.SecretValues {
			if bytes.Contains(data, []byte(s)) || bytes.Contains(data, []byte(jsonText(s))) {
				t.Errorf("%s holds %q", name, s)
			}
		}
	}
	if !strings.Contains(string(outputs[filepath.Base(b.RecordsPath)]), "j-secret") || !strings.Contains(string(outputs[filepath.Base(b.StatusPath)]), "j-secret") {
		t.Error("the files lack the job (the test injects nothing)")
	}
	for _, name := range []string{"json", filepath.Base(b.StatusPath)} {
		if !json.Valid(outputs[name]) {
			t.Errorf("%s is not valid JSON: %s", name, outputs[name])
		}
	}
	for i, line := range bytes.Split(bytes.TrimRight(outputs[filepath.Base(b.RecordsPath)], "\n"), []byte("\n")) {
		if !json.Valid(line) {
			t.Errorf("records line %d is not valid JSON: %s", i+1, line)
		}
	}
	// The Markdown's anchor record block is JSON too.
	if i := strings.Index(md, "```json\n"); i >= 0 {
		block := md[i+len("```json\n"):]
		if !json.Valid([]byte(block[:strings.Index(block, "\n```")])) {
			t.Error("the anchor record block is not valid JSON")
		}
	}
	// The deep link carries the redacted prompt.
	if u := DesktopURL(embedded, ""); strings.Contains(u, url.QueryEscape("S3CRET")) {
		t.Error("deep link holds a secret")
	}
}

// editRecords rewrites every record of dir's decisions.jsonl with edit.
func editRecords(t *testing.T, dir string, edit func(r *dlog.Record)) {
	t.Helper()
	path := filepath.Join(dir, "decisions.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	for _, line := range bytes.Split(bytes.TrimRight(data, "\n"), []byte("\n")) {
		var r dlog.Record
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatal(err)
		}
		edit(&r)
		if line, err = json.Marshal(r); err != nil {
			t.Fatal(err)
		}
		out = append(append(out, line...), '\n')
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
}

// addKeys gives every record's state a job and a history entry per key.
func addKeys(t *testing.T, dir string, keys ...string) {
	editRecords(t, dir, func(r *dlog.Record) {
		if r.State == nil {
			return
		}
		for i, k := range keys {
			r.State.Jobs = append(r.State.Jobs, policy.Job{ID: fmt.Sprintf("j-old%d", i), Seq: int64(1000 + i), Class: "default", Key: k, State: "running"})
			r.State.History = append(r.State.History, policy.History{Key: "key:" + k, Peaks: []int64{1 << 30}})
		}
		sort.Slice(r.State.History, func(i, j int) bool { return r.State.History[i].Key < r.State.History[j].Key })
	})
}

// briefOutputs renders and saves b and returns every output by name.
func briefOutputs(t *testing.T, b *Brief) map[string][]byte {
	t.Helper()
	md := Render(b)
	if err := b.Save(md); err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{"markdown": []byte(md), "json": b.JSON()}
	for _, p := range []string{b.Path, b.RecordsPath, b.StatusPath} {
		if data, err := os.ReadFile(p); err == nil {
			out[filepath.Base(p)] = data
		}
	}
	return out
}

func TestRedactedBriefReplaysWithStateHash(t *testing.T) {
	inc := incident(t, dlog.Options{})
	const key = "mysql hunter2x"
	editRecords(t, inc.Dir, func(r *dlog.Record) {
		if r.Kind != dlog.KindStep || r.State == nil || r.In == nil || r.Params == nil {
			return
		}
		r.State.History = append(r.State.History, policy.History{Key: "key:" + key, Peaks: []int64{1 << 30}})
		next, _ := policy.Step(*r.Params, *r.State, *r.In)
		r.StateHash = dlog.StateHash(next)
	})
	b := collect(t, Options{LogDir: inc.Dir, Seq: inc.AnchorSeq})
	b.SetPaths(filepath.Join(inc.Dir, "briefs"))
	out := briefOutputs(t, b)[filepath.Base(b.RecordsPath)]
	if bytes.Contains(out, []byte(key)) || !bytes.Contains(out, []byte("key:mysql [REDACTED]")) || !bytes.Contains(out, []byte(`"state_hash":"sha256:`)) {
		t.Fatal("expected redacted key and a state hash in the exported records")
	}
	rep, err := dlog.Replay([]string{b.RecordsPath}, nil, io.Discard)
	if err != nil || rep.Replayed == 0 || rep.Mismatches != 0 {
		t.Fatalf("redacted replay = %+v, %v", rep, err)
	}
}

func TestRedactedBriefPreservesReplayMismatches(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*dlog.Record)
		want string
	}{
		{"source hash", func(r *dlog.Record) { r.StateHash = "invalid-original-hash" }, "state_hash:"},
		{"recorded output", func(r *dlog.Record) { r.Out = &policy.Output{} }, "out."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inc := incident(t, dlog.Options{})
			editRecords(t, inc.Dir, func(r *dlog.Record) {
				if r.Seq != inc.AnchorSeq {
					return
				}
				r.State.History = append(r.State.History, policy.History{Key: "key:mysql hunter2x"})
				next, _ := policy.Step(*r.Params, *r.State, *r.In)
				r.StateHash = dlog.StateHash(next)
				tc.edit(r)
			})
			b := collect(t, Options{LogDir: inc.Dir, Seq: inc.AnchorSeq})
			b.SetPaths(filepath.Join(inc.Dir, "briefs"))
			briefOutputs(t, b)
			var diagnostics bytes.Buffer
			rep, err := dlog.Replay([]string{b.RecordsPath}, nil, &diagnostics)
			if err != nil || rep.Mismatches != 1 || !strings.Contains(diagnostics.String(), tc.want) {
				t.Fatalf("replay = %+v, %v\n%s", rep, err, &diagnostics)
			}
		})
	}
}

// A job key derived from a secret argv ("mysql --password hunter2x" keys as
// "mysql hunter2x") goes from every output even when the brief never sees
// the argv: the job finished before the window, and its key is only in the
// records' state (jobs, and the "key:" history). Ordinary keys stay.
func TestRedactJobKeyWithoutArgv(t *testing.T) {
	inc := incident(t, dlog.Options{})
	addKeys(t, inc.Dir, "mysql hunter2x", "make build", "go test")
	b := collect(t, Options{LogDir: inc.Dir, Seq: inc.AnchorSeq})
	b.SetPaths(filepath.Join(inc.Dir, "briefs"))
	outs := briefOutputs(t, b)
	for name, data := range outs {
		if bytes.Contains(data, []byte("hunter2x")) {
			t.Errorf("%s holds the secret of the job key", name)
		}
	}
	rec := string(outs[filepath.Base(b.RecordsPath)])
	for _, want := range []string{`"key:mysql [REDACTED]"`, `"key:make build"`, `"key:go test"`, `"key":"make build"`} {
		if !strings.Contains(rec, want) {
			t.Errorf("records lack %s", want)
		}
	}
	if md := string(outs["markdown"]); !strings.Contains(md, "mysql [REDACTED]") || !strings.Contains(md, "make build") {
		t.Errorf("jobs table: %s", md)
	}
}

// A secret of any length goes from a job key pace derived before it
// skipped secret flag values ("mysql pa55") when a submit in the window
// shows the argv, in a record the brief does not keep whole.
func TestRedactJobKeyShortSecret(t *testing.T) {
	inc := incident(t, dlog.Options{})
	argv := []string{"mysql", "--password", "pa55", "db"}
	if k := policy.DeriveKey(argv); k != "mysql db" {
		t.Fatalf("DeriveKey = %q", k)
	}
	addKeys(t, inc.Dir, "mysql pa55")
	first := collect(t, Options{LogDir: inc.Dir, Seq: inc.AnchorSeq})
	kept := map[int64]bool{}
	for _, k := range first.KeyRecords {
		kept[k.Seq] = true
	}
	seq := inc.AnchorSeq - 1
	for kept[seq] {
		seq--
	}
	if err := brieftest.InjectSubmit(inc.Dir, seq, argv); err != nil {
		t.Fatal(err)
	}
	b := collect(t, Options{LogDir: inc.Dir, Seq: inc.AnchorSeq})
	for _, k := range b.KeyRecords {
		if k.Seq == seq {
			t.Fatalf("setup: the submit is in key record %d", seq)
		}
	}
	if len(b.seenArgv) != 1 {
		t.Fatalf("setup: argvs in the window %q", b.seenArgv)
	}
	b.SetPaths(filepath.Join(inc.Dir, "briefs"))
	for name, data := range briefOutputs(t, b) {
		if bytes.Contains(data, []byte("pa55")) {
			t.Errorf("%s holds the short secret", name)
		}
	}
}

// Values of flags merely named like a secret (--author, --auth-mode,
// --max-tokens) go from the argv only: the brief's own words and paths
// ("observe", "critical", the user's name in every path) stay.
func TestRedactKeepsOrdinaryWords(t *testing.T) {
	home := filepath.Join(t.TempDir(), "sample-user")
	inc, err := brieftest.WriteIncident(filepath.Join(home, "logs"), start, dlog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	st, _ := json.Marshal(proto.Status{V: 1, TS: 1, Mode: "observe", Pressure: "critical", Running: []proto.JobStatus{
		{ID: "j1", Class: "default", State: "running", Argv: []string{"gh", "pr", "list", "--author", "sample-user"}},
		{ID: "j2", Class: "default", State: "running", Argv: []string{"node", "server.js", "--auth-mode", "observe"}},
		{ID: "j3", Class: "default", State: "running", Argv: []string{"aider", "--max-tokens", "critical"}},
		{ID: "j4", Class: "default", State: "running", Argv: []string{"git", "log", "--auth-type", "default"}},
	}})
	b := collect(t, Options{LogDir: inc.Dir, Seq: inc.AnchorSeq, StatusJSON: st, Folder: filepath.Join(home, "src")})
	b.SetPaths(filepath.Join(inc.Dir, "briefs"))
	outs := briefOutputs(t, b)
	md := string(outs["markdown"])
	for _, want := range []string{b.Path, b.RecordsPath, filepath.Join(home, "src"), "out of observe mode", "PACE_MODE=observe"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q", want)
		}
	}
	if b.Status.Mode != "observe" || b.Status.Pressure != "critical" || !strings.Contains(b.Title, "critical") {
		t.Errorf("status %+v, title %q", b.Status, b.Title)
	}
	var saved proto.Status
	if err := json.Unmarshal(outs[filepath.Base(b.StatusPath)], &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Mode != "observe" || saved.Pressure != "critical" || saved.Running[0].Class != "default" {
		t.Errorf("saved status %+v", saved)
	}
	if got := saved.Running[0].Argv; got[4] != Redacted {
		t.Errorf("flag value kept: %q", got)
	}
	rec := string(outs[filepath.Base(b.RecordsPath)])
	for _, want := range []string{`"mode":"observe"`, `"name":"default"`} {
		if !strings.Contains(rec, want) {
			t.Errorf("records lack %s", want)
		}
	}
}

// Keys learned before DeriveKey skipped secret flag values can still hold
// one, in every record's "key:" history long after the submit left the
// window. Such a key goes when any argv the brief sees (here a queued job
// in the status) puts its argument after a secret-named flag, or when the
// argument looks like a credential. With neither, it stays (the residual
// docs/CONTRACT.md names).
func TestRedactLegacyJobKey(t *testing.T) {
	for _, c := range []struct {
		name, key, secret string
		argv              []string
		gone              bool
	}{
		{"looks secret", "mysql c0rrecthorse9", "c0rrecthorse9", nil, true},
		{"argv seen", "mysql correcthorse", "correcthorse", []string{"/usr/bin/mysql", "-u", "me", "--password", "correcthorse", "db"}, true},
		{"flag not first", "deploy pw12345", "pw12345", []string{"deploy", "prod", "--token", "pw12345"}, true},
		{"residual", "mysql correcthorse", "correcthorse", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			inc := incident(t, dlog.Options{})
			editRecords(t, inc.Dir, func(r *dlog.Record) {
				if r.State != nil {
					r.State.History = append(r.State.History, policy.History{Key: "key:" + c.key, Peaks: []int64{1 << 30}})
					sort.Slice(r.State.History, func(i, j int) bool { return r.State.History[i].Key < r.State.History[j].Key })
				}
			})
			o := Options{LogDir: inc.Dir, Seq: inc.AnchorSeq}
			if c.argv != nil {
				o.StatusJSON, _ = json.Marshal(proto.Status{V: 1, TS: 1, Mode: "observe", Pressure: "warn",
					Queued: []proto.JobStatus{{ID: "j-q", Class: "default", State: "queued", Argv: c.argv}}})
			}
			b := collect(t, o)
			if len(b.seenArgv) != 0 {
				t.Fatalf("setup: argvs in the window %q", b.seenArgv)
			}
			b.SetPaths(filepath.Join(inc.Dir, "briefs"))
			outs := briefOutputs(t, b)
			rec := string(outs[filepath.Base(b.RecordsPath)])
			if !strings.Contains(rec, `"key:`) {
				t.Fatal("setup: the records lack the history")
			}
			for name, data := range outs {
				if c.gone && bytes.Contains(data, []byte(c.secret)) {
					t.Errorf("%s holds %q", name, c.secret)
				}
			}
			if !c.gone && !strings.Contains(rec, `"key:`+c.key+`"`) {
				t.Errorf("records lack the key %q", c.key)
			}
			if want := `"key:` + strings.Fields(c.key)[0] + ` [REDACTED]"`; c.gone && !strings.Contains(rec, want) {
				t.Errorf("records lack %s", want)
			}
		})
	}
}

// A command line from ps has no quotes: a secret's value runs to the next
// word that starts with '-', or to the end.
func TestRedactCmdline(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"tool --password my secret phrase", "tool --password [REDACTED]"},
		{"tool --password my secret phrase --check x", "tool --password [REDACTED] --check x"},
		{"tool --password hunter2 --check", "tool --password [REDACTED] --check"},
		{"tool --password=my secret -v", "tool --password=[REDACTED] -v"},
		{"env PGPASSWORD=x y psql -c 1", "env PGPASSWORD=[REDACTED] -c 1"},
		{`x --password "a b`, "x --password [REDACTED]"},
		{"mysql --password x db", "mysql --password [REDACTED]"}, // conservative
		{"make -j8 build", "make -j8 build"},
		{"curl -H Authorization: Bearer abcdefgh123 -s u", "curl -H Authorization: Bearer [REDACTED] -s u"},
		{brieftest.SecretCmdline, "python3 build.py --token [REDACTED] --check PGPASSWORD=[REDACTED] -v"},
	} {
		got, n := RedactCmdline(c.in)
		if got != c.want || (n == 0) != (c.in == c.want) {
			t.Errorf("RedactCmdline(%q) = %q (%d), want %q", c.in, got, n, c.want)
		}
		if again, n2 := RedactCmdline(got); again != got || n2 != 0 {
			t.Errorf("RedactCmdline not idempotent on %q: %q (%d)", got, again, n2)
		}
	}
	// Other text keeps the one-word rule.
	if got, _ := Redact("mysql --password x db"); got != "mysql --password [REDACTED] db" {
		t.Errorf("Redact = %q", got)
	}
}

func TestRewriteKeys(t *testing.T) {
	r := newRedactor()
	r.argv([]string{"mysql", "--password", "hunter2x", "db"})
	r.argv([]string{"go", "test", "./..."})
	r.jobKey("key:cargo build-x86v2")
	r.jobKey("make install")
	r.finish()
	for _, c := range []struct{ in, want string }{
		{"mysql hunter2x", "mysql [REDACTED]"},
		{`key:mysql hunter2x (j1)`, `key:mysql [REDACTED] (j1)`},
		{"mysql hunter2xyz", "mysql hunter2xyz"}, // another key
		{"pmysql hunter2x", "pmysql hunter2x"},
		{"hunter2x alone", "hunter2x alone"}, // the argument alone stays
		{"go test", "go test"},
		{"cargo build-x86v2", "cargo [REDACTED]"}, // no argv: looks secret
		{"make install", "make install"},
	} {
		if got := r.text(c.in); got != c.want {
			t.Errorf("text(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
