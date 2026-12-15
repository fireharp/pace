package brief

import (
	"fmt"
	"sort"
	"syscall"

	"github.com/fireharp/pace/internal/dlog"
	"github.com/fireharp/pace/internal/policy"
	"github.com/fireharp/pace/internal/proto"
)

// WhatIf is what the policy would have done in enforce mode over the
// window: policy.Step re-run on the logged inputs, chained from the first
// record's state, with params.mode = enforce. It uses the policy code of the
// pace binary that makes the brief, so a policy change shows up here.
type WhatIf struct {
	Mode    string     `json:"mode"`     // always enforce
	FromSeq int64      `json:"from_seq"` // first record replayed
	ToSeq   int64      `json:"to_seq"`
	Steps   int        `json:"steps"`
	Actions []WouldAct `json:"actions,omitempty"` // first time each target was signalled, in order
	Lines   []string   `json:"lines,omitempty"`   // WARN/KILLED/FROZEN/THROTTLED lines, deduplicated
	// Note: the simulation is approximate after its first kill, because the
	// logged samples that follow still contain the processes it killed.
	Note  string `json:"note,omitempty"`
	Error string `json:"error,omitempty"`
}

// WouldAct is one enforcement action of the what-if run.
type WouldAct struct {
	TS        int64  `json:"ts"`
	Seq       int64  `json:"seq"`
	Op        string `json:"op"`
	Signal    string `json:"signal,omitempty"`
	Policy    string `json:"policy,omitempty"`
	Target    string `json:"target"` // job id or unit key
	PGID      int    `json:"pgid,omitempty"`
	Comm      string `json:"comm,omitempty"`
	UsedBytes int64  `json:"used_bytes,omitempty"`
}

func sigName(n int) string {
	switch syscall.Signal(n) {
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGKILL:
		return "SIGKILL"
	case syscall.SIGSTOP:
		return "SIGSTOP"
	case syscall.SIGCONT:
		return "SIGCONT"
	case 0:
		return ""
	}
	return fmt.Sprintf("signal %d", n)
}

// Current macOS defaults for previews. Exact replay uses the recorded params.
func previewParams(p policy.Params, in policy.Inputs) policy.Params {
	if in.Machine.KernelLevel > 0 {
		p.WarnPressureNotifyOnly = true
		p.RankGrowthAtFullSwap = true
		p.TrackExhaustRecovery = true
	}
	return p
}

// whatIfEnforce chains policy.Step over recs (step and heartbeat records in
// order, all with State and In) in enforce mode.
func whatIfEnforce(recs []dlog.Record, params func(dlog.Record) *policy.Params) (w WhatIf) {
	w.Mode = policy.ModeEnforce
	defer func() {
		if r := recover(); r != nil {
			w.Error = fmt.Sprintf("policy step panicked: %v", r)
		}
	}()
	var s policy.State
	started := false
	seen := map[string]bool{}
	seenLine := map[string]bool{}
	killed := false
	for _, rec := range recs {
		if rec.State == nil || rec.In == nil {
			continue
		}
		p := params(rec)
		if p == nil {
			continue
		}
		pp := previewParams(*p, *rec.In)
		pp.Mode = policy.ModeEnforce
		if !started {
			s = *rec.State // Step deep-copies its input state
			started = true
			w.FromSeq = rec.Seq
		}
		w.ToSeq = rec.Seq
		w.Steps++
		in := *rec.In
		var out policy.Output
		s, out = policy.Step(pp, s, in)
		names := unitNames(in, s)
		for _, a := range out.Actions {
			if a.Op != policy.OpSignalGroup && a.Op != policy.OpSignal {
				continue
			}
			target := a.Job
			if target == "" {
				target = a.Unit
			}
			k := target + "/" + sigName(a.Signal)
			if seen[k] {
				continue
			}
			seen[k] = true
			wa := WouldAct{TS: rec.TS, Seq: rec.Seq, Op: a.Op, Signal: sigName(a.Signal), Policy: a.Policy, Target: target, PGID: a.PGID}
			if n, ok := names[target]; ok {
				wa.Comm, wa.UsedBytes = n.comm, n.used
				if wa.PGID == 0 {
					wa.PGID = n.pgid
				}
			}
			if a.Signal == int(syscall.SIGTERM) || a.Signal == int(syscall.SIGKILL) {
				killed = true
			}
			w.Actions = append(w.Actions, wa)
		}
		for _, e := range out.Events {
			switch e.Verb {
			case proto.VerbWarn, proto.VerbKilled, proto.VerbFrozen, proto.VerbThrottled:
			default:
				continue
			}
			line := clock(e.TS) + " " + eventLine(e)
			key := eventLine(e)
			if seenLine[key] {
				continue
			}
			seenLine[key] = true
			w.Lines = append(w.Lines, line)
		}
	}
	if killed {
		w.Note = "approximate after the first kill: the logged samples that follow still contain the processes this run killed"
	}
	return w
}

type targetName struct {
	comm string
	used int64
	pgid int
}

// unitNames maps job ids and unit keys to names and sizes for one step.
func unitNames(in policy.Inputs, s policy.State) map[string]targetName {
	m := map[string]targetName{}
	for _, u := range in.Units {
		m[u.Key] = targetName{u.Comm, u.UsedBytes, u.PGID}
	}
	used := map[string]int64{}
	for _, j := range in.Jobs {
		used[j.ID] = j.UsedBytes
	}
	for _, j := range s.Jobs {
		name := j.Key
		if name == "" {
			name = j.Class
		}
		m[j.ID] = targetName{name, used[j.ID], j.PGID}
	}
	return m
}

// eventLine renders an event in the `pace: VERB key=value` style, short.
func eventLine(e proto.Event) string {
	s := e.Verb
	add := func(k, v string) {
		if v != "" {
			s += " " + k + "=" + v
		}
	}
	add("job", e.Job)
	add("unit", e.Unit)
	add("comm", e.Comm)
	add("level", e.Level)
	add("policy", e.Policy)
	add("reason", e.Reason)
	if e.UsedBytes != nil {
		add("used", fmtBytes(*e.UsedBytes))
	}
	if e.FreeBytes != nil {
		add("free", fmtBytes(*e.FreeBytes))
	}
	add("next", e.Next)
	add("mode", e.Mode)
	if e.Msg != "" {
		s += " msg=" + quoteIfSpace(e.Msg)
	}
	return s
}

func quoteIfSpace(s string) string {
	for _, r := range s {
		if r == ' ' {
			return fmt.Sprintf("%q", s)
		}
	}
	return s
}

// sortedUnits returns in.Units sorted by footprint, largest first.
func sortedUnits(in *policy.Inputs) []policy.UnitSample {
	if in == nil {
		return nil
	}
	u := append([]policy.UnitSample(nil), in.Units...)
	sort.SliceStable(u, func(i, j int) bool { return u[i].UsedBytes > u[j].UsedBytes })
	return u
}
