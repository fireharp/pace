package policy

import (
	"testing"

	"github.com/fireharp/pace/internal/proto"
)

// A low-swap alert arrived while the live kernel level was still warn.
// The large group exited before compressed memory caught up.
func TestLowSwapRecovery(t *testing.T) {
	p := exhaustParams()
	p.WarnPressureNotifyOnly, p.RankGrowthAtFullSwap, p.TrackExhaustRecovery = true, true, true
	in := Inputs{NowMS: T0, Machine: incidentMachine(T0), Units: []UnitSample{
		{Key: "pack", PGID: 100, LeaderPID: 100, StartMS: 2, UsedBytes: 31 * GiB, GrowthBytes: 13 * GiB},
		{Key: "app", PGID: 200, LeaderPID: 200, StartMS: 1, UsedBytes: 4 * GiB},
		{Key: "shell", PGID: 300, LeaderPID: 300, StartMS: 3, UsedBytes: 774 * MiB},
	}}
	m := &in.Machine
	m.KernelCritMS, m.LowSwapMS, m.CompressedBytes = 0, T0, 87*GiB
	legacy := p
	legacy.TrackExhaustRecovery = false
	_, old := Step(legacy, State{}, in)
	if len(old.Actions) != 2 || old.Actions[0].Unit != "shell" {
		t.Fatalf("historical order: %+v", old.Actions)
	}
	need, order := PressureOrder(p, State{}, in, 3)
	if need > 31*GiB || len(order) != 3 || order[0].Unit != "pack" || order[1].Chosen {
		t.Fatalf("preview: need=%d order=%+v", need, order)
	}
	s, out := Step(p, State{}, in)
	if len(out.Actions) != 1 || out.Actions[0].Unit != "pack" || out.Actions[0].Signal != sigTERM {
		t.Fatalf("first round: %+v", out.Actions)
	}
	in.Units = in.Units[1:]
	for _, mb := range []int64{82 * 1024, 79 * 1024, 79*1024 + 160, 75 * 1024} {
		in.NowMS += p.CriticalStepMS
		m.NowMS, m.CompressedBytes = in.NowMS, mb*MiB
		s, out = Step(p, s, in)
		if len(out.Actions) != 0 || !ExhaustionAt(p, s, in).Answered || Assess(p, s, in).Admitting {
			t.Fatalf("recovering at %d MiB: %+v", mb, out)
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*Inputs)
	}{
		{"stalled", func(i *Inputs) { i.NowMS += p.CriticalStepMS }},
		{"rising", func(i *Inputs) { i.Machine.CompressedBytes += GiB }},
		{"new low swap", func(i *Inputs) { i.Machine.LowSwapMS = i.NowMS }},
		{"new critical note", func(i *Inputs) { i.Machine.KernelCritMS = i.NowMS }},
		{"live critical", func(i *Inputs) { i.Machine.KernelLevel = 4 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := in
			next.NowMS += p.CriticalStepMS
			tc.change(&next)
			next.Machine.NowMS = next.NowMS
			ns, out := Step(p, s, next)
			if ns.Pressure.Level != proto.LevelCritical || len(out.Actions) == 0 {
				t.Fatalf("critical enforcement missing: %+v", out)
			}
		})
	}
}
