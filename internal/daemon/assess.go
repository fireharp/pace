package daemon

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/fireharp/pace/internal/platform"
	"github.com/fireharp/pace/internal/policy"
	"github.com/fireharp/pace/internal/proto"
	"github.com/fireharp/pace/internal/units"
)

// Assessment is the "inform" stage: the figures published in status and
// metrics. The policy package owns the decisions; this only describes.
type Assessment struct {
	CapacityBytes        int64
	AvailBytes           int64
	ReserveBytes         int64
	ReservedBytes        int64 // sum of unconsumed reservations of running jobs
	HeadroomBytes        int64 // what a new job may use now (>= 0)
	Level                string
	Admitting            bool
	NotAdmittingReasons  []string
	SuggestedConcurrency int
	SuggestedByClass     map[string]int
}

// AssessFunc computes an Assessment for the state after a step.
type AssessFunc func(p policy.Params, s policy.State, in policy.Inputs) Assessment

// maxSuggested caps suggested concurrency (a huge headroom divided by a
// small estimate is not a useful number for an agent).
const maxSuggested = 64

// DefaultAssess adapts policy.Assess, the same code Step uses for
// admission, so `pace status` can never disagree with admission decisions.
func DefaultAssess(p policy.Params, s policy.State, in policy.Inputs) Assessment {
	pa := policy.Assess(p, s, in)
	a := Assessment{
		CapacityBytes:        pa.CapacityBytes,
		AvailBytes:           max(0, pa.AvailBytes),
		ReserveBytes:         pa.ReserveBytes,
		ReservedBytes:        pa.ReservedBytes,
		HeadroomBytes:        max(0, pa.HeadroomBytes),
		Level:                displayLevel(pa.Level, s.Pressure.Level),
		Admitting:            pa.Admitting,
		NotAdmittingReasons:  pa.Reasons,
		SuggestedConcurrency: pa.Suggested,
		SuggestedByClass:     pa.SuggestedByClass,
	}
	// No headroom is not a pause (a small job may still fit a reservation
	// slack), but agents should see it as a reason not to start more work.
	if p.Mode != policy.ModeObserve && a.HeadroomBytes <= 0 && !slices.Contains(a.NotAdmittingReasons, proto.ReasonHeadroom) {
		a.NotAdmittingReasons = append(append([]string(nil), a.NotAdmittingReasons...), proto.ReasonHeadroom)
		a.Admitting = false
	}
	return a
}

// displayLevel is the worse of the instantaneous level and the level the
// policy holds (hysteresis), which is what admission actually acts on.
func displayLevel(now, held string) string {
	rank := func(l string) int {
		switch l {
		case proto.LevelCritical:
			return 2
		case proto.LevelWarn:
			return 1
		}
		return 0
	}
	if rank(held) > rank(now) {
		return held
	}
	if now == "" {
		return proto.LevelNormal
	}
	return now
}

// snapshot is what the loop publishes after each step for handlers.
type snapshot struct {
	status     *proto.Status // immutable once published
	totalBytes int64
	level      int
	queued     int
	running    int
	done       int
}

// publish builds and atomically publishes the status snapshot.
func (d *daemon) publish(now int64, p policy.Params, s policy.State, in policy.Inputs, a Assessment) {
	st := &proto.Status{
		V: 1, TS: now, Version: d.o.Version, Platform: d.backend.Name(), Mode: p.Mode,
		CapacityBytes: a.CapacityBytes, AvailBytes: a.AvailBytes, ReserveBytes: a.ReserveBytes,
		ReservedBytes: a.ReservedBytes, HeadroomBytes: a.HeadroomBytes, Pressure: a.Level,
		KernelLevel: in.Machine.KernelLevel, SwapUsedBytes: in.Machine.SwapUsed,
		Load1Milli: in.Machine.Load1Milli, NCPU: in.Machine.NCPU, DiskFreeBytes: in.Machine.DiskFreeBytes,
		SwapTotalBytes: in.Machine.SwapTotal, CompressedBytes: in.Machine.CompressedBytes,
		RAMBytes:  in.Machine.TotalBytes,
		Admitting: a.Admitting, NotAdmittingReasons: a.NotAdmittingReasons,
		SuggestedConcurrency: a.SuggestedConcurrency, SuggestedByClass: a.SuggestedByClass,
	}
	st.Exhaustion = exhaustionStatus(now, p, s, in)
	st.Running, st.Queued = d.reg.statusesOf(s.Jobs)
	st.Recent = d.reg.recent(maxRecentJobs)
	st.Unmanaged = topUnits(p, s, in)
	if d.lastAttr.SmallGroups > 0 {
		st.UnmanagedBelowMinVictim = &proto.SmallUnitsStatus{
			Groups: d.lastAttr.SmallGroups, UsedBytes: d.lastAttr.SmallBytes, MinVictimBytes: p.MinVictimBytes,
		}
	}
	st.Warnings = d.activeWarnings(now, s)
	st.RecentAlerts = d.recentAlertsAt(now)
	st.Faults = d.faults.active(time.Now().UnixMilli())
	st.Notes = d.platformNotes()

	q, r, dn := d.reg.counts()
	d.snap.Store(&snapshot{status: st, totalBytes: in.Machine.TotalBytes, level: levelNum(a.Level), queued: q, running: r, done: dn})
}

// platformNotes are the backend's standing limits, for status.
func (d *daemon) platformNotes() []string {
	var out []string
	if n := d.containerNote(); n != "" {
		out = append(out, n)
	}
	if tn, ok := d.backend.(platform.ThrottleNoter); ok {
		if n := tn.ThrottleNote(d.contCPUMax()); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// throttleCaveat is the backend's short note for a THROTTLED line of job
// (or a unit: job "") ("" for a strong, reversible throttle, as on macOS).
// A job in an adopted container is also capped by its cpu.max quota, when
// the container part of the throttle has one.
func (d *daemon) throttleCaveat(job string) string {
	if tc, ok := d.backend.(platform.ThrottleCaveater); ok {
		return tc.ThrottleCaveat(d.contCPUMax() && d.cgFor(job) != nil)
	}
	return ""
}

// contCPUMax: the job containers' throttle includes a cpu.max quota.
func (d *daemon) contCPUMax() bool {
	return d.cont != nil && strings.Contains(d.contWeights, "cpu.max")
}

// publishBootSnapshot serves a minimal status before the first sample.
func (d *daemon) publishBootSnapshot() {
	st := &proto.Status{
		V: 1, TS: d.now(), Version: d.o.Version, Platform: d.backend.Name(), Mode: d.cfg.Params.Mode,
		Pressure: proto.LevelNormal, Running: []proto.JobStatus{}, Queued: []proto.JobStatus{},
		SuggestedByClass: map[string]int{},
		Faults:           append([]string{"no sample yet"}, d.faults.active(time.Now().UnixMilli())...),
		Notes:            d.platformNotes(),
	}
	d.snap.Store(&snapshot{status: st})
}

// topUnits lists the largest unmanaged process groups.
func topUnits(p policy.Params, s policy.State, in policy.Inputs) []proto.UnitStatus {
	if len(in.Units) == 0 {
		return nil
	}
	idx := make([]int, len(in.Units))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool {
		ua, ub := &in.Units[idx[a]], &in.Units[idx[b]]
		if ua.UsedBytes != ub.UsedBytes {
			return ua.UsedBytes > ub.UsedBytes
		}
		return ua.Key < ub.Key
	})
	if len(idx) > topUnmanaged {
		idx = idx[:topUnmanaged]
	}
	out := make([]proto.UnitStatus, 0, len(idx))
	for _, i := range idx {
		u := &in.Units[i]
		us := proto.UnitStatus{
			Key: proto.UnitRef(u.Key), PGID: u.PGID, LeaderPID: u.LeaderPID, Comm: u.Comm, NProcs: u.NProcs,
			UsedBytes: u.UsedBytes, StartTS: u.StartMS, Priority: p.UnmanagedPriority,
		}
		if k := sort.Search(len(s.Units), func(k int) bool { return s.Units[k].Key >= u.Key }); k < len(s.Units) && s.Units[k].Key == u.Key && !s.Units[k].Enf.Virtual {
			us.Stage = s.Units[k].Enf.Stage
		}
		out = append(out, us)
	}
	return out
}

// activeWarnings lists warnings still outstanding in the policy state,
// using the WARN event that announced each one when we have it. Entries for
// warnings that cleared are forgotten.
func (d *daemon) activeWarnings(now int64, s policy.State) []proto.Event {
	var out []proto.Event
	live := map[string]bool{}
	add := func(job, unit, class string, w policy.Warning, enf *policy.Enforcement) {
		k := warnKey(job, unit, w.Policy)
		live[k] = true
		e, ok := d.lastWarn[k]
		if !ok {
			e = proto.Event{V: 1, TS: w.IssuedMS, Verb: proto.VerbWarn, Job: job, Unit: unit, Class: class, Policy: w.Policy}
		}
		if w.DeadlineMS > 0 {
			e.InMS = proto.I64(max(0, w.DeadlineMS-now))
		}
		if next, at, ok := pressureNext(w, enf, now); ok {
			// The warning's deadline passed and the ladder moved on: what
			// follows now is the next rung, at its step time (the same next
			// and in the latest THROTTLED or FROZEN line gave).
			e.Next, e.InMS = next, proto.I64(max(0, at-now))
		}
		out = append(out, e)
	}
	for i := range s.Jobs {
		j := &s.Jobs[i]
		for _, w := range j.Enf.Warnings {
			add(j.ID, "", j.Class, w, &j.Enf)
		}
	}
	for i := range s.Units {
		u := &s.Units[i]
		for _, w := range u.Enf.Warnings {
			add("", proto.UnitRef(u.Key), "", w, &u.Enf)
		}
	}
	// Machine-level warnings (no job, no unit) last while the condition that
	// raised them holds: disk while the policy holds the disk low, anything
	// else while memory pressure is up. (A matching OK also drops one; see
	// fanout.)
	keys := make([]string, 0)
	for k, e := range d.lastWarn {
		if e.Job == "" && e.Unit == "" && machineWarnLive(&e, s) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		live[k] = true
		out = append(out, d.lastWarn[k])
	}
	for k := range d.lastWarn {
		if !live[k] {
			delete(d.lastWarn, k)
		}
	}
	return out
}

// pressureNext is the next step of a pressure warning whose deadline has
// passed while the target climbs the ladder: freeze after the throttle,
// kill after the freeze, at the target's next step time.
func pressureNext(w policy.Warning, e *policy.Enforcement, now int64) (next string, atMS int64, ok bool) {
	if w.Policy != proto.PolicyPressure || now < w.DeadlineMS {
		return "", 0, false
	}
	switch e.Stage {
	case policy.StageThrottled:
		return "freeze", e.NextStepMS, true
	case policy.StageFrozen:
		return "kill", e.NextStepMS, true
	}
	return "", 0, false
}

// machineWarnLive reports whether a machine-level WARN still applies.
func machineWarnLive(e *proto.Event, s policy.State) bool {
	if e.Policy == proto.PolicyDisk {
		return s.Pressure.DiskLow != ""
	}
	return s.Pressure.Level != "" && s.Pressure.Level != proto.LevelNormal
}

// exhaustRecentMS is how long status keeps reporting a kernel low-swap or
// critical note after it (a client that polls must not miss one that came
// and went between two polls).
const exhaustRecentMS = 15 * 60 * 1000

// exhaustionStatus reports macOS "out of application memory" for status:
// what holds now, the kernel notes of the last 15 minutes, and what the
// governor does (or, outside enforce mode, would do) about it. nil when
// there is nothing to report or the kernel level is not used. s is the
// state after the step that saw in.
func exhaustionStatus(now int64, p policy.Params, s policy.State, in policy.Inputs) *proto.Exhaustion {
	if !p.UseKernelLevel {
		return nil
	}
	ex := policy.ExhaustionAt(p, s, in)
	m := &in.Machine
	recent := func(ts int64) int64 {
		if ts > 0 && now-ts <= exhaustRecentMS {
			return ts
		}
		return 0
	}
	// Active is an alarm (PaceBar's banner, pace brief's "now" anchor):
	// only a signal that adds to pressure. One that holds but adds nothing
	// alone (swap_disk) is a note, with its reasons.
	out := &proto.Exhaustion{
		Active: ex.Level != proto.LevelNormal, Level: ex.Level, Reasons: ex.Reasons, Msg: ex.Msg,
		LastLowSwapTS: recent(m.LowSwapMS), LastKernelCriticalTS: recent(m.KernelCritMS),
		SwapDiskFreeBytes: m.SwapDiskFreeBytes,
	}
	if !out.Active && len(ex.Reasons) == 0 && out.LastLowSwapTS == 0 && out.LastKernelCriticalTS == 0 {
		return nil
	}
	if !out.Active {
		ago := func(ts int64) string { return units.FormatMS(now-ts) + " ago" }
		var parts []string
		if ex.Msg != "" {
			parts = append(parts, ex.Msg)
		}
		switch {
		case out.LastLowSwapTS != 0:
			parts = append(parts, "macOS ran out of application memory "+ago(out.LastLowSwapTS))
		case out.LastKernelCriticalTS != 0:
			parts = append(parts, "kernel memory pressure was critical "+ago(out.LastKernelCriticalTS))
		}
		out.Msg = strings.Join(parts, "; ")
		if len(ex.Reasons) > 0 {
			out.Would = exhaustWould(p, s, in, ex)
		}
		return out
	}
	out.Would = exhaustWould(p, s, in, ex)
	return out
}

// exhaustWould says what the governor does about exhaustion in this mode
// (outside enforce mode: what enforce mode would do), from the critical
// ladder's own victim order over the state after the step
// (policy.CriticalPlanOf, the order pace brief shows too): a victim already
// being stopped is said to be, and no new one is named while it covers the
// deficit. When the ladder is critical on its own (avail, the kernel level
// or PSI) while exhaustion is only warn, it stops work now, and the line
// says so.
func exhaustWould(p policy.Params, s policy.State, in policy.Inputs, ex policy.Exhaustion) string {
	if ex.Level == proto.LevelNormal {
		return "nothing is paused or stopped for this alone: it only makes other memory pressure worse"
	}
	const show = 3
	pl := policy.CriticalPlanOf(p, s, in, show)
	stopping := "" // the victims already being stopped
	if len(pl.Stopping) > 0 {
		stopping = victimNames(pl.Stopping, pl.MoreStopping)
		if len(pl.Stopping) == 1 && !pl.MoreStopping {
			stopping += " is already being stopped"
		} else {
			stopping += " are already being stopped"
		}
	}
	// vp is what enforce mode's critical ladder does, as a verb phrase.
	var vp string
	switch {
	case len(pl.Next) > 0:
		vp = "stop " + victimNames(pl.Next, pl.MoreNext)
		if stopping != "" {
			vp += " (" + stopping + ")"
		}
	case stopping != "":
		vp = "stop nothing more: " + stopping
	default:
		vp = "find nothing it may stop"
	}
	// Exhaustion at warn (or answered) stops nothing itself; the ladder
	// still acts on avail, the kernel level or PSI. At critical it warns
	// and stops in the same step, so the line says the stop is now.
	ladder := policy.LadderLevel(p, s, in)
	ladderCrit := ex.Level != proto.LevelCritical && ladder == proto.LevelCritical
	baseWarn := ladder != proto.LevelNormal
	// vpNow is vp for a ladder already critical: the stop is now.
	var vpNow string
	switch {
	case len(pl.Next) > 0:
		vpNow = "stop " + victimNames(pl.Next, pl.MoreNext) + " now"
		if stopping != "" {
			vpNow += " (" + stopping + ")"
		}
	default:
		vpNow = vp
	}
	// An answer comes only from a real enforce-mode round, so outside
	// enforce mode it was given before a switch to this mode.
	answered := "stop more only if pressure worsens or recovery stalls: pace already stopped enough for this in enforce mode"
	if baseWarn {
		answered += "; meanwhile it would warn the largest work and stop it if pressure stayed up"
	}
	switch p.Mode {
	case policy.ModeObserve:
		const pre = "observe mode only reports: nothing is queued or stopped. "
		switch {
		case ex.Level == proto.LevelCritical:
			return pre + "Enforce mode would queue new jobs and " + vp
		case ladderCrit:
			return pre + "Memory pressure is critical now: enforce mode would queue new jobs and " + vpNow
		case ex.Answered:
			return pre + "Enforce mode would queue new jobs and " + answered
		case baseWarn:
			return pre + "Enforce mode would queue jobs over 256 MiB and warn the largest work, stopping it if pressure stayed up; if it turned critical, it would " + vp
		}
		return pre + "Enforce mode would queue jobs over 256 MiB and stop nothing at warn; if it turned critical, it would " + vp
	case policy.ModeWarnOnly:
		pre := "warn-only mode: new jobs wait, nothing running is stopped. "
		if ex.Level == proto.LevelWarn && !ladderCrit && !ex.Answered {
			pre = "warn-only mode: jobs over 256 MiB wait, nothing running is stopped. "
		}
		switch {
		case ex.Level == proto.LevelCritical:
			return pre + "Enforce mode would " + vp
		case ladderCrit:
			return pre + "Memory pressure is critical now: enforce mode would " + vpNow
		case ex.Answered:
			return pre + "Enforce mode would " + answered
		case baseWarn:
			return pre + "Enforce mode would warn the largest work, stopping it if pressure stayed up; if it turned critical, it would " + vp
		}
		return pre + "Enforce mode would stop nothing at warn; if it turned critical, it would " + vp
	}
	switch {
	case ex.Level == proto.LevelCritical:
		return "new jobs wait; pace will " + vp
	case ladderCrit:
		const pre = "new jobs wait; memory pressure is critical now, "
		switch {
		case len(pl.Next) > 0:
			w := pre + "so pace is stopping work now: " + victimNames(pl.Next, pl.MoreNext)
			if stopping != "" {
				w += " (" + stopping + ")"
			}
			return w
		case stopping != "":
			return pre + "so pace is stopping work now: " + stopping + ", and nothing more while that covers the deficit"
		}
		return pre + "but pace finds nothing it may stop"
	case ex.Answered:
		w := "new jobs wait; pace has stopped enough for this"
		if stopping != "" {
			w += " (" + stopping + ")"
		}
		w += " and stops more only if pressure worsens or recovery stalls"
		if baseWarn {
			w += "; meanwhile it warns the largest work and stops it if pressure stays up"
		}
		return w
	case baseWarn:
		return "jobs over 256 MiB wait; pace warns the largest work and stops it if pressure stays up (critical: pace will " + vp + ")"
	}
	return "jobs over 256 MiB wait; nothing is stopped at warn (critical: pace will " + vp + ")"
}

// victimNames lists victims for a would line ("and more" when cut).
func victimNames(vs []policy.Victim, more bool) string {
	names := make([]string, 0, len(vs))
	for _, v := range vs {
		if v.Job != "" {
			names = append(names, fmt.Sprintf("job %s (%s, %s)", v.Job, v.Class, units.FormatBytes(v.UsedBytes)))
		} else {
			names = append(names, fmt.Sprintf("%s (%s, %s)", v.Comm, v.Unit, units.FormatBytes(v.UsedBytes)))
		}
	}
	s := strings.Join(names, ", ")
	if more {
		s += " and more"
	}
	return s
}
