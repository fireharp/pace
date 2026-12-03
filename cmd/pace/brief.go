package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/fireharp/pace/internal/brief"
	"github.com/fireharp/pace/internal/config"
	"github.com/fireharp/pace/internal/integrate"
	"github.com/fireharp/pace/internal/units"
)

const briefHelp = `
Usage: pace brief [--at WHEN | --seq N] [--window 10m] [--to TARGET] [--json] [flags]

Turn what pace observed into a self-contained Markdown brief that a coding
agent can act on, and hand it over. The brief holds the observation with
timestamps; the evidence from pace's own data (a timeline of decision log
records, the largest process groups and their growth, the alerts, status
now); what pace concluded and what enforce mode would have done (policy.Step
re-run on the logged inputs with mode=enforce); the files and how to replay
the records; the constraints; and what done looks like.

Source (--at): auto (default: now when pressure is not normal, else the last
burst of alerts if it is under 15m old, else now), now, last-alert, a clock
time (22:40 or 22:40:26, today), "2026-11-26 22:40", RFC 3339 or unix ms.
--seq N anchors on decision log record N. The window is --window before the
anchor and --after after it.

The brief, the key records (whole, for 'pace replay') and the status are
saved in <log dir>/briefs/ (private to you; --no-save to skip).
Credential-like strings in command lines and logs are redacted. Nothing is
uploaded: every target is local.

Targets (--to):
  stdout     print the Markdown (default)
  desktop    open a new Claude Code session in Claude Desktop with the brief
             prefilled (claude://code/new; not sent until you press Enter).
             A brief over 13500 characters goes as a short prompt that
             points at the saved file (not saved: the brief's first
             part), and the brief goes to the clipboard.
  cli        the same in Claude Code in a terminal (claude-cli://open;
             5000 characters)
  clipboard  copy the Markdown and post a notification
  file       open the saved brief in the default app
  auto       desktop, else cli, else clipboard, else file

The session's folder is --folder, else $PACE_BRIEF_FOLDER, else the pace
source checkout this binary was built from (when it still exists).

Exit codes: 0 ok, 1 could not deliver, 202 usage error (e.g. unknown --seq).
`

// briefSys and briefCmdlines are replaced in tests.
var (
	briefSys      = func() brief.Sys { return brief.OSSys(runtime.GOOS) }
	briefCmdlines = brief.PSCmdlines
)

func (c *cli) cmdBrief(args []string) int {
	fs := c.newFlags("brief", briefHelp)
	at := fs.String("at", "auto", "anchor: auto, now, last-alert, a time, or unix ms")
	seq := fs.Int64("seq", 0, "anchor on this decision log record")
	window := fs.String("window", "10m", "evidence window before the anchor")
	after := fs.String("after", "1m", "evidence window after the anchor (never past now)")
	rows := fs.Int("rows", brief.DefaultRows, "timeline rows at most")
	top := fs.Int("top", brief.DefaultTop, "process groups listed")
	maxChars := fs.Int("max-chars", brief.DefaultMaxChars, "trim the evidence until the Markdown fits")
	task := fs.String("task", "", "what the agent should do (default: derived from the findings)")
	to := fs.String("to", brief.ToStdout, "stdout, desktop, cli, clipboard, file or auto")
	folder := fs.String("folder", "", "folder the agent session opens in (default $PACE_BRIEF_FOLDER, else the pace source checkout)")
	logDir := fs.String("log-dir", "", "daemon log directory (default from the config)")
	asJSON := fs.Bool("json", false, "print the brief as JSON (with the delivery result)")
	noSave := fs.Bool("no-save", false, "do not write the brief and its records to <log dir>/briefs")
	noCmd := fs.Bool("no-cmdlines", false, "do not read live command lines of the listed process groups")
	cfg := fs.String("config", "", "config file (for the socket and log paths)")
	if code, done := fs.parse(args); done {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(c.stderr, "pace brief: unexpected argument %q\n", fs.Arg(0))
		return exitUsage
	}
	before, err1 := units.ParseDuration(*window)
	aft, err2 := units.ParseDuration(*after)
	if err1 != nil || err2 != nil || before <= 0 {
		fmt.Fprintln(c.stderr, "pace brief: --window and --after take durations such as 10m or 90s")
		return exitUsage
	}
	switch *to {
	case brief.ToStdout, brief.ToDesktop, brief.ToCLI, brief.ToClipboard, brief.ToFile, brief.ToAuto:
	default:
		fmt.Fprintf(c.stderr, "pace brief: unknown --to %q (want stdout, desktop, cli, clipboard, file or auto)\n", *to)
		return exitUsage
	}
	r, cerr := c.loadConfig(*cfg)
	dir := *logDir
	if dir == "" {
		dir = r.LogDir
		if cerr != nil || dir == "" {
			dir = integrate.DefaultLogDir(c.env, runtime.GOOS)
		}
	}
	o := brief.Options{
		LogDir: dir, At: *at, Seq: *seq, Before: before, After: aft, Rows: *rows, Top: *top,
		Task: *task, MaxChars: *maxChars, Version: version, Folder: briefFolder(*folder, c.env),
	}
	if aft == 0 {
		o.After = -1 // explicit 0: nothing after the anchor
	}
	o.Host, _ = os.Hostname()
	o.Host = strings.TrimSuffix(o.Host, ".local")
	if p := c.env("PACE_CONFIG"); p != "" {
		o.ConfigPath = p
	} else if p, err := config.DefaultPath(); err == nil {
		if _, err := os.Stat(p); err == nil {
			o.ConfigPath = p
		}
	}
	if *cfg != "" {
		o.ConfigPath = *cfg
	}
	if !*noCmd {
		o.Cmdlines = briefCmdlines
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, raw, err := c.client(*cfg).Status(ctx)
	cancel()
	if err != nil {
		o.StatusErr = err.Error()
	} else {
		o.StatusJSON = raw
	}
	b, err := brief.Collect(o)
	if err != nil {
		fmt.Fprintf(c.stderr, "pace brief: %v\n", err)
		return exitUsage
	}
	if !*noSave {
		b.SetPaths(filepath.Join(dir, "briefs"))
	}
	md := brief.Render(b)
	if !*noSave {
		if err := b.Save(md); err != nil {
			fmt.Fprintf(c.stderr, "pace brief: cannot save: %v\n", err)
			// Save removed what it wrote and cleared the paths: render
			// again, so the brief lists no file that is not there.
			md = brief.Render(b)
		}
	}
	res, derr := brief.Deliver(briefSys(), b, md, *to, o.Folder)
	if *asJSON {
		out := struct {
			*brief.Brief
			Markdown string        `json:"markdown"`
			Delivery *brief.Result `json:"delivery,omitempty"`
			Error    string        `json:"delivery_error,omitempty"`
		}{Brief: b, Markdown: md}
		if *to != brief.ToStdout {
			out.Delivery = &res
		}
		if derr != nil {
			out.Error, _ = brief.Redact(derr.Error())
		}
		// The brief and the Markdown are redacted already (string by
		// string); the encoded JSON is never redacted as text.
		j, _ := json.MarshalIndent(out, "", "  ")
		fmt.Fprintln(c.stdout, string(j))
	} else if res.To == brief.ToStdout {
		fmt.Fprint(c.stdout, md)
	}
	if derr != nil {
		fmt.Fprintf(c.stderr, "pace brief: %v\n", derr)
		if b.Path != "" {
			fmt.Fprintf(c.stderr, "pace: hint: the brief is saved at %s; try --to clipboard or --to file\n", b.Path)
		}
		return exitFail
	}
	if res.To != brief.ToStdout || *asJSON {
		where := ""
		if b.Path != "" {
			where = "; saved " + b.Path
		}
		fmt.Fprintf(c.stderr, "pace brief: %s: %s%s\n", b.Title, res.Detail, where)
	}
	return exitOK
}

// briefFolder is the folder the agent session opens in.
func briefFolder(flagVal string, env integrate.Env) string {
	if flagVal != "" {
		return flagVal
	}
	if v := env("PACE_BRIEF_FOLDER"); v != "" {
		return v
	}
	return sourceCheckout()
}

// sourceCheckout is the pace source tree this binary was built from, if it
// still exists: the compiler records this file's path (unless -trimpath).
func sourceCheckout() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok || !filepath.IsAbs(file) {
		return ""
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(file))) // cmd/pace/brief.go -> root
	b, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil || !strings.Contains(string(b), "module github.com/fireharp/pace") {
		return ""
	}
	return root
}
