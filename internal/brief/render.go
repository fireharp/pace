package brief

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fireharp/pace/internal/policy"
)

// limits are how much evidence one rendering keeps.
type limits struct {
	rows, units, alerts, concluded int
	anchorJSON                     bool
}

// levels go from everything to the bare minimum; RenderFit takes the first
// that fits MaxChars.
func levels(o Options) []limits {
	return []limits{
		{o.Rows, o.Top, 12, 20, true},
		{o.Rows, o.Top, 10, 12, false},
		{min(o.Rows, 10), min(o.Top, 6), 8, 8, false},
		{min(o.Rows, 6), min(o.Top, 4), 5, 5, false},
		{min(o.Rows, 4), min(o.Top, 3), 3, 3, false},
	}
}

// Render is the Markdown of b, trimmed to fit Options.MaxChars where it
// can be, and redacted.
func Render(b *Brief) string {
	b.ensureRedacted()
	var md string
	for _, l := range levels(b.opts) {
		md = render(b, l)
		if len(md) <= b.opts.MaxChars {
			break
		}
	}
	return b.redactMarkdown(md)
}

// ensureRedacted redacts b once (Collect does; a Brief made by hand has not).
func (b *Brief) ensureRedacted() {
	if b.red == nil {
		b.redact()
	}
}

func render(b *Brief, l limits) string {
	var w strings.Builder
	p := func(f string, a ...any) { fmt.Fprintf(&w, f, a...) }
	p("# pace brief: %s\n\n", b.Title)
	p("Generated %s by pace %s on %s. Source: %s. Everything below comes from pace's own logs and status on this machine; credential-like strings are replaced by %s.\n\n",
		stamp(b.GeneratedTS), dash(b.Version), dash(b.Host), b.Source.Kind, Redacted)

	p("## Task\n\n%s\n\n", b.Task)

	p("## Observation\n\n")
	for _, s := range b.Observation {
		p("- %s\n", s)
	}
	p("\n## What the data shows\n\n")
	for _, s := range b.Findings {
		p("- %s\n", s)
	}
	if len(b.Findings) == 0 {
		p("- Nothing stands out in the window.\n")
	}

	p("\n## What pace concluded\n\n")
	if s := b.Status; s != nil {
		if s.Error != "" {
			p("- Status now: the daemon did not answer (%s).\n", s.Error)
		} else {
			p("- Status now (%s, pace %s): mode=%s pressure=%s avail %s headroom %s swap %s", clock(s.TS), s.Version, s.Mode, s.Pressure, fmtBytes(s.AvailBytes), fmtBytes(s.HeadroomBytes), fmtBytes(s.SwapUsedBytes))
			if s.SwapTotalBytes > 0 {
				p(" of %s", fmtBytes(s.SwapTotalBytes))
			}
			if s.CompressedBytes > 0 {
				p(" compressed %s", fmtBytes(s.CompressedBytes))
			}
			p(", admitting=%v, %d running, %d queued, %d recent alerts.\n", s.Admitting, s.Running, s.Queued, s.RecentAlerts)
			if s.ExhaustionMsg != "" {
				p("- Exhaustion (%s, active=%v): %s", s.ExhaustionLevel, s.ExhaustionActive, s.ExhaustionMsg)
				if s.ExhaustionWould != "" {
					p(". Would: %s", s.ExhaustionWould)
				}
				p("\n")
			}
			for _, x := range s.Warnings {
				p("- Active warning: `%s`\n", x)
			}
			for _, f := range s.Faults {
				p("- Fault: %s\n", f)
			}
		}
	}
	if len(b.Concluded) == 0 {
		p("- In the window pace logged no decision beyond the pressure level lines (see Alerts).\n")
	}
	for i, s := range b.Concluded {
		if i >= l.concluded {
			p("- … %d more\n", len(b.Concluded)-i)
			break
		}
		if strings.HasPrefix(s, "(") {
			p("- %s\n", strings.Trim(s, "()"))
			continue
		}
		p("- `%s`\n", s)
	}

	if wi := b.WhatIf; wi != nil {
		p("\n## What enforce mode would do\n\n")
		p("policy.Step re-run on the logged inputs of seq %d to %d (%d steps) with mode=enforce, chained from the first record's state, using the policy code of this pace (%s).", wi.FromSeq, wi.ToSeq, wi.Steps, dash(b.Version))
		if wi.Note != "" {
			p(" Note: %s.", wi.Note)
		}
		p("\n\n")
		if wi.Error != "" {
			p("- Failed: %s\n", wi.Error)
		}
		if len(wi.Actions) == 0 && wi.Error == "" {
			p("- No signal would be sent.\n")
		} else if len(wi.Actions) > 0 {
			p("| time | seq | action | target | comm | used | policy |\n|---|---|---|---|---|---|---|\n")
			for i, a := range wi.Actions {
				if i >= 10 {
					p("| … | | %d more | | | | |\n", len(wi.Actions)-i)
					break
				}
				p("| %s | %d | %s %s | %s | %s | %s | %s |\n", clock(a.TS), a.Seq, a.Op, a.Signal, a.Target, cell(a.Comm), fmtBytes(a.UsedBytes), a.Policy)
			}
		}
		for i, s := range wi.Lines {
			if i >= l.concluded {
				break
			}
			p("- `%s`\n", s)
		}
	}

	if o := b.Order; o != nil && len(o.Ranked) > 0 {
		p("\n### Victim order at critical (seq %d, %s)\n\n", o.Seq, clock(o.TS))
		p("policy.PressureOrder: the critical ladder's candidates in victim order (over budget, lowest priority, recent growth during critical macOS pressure with heavy swap, then youngest group first) and the deficit %s it must free; chosen = what enforce mode would stop.\n\n", fmtBytes(o.NeedBytes))
		p("| # | target | comm | used | priority | group age | chosen |\n|---|---|---|---|---|---|---|\n")
		shown, last := 0, 0
		for _, r := range o.Ranked {
			if shown >= l.units+2 && !(r.Unit != "" && r.Unit == growerKeyOf(b)) {
				continue
			}
			if r.Rank > last+1 {
				p("| … | %d more | | | | | |\n", r.Rank-last-1)
			}
			shown, last = shown+1, r.Rank
			t := r.Unit
			if t == "" {
				t = "job " + r.Job
			}
			ch := ""
			if r.Chosen {
				ch = "yes"
			}
			p("| %d | %s | %s | %s | %d | %s | %s |\n", r.Rank, t, cell(r.Comm), fmtBytes(r.UsedBytes), r.Priority, age(o.TS, r.StartMS), ch)
		}
		if last < o.Total {
			p("| … | %d more | | | | | |\n", o.Total-last)
		}
	}

	p("\n## Evidence\n\n")
	if len(b.Timeline) > 0 {
		p("### Timeline (%d of %d records)\n\n", min(len(b.Timeline), l.rows), b.Source.Records)
		p("| time | seq | kind | pressure | kern | avail | swap used/total | footprints | top | lines | kept as |\n|---|---|---|---|---|---|---|---|---|---|---|\n")
		for _, r := range pick(b.Timeline, l.rows) {
			p("| %s | %d | %s | %s | %d | %s | %s / %s | %.2fx | %s | %s | %s |\n", clock(r.TS), r.Seq, r.Kind, r.Pressure, r.KernelLevel,
				fmtBytes(r.AvailBytes), fmtBytes(r.SwapUsed), fmtBytes(r.SwapTotal), r.FootprintX, cell(r.Top), cell(trunc(r.Events, 90)), r.Why)
		}
		p("\n")
	}
	if len(b.Units) > 0 {
		p("### Largest process groups at the anchor (seq %d, %s)\n\n", b.Source.Seq, clock(b.Machine.TS))
		p("| pg | comm | used | in window: first → peak | peak at | group age | procs | stage | command (live, now) |\n|---|---|---|---|---|---|---|---|---|\n")
		g := grower(b)
		for i, u := range b.Units {
			if i >= l.units && (g == nil || u.Key != g.Key) {
				continue
			}
			stage := u.Stage
			if u.Virtual {
				stage += " (virtual)"
			}
			p("| %d | %s | %s | %s → %s (+%s) | %s | %s | %d | %s | %s |\n", u.PGID, cell(u.Comm), fmtBytes(u.UsedBytes), fmtBytes(u.FirstBytes), fmtBytes(u.PeakBytes),
				fmtBytes(u.GrowBytes), clock(u.PeakTS), age(b.Source.AnchorTS, u.StartTS), u.NProcs, stage, cell(trunc(u.Cmdline, 80)))
		}
		p("\n")
	}
	if len(b.Jobs) > 0 {
		p("### Jobs under pace run at the anchor\n\n| id | class | key | state | used | budget | stage |\n|---|---|---|---|---|---|---|\n")
		for _, j := range b.Jobs {
			p("| %s | %s | %s | %s | %s | %s | %s |\n", j.ID, j.Class, cell(j.Key), j.State, fmtBytes(j.UsedBytes), fmtBytes(j.Budget), j.Stage)
		}
		p("\n")
	}
	if len(b.Alerts) > 0 {
		p("### Alerts in the window (alerts.jsonl, folded)\n\n| first | last | lines | alert | levels |\n|---|---|---|---|---|\n")
		for i, a := range b.Alerts {
			if i >= l.alerts {
				p("| … | | | %d more kinds | |\n", len(b.Alerts)-i)
				break
			}
			p("| %s | %s | %d | `%s` | %s |\n", clock(a.FirstTS), clock(a.LastTS), a.Count, cell(trunc(a.Line, 100)), strings.Join(a.Levels, "↔"))
		}
		p("\n")
	}
	if l.anchorJSON && len(b.rawRecords) > 0 {
		if j := trimmedAnchor(b); j != "" {
			p("### Anchor record, trimmed (params and most of state and in left out; the whole record is in the records file)\n\n```json\n%s\n```\n\n", j)
		}
	}

	p("## Files\n\n")
	if b.Path != "" {
		p("- `%s`: this brief\n", b.Path)
	}
	if b.RecordsPath != "" {
		p("- `%s`: the key records, whole (", b.RecordsPath)
		for i, k := range b.KeyRecords {
			if i > 0 {
				p("; ")
			}
			p("seq %d %s %s: %s", k.Seq, k.Kind, clock(k.TS), k.Why)
		}
		p(")\n")
	}
	if b.StatusPath != "" {
		p("- `%s`: `pace status --json` when the brief was made\n", b.StatusPath)
	}
	for _, f := range b.Files {
		p("- `%s`: %s\n", f.Path, f.What)
	}

	p("\n## How to replay\n\n")
	for _, s := range b.Replay {
		p("- %s\n", s)
	}
	p("\n## Constraints\n\n")
	for _, s := range b.Constraints {
		p("- %s\n", s)
	}
	p("\n## Done when\n\n")
	for _, s := range b.Done {
		p("- %s\n", s)
	}
	if len(b.Notes) > 0 {
		p("\n## Gaps in the evidence\n\n")
		for _, s := range b.Notes {
			p("- %s\n", s)
		}
	}
	return w.String()
}

func growerKeyOf(b *Brief) string {
	if g := grower(b); g != nil {
		return g.Key
	}
	return ""
}

// pick keeps the rows marked with a reason first, then fills to n in time order.
func pick(rows []Row, n int) []Row {
	if len(rows) <= n {
		return rows
	}
	keep := make([]bool, len(rows))
	k := 0
	for _, w := range []string{"anchor", "lowest avail", "highest footprint", "action", "window start", "window end", "level"} {
		for i, r := range rows {
			if k < n && !keep[i] && strings.Contains(r.Why, w) {
				keep[i] = true
				k++
			}
		}
	}
	for i := range rows {
		if k < n && !keep[i] {
			keep[i] = true
			k++
		}
	}
	var out []Row
	for i, r := range rows {
		if keep[i] {
			out = append(out, r)
		}
	}
	return out
}

func cell(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.ReplaceAll(s, "\n", " ")
}

func trunc(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// trimmedAnchor is the anchor record without params, most of state, and
// all but the top units, as indented JSON.
func trimmedAnchor(b *Brief) string {
	var raw []byte
	for i, k := range b.KeyRecords {
		if strings.Contains(k.Why, "anchor") {
			raw = b.rawRecords[i]
		}
	}
	if raw == nil {
		return ""
	}
	var r struct {
		V       int             `json:"v"`
		Kind    string          `json:"kind"`
		Seq     int64           `json:"seq"`
		TS      int64           `json:"ts"`
		Version string          `json:"ver"`
		CfgHash string          `json:"cfg"`
		Params  *policy.Params  `json:"params"`
		State   *policy.State   `json:"state"`
		In      *policy.Inputs  `json:"in"`
		Out     json.RawMessage `json:"out"`
	}
	if json.Unmarshal(raw, &r) != nil || r.In == nil {
		return ""
	}
	t := map[string]any{"v": r.V, "kind": r.Kind, "seq": r.Seq, "ts": r.TS, "ver": r.Version, "cfg": r.CfgHash}
	if r.Params != nil {
		t["params"] = map[string]any{"mode": r.Params.Mode, "use_kernel_level": r.Params.UseKernelLevel, "min_victim_bytes": r.Params.MinVictimBytes, "unmanaged_priority": r.Params.UnmanagedPriority, "…": "see records file"}
	}
	if r.State != nil {
		t["state"] = map[string]any{"pressure": r.State.Pressure, "jobs": len(r.State.Jobs), "units": len(r.State.Units), "…": "see records file"}
	}
	us := sortedUnits(r.In)
	if len(us) > 4 {
		us = us[:4]
	}
	for i := range us {
		us[i].PIDs = nil
	}
	t["in"] = map[string]any{"now_ms": r.In.NowMS, "machine": r.In.Machine, "scoped_used_bytes": r.In.ScopedUsedBytes, "units (top 4 of " + fmt.Sprint(len(r.In.Units)) + ")": us}
	if len(r.Out) > 0 {
		t["out"] = r.Out
	}
	j, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return ""
	}
	return string(j)
}

// SetPaths names the files Save writes, in dir.
func (b *Brief) SetPaths(dir string) {
	name := "brief-" + time.UnixMilli(b.Source.AnchorTS).Format("20060102-150405")
	if b.Source.Kind == "now" {
		name = "brief-" + time.UnixMilli(b.GeneratedTS).Format("20060102-150405")
	}
	b.Path = filepath.Join(dir, name+".md")
	if len(b.rawRecords) > 0 {
		b.RecordsPath = filepath.Join(dir, name+".records.jsonl")
	}
	if len(b.rawStatus) > 0 {
		b.StatusPath = filepath.Join(dir, name+".status.json")
	}
}

// Save writes the brief md (as Render made it), the key records and the
// status next to it (paths from SetPaths), private to the user. The records
// and the status are the redacted copies Collect made: decoded, redacted
// string by string and encoded again, so both stay valid JSON.
//
// Each file is written to a temporary name in the same directory and
// renamed over its path only when all of them are written, so a failed
// write (a full disk) touches no file that was there before: an earlier
// brief for the same anchor stays whole. When Save fails it removes its
// temporary files and the files it created, clears the paths and returns
// the error: md lists files that are not there, so the caller renders the
// brief again (it then says nothing was saved). A rename that fails after
// an earlier one replaced a file of an earlier brief leaves that file with
// this brief's content (the same anchor, so nearly the same records).
func (b *Brief) Save(md string) (err error) {
	if b.Path == "" {
		return fmt.Errorf("brief: no path (SetPaths)")
	}
	b.ensureRedacted()
	type file struct {
		path, tmp string
		created   bool // renamed over a path that was not there
	}
	var files []*file
	defer func() {
		if err != nil {
			for _, f := range files {
				if f.tmp != "" {
					_ = os.Remove(f.tmp)
				}
				if f.created {
					_ = os.Remove(f.path)
				}
			}
			b.Path, b.RecordsPath, b.StatusPath = "", "", ""
		}
	}()
	if err := os.MkdirAll(filepath.Dir(b.Path), 0o700); err != nil {
		return err
	}
	stage := func(path string, data []byte) error {
		t, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*") // 0600
		if err != nil {
			return err
		}
		files = append(files, &file{path: path, tmp: t.Name()})
		_, err = saveWrite(t, data)
		if cerr := t.Close(); err == nil {
			err = cerr
		}
		return err
	}
	if b.RecordsPath != "" {
		var all []byte
		for _, r := range b.rawRecords {
			if len(r) > 0 {
				all = append(append(all, r...), '\n')
			}
		}
		if err := stage(b.RecordsPath, all); err != nil {
			return err
		}
	}
	if b.StatusPath != "" && len(b.rawStatus) > 0 {
		if err := stage(b.StatusPath, b.rawStatus); err != nil {
			return err
		}
	}
	if err := stage(b.Path, []byte(md)); err != nil {
		return err
	}
	for _, f := range files {
		_, serr := os.Lstat(f.path)
		if err := os.Rename(f.tmp, f.path); err != nil {
			return err
		}
		f.tmp, f.created = "", serr != nil
	}
	return nil
}

// saveWrite writes a file's data in Save; tests replace it to fail a write.
var saveWrite = func(f *os.File, data []byte) (int, error) { return f.Write(data) }

// JSON is the brief as JSON (`pace brief --json`), redacted (its strings,
// before they are encoded).
func (b *Brief) JSON() []byte {
	b.ensureRedacted()
	j, _ := json.MarshalIndent(b, "", "  ")
	return j
}
