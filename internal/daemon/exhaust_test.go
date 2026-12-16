package daemon

import (
	"fmt"
	"strings"
	"testing"

	"github.com/fireharp/pace/internal/platform"
	"github.com/fireharp/pace/internal/policy"
	"github.com/fireharp/pace/internal/proto"
)

const gib = int64(1) << 30

// incident is the MacBook at the moment macOS showed "Your system has run
// out of application memory" (2026-11-26 15:55:37): kernel critical for a
// moment, ~2.1x RAM compressed, avail (memorystatus_level) still 12.6G.
func incident(mode string) (policy.Params, policy.Inputs) {
	p := policy.Params{
		Mode: mode, UseKernelLevel: true, WarnAvailPermille: 150, CritAvailPermille: 70,
		ExhaustHoldMS: 30_000, CompressedWarnPermille: 1750, CompressedCritPermille: 2000,
		SwapDiskCritFreeBytes: 5 * gib, MinVictimBytes: 64 << 20, UnmanagedPriority: 2,
		Classes: []policy.ClassParams{{Name: "default", Priority: 5}}, DefaultClass: "default",
	}
	const now = 1_795_704_937_000
	in := policy.Inputs{NowMS: now, Machine: platform.Machine{
		NowMS: now, TotalBytes: 36 * gib, AvailBytes: 12_600 << 20, KernelLevel: 2,
		SwapTotal: 35 * gib, SwapUsed: 34_500 << 20, PSIMemSome10: -1, PSIMemFull10: -1,
		CompressedBytes: 36 * gib * 21 / 10, SwapDiskFreeBytes: 76 * gib, KernelCritMS: now - 400,
	}}
	for _, u := range []struct {
		key, comm string
		pg        int
		used      int64
		start     int64
	}{
		{"pg:100", "Google Chrome", 100, 21_500 << 20, now - 3_600_000},
		{"pg:200", "ChatGPT", 200, 9_800 << 20, now - 1_800_000},
		{"pg:300", "python3.12", 300, 7 * gib, now - 600_000},
	} {
		in.Units = append(in.Units, policy.UnitSample{Key: u.key, PGID: u.pg, LeaderPID: u.pg, StartMS: u.start,
			Comm: u.comm, UsedBytes: u.used, NProcs: 1, PIDs: []int{u.pg}})
	}
	return p, in
}

func TestExhaustionStatusIncidentObserve(t *testing.T) {
	p, in := incident(policy.ModeObserve)
	ex := exhaustionStatus(in.NowMS, p, policy.State{}, in)
	if ex == nil || !ex.Active || ex.Level != proto.LevelCritical {
		t.Fatalf("exhaustion = %+v", ex)
	}
	if strings.Join(ex.Reasons, ",") != "kernel_critical,compressor" {
		t.Errorf("reasons %v", ex.Reasons)
	}
	if ex.LastKernelCriticalTS != in.NowMS-400 {
		t.Errorf("last kernel critical %d", ex.LastKernelCriticalTS)
	}
	for _, want := range []string{"observe mode only reports", "Enforce mode would queue new jobs and stop python3.12 (pg:300, 7.0G)"} {
		if !strings.Contains(ex.Would, want) {
			t.Errorf("would %q lacks %q", ex.Would, want)
		}
	}
	if !strings.Contains(ex.Msg, "(2.10x RAM)") {
		t.Errorf("msg %q", ex.Msg)
	}
}

func TestExhaustionStatusModes(t *testing.T) {
	for mode, want := range map[string]string{
		policy.ModeWarnOnly: "warn-only mode: new jobs wait, nothing running is stopped. Enforce mode would stop python3.12",
		policy.ModeEnforce:  "new jobs wait; pace will stop python3.12",
	} {
		p, in := incident(mode)
		ex := exhaustionStatus(in.NowMS, p, policy.State{}, in)
		if ex == nil || !strings.HasPrefix(ex.Would, want) {
			t.Errorf("%s: would = %+v", mode, ex)
		}
	}
}

// After the hold the note is still reported for 15 minutes, as past.
func TestExhaustionStatusRecent(t *testing.T) {
	p, in := incident(policy.ModeObserve)
	in.Machine.CompressedBytes = 0
	in.Machine.LowSwapMS = in.NowMS - 500
	now := in.NowMS + 2*60_000
	in.NowMS, in.Machine.NowMS = now, now
	ex := exhaustionStatus(now, p, policy.State{}, in)
	if ex == nil || ex.Active || ex.Would != "" || ex.LastLowSwapTS == 0 {
		t.Fatalf("exhaustion = %+v", ex)
	}
	if !strings.HasPrefix(ex.Msg, "macOS ran out of application memory 2m") {
		t.Errorf("msg %q", ex.Msg)
	}
	now += 15 * 60_000
	in.NowMS, in.Machine.NowMS = now, now
	if ex := exhaustionStatus(now, p, policy.State{}, in); ex != nil {
		t.Errorf("still reported after 15 minutes: %+v", ex)
	}
	p.UseKernelLevel = false
	if ex := exhaustionStatus(in.NowMS, p, policy.State{}, in); ex != nil {
		t.Errorf("reported without use_kernel_level: %+v", ex)
	}
}

func TestExhaustionWouldSaysMore(t *testing.T) {
	p, in := incident(policy.ModeObserve)
	in.Machine.CompressedBytes = in.Machine.TotalBytes * 4 // excess 72G: all three and more
	for i := 0; i < 2; i++ {
		pg := 400 + i
		in.Units = append(in.Units, policy.UnitSample{Key: fmt.Sprintf("pg:%d", pg), PGID: pg, LeaderPID: pg,
			StartMS: in.NowMS - 60_000 - int64(i), Comm: "node", UsedBytes: 1 * gib, NProcs: 1, PIDs: []int{pg}})
	}
	ex := exhaustionStatus(in.NowMS, p, policy.State{}, in)
	if ex == nil || !strings.HasSuffix(ex.Would, " and more") || strings.Count(ex.Would, "(pg:") != 3 {
		t.Fatalf("would = %+v", ex)
	}
}

// step runs policy.Step n times, dt apart, and returns the state after.
func step(t *testing.T, p policy.Params, s policy.State, in *policy.Inputs, n int, dt int64) policy.State {
	t.Helper()
	for i := 0; i < n; i++ {
		in.NowMS += dt
		in.Machine.NowMS = in.NowMS
		s, _ = policy.Step(p, s, *in)
	}
	return s
}

// In observe mode the ladder kills virtually: after a few steps of the
// incident, would still names python3.12, which enforce mode would stop,
// and agrees with the victim order pace brief shows (policy.PressureOrder).
func TestExhaustionWouldAfterObserveSteps(t *testing.T) {
	p, in := incident(policy.ModeObserve)
	s := step(t, p, policy.State{}, &in, 3, 1000)
	if len(s.Units) == 0 || s.Units[len(s.Units)-1].Comm != "python3.12" || !s.Units[len(s.Units)-1].Enf.Virtual {
		t.Fatalf("python3.12 not virtually stopped: %+v", s.Units)
	}
	ex := exhaustionStatus(in.NowMS, p, s, in)
	if ex == nil || !strings.HasSuffix(ex.Would, "Enforce mode would queue new jobs and stop python3.12 (pg:300, 7.0G)") {
		t.Fatalf("would = %+v", ex)
	}
	_, ord := policy.PressureOrder(p, s, in, 10)
	if len(ord) == 0 || ord[0].Comm != "python3.12" || !ord[0].Chosen || ord[1].Chosen {
		t.Fatalf("order = %+v", ord)
	}
}

// Enforce mode, while the victim terminates: would says so, and names no
// new victim the ladder will not stop.
func TestExhaustionWouldWhileTerminating(t *testing.T) {
	p, in := incident(policy.ModeEnforce)
	p.CriticalGraceMS, p.GraceMS = 3_000, 5_000
	s := step(t, p, policy.State{}, &in, 1, 0)
	ex := exhaustionStatus(in.NowMS, p, s, in)
	want := "new jobs wait; pace will stop nothing more: python3.12 (pg:300, 7.0G) is already being stopped"
	if ex == nil || ex.Would != want {
		t.Fatalf("would = %q, want %q", ex.Would, want)
	}
	if strings.Contains(ex.Would, "ChatGPT") {
		t.Fatalf("names ChatGPT: %q", ex.Would)
	}
}

// No job or process group in scope to stop: would says so.
func TestExhaustionWouldNothingToStop(t *testing.T) {
	for mode, want := range map[string]string{
		policy.ModeEnforce:  "new jobs wait; pace will find nothing it may stop",
		policy.ModeObserve:  "observe mode only reports: nothing is queued or stopped. Enforce mode would queue new jobs and find nothing it may stop",
		policy.ModeWarnOnly: "warn-only mode: new jobs wait, nothing running is stopped. Enforce mode would find nothing it may stop",
	} {
		p, in := incident(mode)
		in.Units = nil
		if ex := exhaustionStatus(in.NowMS, p, policy.State{}, in); ex == nil || ex.Would != want {
			t.Errorf("%s: would = %+v, want %q", mode, ex, want)
		}
	}
}

// The compressor at warn alone stops nothing; with the kernel at warn too
// the ladder still warns the largest work.
func TestExhaustionWouldAtWarn(t *testing.T) {
	cases := []struct {
		mode   string
		kernel int
		want   string
	}{
		{policy.ModeEnforce, 1, "jobs over 256 MiB wait; nothing is stopped at warn (critical: pace will stop python3.12 (pg:300, 7.0G))"},
		{policy.ModeEnforce, 2, "jobs over 256 MiB wait; pace warns the largest work and stops it if pressure stays up (critical: pace will stop python3.12"},
		{policy.ModeObserve, 1, "observe mode only reports: nothing is queued or stopped. Enforce mode would queue jobs over 256 MiB and stop nothing at warn; if it turned critical, it would stop python3.12"},
		{policy.ModeWarnOnly, 1, "warn-only mode: jobs over 256 MiB wait, nothing running is stopped. Enforce mode would stop nothing at warn; if it turned critical, it would stop python3.12"},
	}
	for _, tc := range cases {
		p, in := incident(tc.mode)
		in.Machine.KernelCritMS, in.Machine.KernelLevel = 0, tc.kernel
		ex := exhaustionStatus(in.NowMS, p, policy.State{}, in)
		if ex == nil || ex.Level != proto.LevelWarn || !strings.HasPrefix(ex.Would, tc.want) {
			t.Errorf("%s kernel %d: would = %+v, want %q", tc.mode, tc.kernel, ex, tc.want)
		}
	}
}

// A nearly full swap volume on a Mac with plenty of memory: reported, but
// it adds nothing and stops nothing.
func TestExhaustionStatusSwapDiskAlone(t *testing.T) {
	p, in := incident(policy.ModeEnforce)
	m := &in.Machine
	m.KernelLevel, m.KernelCritMS, m.AvailBytes = 1, 0, 25*gib
	m.CompressedBytes, m.SwapUsed, m.SwapDiskFreeBytes = 2*gib, 200<<20, 4*gib
	ex := exhaustionStatus(in.NowMS, p, policy.State{}, in)
	// Not an alarm: active stays false (PaceBar's banner, brief's anchor).
	if ex == nil || ex.Active || ex.Level != proto.LevelNormal || strings.Join(ex.Reasons, ",") != "swap_disk" {
		t.Fatalf("exhaustion = %+v", ex)
	}
	if !strings.Contains(ex.Msg, "4.0G free on the swap volume") || !strings.HasPrefix(ex.Would, "nothing is paused or stopped") {
		t.Errorf("exhaustion = %+v", ex)
	}
	if a := DefaultAssess(p, policy.State{}, in); a.Level != proto.LevelNormal || !a.Admitting {
		t.Errorf("assessment = %+v", a)
	}
}

// One low-swap note, one answer: once the victim is gone the hold stays
// warn while pressure stays low.
func TestExhaustionWouldAnswered(t *testing.T) {
	for mode, want := range map[string]string{
		policy.ModeEnforce:  "new jobs wait; pace has stopped enough for this and stops more only if pressure worsens or recovery stalls",
		policy.ModeObserve:  "observe mode only reports: nothing is queued or stopped. Enforce mode would queue new jobs and stop more only if pressure worsens or recovery stalls: pace already stopped enough for this in enforce mode",
		policy.ModeWarnOnly: "warn-only mode: new jobs wait, nothing running is stopped. Enforce mode would stop more only if pressure worsens or recovery stalls: pace already stopped enough for this in enforce mode",
	} {
		// Only a real round answers: the note is answered in enforce mode,
		// then the mode is switched.
		p, in := incident(policy.ModeEnforce)
		in.Machine.KernelCritMS, in.Machine.KernelLevel = 0, 1
		in.Machine.CompressedBytes = in.Machine.TotalBytes // 1.0x: no excess
		in.Machine.LowSwapMS = in.NowMS
		s := step(t, p, policy.State{}, &in, 1, 500)
		in.Units = in.Units[:2] // python3.12 exited
		p.Mode = mode
		s = step(t, p, s, &in, 2, 500)
		ex := exhaustionStatus(in.NowMS, p, s, in)
		if ex == nil || ex.Level != proto.LevelWarn || ex.Would != want {
			t.Errorf("%s: exhaustion = %+v\nwant would %q", mode, ex, want)
		}
	}
}

// Exhaustion only at warn (compressor 1.8x RAM, no kernel note), but avail
// critical: the ladder is critical and stops work now, and the would line
// says so in every mode, naming the plan's victims.
func TestExhaustionWouldLadderCritical(t *testing.T) {
	crit := func(mode string) (policy.Params, policy.Inputs) {
		p, in := incident(mode)
		m := &in.Machine
		m.KernelCritMS, m.CompressedBytes, m.AvailBytes = 0, m.TotalBytes*18/10, 1*gib
		return p, in
	}
	for mode, want := range map[string]string{
		policy.ModeEnforce:  "new jobs wait; memory pressure is critical now, so pace is stopping work now: python3.12 (pg:300, 7.0G)",
		policy.ModeObserve:  "observe mode only reports: nothing is queued or stopped. Memory pressure is critical now: enforce mode would queue new jobs and stop python3.12 (pg:300, 7.0G) now",
		policy.ModeWarnOnly: "warn-only mode: new jobs wait, nothing running is stopped. Memory pressure is critical now: enforce mode would stop python3.12 (pg:300, 7.0G) now",
	} {
		p, in := crit(mode)
		if l := policy.LadderLevel(p, policy.State{}, in); l != proto.LevelCritical {
			t.Fatalf("%s: ladder %s", mode, l)
		}
		ex := exhaustionStatus(in.NowMS, p, policy.State{}, in)
		if ex == nil || ex.Level != proto.LevelWarn || strings.Join(ex.Reasons, ",") != "compressor" || ex.Would != want {
			t.Errorf("%s: exhaustion = %+v\nwant would %q", mode, ex, want)
		}
		if strings.Contains(ex.Would, "stopping it if pressure") || strings.Contains(ex.Would, "if it turned critical") {
			t.Errorf("%s: would is conditional: %q", mode, ex.Would)
		}
	}
	// Enforce, after the step that started stopping it: said as being stopped.
	p, in := crit(policy.ModeEnforce)
	p.CriticalGraceMS, p.GraceMS = 3_000, 5_000
	s := step(t, p, policy.State{}, &in, 1, 0)
	ex := exhaustionStatus(in.NowMS, p, s, in)
	want := "new jobs wait; memory pressure is critical now, so pace is stopping work now: python3.12 (pg:300, 7.0G) is already being stopped, and nothing more while that covers the deficit"
	if ex == nil || ex.Would != want {
		t.Fatalf("would = %+v\nwant %q", ex, want)
	}
	// Nothing in scope: no stop is claimed.
	p, in = crit(policy.ModeEnforce)
	in.Units = nil
	if ex := exhaustionStatus(in.NowMS, p, policy.State{}, in); ex == nil || ex.Would != "new jobs wait; memory pressure is critical now, but pace finds nothing it may stop" {
		t.Errorf("would = %+v", ex)
	}
}
