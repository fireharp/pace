package main

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fireharp/pace/internal/brief"
	"github.com/fireharp/pace/internal/brief/brieftest"
	"github.com/fireharp/pace/internal/dlog"
	"github.com/fireharp/pace/internal/proto"
)

// briefEnv: a test env with the synthetic 22:40 incident in its log dir and
// delivery that only records what it would run.
func briefEnv(t *testing.T) (*testEnv, brieftest.Incident, *[]string) {
	te := newTestEnv(t)
	logs := filepath.Join(te.home, "logs")
	// Align the fixture with the policy's minute boundaries for growth sampling.
	inc, err := brieftest.WriteIncident(logs, time.Now().Add(-30*time.Minute).Truncate(time.Minute), dlog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	oldSys, oldCmd := briefSys, briefCmdlines
	briefSys = func() brief.Sys {
		return brief.Sys{GOOS: "darwin", Home: te.home,
			Exists: func(p string) bool { return p == "/Applications/Claude.app" },
			Run: func(_ []byte, name string, args ...string) error {
				calls = append(calls, name+" "+strings.Join(args, " "))
				return nil
			}}
	}
	briefCmdlines = func([]int) map[int]brief.Cmdline { return nil }
	t.Cleanup(func() { briefSys, briefCmdlines = oldSys, oldCmd })
	return te, inc, &calls
}

func TestBriefStdout(t *testing.T) {
	te, inc, calls := briefEnv(t)
	seq := strconv.FormatInt(inc.AnchorSeq, 10)
	// The daemon is down: the brief still comes, with a note.
	if code := te.run("brief", "--log-dir", inc.Dir, "--seq", seq, "--folder", "/src/pace"); code != exitOK {
		t.Fatalf("exit %d: %s", code, te.err)
	}
	md := te.out.String()
	for _, want := range []string{"# pace brief: ", "python3.12 (pg 4489)", "the first pressure victim is python3.12", "daemon did not answer", "/src/pace", "## Done when"} {
		if !strings.Contains(md, want) {
			t.Errorf("brief lacks %q", want)
		}
	}
	if len(*calls) != 0 {
		t.Errorf("stdout delivery ran %v", *calls)
	}
	saved, _ := filepath.Glob(filepath.Join(inc.Dir, "briefs", "brief-*"))
	if len(saved) != 2 { // .md and .records.jsonl (no status: daemon down)
		t.Errorf("saved %v", saved)
	}
	if code := te.run("brief", "--log-dir", inc.Dir, "--seq", "999999"); code != exitUsage {
		t.Errorf("unknown seq: exit %d", code)
	}
	if code := te.run("brief", "--log-dir", inc.Dir, "--to", "slack"); code != exitUsage {
		t.Errorf("unknown target: exit %d", code)
	}
}

func TestBriefDesktopJSON(t *testing.T) {
	te, inc, calls := briefEnv(t)
	startDaemon(t, te.sock, proto.Status{V: 1, TS: time.Now().UnixMilli(), Version: "v-test", Mode: "observe", Pressure: "normal"}, nil)
	t.Setenv("PACE_BRIEF_FOLDER", "/src/from-env")
	code := te.run("brief", "--log-dir", inc.Dir, "--at", "last-alert", "--to", "desktop", "--json", "--window", "11m")
	if code != exitOK {
		t.Fatalf("exit %d: %s", code, te.err)
	}
	var out struct {
		Title    string        `json:"title"`
		Path     string        `json:"path"`
		Markdown string        `json:"markdown"`
		Delivery *brief.Result `json:"delivery"`
		Status   *brief.StatusSnap
	}
	if err := json.Unmarshal(te.out.Bytes(), &out); err != nil {
		t.Fatalf("%v: %s", err, te.out)
	}
	if out.Delivery == nil || out.Delivery.To != "desktop" || !out.Delivery.Whole || out.Status == nil || out.Status.Mode != "observe" {
		t.Fatalf("delivery = %+v status = %+v", out.Delivery, out.Status)
	}
	if len(*calls) != 1 || !strings.HasPrefix((*calls)[0], "/usr/bin/open claude://code/new?q=") {
		t.Fatalf("calls = %v", *calls)
	}
	u, err := url.Parse(strings.TrimPrefix((*calls)[0], "/usr/bin/open "))
	if err != nil || u.Query().Get("q") != out.Markdown || u.Query().Get("folder") != "/src/from-env" {
		t.Errorf("deep link query = %v (%v)", u.Query(), err)
	}
	md, err := os.ReadFile(out.Path)
	if err != nil || string(md) != out.Markdown {
		t.Errorf("saved brief differs from the one sent (%v)", err)
	}
	if !strings.Contains(te.err.String(), "pace brief: ") || !strings.Contains(te.err.String(), "press Enter") {
		t.Errorf("stderr = %q", te.err)
	}
}

// Secrets in a job's argv (status and a submit record) and in a live
// command line go from `pace brief --json` and the saved files, which stay
// valid JSON.
func TestBriefJSONRedacted(t *testing.T) {
	te, inc, _ := briefEnv(t)
	if err := brieftest.InjectSubmit(inc.Dir, inc.AnchorSeq, brieftest.SecretArgv); err != nil {
		t.Fatal(err)
	}
	briefCmdlines = func([]int) map[int]brief.Cmdline {
		return map[int]brief.Cmdline{4489: {Comm: "python3.12", Args: brieftest.SecretCmdline}}
	}
	startDaemon(t, te.sock, proto.Status{V: 1, TS: time.Now().UnixMilli(), Mode: "observe", Pressure: "normal",
		Running: []proto.JobStatus{{ID: "j-secret", State: "running", Argv: brieftest.SecretArgv}}}, nil)
	if code := te.run("brief", "--log-dir", inc.Dir, "--seq", strconv.FormatInt(inc.AnchorSeq, 10), "--json"); code != exitOK {
		t.Fatalf("exit %d: %s", code, te.err)
	}
	if !json.Valid(te.out.Bytes()) {
		t.Fatalf("--json output is not valid JSON: %s", te.out)
	}
	var out struct {
		Path        string `json:"path"`
		RecordsPath string `json:"records_path"`
		StatusPath  string `json:"status_path"`
	}
	if err := json.Unmarshal(te.out.Bytes(), &out); err != nil || out.StatusPath == "" || out.RecordsPath == "" {
		t.Fatalf("paths %+v (%v)", out, err)
	}
	all := map[string][]byte{"--json": te.out.Bytes()}
	for _, p := range []string{out.Path, out.RecordsPath, out.StatusPath} {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		all[p] = b
	}
	if !json.Valid(all[out.StatusPath]) {
		t.Errorf("status file is not valid JSON: %s", all[out.StatusPath])
	}
	for _, l := range strings.Split(strings.TrimSpace(string(all[out.RecordsPath])), "\n") {
		if !json.Valid([]byte(l)) {
			t.Errorf("records line is not valid JSON: %s", l)
		}
	}
	for name, b := range all {
		for _, s := range brieftest.SecretValues {
			esc, _ := json.Marshal(s)
			if strings.Contains(string(b), s) || strings.Contains(string(b), string(esc[1:len(esc)-1])) {
				t.Errorf("%s holds %q", name, s)
			}
		}
	}
}

// A save that fails: the brief printed and delivered lists no file that
// was not written.
func TestBriefSaveFails(t *testing.T) {
	te, inc, _ := briefEnv(t)
	if err := os.WriteFile(filepath.Join(inc.Dir, "briefs"), nil, 0o600); err != nil {
		t.Fatal(err) // a file where the briefs dir goes
	}
	if code := te.run("brief", "--log-dir", inc.Dir, "--seq", strconv.FormatInt(inc.AnchorSeq, 10), "--json"); code != exitOK {
		t.Fatalf("exit %d: %s", code, te.err)
	}
	var out struct {
		Path        string `json:"path"`
		RecordsPath string `json:"records_path"`
		Markdown    string `json:"markdown"`
	}
	if err := json.Unmarshal(te.out.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Path != "" || out.RecordsPath != "" || strings.Contains(out.Markdown, filepath.Join(inc.Dir, "briefs")) || strings.Contains(out.Markdown, "`: this brief") {
		t.Errorf("paths %q %q; markdown files: %s", out.Path, out.RecordsPath, out.Markdown[strings.Index(out.Markdown, "## Files"):])
	}
	if !strings.Contains(te.err.String(), "cannot save") {
		t.Errorf("stderr = %q", te.err)
	}
}

// --no-save with a deep link the brief does not fit: the prompt holds the
// brief's first part and says it was not saved, never an empty path.
func TestBriefNoSaveCLI(t *testing.T) {
	te, inc, calls := briefEnv(t)
	briefSys = func() brief.Sys {
		return brief.Sys{GOOS: "darwin", Home: te.home,
			Exists: func(p string) bool { return p == filepath.Join(te.home, "Applications/Claude Code URL Handler.app") },
			Run: func(_ []byte, name string, args ...string) error {
				*calls = append(*calls, name+" "+strings.Join(args, " "))
				return nil
			}}
	}
	if code := te.run("brief", "--log-dir", inc.Dir, "--seq", strconv.FormatInt(inc.AnchorSeq, 10), "--no-save", "--to", "cli"); code != exitOK {
		t.Fatalf("exit %d: %s", code, te.err)
	}
	if len(*calls) == 0 || !strings.HasPrefix((*calls)[0], "/usr/bin/open claude-cli://open?q=") {
		t.Fatalf("calls = %v", *calls)
	}
	u, _ := url.Parse(strings.TrimPrefix((*calls)[0], "/usr/bin/open "))
	q := u.Query().Get("q")
	if len(q) > brief.CLIPromptMax || !strings.Contains(q, "not saved") || !strings.Contains(q, "# pace brief: ") || strings.Contains(q, "first: .") {
		t.Errorf("prompt (%d bytes) = %q", len(q), q[:min(len(q), 300)])
	}
	if saved, _ := filepath.Glob(filepath.Join(inc.Dir, "briefs", "*")); len(saved) != 0 {
		t.Errorf("--no-save wrote %v", saved)
	}
	if !strings.Contains(te.err.String(), "not saved") {
		t.Errorf("stderr = %q", te.err)
	}
}
