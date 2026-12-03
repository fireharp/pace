package brief

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/fireharp/pace/internal/proto"
	"github.com/fireharp/pace/internal/units"
)

// grower is the unit that grew most in the window (nil if none grew 256M).
func grower(b *Brief) *UnitRow {
	var g *UnitRow
	for i := range b.Units {
		u := &b.Units[i]
		if u.GrowBytes >= 256<<20 && (g == nil || u.GrowBytes > g.GrowBytes) {
			g = u
		}
	}
	return g
}

// largest is the largest unit at the anchor.
func largest(b *Brief) *UnitRow {
	if len(b.Units) == 0 {
		return nil
	}
	return &b.Units[0]
}

// firstKill is the what-if run's first termination or freeze for memory
// pressure (other policies, such as wall_clock, are not about the pressure).
func firstKill(b *Brief) *WouldAct {
	if b.WhatIf == nil {
		return nil
	}
	for i := range b.WhatIf.Actions {
		a := &b.WhatIf.Actions[i]
		if a.Policy == proto.PolicyPressure && (a.Signal == "SIGTERM" || a.Signal == "SIGKILL" || a.Signal == "SIGSTOP") {
			return a
		}
	}
	return nil
}

// victim is who enforce mode stops first for the pressure: the what-if's
// first pressure kill, else the head of the victim order.
type victim struct {
	target, comm string
	pgid         int
	used         int64
	from         string // "what-if" or "victim order"
}

func firstVictim(b *Brief) *victim {
	if fk := firstKill(b); fk != nil {
		return &victim{fk.Target, fk.Comm, fk.PGID, fk.UsedBytes, "what-if"}
	}
	if b.Order != nil {
		for _, r := range b.Order.Ranked {
			if r.Chosen {
				t := r.Unit
				if t == "" {
					t = r.Job
				}
				return &victim{t, r.Comm, r.PGID, r.UsedBytes, "victim order"}
			}
		}
	}
	return nil
}

// orderRank is the 1-based position of key in the victim order (0 = absent).
func orderRank(b *Brief, key string, pgid int) int {
	if b.Order == nil {
		return 0
	}
	for _, r := range b.Order.Ranked {
		if r.Unit == key || (pgid > 0 && r.PGID == pgid) {
			return r.Rank
		}
	}
	return 0
}

func rank(b *Brief, key string) int {
	for i, u := range b.Units {
		if u.Key == key {
			return i + 1
		}
	}
	return 0
}

func unitName(u *UnitRow) string { return fmt.Sprintf("%s (pg %d)", u.Comm, u.PGID) }

// victimMismatch: enforce mode would stop something other than the unit
// that grew most, while pressure was critical.
func victimMismatch(b *Brief) (v *victim, g *UnitRow, ok bool) {
	v, g = firstVictim(b), grower(b)
	if v == nil || g == nil || b.Machine == nil || b.Machine.CriticalRecords == 0 {
		return v, g, false
	}
	return v, g, v.target != g.Key && v.pgid != g.PGID
}

func findings(b *Brief) []string {
	var out []string
	m := b.Machine
	if m != nil {
		if m.CriticalRecords > 0 {
			out = append(out, fmt.Sprintf("Pressure was critical in %d of %d records of the window.", m.CriticalRecords, b.Source.Records))
		}
		out = append(out, fmt.Sprintf("Lowest avail %s at %s; swap used up to %s of %s; sum of footprints up to %.2fx RAM at %s.",
			fmtBytes(m.MinAvailBytes), clock(m.MinAvailTS), fmtBytes(m.MaxSwapUsed), fmtBytes(m.SwapTotalBytes), m.MaxFootprintX, clock(m.MaxFootprintTS)))
		if m.SwapTotalBytes > 0 && m.TotalBytes > 0 && m.MaxSwapUsed*100 >= m.SwapTotalBytes*95 && m.KernelLevel > 0 {
			out = append(out, "Swap was nearly full while avail still looked large: on macOS avail counts reclaimable RAM only, not the compressor or swap.")
		}
		switch {
		case m.ExhaustionRecords > 0:
			out = append(out, fmt.Sprintf("macOS was out of application memory (exhaustion critical) in %d of %d records of the window, first at %s: %s.", m.ExhaustionRecords, b.Source.Records, clock(m.ExhaustionTS), m.ExhaustionMsg))
		case m.ExhaustionLevel != "":
			out = append(out, fmt.Sprintf("Memory was nearly exhausted (exhaustion %s, never critical in the window) at %s: %s.", m.ExhaustionLevel, clock(m.ExhaustionTS), m.ExhaustionMsg))
		}
	}
	if g := grower(b); g != nil {
		dur := ""
		if g.PeakTS > b.Source.FromTS {
			dur = " by " + clock(g.PeakTS)
		}
		out = append(out, fmt.Sprintf("%s grew from %s to %s (+%s)%s, the largest growth in the window; it is #%d by size at the anchor and its group started %s before it.",
			unitName(g), fmtBytes(g.FirstBytes), fmtBytes(g.PeakBytes), fmtBytes(g.GrowBytes), dur, rank(b, g.Key), age(b.Source.AnchorTS, g.StartTS)))
	}
	if wi := b.WhatIf; wi != nil {
		switch fk := firstKill(b); {
		case wi.Error != "":
			out = append(out, "The enforce-mode what-if failed: "+wi.Error)
		case fk == nil && m != nil && m.CriticalRecords > 0:
			out = append(out, "Replayed in enforce mode, this window stops nothing for the pressure: critical never lasted long enough for the ladder to act.")
		case fk != nil:
			out = append(out, fmt.Sprintf("Replayed in enforce mode, the first pressure victim is %s %s (%s) at %s.", fk.Comm, fk.Target, fmtBytes(fk.UsedBytes), clock(fk.TS)))
		}
		for _, a := range wi.Actions {
			if a.Policy != proto.PolicyPressure && (a.Signal == "SIGTERM" || a.Signal == "SIGKILL") {
				out = append(out, fmt.Sprintf("Enforce mode would also kill %s %s (%s) for policy=%s at %s (not the pressure).", a.Comm, a.Target, fmtBytes(a.UsedBytes), a.Policy, clock(a.TS)))
				break
			}
		}
	}
	if o := b.Order; o != nil && len(o.Ranked) > 0 {
		var names []string
		for _, r := range o.Ranked {
			if !r.Chosen {
				break
			}
			names = append(names, fmt.Sprintf("%s %s", r.Comm, fmtBytes(r.UsedBytes)))
		}
		out = append(out, fmt.Sprintf("At critical (seq %d, %s) enforce mode would stop, in victim order, until %s is freed: %s.", o.Seq, clock(o.TS), fmtBytes(o.NeedBytes), joinMax(names, 6)))
	}
	if v, g, ok := victimMismatch(b); ok {
		rk := "not a candidate at all"
		if n := orderRank(b, g.Key, g.PGID); n > 0 {
			rk = fmt.Sprintf("#%d of %d in the order", n, b.Order.Total)
		}
		out = append(out, fmt.Sprintf("**Victim order mismatch:** enforce mode would stop %s (%s) first (%s), while %s, which grew by %s and drove the pressure, is %s.",
			v.comm, fmtBytes(v.used), v.from, unitName(g), fmtBytes(g.GrowBytes), rk))
	}
	if s := b.Status; s != nil && s.ExhaustionMsg != "" {
		l := "Status now: exhaustion " + s.ExhaustionLevel + ": " + s.ExhaustionMsg
		if s.ExhaustionWould != "" {
			l += ". " + s.ExhaustionWould
		}
		out = append(out, l)
	}
	return out
}

func joinMax(xs []string, n int) string {
	if len(xs) > n {
		return strings.Join(xs[:n], ", ") + fmt.Sprintf(" and %d more", len(xs)-n)
	}
	if len(xs) == 0 {
		return "nothing"
	}
	return strings.Join(xs, ", ")
}

func age(now, start int64) string {
	if start <= 0 || now <= start {
		return "-"
	}
	d := now - start
	const h = int64(time.Hour / time.Millisecond)
	if d >= 48*h {
		return fmt.Sprintf("%dd%dh", d/(24*h), d%(24*h)/h)
	}
	if d >= h {
		return fmt.Sprintf("%dh%dm", d/h, d%h/(h/60))
	}
	return units.FormatMS(d)
}

func observation(b *Brief) []string {
	var out []string
	out = append(out, fmt.Sprintf("Anchor: %s (%s), seq %d. Window %s to %s, %d decision log records.",
		stamp(b.Source.AnchorTS), b.Source.Why, b.Source.Seq, clock(b.Source.FromTS), clock(b.Source.ToTS), b.Source.Records))
	if m := b.Machine; m != nil {
		out = append(out, fmt.Sprintf("At the anchor: pressure %s (kernel level %d), avail %s of %s, swap %s of %s, sum of footprints %s (%.2fx RAM), load %.1f/%d, mode %s.",
			m.Pressure, m.KernelLevel, fmtBytes(m.AvailBytes), fmtBytes(m.TotalBytes), fmtBytes(m.SwapUsedBytes), fmtBytes(m.SwapTotalBytes),
			fmtBytes(m.FootprintBytes), m.FootprintXRAM, float64(m.Load1Milli)/1000, m.NCPU, dash(m.Mode)))
	}
	if n := len(b.Alerts); n > 0 {
		total := 0
		for _, a := range b.Alerts {
			total += a.Count
		}
		out = append(out, fmt.Sprintf("%d alert lines in the window (%d kinds), first at %s.", total, n, clock(b.Alerts[0].FirstTS)))
	}
	return out
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// outOfMemory: the incident the brief is about reached critical exhaustion
// (macOS out of application memory). It is the window's own records, not
// status now (which may describe a later moment, or only warn); status
// counts only for a brief of now with no records to judge by.
func outOfMemory(b *Brief) bool {
	if m := b.Machine; m != nil {
		return m.ExhaustionRecords > 0
	}
	s := b.Status
	return b.Source.Kind == "now" && s != nil && s.ExhaustionActive && s.ExhaustionLevel == proto.LevelCritical
}

func title(b *Brief) string {
	what := "pace status"
	if m := b.Machine; m != nil {
		what = "memory pressure " + m.Pressure
		if m.CriticalRecords > 0 {
			what = "memory pressure critical"
		}
	}
	if outOfMemory(b) {
		what = "out of application memory"
	}
	t := fmt.Sprintf("%s on %s at %s", what, dash(b.Host), stamp(b.Source.AnchorTS))
	if g := grower(b); g != nil {
		t += fmt.Sprintf(": %s grew to %s", unitName(g), fmtBytes(g.PeakBytes))
	}
	if _, _, ok := victimMismatch(b); ok {
		t += "; enforce would stop the wrong process"
	}
	return t
}

func task(b *Brief, given string) string {
	if given != "" {
		return given
	}
	if fk, g, ok := victimMismatch(b); ok {
		return fmt.Sprintf("Fix pace's victim choice so that in this situation enforce mode stops the process group that causes the pressure, %s (%s, +%s in the window), instead of %s (%s) and the other small apps ahead of it in the victim order. Check whether the pressure and growth thresholds in internal/policy/ladder.go and internal/policy/growth.go explain the order. Reproduce the decision using these records.",
			unitName(g), fmtBytes(g.PeakBytes), fmtBytes(g.GrowBytes), fk.comm, fmtBytes(fk.used))
	}
	if outOfMemory(b) {
		return "Find what drove macOS out of application memory in this window (the compressor, swap and the kernel's own pressure: avail alone does not show it) and check pace's decisions against it: what it reported, and what enforce mode would have done (the what-if). Fix pace where its signal or its choice was wrong; otherwise explain why it was right."
	}
	if m := b.Machine; m != nil && m.CriticalRecords > 0 {
		return "Find what drove memory pressure to critical in this window and check pace's decisions against it: what it reported, and what enforce mode would have done (the what-if). Fix pace where its signal or its choice was wrong; otherwise explain why it was right."
	}
	return "Review what pace observed here and decide whether pace's view or decision was wrong. Fix pace if it was; otherwise say why nothing needs to change."
}

func fileRefs(b *Brief, logs []string) []FileRef {
	o := b.opts
	var out []FileRef
	for _, f := range logs {
		out = append(out, FileRef{f, "decision log (JSONL, gz when rotated): one record per non-empty policy step and heartbeat, each with params, state, in, out"})
	}
	out = append(out, FileRef{filepath.Join(o.LogDir, "alerts.jsonl"), "every alert line the daemon emitted (proto.Event JSON)"})
	if o.ConfigPath != "" {
		out = append(out, FileRef{o.ConfigPath, "the daemon's config file"})
	}
	if o.Folder != "" {
		out = append(out, FileRef{o.Folder, "pace source checkout: internal/policy (Step, victim order), internal/dlog (records, replay), docs/CONTRACT.md"})
	}
	return out
}

func replaySteps(b *Brief) []string {
	logs := filepath.Join(b.opts.LogDir, "decisions.jsonl")
	out := []string{
		"`pace replay <records file>` checks the recorded output and the redacted post-step state hash using the policy version in `ver`.",
		"`pace replay --config <file.toml> <records file>` is the what-if with other params.",
		fmt.Sprintf("Any other record: `grep -E '^\\{\"v\":1,\"kind\":\"[a-z]+\",\"seq\":%d,' %s` (rotated files: `gzcat %s.1.gz | grep ...`).", b.Source.Seq, logs, logs),
		fmt.Sprintf("`pace brief --seq %d --json | jq .what_if` re-runs the enforce-mode what-if over this window with the policy code of the pace you built.", b.Source.Seq),
		"In Go: `dlog.ReadRecords(path, func(r dlog.Record) error { ns, out := policy.Step(*r.Params, *r.State, *r.In); ... })`; set `p.Mode = policy.ModeEnforce` for the what-if. Copy the records file into testdata for a regression test.",
	}
	return out
}

// mode is the daemon's mode: status now, else the anchor record's params
// ("" when neither says).
func mode(b *Brief) string {
	if s := b.Status; s != nil && s.Mode != "" {
		return s.Mode
	}
	if m := b.Machine; m != nil {
		return m.Mode
	}
	return ""
}

// host is how the constraints name this machine, its installed services
// and the tool that manages them.
func host(goos string) (machine, services, tool string) {
	switch goos {
	case "darwin":
		return "this Mac", "the installed services (launchd com.pace.daemon, com.pace.bar)", "`launchctl`"
	case "linux":
		return "this machine", "the installed service (systemd user unit pace.service)", "`systemctl --user`"
	}
	return "this machine", "the installed pace service", "the service manager"
}

func constraints(b *Brief) []string {
	machine, services, tool := host(b.opts.GOOS)
	cfg := "~/.config/pace"
	if b.opts.ConfigPath != "" {
		cfg = b.opts.ConfigPath
	}
	keep := "Leave " + services + " in the mode they run in"
	switch m := mode(b); m {
	case "":
		keep += " (the daemon did not report it: check `pace status` first)"
	case "observe":
		keep = "Never switch " + services + " out of observe mode"
	default:
		keep += " (mode=" + m + " now): do not change it"
	}
	heavy := "Heavy commands (go test, builds) go through `pace run` (the Claude hook does this); follow `pace:` stderr lines."
	switch mode(b) {
	case "enforce":
		heavy += " In mode=enforce pace may queue, refuse, freeze or kill them under pressure: wait for it rather than working around it."
	case "warn-only":
		heavy += " In mode=warn-only pace may queue (or, with --no-wait, refuse) new ones under pressure, and stops nothing: wait for the queue rather than working around it."
	}
	return []string{
		"Never run the stress suite (scripts/stress) or any synthetic memory or CPU load on " + machine + ": it is the user's working machine. Reproduce with the records (replay, unit tests), or on a separate test VM.",
		keep + ", and do not reinstall, restart or reconfigure them (`pace install`, " + tool + ", " + cfg + ") without the user's say. For a live check run an isolated daemon: `PACE_HOME=$(mktemp -d) PACE_MODE=observe pace daemon` with its own socket.",
		heavy,
		"Keep this brief and the records local: they hold process names and paths. Do not paste them into external services.",
	}
}

func done(b *Brief) []string {
	var out []string
	if fk, g, ok := victimMismatch(b); ok {
		out = append(out,
			fmt.Sprintf("`pace brief --seq %d --json | jq '.victim_order, .what_if.actions'` (pace built from your branch) puts %s first, not %s; the replayed window stops it if anything.", b.Source.Seq, unitName(g), fk.comm),
			"A unit test replays the kept records (copied into testdata) in enforce mode and asserts that victim; the existing victim order tests still pass or are updated with a reason.")
	} else {
		out = append(out, "The cause is named with evidence from the records (seq, ts, values), and pace's decision for it is shown to be right or fixed.",
			"If pace changed: a unit test replays the kept records (copied into testdata) and asserts the new decision.")
	}
	untouched := "The installed services are untouched: `pace status` shows the same mode as before you started."
	if m := mode(b); m != "" {
		untouched = fmt.Sprintf("The installed services are untouched and still in mode=%s (`pace status` shows mode=%s).", m, m)
	}
	out = append(out,
		"`gofmt -l .` is empty, and `go vet ./...` and `go test ./...` pass (through pace run).",
		untouched,
		"Work is committed on a branch (not pushed), and the summary quotes the replay or what-if output before and after.")
	return out
}
