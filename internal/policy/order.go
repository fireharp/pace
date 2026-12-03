package policy

import (
	"sort"

	"github.com/fireharp/pace/internal/proto"
)

// Ranked is one target in the pressure ladder's victim order.
type Ranked struct {
	Job        string `json:"job,omitempty"`
	Class      string `json:"class,omitempty"`
	Unit       string `json:"unit,omitempty"` // unit key
	Comm       string `json:"comm,omitempty"`
	PGID       int    `json:"pgid,omitempty"`
	UsedBytes  int64  `json:"used_bytes"`
	Priority   int    `json:"priority"`
	StartMS    int64  `json:"start_ms"`
	OverBudget bool   `json:"over_budget,omitempty"`
	// Chosen: in the prefix of the order whose usage covers the deficit,
	// i.e. what the critical ladder would stop in enforce mode (a target
	// already being stopped included).
	Chosen bool `json:"chosen,omitempty"`
	// Stopping: already being stopped (terminating or killed). These come
	// first, and their usage counts toward the deficit, as in the ladder.
	Stopping bool `json:"stopping,omitempty"`
}

// PressureOrder explains the critical pressure ladder at (p, s, in): the
// bytes it must free (need) and its targets in victim order (at most
// limit), as if pressure were critical now and the mode were enforce:
// first those already being stopped, then the candidates. Virtual (observe
// mode) stages are ignored, as enforce mode ignores them. It runs the
// ladder's own candidate code, so it changes with the policy; the status
// line exhaustion.would (CriticalPlanOf) is built from it too.
func PressureOrder(p Params, s State, in Inputs, limit int) (need int64, out []Ranked) {
	need, dying, cands := criticalOrder(p, s, in)
	var freed int64
	for _, t := range dying {
		freed += t.used
	}
	add := func(t *target, chosen, stopping bool) {
		if len(out) >= limit {
			return
		}
		r := Ranked{UsedBytes: t.used, Priority: t.prio, StartMS: t.start, PGID: t.pgid, OverBudget: t.overBudget(),
			Chosen: chosen, Stopping: stopping}
		if t.job != nil {
			r.Job, r.Class, r.Comm = t.job.ID, t.job.Class, t.job.Key
		} else {
			r.Unit, r.Comm = t.unit.Key, t.unit.Comm
		}
		out = append(out, r)
	}
	for _, t := range dying {
		add(t, true, true)
	}
	for _, t := range cands {
		add(t, freed < need, false)
		freed += t.used
	}
	return need, out
}

// criticalOrder runs what critical() does in enforce mode at (p, s, in), as
// if pressure were critical now, without acting: the deficit (with the
// compressor's excess over CompressedCritPermille when UseKernelLevel), the
// targets already dying (in victim order; their usage counts as freed) and
// the candidates in victim order.
func criticalOrder(p Params, s State, in Inputs) (need int64, dying, cands []*target) {
	p.Mode = ModeEnforce
	ns := cloneState(s)
	c := &stepCtx{p: &p, s: &ns, in: &in, now: in.NowMS, enforce: true,
		newJobs: map[string]bool{}, startedNow: map[string]bool{}}
	c.indexSamples()
	c.mergeUnits()
	c.capacity, c.avail = capacityAvail(c.p, c.in)
	c.level, c.ladder = proto.LevelCritical, proto.LevelCritical
	if c.p.UseKernelLevel {
		c.exh = exhaustion(c.p, ns.Pressure.ExhaustAnsweredMS, c.in)
	}
	c.buildTargets()
	c.normalizeMode()
	need = c.deficit()
	if c.p.UseKernelLevel {
		// As if exhaustion were critical now: the compressor's excess counts.
		need = max(need, compressorExcess(c.p, c.in))
	}
	var freed int64
	for _, t := range c.targets {
		if t.dying() {
			dying = append(dying, t)
			freed += t.used
		}
	}
	sort.SliceStable(dying, func(i, j int) bool { return victimLess(dying[i], dying[j]) })
	return need, dying, c.candidates(need, freed, func(*target) bool { return false })
}

// Victim is a target the pressure ladder acts on: a governed job (Job,
// Class) or an unmanaged process group (Unit, Comm).
type Victim struct {
	Job, Class string
	Unit, Comm string
	UsedBytes  int64
}

// CriticalPlan is what enforce mode's critical pressure ladder does at a
// state, as if pressure were critical (see PressureOrder, whose order it
// is).
type CriticalPlan struct {
	NeedBytes    int64
	Stopping     []Victim // already being stopped; their usage counts toward NeedBytes
	Next         []Victim // what it stops next, in victim order, until NeedBytes is covered
	MoreStopping bool     // Stopping was cut at the limit
	MoreNext     bool     // Next was cut at the limit
}

// CriticalPlanOf is the CriticalPlan at (p, s, in), with at most limit
// victims in each list. The daemon says what pace does (or, outside
// enforce mode, would do) about exhaustion from it, over the state after a
// step: a victim that step started to stop is in Stopping, so no new one
// is named while it covers the deficit.
func CriticalPlanOf(p Params, s State, in Inputs, limit int) CriticalPlan {
	need, ranked := PressureOrder(p, s, in, int(^uint(0)>>1))
	pl := CriticalPlan{NeedBytes: need}
	for _, r := range ranked {
		if !r.Chosen {
			break
		}
		v := Victim{UsedBytes: r.UsedBytes}
		if r.Job != "" {
			v.Job, v.Class = r.Job, r.Class
		} else {
			v.Unit, v.Comm = proto.UnitRef(r.Unit), r.Comm
		}
		list, more := &pl.Next, &pl.MoreNext
		if r.Stopping {
			list, more = &pl.Stopping, &pl.MoreStopping
		}
		if len(*list) >= limit {
			*more = true
			continue
		}
		*list = append(*list, v)
	}
	return pl
}
