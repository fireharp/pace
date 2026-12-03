package brief

import (
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fireharp/pace/internal/brief/brieftest"
	"github.com/fireharp/pace/internal/dlog"
	"github.com/fireharp/pace/internal/proto"
)

var start = time.Date(2026, 11, 26, 22, 30, 21, 0, time.Local)

func incident(t *testing.T, opts dlog.Options) brieftest.Incident {
	t.Helper()
	inc, err := brieftest.WriteIncident(t.TempDir(), start, opts)
	if err != nil {
		t.Fatal(err)
	}
	return inc
}

func collect(t *testing.T, o Options) *Brief {
	t.Helper()
	if o.Now.IsZero() {
		o.Now = start.Add(time.Hour)
	}
	if o.Host == "" {
		o.Host = "mbp"
	}
	b, err := Collect(o)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestIncidentBrief(t *testing.T) {
	inc := incident(t, dlog.Options{})
	b := collect(t, Options{LogDir: inc.Dir, Seq: inc.AnchorSeq, Version: "test", Folder: "/src/pace", Before: 11 * time.Minute})

	if b.Source.Kind != "seq" || b.Source.Seq != inc.AnchorSeq || b.Source.AnchorTS != inc.AnchorTS {
		t.Fatalf("source = %+v, want seq %d at %d", b.Source, inc.AnchorSeq, inc.AnchorTS)
	}
	if b.Source.Records != inc.Records {
		t.Errorf("records in window = %d, want all %d", b.Source.Records, inc.Records)
	}
	if b.Machine == nil || b.Machine.KernelLevel != 4 || b.Machine.Pressure != proto.LevelCritical {
		t.Fatalf("machine at anchor = %+v, want kernel level 4, critical", b.Machine)
	}
	g := grower(b)
	if g == nil || g.PGID != inc.BuildPGID || g.GrowBytes < 8*brieftest.GiB {
		t.Fatalf("grower = %+v, want pg %d grown by > 8G", g, inc.BuildPGID)
	}
	if b.Order == nil || len(b.Order.Ranked) == 0 || b.Order.Ranked[0].PGID != inc.BuildPGID || !b.Order.Ranked[0].Chosen {
		t.Fatalf("victim order = %+v, want the growing build group %d first and chosen", b.Order, inc.BuildPGID)
	}
	if n := orderRank(b, g.Key, g.PGID); n != 1 {
		t.Errorf("build's rank in the victim order = %d, want 1", n)
	}
	if _, _, ok := victimMismatch(b); ok {
		t.Error("critical replay should select the growing build first")
	}
	if !strings.Contains(b.Title, "python3.12 (pg 4489)") || strings.Contains(b.Title, "wrong process") {
		t.Errorf("title = %q", b.Title)
	}
	if !strings.Contains(b.Task, "check pace's decisions") {
		t.Errorf("task = %q", b.Task)
	}
	if len(b.Timeline) == 0 || len(b.Timeline) > DefaultRows {
		t.Fatalf("timeline has %d rows", len(b.Timeline))
	}
	anchorRow := false
	for _, r := range b.Timeline {
		if r.Seq == inc.AnchorSeq && strings.Contains(r.Why, "anchor") {
			anchorRow = true
		}
	}
	if !anchorRow {
		t.Error("timeline lacks the anchor row")
	}
	if len(b.KeyRecords) == 0 || len(b.KeyRecords) > 4 {
		t.Fatalf("key records = %+v", b.KeyRecords)
	}
	if len(b.Alerts) == 0 || b.Alerts[0].Line != "INFO memory pressure" {
		t.Errorf("alerts = %+v, want memory pressure lines folded", b.Alerts)
	}
	if b.WhatIf == nil || b.WhatIf.Steps != inc.Records || b.WhatIf.Error != "" {
		t.Errorf("what-if = %+v", b.WhatIf)
	}
	if first := firstKill(b); first == nil || first.PGID != inc.BuildPGID || first.Signal != "SIGTERM" || first.Seq != inc.AnchorSeq {
		t.Errorf("first pressure action should be the critical build SIGTERM: %+v", b.WhatIf.Actions)
	}

	md := Render(b)
	if len(md) > DefaultMaxChars {
		t.Errorf("markdown is %d chars, over %d", len(md), DefaultMaxChars)
	}
	for _, want := range []string{
		"# pace brief: ", "## Task", "## Observation", "## What the data shows", "## What pace concluded",
		"## What enforce mode would do", "### Victim order at critical", "### Timeline", "### Largest process groups",
		"## Files", "## How to replay", "## Constraints", "## Done when",
		"Never run the stress suite", "out of observe mode", "pace replay",
		"/src/pace", "disclaimer",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q", want)
		}
	}
}

func TestSaveAndReplay(t *testing.T) {
	inc := incident(t, dlog.Options{})
	b := collect(t, Options{LogDir: inc.Dir, Seq: inc.AnchorSeq, StatusJSON: []byte(`{"v":1,"ts":1,"mode":"observe","pressure":"warn","exhaustion":{"active":true,"level":"critical","msg":"kernel memory pressure critical 0s ago","would":"Enforce mode would stop disclaimer"}}`)})
	out := filepath.Join(inc.Dir, "briefs")
	b.SetPaths(out)
	md := Render(b)
	if err := b.Save(md); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{b.Path, b.RecordsPath, b.StatusPath} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %v, want 0600", p, fi.Mode().Perm())
		}
	}
	if !strings.Contains(md, b.RecordsPath) || !strings.Contains(md, "exhaustion") && !strings.Contains(md, "Exhaustion") {
		t.Error("markdown lacks the records path or the status exhaustion")
	}
	if b.Status == nil || b.Status.ExhaustionLevel != "critical" || !b.Status.ExhaustionActive {
		t.Errorf("status = %+v, want exhaustion from the newer status field", b.Status)
	}
	// The kept records replay cleanly with the policy that wrote them.
	rep, err := dlog.Replay([]string{b.RecordsPath}, nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	steps := 0
	for _, k := range b.KeyRecords {
		if k.Kind == dlog.KindStep {
			steps++
		}
	}
	if rep.Records != len(b.KeyRecords) || rep.Replayed != steps || steps == 0 || rep.Mismatches != 0 {
		t.Errorf("replay = %+v, want %d records, %d steps replayed, 0 mismatches", rep, len(b.KeyRecords), steps)
	}
	var j map[string]any
	if err := json.Unmarshal(b.JSON(), &j); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"title", "source", "timeline", "units", "victim_order", "what_if", "findings", "task", "files", "replay", "constraints", "done", "records_path"} {
		if _, ok := j[k]; !ok {
			t.Errorf("JSON lacks %q", k)
		}
	}
}

// A Save that fails after it wrote some files removes them and clears the
// paths, and the brief rendered again lists no file that is not there; the
// redaction count is not counted twice.
func TestSaveFailure(t *testing.T) {
	inc := incident(t, dlog.Options{})
	b := collect(t, Options{LogDir: inc.Dir, Seq: inc.AnchorSeq, StatusJSON: []byte(`{"v":1,"ts":1,"mode":"observe","pressure":"warn","running":[{"id":"j1","state":"running","argv":["x","--token","abc"]}]}`)})
	out := filepath.Join(inc.Dir, "briefs")
	b.SetPaths(out)
	md := Render(b)
	if !strings.Contains(md, b.Path) || !strings.Contains(md, b.RecordsPath) || !strings.Contains(md, b.StatusPath) {
		t.Fatal("setup: the brief lacks its paths")
	}
	// The .md path is a directory: the records and the status are written,
	// then the brief is not.
	if err := os.MkdirAll(b.Path, 0o700); err != nil {
		t.Fatal(err)
	}
	redactions := b.Redactions
	if err := b.Save(md); err == nil {
		t.Fatal("Save succeeded")
	}
	if b.Path != "" || b.RecordsPath != "" || b.StatusPath != "" {
		t.Errorf("paths kept: %q %q %q", b.Path, b.RecordsPath, b.StatusPath)
	}
	left, _ := filepath.Glob(filepath.Join(out, "brief-*.*"))
	for _, p := range left {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			t.Errorf("Save left %s", p)
		}
	}
	md = Render(b)
	if strings.Contains(md, out) || strings.Contains(md, "`: this brief") {
		t.Errorf("the brief lists files that were not written:\n%s", md[strings.Index(md, "## Files"):])
	}
	if b.Redactions != redactions {
		t.Errorf("redactions %d after rendering again, want %d", b.Redactions, redactions)
	}
	if p, _ := Prompt(b, md, 3000); !strings.Contains(p, "not saved") || strings.Contains(p, out) {
		t.Errorf("prompt names a file: %q", p[:min(len(p), 300)])
	}
}

// A second brief for the same anchor whose write fails partway (a full
// disk) leaves the first brief's files whole and no partial or temporary
// file behind.
func TestSaveFailureKeepsEarlierBrief(t *testing.T) {
	inc := incident(t, dlog.Options{})
	opts := Options{LogDir: inc.Dir, Seq: inc.AnchorSeq, StatusJSON: []byte(`{"v":1,"ts":1,"mode":"observe","pressure":"warn"}`)}
	out := filepath.Join(inc.Dir, "briefs")
	first := collect(t, opts)
	first.SetPaths(out)
	if err := first.Save(Render(first)); err != nil {
		t.Fatal(err)
	}
	paths := []string{first.Path, first.RecordsPath, first.StatusPath}
	before := map[string]string{}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		before[p] = string(data)
	}

	second := collect(t, opts)
	second.SetPaths(out)
	if second.Path != first.Path {
		t.Fatalf("setup: paths differ: %q %q", second.Path, first.Path)
	}
	md := Render(second) + "\nsecond run\n"
	orig := saveWrite
	defer func() { saveWrite = orig }()
	saveWrite = func(f *os.File, data []byte) (int, error) {
		if string(data) != md {
			return f.Write(data)
		}
		n, _ := f.Write(data[:len(data)/2])
		return n, syscall.ENOSPC
	}
	if err := second.Save(md); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("Save = %v, want ENOSPC", err)
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil || string(data) != before[p] {
			t.Errorf("%s changed (err %v)", p, err)
		}
	}
	entries, _ := os.ReadDir(out)
	if len(entries) != len(paths) {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("briefs dir holds %v, want only the first brief's files", names)
	}
	if second.Path != "" || second.RecordsPath != "" || second.StatusPath != "" {
		t.Errorf("paths kept: %q %q %q", second.Path, second.RecordsPath, second.StatusPath)
	}
}

func TestWindowAcrossRotation(t *testing.T) {
	inc := incident(t, dlog.Options{MaxBytes: 16 << 10})
	files := dlog.LogFiles(inc.Dir)
	if len(files) < 2 {
		t.Fatalf("want rotated files, got %v", files)
	}
	b := collect(t, Options{LogDir: inc.Dir, At: time.UnixMilli(inc.AnchorTS).Format("2006-01-02 15:04:05"), Before: 11 * time.Minute})
	if b.Source.Records != inc.Records {
		t.Errorf("records = %d, want %d from %d files", b.Source.Records, inc.Records, len(files))
	}
	// A narrow window reads only what it covers.
	b = collect(t, Options{LogDir: inc.Dir, At: itoa(inc.AnchorTS), Before: time.Minute, After: -1})
	for _, r := range b.Timeline {
		if r.TS < inc.AnchorTS-60_000 || r.TS > inc.AnchorTS {
			t.Errorf("row %d at %d outside the window", r.Seq, r.TS)
		}
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestAnchors(t *testing.T) {
	inc := incident(t, dlog.Options{})
	// last-alert: the first line of the newest burst of severe alerts.
	b := collect(t, Options{LogDir: inc.Dir, At: "last-alert"})
	if b.Source.Kind != "last-alert" || b.Source.AnchorTS != inc.AnchorTS {
		t.Errorf("last-alert anchor = %+v, want %d", b.Source, inc.AnchorTS)
	}
	// auto, 5 minutes after: the recent alert burst.
	b = collect(t, Options{LogDir: inc.Dir, Now: time.UnixMilli(inc.LastTS).Add(5 * time.Minute)})
	if b.Source.Kind != "last-alert" {
		t.Errorf("auto soon after = %s, want last-alert", b.Source.Kind)
	}
	// auto, hours later and calm: now.
	b = collect(t, Options{LogDir: inc.Dir, StatusJSON: []byte(`{"pressure":"normal"}`)})
	if b.Source.Kind != "now" {
		t.Errorf("auto later = %s, want now", b.Source.Kind)
	}
	// auto with pressure now: now.
	b = collect(t, Options{LogDir: inc.Dir, Now: time.UnixMilli(inc.LastTS).Add(time.Minute), StatusJSON: []byte(`{"pressure":"critical"}`)})
	if b.Source.Kind != "now" || b.Source.Records == 0 {
		t.Errorf("auto under pressure = %+v, want now with records", b.Source)
	}
	if _, err := Collect(Options{LogDir: inc.Dir, Seq: 99999, Now: start}); err == nil {
		t.Error("unknown seq: no error")
	}
	if _, err := Collect(Options{LogDir: inc.Dir, At: "yesterday-ish", Now: start}); err == nil {
		t.Error("bad --at: no error")
	}
	// An empty log dir still gives a brief, with a gap note.
	b = collect(t, Options{LogDir: t.TempDir(), At: "now"})
	if len(b.Notes) == 0 || b.Machine != nil {
		t.Errorf("empty dir: notes=%v machine=%v", b.Notes, b.Machine)
	}
	if md := Render(b); !strings.Contains(md, "## Gaps in the evidence") {
		t.Error("empty dir: no gaps section")
	}
}

func TestParseTime(t *testing.T) {
	now := time.Date(2026, 11, 26, 23, 0, 0, 0, time.Local)
	for in, want := range map[string]time.Time{
		"22:40:26":             time.Date(2026, 11, 26, 22, 40, 26, 0, time.Local),
		"22:40":                time.Date(2026, 11, 26, 22, 40, 0, 0, time.Local),
		"23:30":                time.Date(2026, 11, 25, 23, 30, 0, 0, time.Local), // future -> yesterday
		"2026-11-26 22:40:26":  time.Date(2026, 11, 26, 22, 40, 26, 0, time.Local),
		"1795729226763":        time.UnixMilli(1795729226763),
		"1795729226":           time.Unix(1795729226, 0),
		"2026-11-26T21:40:26Z": time.Date(2026, 11, 26, 21, 40, 26, 0, time.UTC),
	} {
		got, err := ParseTime(in, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("ParseTime(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
}

func TestCmdlines(t *testing.T) {
	inc := incident(t, dlog.Options{})
	o := Options{LogDir: inc.Dir, Seq: inc.AnchorSeq, Cmdlines: func(pg []int) map[int]Cmdline {
		return map[int]Cmdline{
			4489:  {Comm: "/usr/bin/python3.12", Args: "python3 build.py --check --token=abcdef123456 GITHUB_TOKEN=ghp_abcdefghijklmnopqrstuvwxyz0123"},
			28842: {Comm: "someotherapp", Args: "reused pid"}, // the group is gone: pid reused
		}
	}}
	b := collect(t, o)
	var build, young *UnitRow
	for i := range b.Units {
		switch b.Units[i].PGID {
		case 4489:
			build = &b.Units[i]
		case 28842:
			young = &b.Units[i]
		}
	}
	if build == nil || !strings.Contains(build.Cmdline, "build.py --check") || strings.Contains(build.Cmdline, "abcdef123456") || strings.Contains(build.Cmdline, "ghp_") {
		t.Errorf("build cmdline = %+v", build)
	}
	if young == nil || young.Cmdline != "" {
		t.Errorf("reused pid got a cmdline: %+v", young)
	}
}

func TestRedact(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"curl -H 'Authorization: Bearer abcdefghijkl123' x", "curl -H 'Authorization: Bearer [REDACTED]' x"},
		{"tool --password=hunter22 --verbose", "tool --password=[REDACTED] --verbose"},
		{"tool --api-key sk1234567890 run", "tool --api-key [REDACTED] run"},
		{"env AWS_SECRET_ACCESS_KEY=abc/def+ghi python x.py", "env AWS_SECRET_ACCESS_KEY=[REDACTED] python x.py"},
		{"git clone https://user:s3cret@github.com/x/y", "git clone https://user:[REDACTED]@github.com/x/y"},
		{"export KEY sk-ant-api03-abcdefghijklmnopqrstuv", "export KEY [REDACTED]"},
		{"x ghp_abcdefghijklmnopqrstuvwxyz0123 y", "x [REDACTED] y"},
		{"id AKIAABCDEFGHIJKLMNOP", "id [REDACTED]"},
		{`{"token":"abc.def"}`, `{"token":"[REDACTED]"}`},
		{"jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N", "jwt [REDACTED]"},
		// Left alone.
		{"cfg sha256:a9cccbadf741fb66d055102021bab06de8181f021dfbdd098d73884a5c340266", "cfg sha256:a9cccbadf741fb66d055102021bab06de8181f021dfbdd098d73884a5c340266"},
		{"python3 build.py --check", "python3 build.py --check"},
		{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"},
		{"memory pressure critical", "memory pressure critical"},
	} {
		got, n := Redact(c.in)
		if got != c.want {
			t.Errorf("Redact(%q) = %q, want %q", c.in, got, c.want)
		}
		if (n > 0) != (c.in != c.want) {
			t.Errorf("Redact(%q) count %d", c.in, n)
		}
		if again, n2 := Redact(got); again != got || n2 != 0 {
			t.Errorf("Redact not idempotent on %q: %q (%d)", got, again, n2)
		}
	}
}

// fakeSys records what delivery runs.
type fakeSys struct {
	calls []string
	stdin [][]byte
	have  map[string]bool
}

func (f *fakeSys) sys(goos string) Sys {
	return Sys{GOOS: goos, Home: "/Users/u",
		Exists: func(p string) bool { return f.have[p] },
		Run: func(stdin []byte, name string, args ...string) error {
			f.calls = append(f.calls, name+" "+strings.Join(args, " "))
			f.stdin = append(f.stdin, stdin)
			return nil
		}}
}

func TestDeliver(t *testing.T) {
	b := &Brief{Title: "memory pressure critical", Task: "fix it", Path: "/logs/briefs/brief-1.md", RecordsPath: "/logs/briefs/brief-1.records.jsonl", Findings: []string{"grew"}}
	small := "# pace brief\n\nshort & sweet + 100%"
	big := strings.Repeat("x", DesktopPromptMax+10)

	f := &fakeSys{have: map[string]bool{"/Applications/Claude.app": true}}
	s := f.sys("darwin")
	if got := s.Resolve(ToAuto); got != ToDesktop {
		t.Errorf("auto with Claude Desktop = %s", got)
	}
	r, err := Deliver(s, b, small, ToAuto, "/src/pace")
	if err != nil || !r.Whole || len(f.calls) != 1 {
		t.Fatalf("desktop: %+v %v %v", r, err, f.calls)
	}
	u, err := url.Parse(strings.TrimPrefix(f.calls[0], "/usr/bin/open "))
	if err != nil || u.Scheme != "claude" || u.Host != "code" || u.Path != "/new" {
		t.Fatalf("desktop url = %q (%v)", f.calls[0], err)
	}
	if q := u.Query(); q.Get("q") != small || q.Get("folder") != "/src/pace" {
		t.Errorf("desktop query = %v", q)
	}
	if strings.Contains(u.RawQuery, "+") {
		t.Errorf("spaces must be %%20, not +: %s", u.RawQuery)
	}

	// Over the limit: a pointer prompt, the whole brief on the clipboard.
	f.calls, f.stdin = nil, nil
	r, err = Deliver(s, b, big, ToDesktop, "")
	if err != nil || r.Whole || len(f.calls) != 2 || !strings.HasPrefix(f.calls[1], "/usr/bin/pbcopy") || string(f.stdin[1]) != big {
		t.Fatalf("desktop big: %+v %v %v", r, err, f.calls)
	}
	u, _ = url.Parse(strings.TrimPrefix(f.calls[0], "/usr/bin/open "))
	if q := u.Query().Get("q"); len(q) > DesktopPromptMax || !strings.Contains(q, b.Path) || !strings.Contains(q, "fix it") || u.Query().Has("folder") {
		t.Errorf("pointer prompt = %q", q)
	}

	// cli: not registered -> error; registered -> claude-cli:// with cwd.
	if _, err := Deliver(s, b, small, ToCLI, "/src"); err == nil {
		t.Error("cli without handler: no error")
	}
	f.have["/Users/u/Applications/Claude Code URL Handler.app"] = true
	f.calls = nil
	if _, err := Deliver(s, b, small, ToCLI, "/src"); err != nil || !strings.HasPrefix(f.calls[0], "/usr/bin/open claude-cli://open?q=") || !strings.Contains(f.calls[0], "&cwd=%2Fsrc") {
		t.Errorf("cli: %v %v", err, f.calls)
	}
	if p, whole := Prompt(b, strings.Repeat("y", CLIPromptMax+1), CLIPromptMax); whole || len(p) > CLIPromptMax {
		t.Errorf("cli prompt %d chars whole=%v", len(p), whole)
	}

	// clipboard: pbcopy + notification.
	f.calls, f.stdin = nil, nil
	if _, err := Deliver(s, b, small, ToClipboard, ""); err != nil || len(f.calls) != 2 || string(f.stdin[0]) != small || !strings.HasPrefix(f.calls[1], "/usr/bin/osascript") {
		t.Errorf("clipboard: %v %v", err, f.calls)
	}
	// auto falls back: no Desktop -> cli -> clipboard; Linux -> file.
	f.have = map[string]bool{}
	if got := f.sys("darwin").Resolve(ToAuto); got != ToClipboard {
		t.Errorf("auto bare mac = %s", got)
	}
	if got := f.sys("linux").Resolve(ToAuto); got != ToFile {
		t.Errorf("auto linux = %s", got)
	}
	if _, err := Deliver(f.sys("linux"), b, small, ToDesktop, ""); err == nil {
		t.Error("desktop on linux: no error")
	}
	if _, err := Deliver(f.sys("darwin"), b, small, ToDesktop, ""); err == nil {
		t.Error("desktop not installed: no error")
	}
	f.calls = nil
	if r, err := Deliver(f.sys("darwin"), b, small, ToFile, ""); err != nil || f.calls[0] != "/usr/bin/open "+b.Path || !r.Whole {
		t.Errorf("file: %v %v", err, f.calls)
	}
}
