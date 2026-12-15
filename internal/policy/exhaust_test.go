package policy

import (
	"reflect"
	"strings"
	"testing"

	"github.com/fireharp/pace/internal/platform"
	"github.com/fireharp/pace/internal/proto"
	"github.com/fireharp/pace/internal/units"
)

// exhaustParams are the shipped exhaustion defaults on top of testParams.
func exhaustParams() Params {
	p := testParams()
	p.CapacityBytes = 0
	p.UseKernelLevel = true
	p.ExhaustHoldMS = 30_000
	p.CompressedWarnPermille = 1750
	p.CompressedCritPermille = 2000
	p.SwapDiskCritFreeBytes = 5 * GiB
	return p
}

// incidentMachine is the MacBook at 15:55:37 on 2026-11-26, when macOS
// showed "Your system has run out of application memory": 36G of RAM,
// kern.memorystatus_level still at 35% (12.6G "available"), swap 34.5G of
// 35G, about 2.1x RAM in the compressor, the kernel critical for less than
// a second (KernelLevel back to 2 by the next sample).
func incidentMachine(now int64) platform.Machine {
	return platform.Machine{
		NowMS: now, TotalBytes: 36 * GiB, AvailBytes: 12_600 * MiB, KernelLevel: 2,
		SwapTotal: 35 * GiB, SwapUsed: 34_500 * MiB, PSIMemSome10: -1, PSIMemFull10: -1,
		NCPU: 12, Load1Milli: 6_100, DiskFreeBytes: 76 * GiB,
		CompressedBytes: 36 * GiB * 21 / 10, SwapDiskFreeBytes: 76 * GiB,
		KernelCritMS: now - 400,
	}
}

func TestExhaustion(t *testing.T) {
	const now = T0
	cases := []struct {
		name    string
		mod     func(p *Params, m *platform.Machine)
		level   string
		reasons []string
		msg     string // substring
	}{
		{"nothing", func(p *Params, m *platform.Machine) {}, proto.LevelNormal, nil, ""},
		{"low swap note now", func(p *Params, m *platform.Machine) { m.LowSwapMS = now }, proto.LevelCritical,
			[]string{proto.ExhaustLowSwap}, "out of application memory"},
		{"low swap note at the end of the hold", func(p *Params, m *platform.Machine) { m.LowSwapMS = now - 30_000 }, proto.LevelCritical,
			[]string{proto.ExhaustLowSwap}, ""},
		{"low swap note expired", func(p *Params, m *platform.Machine) { m.LowSwapMS = now - 30_001 }, proto.LevelNormal, nil, ""},
		{"low swap note from the future is ignored", func(p *Params, m *platform.Machine) { m.LowSwapMS = now + 5_000 }, proto.LevelNormal, nil, ""},
		{"no hold, no note", func(p *Params, m *platform.Machine) { p.ExhaustHoldMS = 0; m.LowSwapMS = now }, proto.LevelNormal, nil, ""},
		{"kernel critical with little compressed: warn", func(p *Params, m *platform.Machine) {
			m.KernelCritMS = now - 1_000
			m.CompressedBytes = m.TotalBytes * 17 / 10
		}, proto.LevelWarn, []string{proto.ExhaustKernelCritical}, "critical 1s ago"},
		{"kernel critical at 2x compressed: critical", func(p *Params, m *platform.Machine) {
			m.KernelCritMS = now - 1_000
			m.CompressedBytes = m.TotalBytes * 2
		}, proto.LevelCritical, []string{proto.ExhaustKernelCritical, proto.ExhaustCompressor}, "2.00x RAM"},
		{"kernel critical, compressor unknown: warn", func(p *Params, m *platform.Machine) { m.KernelCritMS = now }, proto.LevelWarn,
			[]string{proto.ExhaustKernelCritical}, ""},
		{"compressor at warn line", func(p *Params, m *platform.Machine) { m.CompressedBytes = m.TotalBytes * 175 / 100 }, proto.LevelWarn,
			[]string{proto.ExhaustCompressor}, "1.75x RAM"},
		{"compressor just below warn line", func(p *Params, m *platform.Machine) { m.CompressedBytes = m.TotalBytes*175/100 - 1<<20 }, proto.LevelNormal, nil, ""},
		{"compressor alone is never critical", func(p *Params, m *platform.Machine) { m.CompressedBytes = m.TotalBytes * 5 }, proto.LevelWarn,
			[]string{proto.ExhaustCompressor}, ""},
		{"compressor line disabled", func(p *Params, m *platform.Machine) {
			p.CompressedWarnPermille = 0
			m.CompressedBytes = m.TotalBytes * 5
		}, proto.LevelNormal, nil, ""},
		// A nearly full swap volume alone is only reported: memory is fine.
		{"swap volume full alone: reported, adds nothing", func(p *Params, m *platform.Machine) {
			m.SwapUsed, m.SwapDiskFreeBytes = 8*GiB, 4*GiB
		}, proto.LevelNormal, []string{proto.ExhaustSwapDisk}, "4.0G free on the swap volume"},
		{"swap volume low alone: reported, adds nothing", func(p *Params, m *platform.Machine) {
			m.SwapUsed, m.SwapDiskFreeBytes = 8*GiB, 9*GiB
		}, proto.LevelNormal, []string{proto.ExhaustSwapDisk}, ""},
		// With the compressor at warn alone it is warn too: stopping young
		// work lowers neither.
		{"swap volume full with the compressor at warn: warn", func(p *Params, m *platform.Machine) {
			m.SwapUsed, m.SwapDiskFreeBytes = 8*GiB, 4*GiB
			m.CompressedBytes = m.TotalBytes * 18 / 10
		}, proto.LevelWarn, []string{proto.ExhaustSwapDisk, proto.ExhaustCompressor}, "swap cannot grow"},
		{"swap volume low with the compressor at warn: warn", func(p *Params, m *platform.Machine) {
			m.SwapUsed, m.SwapDiskFreeBytes = 8*GiB, 9*GiB
			m.CompressedBytes = m.TotalBytes * 18 / 10
		}, proto.LevelWarn, []string{proto.ExhaustSwapDisk, proto.ExhaustCompressor}, ""},
		// With memory short now (avail, the kernel level, PSI, a kernel
		// note), it makes it worse.
		{"swap volume full with the compressor and the kernel at warn: critical", func(p *Params, m *platform.Machine) {
			m.SwapUsed, m.SwapDiskFreeBytes, m.KernelLevel = 8*GiB, 4*GiB, 2
			m.CompressedBytes = m.TotalBytes * 18 / 10
		}, proto.LevelCritical, []string{proto.ExhaustSwapDisk, proto.ExhaustCompressor}, ""},
		{"swap volume full with the kernel at warn: critical", func(p *Params, m *platform.Machine) {
			m.SwapUsed, m.SwapDiskFreeBytes, m.KernelLevel = 8*GiB, 4*GiB, 2
		}, proto.LevelCritical, []string{proto.ExhaustSwapDisk}, ""},
		{"swap volume full with avail at warn: critical", func(p *Params, m *platform.Machine) {
			m.SwapUsed, m.SwapDiskFreeBytes, m.AvailBytes = 8*GiB, 4*GiB, 4*GiB
		}, proto.LevelCritical, []string{proto.ExhaustSwapDisk}, ""},
		{"swap volume full with a kernel critical note: critical", func(p *Params, m *platform.Machine) {
			m.SwapUsed, m.SwapDiskFreeBytes, m.KernelCritMS = 8*GiB, 4*GiB, now
		}, proto.LevelCritical, []string{proto.ExhaustSwapDisk, proto.ExhaustKernelCritical}, ""},
		{"swap volume low but no swap in use", func(p *Params, m *platform.Machine) {
			m.SwapUsed, m.SwapDiskFreeBytes = 0, 1*GiB
		}, proto.LevelNormal, nil, ""},
		{"swap volume unknown", func(p *Params, m *platform.Machine) { m.SwapUsed, m.SwapDiskFreeBytes = 8*GiB, 0 }, proto.LevelNormal, nil, ""},
		{"swap volume line disabled", func(p *Params, m *platform.Machine) {
			p.SwapDiskCritFreeBytes = 0
			m.SwapUsed, m.SwapDiskFreeBytes = 8*GiB, 1*GiB
		}, proto.LevelNormal, nil, ""},
		{"all at once, in order", func(p *Params, m *platform.Machine) {
			m.LowSwapMS, m.KernelCritMS = now, now
			m.SwapUsed, m.SwapDiskFreeBytes = 8*GiB, 1*GiB
			m.CompressedBytes = m.TotalBytes * 3
		}, proto.LevelCritical, []string{proto.ExhaustLowSwap, proto.ExhaustSwapDisk, proto.ExhaustKernelCritical, proto.ExhaustCompressor}, "; "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := exhaustParams()
			m := platform.Machine{NowMS: now, TotalBytes: 36 * GiB, AvailBytes: 20 * GiB, KernelLevel: 1, PSIMemSome10: -1, PSIMemFull10: -1}
			tc.mod(&p, &m)
			ex := ExhaustionOf(p, Inputs{NowMS: now, Machine: m})
			eq(t, "level", ex.Level, tc.level)
			if !reflect.DeepEqual(ex.Reasons, tc.reasons) {
				t.Errorf("reasons = %v, want %v", ex.Reasons, tc.reasons)
			}
			if (len(tc.reasons) == 0) != (ex.Msg == "") {
				t.Errorf("msg %q with reasons %v", ex.Msg, tc.reasons)
			}
			if ex.Answered {
				t.Errorf("answered without an answer")
			}
			if !strings.Contains(ex.Msg, tc.msg) {
				t.Errorf("msg %q does not contain %q", ex.Msg, tc.msg)
			}
		})
	}
}

// The incident: avail says a third of RAM is free, so before this change
// pace stayed at warn (kernel level 2) while macOS showed its dialog.
func TestIncidentIsCritical(t *testing.T) {
	p := exhaustParams()
	in := Inputs{NowMS: T0, Machine: incidentMachine(T0)}

	old := p
	old.ExhaustHoldMS, old.CompressedWarnPermille, old.CompressedCritPermille, old.SwapDiskCritFreeBytes = 0, 0, 0, 0
	eq(t, "level without exhaustion signals", memLevel(&old, nil, &in), proto.LevelWarn)

	eq(t, "level", memLevel(&p, nil, &in), proto.LevelCritical)
	ex := ExhaustionOf(p, in)
	if !reflect.DeepEqual(ex.Reasons, []string{proto.ExhaustKernelCritical, proto.ExhaustCompressor}) {
		t.Errorf("reasons = %v", ex.Reasons)
	}
	// The kernel's low-swap note alone says it too.
	in.Machine.KernelCritMS = 0
	in.Machine.LowSwapMS = T0 - 2_000
	eq(t, "level from the low-swap note", memLevel(&p, nil, &in), proto.LevelCritical)

	// Without use_kernel_level none of it counts (like the kernel level).
	p.UseKernelLevel = false
	eq(t, "level without use_kernel_level", memLevel(&p, nil, &in), proto.LevelNormal)

	// Once the hold is over and the compressor is below the critical line,
	// only the warn line is left.
	p = exhaustParams()
	in = Inputs{NowMS: T0 + 31_000, Machine: incidentMachine(T0)}
	in.Machine.NowMS, in.Machine.KernelLevel = T0+31_000, 1
	eq(t, "level after the hold", memLevel(&p, nil, &in), proto.LevelWarn)
}

func TestExhaustDeficit(t *testing.T) {
	p := exhaustParams()
	in := Inputs{NowMS: T0, Machine: incidentMachine(T0)}
	ex := ExhaustionOf(p, in)
	// 2.1x - 2.0x of 36G, plus one MinVictim.
	want := in.Machine.CompressedBytes - in.Machine.TotalBytes/1000*2000 + p.MinVictimBytes
	eq(t, "deficit", exhaustDeficit(&p, &in, ex), want)

	in.Machine.CompressedBytes = 0
	in.Machine.LowSwapMS = T0
	eq(t, "deficit without the compressor", exhaustDeficit(&p, &in, ExhaustionOf(p, in)), p.MinVictimBytes)

	in.Machine.LowSwapMS, in.Machine.KernelCritMS = 0, 0
	eq(t, "deficit when not critical", exhaustDeficit(&p, &in, ExhaustionOf(p, in)), int64(0))
}

// exhaustSim is a sim at the incident, with RAM in the capacity override
// switched off so the machine sample decides, as on a real Mac.
func exhaustSim(t *testing.T, mode string) *sim {
	p := exhaustParams()
	p.Mode = mode
	m := newSim(t, p)
	m.mach = incidentMachine(m.now)
	m.mach.KernelCritMS = 0
	m.unit("pg:100", 100, T0-3_600_000, 21_500*MiB) // Google Chrome
	m.units["pg:100"].Comm = "Google Chrome"
	m.unit("pg:200", 200, T0-1_800_000, 9_800*MiB) // ChatGPT
	m.units["pg:200"].Comm = "ChatGPT"
	m.unit("pg:300", 300, T0-600_000, 7*GiB) // python3.12
	m.units["pg:300"].Comm = "python3.12"
	return m
}

// Enforce mode: the kernel's low-swap note makes pressure critical and the
// critical ladder kills enough to bring the compressor under its line, in
// victim order (unmanaged groups, youngest first), and no more.
func TestLowSwapKillsToCompressorLine(t *testing.T) {
	m := exhaustSim(t, ModeEnforce)
	m.mach.LowSwapMS = m.now
	out := m.tick(1000)
	info := evs(out, proto.VerbInfo)
	if len(info) == 0 || !strings.HasPrefix(info[0].Msg, "memory pressure critical: macOS is out of application memory") {
		t.Fatalf("no critical INFO naming the exhaustion:\n%s", dumpEvents(out))
	}
	if !hasAct(out.Actions, "pg:300", OpSignalGroup, sigTERM) {
		t.Fatalf("python3.12 (youngest) not terminated:\n%s", dumpEvents(out))
	}
	// Deficit 0.1x36G+64M ~= 3.7G: python3.12 (7G) covers it; Chrome and
	// ChatGPT are left alone, also on the following rounds while it dies.
	for i := 0; i < 4; i++ {
		for _, k := range []string{"pg:100", "pg:200"} {
			if hasAct(out.Actions, k, OpSignalGroup, sigTERM) || hasAct(out.Actions, k, OpSignalGroup, sigKILL) {
				t.Fatalf("%s signalled although python3.12 covers the deficit:\n%s", k, dumpEvents(out))
			}
		}
		out = m.tick(500)
	}
}

// Observe mode: the same situation only reports, and says what enforce
// mode would do.
func TestLowSwapObserveOnlyReports(t *testing.T) {
	m := exhaustSim(t, ModeObserve)
	m.mach.LowSwapMS = m.now
	out := m.tick(1000)
	if len(out.Actions) != 0 {
		t.Fatalf("observe mode acted: %+v", out.Actions)
	}
	var would []string
	for _, e := range evs(out, proto.VerbInfo) {
		if strings.HasPrefix(e.Msg, "would ") {
			would = append(would, e.Unit+" "+e.Msg)
		}
	}
	if len(would) == 0 || !strings.Contains(would[0], "pg:300") {
		t.Fatalf("no 'would kill' for python3.12:\n%s", dumpEvents(out))
	}
}

// One kernel note buys one answer: once a critical round has covered its
// deficit, the note counts as warn until there is fresh evidence.
func TestExhaustionAnswered(t *testing.T) {
	const now = T0
	p := exhaustParams()
	base := platform.Machine{NowMS: now, TotalBytes: 36 * GiB, AvailBytes: 20 * GiB, KernelLevel: 1,
		PSIMemSome10: -1, PSIMemFull10: -1, LowSwapMS: now - 2_000}
	in := Inputs{NowMS: now, Machine: base}
	eq(t, "unanswered", exhaustion(&p, nil, &in).Level, proto.LevelCritical)
	pr := &Pressure{ExhaustAnsweredMS: now - 1_000}
	ex := exhaustion(&p, pr, &in)
	if ex.Level != proto.LevelWarn || !ex.Answered || !reflect.DeepEqual(ex.Reasons, []string{proto.ExhaustLowSwap}) {
		t.Fatalf("answered note: %+v", ex)
	}
	eq(t, "memory level", memLevel(&p, pr, &in), proto.LevelWarn)
	eq(t, "ladder level", ladderLevel(&p, pr, &in), proto.LevelNormal)
	eq(t, "ladder level unanswered", ladderLevel(&p, nil, &in), proto.LevelCritical)

	in.Machine.LowSwapMS = now - 500 // a newer note
	eq(t, "newer note", exhaustion(&p, pr, &in).Level, proto.LevelCritical)

	in.Machine.LowSwapMS = now - 2_000
	in.Machine.CompressedBytes = in.Machine.TotalBytes * 21 / 10 // still over the line
	eq(t, "compressor over its line", exhaustion(&p, pr, &in).Level, proto.LevelCritical)

	// The same for a kernel critical note (at the compressor line exactly:
	// critical, but no excess left to free).
	p.CompressedCritPermille = 2000
	in.Machine = base
	in.Machine.TotalBytes = 36_000_000_000
	in.Machine.LowSwapMS, in.Machine.KernelCritMS = 0, now-2_000
	in.Machine.CompressedBytes = in.Machine.TotalBytes / 1000 * 2000
	eq(t, "kernel note unanswered", exhaustion(&p, nil, &in).Level, proto.LevelCritical)
	if ex := exhaustion(&p, pr, &in); ex.Level != proto.LevelWarn || !ex.Answered {
		t.Fatalf("answered kernel note: %+v", ex)
	}
	in.Machine.KernelCritMS = now - 100
	eq(t, "newer kernel note", exhaustion(&p, pr, &in).Level, proto.LevelCritical)

	// Below critical there is nothing to answer.
	in.Machine.KernelCritMS = 0
	if ex := exhaustion(&p, pr, &in); ex.Level != proto.LevelWarn || ex.Answered {
		t.Fatalf("compressor warn: %+v", ex)
	}
}

// unitKills ticks n times by dt and records, by unit key, when each unit
// was first sent SIGTERM; a unit is removed from the samples once
// signalled, as a process that exits on SIGTERM would be.
func unitKills(m *sim, killed map[string]int64, n int, dt int64) {
	for i := 0; i < n; i++ {
		out := m.tick(dt)
		for _, a := range out.Actions {
			if a.Unit == "" || a.Op != OpSignalGroup || a.Signal != sigTERM {
				continue
			}
			if _, ok := killed[a.Unit]; !ok {
				killed[a.Unit] = m.now
			}
			delete(m.units, a.Unit)
		}
	}
}

// The low-swap hold: one note, one answer. Victims exit once signalled, so
// they stop counting as dying; the rest of the hold must not pick new
// ones. It used to kill python3.12, ChatGPT and Google Chrome within 1.5s
// of a single note although python3.12 was enough (the compressor at 1.0x
// has no excess). TestLowSwapKillsToCompressorLine missed it: there
// python3.12 stays alive (dying) for the whole loop.
func TestLowSwapOneNoteOneAnswer(t *testing.T) {
	m := exhaustSim(t, ModeEnforce)
	m.mach.KernelLevel = 1                     // the kernel level alone is normal
	m.mach.CompressedBytes = m.mach.TotalBytes // 1.0x: no compressor excess
	m.mach.LowSwapMS = m.now
	killed := map[string]int64{}
	unitKills(m, killed, 20, 500)
	if len(killed) != 1 || killed["pg:300"] == 0 {
		t.Fatalf("killed %v, want only python3.12 (pg:300)", killed)
	}
	// The hold still pauses admission (warn), but stops nothing more.
	eq(t, "level during the hold", m.s.Pressure.Level, proto.LevelWarn)
	if m.s.Pressure.ExhaustAnsweredMS == 0 {
		t.Fatal("the note was not answered")
	}

	// A newer note is fresh evidence: one more victim, and only one.
	m.mach.LowSwapMS = m.now
	unitKills(m, killed, 80, 500)
	if len(killed) != 2 || killed["pg:200"] == 0 {
		t.Fatalf("killed %v, want python3.12 and then ChatGPT (pg:200)", killed)
	}
	// The hold is over: normal again. The answer is kept for another
	// exhaust_hold of calm, then forgotten.
	eq(t, "level after the hold", m.s.Pressure.Level, proto.LevelNormal)
	unitKills(m, killed, 60, 500)
	eq(t, "answer after the calm", m.s.Pressure.ExhaustAnsweredMS, int64(0))
	eq(t, "calm after the calm", m.s.Pressure.ExhaustCalmMS, int64(0))
	if len(killed) != 2 {
		t.Fatalf("killed %v after the hold", killed)
	}
}

// flapKills is unitKills while flip(on) toggles a signal every period ms.
func flapKills(m *sim, killed map[string]int64, total, period int64, flip func(on bool)) {
	on := true
	for t := int64(0); t < total; t += period {
		flip(on)
		unitKills(m, killed, int(period/500), 500)
		on = !on
	}
}

// A nearly full swap volume with only the compressor at warn (old data
// swapped out, memory not short by avail or the kernel level): warn, which
// stops nothing, also while the compressor flaps across its warn line. It
// used to be critical, killing python3.12 at once and one more group on
// each crossing.
func TestSwapDiskWithCompressorStopsNothing(t *testing.T) {
	m := exhaustSim(t, ModeEnforce)
	m.mach.KernelLevel, m.mach.AvailBytes = 1, 20*GiB
	m.mach.SwapUsed, m.mach.SwapDiskFreeBytes = 30*GiB, 4*GiB
	killed := map[string]int64{}
	flapKills(m, killed, 120_000, 10_000, func(on bool) {
		m.mach.CompressedBytes = m.mach.TotalBytes * 176 / 100
		if !on {
			m.mach.CompressedBytes = m.mach.TotalBytes * 174 / 100
		}
	})
	if len(killed) != 0 {
		t.Fatalf("killed %v at compressor warn with the swap volume full", killed)
	}
	m.mach.CompressedBytes = m.mach.TotalBytes * 18 / 10
	m.tick(1000)
	ex := ExhaustionAt(m.p, m.s, m.lastIn)
	if ex.Level != proto.LevelWarn || !reflect.DeepEqual(ex.Reasons, []string{proto.ExhaustSwapDisk, proto.ExhaustCompressor}) {
		t.Fatalf("exhaustion %+v", ex)
	}
}

// A nearly full swap volume with the kernel level flapping between warn
// and normal: critical on the first crossing, answered once, and the
// answer outlives dips shorter than exhaust_hold, so later crossings stop
// nothing more. It used to kill python3.12, ChatGPT and Google Chrome 20s
// apart. A dip as long as exhaust_hold ends the episode.
func TestSwapDiskFlappingKernelLevelOneAnswer(t *testing.T) {
	m := exhaustSim(t, ModeEnforce)
	m.mach.AvailBytes = 25 * GiB
	m.mach.CompressedBytes, m.mach.SwapUsed, m.mach.SwapDiskFreeBytes = 2*GiB, 10*GiB, 4*GiB
	killed := map[string]int64{}
	flapKills(m, killed, 120_000, 10_000, func(on bool) {
		m.mach.KernelLevel = 2
		if !on {
			m.mach.KernelLevel = 1
		}
	})
	if len(killed) != 1 || killed["pg:300"] == 0 {
		t.Fatalf("killed %v, want only python3.12 (pg:300)", killed)
	}
	if m.s.Pressure.ExhaustAnsweredMS == 0 {
		t.Fatal("answer lost during the flapping")
	}
	// A calm as long as the hold ends the episode; the next crossing is a
	// new one, with one answer of its own.
	m.mach.KernelLevel = 1
	unitKills(m, killed, int(m.p.ExhaustHoldMS/500)+2, 500)
	eq(t, "answer after the calm", m.s.Pressure.ExhaustAnsweredMS, int64(0))
	m.mach.KernelLevel = 2
	unitKills(m, killed, 20, 500)
	if len(killed) != 2 || killed["pg:200"] == 0 {
		t.Fatalf("killed %v, want python3.12 and then ChatGPT (pg:200)", killed)
	}
}

// Observe mode stops nothing, so it answers nothing: after a switch to
// enforce during the same low-swap hold, enforce acts on the next step. It
// used to keep the virtual answer and stop nothing for the rest of the
// hold.
func TestObserveThenEnforceStillAnswers(t *testing.T) {
	m := exhaustSim(t, ModeObserve)
	m.mach.KernelLevel = 1
	m.mach.CompressedBytes = m.mach.TotalBytes // 1.0x: no excess
	m.mach.LowSwapMS = m.now
	for i := 0; i < 2; i++ {
		if out := m.tick(500); len(out.Actions) != 0 {
			t.Fatalf("observe mode acted: %+v", out.Actions)
		}
	}
	if u := m.unitState("pg:300"); u == nil || !u.Enf.Virtual || (u.Enf.Stage != StageTerminating && u.Enf.Stage != StageKilled) {
		t.Fatalf("python3.12 not virtually killed: %+v", u)
	}
	eq(t, "observe answer", m.s.Pressure.ExhaustAnsweredMS, int64(0))
	eq(t, "observe level", m.s.Pressure.Level, proto.LevelCritical)

	m.p.Mode = ModeEnforce
	killed := map[string]int64{}
	unitKills(m, killed, 20, 500)
	if len(killed) != 1 || killed["pg:300"] == 0 {
		t.Fatalf("killed %v, want only python3.12 (pg:300)", killed)
	}
	if m.s.Pressure.ExhaustAnsweredMS == 0 {
		t.Fatal("the real round did not answer")
	}
}

// The same for a kernel critical note, with the compressor at its critical
// line (critical, but no excess to free): one victim per note.
func TestKernelCriticalNoteOneAnswer(t *testing.T) {
	m := exhaustSim(t, ModeEnforce)
	m.mach.KernelLevel = 1
	m.mach.TotalBytes = 36_000_000_000
	m.mach.CompressedBytes = m.mach.TotalBytes / 1000 * m.p.CompressedCritPermille
	m.mach.KernelCritMS = m.now
	killed := map[string]int64{}
	unitKills(m, killed, 60, 500)
	if len(killed) != 1 || killed["pg:300"] == 0 {
		t.Fatalf("killed %v, want only python3.12 (pg:300)", killed)
	}
}

// A nearly full disk on a Mac with plenty of memory: swap_disk alone pauses
// nothing and stops nothing (it used to make pressure critical at 4G free
// and kill every group in turn, or freeze and kill them one by one at 8G).
func TestSwapDiskAloneStopsNothing(t *testing.T) {
	for _, free := range []int64{4 * GiB, 8 * GiB} {
		m := exhaustSim(t, ModeEnforce)
		m.mach.KernelLevel, m.mach.AvailBytes = 1, 25*GiB
		m.mach.CompressedBytes, m.mach.SwapUsed, m.mach.SwapDiskFreeBytes = 2*GiB, 200*MiB, free
		m.submit("j", proto.SubmitRequest{})
		mustEv(t, m.tick(1000), proto.VerbAdmitted, "j")
		out := m.run(100, 1000)
		for _, a := range out.Actions {
			if a.Unit != "" {
				t.Fatalf("%s free: acted on %s: %+v", units.FormatBytes(free), a.Unit, a)
			}
		}
		for _, e := range evs(out, proto.VerbWarn) {
			if e.Policy == proto.PolicyPressure {
				t.Fatalf("%s free: pressure warning %s", units.FormatBytes(free), e.Line())
			}
		}
		eq(t, "level", m.s.Pressure.Level, proto.LevelNormal)
		ex := ExhaustionAt(m.p, m.s, m.lastIn)
		if ex.Level != proto.LevelNormal || !reflect.DeepEqual(ex.Reasons, []string{proto.ExhaustSwapDisk}) || ex.Msg == "" {
			t.Fatalf("%s free: exhaustion %+v", units.FormatBytes(free), ex)
		}
	}
}

// The compressor at warn alone (old data swapped out by long-running apps,
// the kernel at normal): admission pauses, but nothing running is warned,
// throttled, frozen or killed, however long it lasts. A victim an earlier
// kernel warn chose steps down as at normal pressure.
func TestCompressorWarnStopsNothing(t *testing.T) {
	m := exhaustSim(t, ModeEnforce)
	m.mach.KernelLevel = 1
	m.mach.CompressedBytes = m.mach.TotalBytes * 18 / 10
	m.submit("j", proto.SubmitRequest{})
	out := m.run(120, 1000)
	if len(out.Actions) != 0 {
		t.Fatalf("acted at compressor warn: %+v", out.Actions)
	}
	if w := evs(out, proto.VerbWarn); len(w) != 0 {
		t.Fatalf("warned at compressor warn: %s", w[0].Line())
	}
	eq(t, "level", m.s.Pressure.Level, proto.LevelWarn)
	if j := m.job("j"); j == nil || j.State != JobQueued {
		t.Fatalf("job not held in the queue: %+v", j)
	}

	m = exhaustSim(t, ModeEnforce)
	m.mach.CompressedBytes = m.mach.TotalBytes * 18 / 10 // kernel level 2: warn
	mustEv(t, m.tick(1000), proto.VerbWarn, "pg:300")
	m.mach.KernelLevel = 1
	out = m.run(10, 1000)
	mustEv(t, out, proto.VerbOK, "pg:300")
	if len(out.Actions) != 0 {
		t.Fatalf("acted after the kernel warn ended: %+v", out.Actions)
	}
}

func TestCriticalPlan(t *testing.T) {
	m := exhaustSim(t, ModeObserve)
	m.mach.LowSwapMS = m.now
	m.now += 1000
	in := m.inputs()
	m.now -= 1000
	pl := CriticalPlanOf(m.p, State{}, in, 3)
	if len(pl.Stopping) != 0 || len(pl.Next) != 1 || pl.Next[0].Unit != "pg:300" || pl.Next[0].Comm != "python3.12" || pl.Next[0].UsedBytes != 7*GiB {
		t.Fatalf("plan = %+v", pl)
	}
	// After observe steps that virtually killed python3.12, enforce mode
	// would still stop python3.12 first, as PressureOrder (pace brief) says.
	for i := 0; i < 3; i++ {
		m.tick(1000)
	}
	if u := m.unitState("pg:300"); u == nil || !u.Enf.Virtual || u.Enf.Stage != StageKilled {
		t.Fatalf("python3.12 not virtually killed: %+v", u)
	}
	pl = CriticalPlanOf(m.p, m.s, m.lastIn, 3)
	if len(pl.Stopping) != 0 || len(pl.Next) != 1 || pl.Next[0].Unit != "pg:300" {
		t.Fatalf("plan after observe steps = %+v", pl)
	}
	need, ord := PressureOrder(m.p, m.s, m.lastIn, 10)
	if need != pl.NeedBytes || len(ord) != 3 || ord[0].Unit != "pg:300" || !ord[0].Chosen || ord[1].Chosen {
		t.Fatalf("order = %d %+v", need, ord)
	}
	// A larger deficit takes more, in victim order (youngest first).
	in.Machine.CompressedBytes = in.Machine.TotalBytes * 26 / 10
	pl = CriticalPlanOf(m.p, State{}, in, 3)
	if len(pl.Next) != 3 || pl.Next[0].Unit != "pg:300" || pl.Next[1].Unit != "pg:200" || pl.Next[2].Unit != "pg:100" || pl.MoreNext {
		t.Fatalf("plan = %+v", pl)
	}
	if pl := CriticalPlanOf(m.p, State{}, in, 1); len(pl.Next) != 1 || !pl.MoreNext {
		t.Fatalf("limit ignored: %+v", pl)
	}
}

// Enforce mode: while the victim terminates, the plan says it is being
// stopped and names no new one, as the ladder takes none.
func TestCriticalPlanWhileTerminating(t *testing.T) {
	m := exhaustSim(t, ModeEnforce)
	m.p.CriticalGraceMS = 3_000
	m.mach.KernelCritMS = m.now // 2.1x RAM compressed: critical
	if out := m.tick(1000); !hasAct(out.Actions, "pg:300", OpSignalGroup, sigTERM) {
		t.Fatalf("python3.12 not terminated:\n%s", dumpEvents(out))
	}
	pl := CriticalPlanOf(m.p, m.s, m.lastIn, 3)
	if len(pl.Stopping) != 1 || pl.Stopping[0].Unit != "pg:300" || len(pl.Next) != 0 {
		t.Fatalf("plan = %+v", pl)
	}
	_, ord := PressureOrder(m.p, m.s, m.lastIn, 10)
	if len(ord) != 3 || !ord[0].Stopping || !ord[0].Chosen || ord[0].Unit != "pg:300" || ord[1].Chosen {
		t.Fatalf("order = %+v", ord)
	}
	if out := m.tick(500); len(acts(out.Actions, "pg:200", OpSignalGroup, sigTERM)) != 0 {
		t.Fatalf("ChatGPT stopped while python3.12 covers the deficit")
	}
}

// Nothing in scope to stop: the plan is empty.
func TestCriticalPlanEmpty(t *testing.T) {
	m := exhaustSim(t, ModeEnforce)
	m.units = map[string]*UnitSample{}
	m.mach.LowSwapMS = m.now
	pl := CriticalPlanOf(m.p, State{}, m.inputs(), 3)
	if pl.NeedBytes <= 0 || len(pl.Stopping) != 0 || len(pl.Next) != 0 || pl.MoreNext || pl.MoreStopping {
		t.Fatalf("plan = %+v", pl)
	}
}

// Below critical, the victims named for "if it turned critical" still
// cover the compressor's excess, not just one byte.
func TestCriticalPlanAtWarn(t *testing.T) {
	m := exhaustSim(t, ModeObserve)
	m.mach.KernelCritMS = 0 // compressor alone: warn
	in := m.inputs()
	eq(t, "level", memLevel(&m.p, nil, &in), proto.LevelWarn)
	pl := CriticalPlanOf(m.p, State{}, in, 3)
	if len(pl.Next) != 1 || pl.Next[0].Unit != "pg:300" {
		t.Fatalf("plan = %+v", pl)
	}
	m.units["pg:300"].UsedBytes = 2 * GiB // python alone no longer covers 0.1x36G
	pl = CriticalPlanOf(m.p, State{}, m.inputs(), 3)
	if len(pl.Next) != 2 || pl.Next[0].Unit != "pg:300" || pl.Next[1].Unit != "pg:200" {
		t.Fatalf("plan = %+v", pl)
	}
}
