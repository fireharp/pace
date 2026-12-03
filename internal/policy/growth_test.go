package policy

import (
	"testing"

	"github.com/fireharp/pace/internal/platform"
	"github.com/fireharp/pace/internal/proto"
)

func TestCriticalAllocatedSwapRanksGrowingGroup(t *testing.T) {
	p := testParams()
	p.UseKernelLevel = true
	p.WarnPressureNotifyOnly = true
	p.RankGrowthAtFullSwap = true
	in := Inputs{
		NowMS: 120_000,
		Machine: platform.Machine{
			TotalBytes: 36 * GiB, AvailBytes: 9 * GiB, KernelLevel: 4,
			SwapUsed: 17 * GiB, SwapTotal: 18 * GiB,
		},
		Units: []UnitSample{
			{Key: "browser", PGID: 100, LeaderPID: 100, StartMS: 1, UsedBytes: 17 * GiB, GrowthBytes: 800 * MiB},
			{Key: "messaging", PGID: 200, LeaderPID: 200, StartMS: 2, UsedBytes: 200 * MiB},
			{Key: "capture", PGID: 300, LeaderPID: 300, StartMS: 3, UsedBytes: 111 * MiB},
		},
	}
	for _, tc := range []struct {
		name        string
		used, total int64
		level       int
		want        string
	}{
		{"nearly full", 17 * GiB, 18 * GiB, 4, "browser"},
		{"space remains", 17 * GiB, 20 * GiB, 4, "capture"},
		{"small allocation", 2 * GiB, 2 * GiB, 4, "capture"},
		{"unknown allocation", 17 * GiB, 0, 4, "capture"},
		{"warning", 17 * GiB, 18 * GiB, 2, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := in
			in.Machine.SwapUsed, in.Machine.SwapTotal = tc.used, tc.total
			in.Machine.KernelLevel = tc.level
			_, out := Step(p, State{}, in)
			if tc.want == "" {
				if len(out.Actions) != 0 {
					t.Fatalf("warning should only notify: %+v", out.Actions)
				}
				return
			}
			if len(out.Actions) != 1 || out.Actions[0].Unit != tc.want || out.Actions[0].Signal != sigTERM {
				t.Fatalf("expected only %s SIGTERM, got %+v", tc.want, out.Actions)
			}
		})
	}
	p.RankGrowthAtFullSwap = false
	_, out := Step(p, State{}, in)
	if len(out.Actions) != 1 || out.Actions[0].Unit != "capture" {
		t.Fatalf("old policy logs should still replay the original target: %+v", out.Actions)
	}
}

func TestCriticalSwapPressureTargetsGrowingGroup(t *testing.T) {
	p := testParams()
	p.UseKernelLevel = true
	now := int64(120_000)
	in := Inputs{
		NowMS:   now,
		Machine: platform.Machine{NowMS: now, TotalBytes: 36 * GiB, AvailBytes: 12 * GiB, KernelLevel: 4, SwapUsed: 35 * GiB},
		Units: []UnitSample{
			{Key: "browser", PGID: 100, LeaderPID: 100, StartMS: 1, UsedBytes: 32 * GiB},
			{Key: "steady", PGID: 200, LeaderPID: 200, StartMS: 2, UsedBytes: 14 * GiB},
			{Key: "ending", PGID: 300, LeaderPID: 300, StartMS: 3, UsedBytes: 300 * MiB},
		},
	}
	var growth UnitGrowth
	previous := in
	previous.Machine.NowMS -= growthWindowMS
	previous.Units = append([]UnitSample(nil), in.Units...)
	previous.Units[0].UsedBytes = 30 * GiB
	growth.Annotate(previous)
	in = growth.Annotate(in)
	state := State{Units: []Unit{{Key: "ending", Enf: Enforcement{Stage: StageTerminating, StageMS: now, NextStepMS: now + 1000}}}}
	next, out := Step(p, state, in)
	if len(out.Actions) != 1 || out.Actions[0].Unit != "browser" || out.Actions[0].Signal != sigTERM || out.Actions[0].Policy != proto.PolicyPressure {
		t.Fatalf("expected browser SIGTERM, got %+v", out.Actions)
	}
	need, order := PressureOrder(p, state, in, 3)
	if need != in.Machine.TotalBytes/20 || len(order) < 2 || !order[0].Stopping || order[1].Unit != "browser" || !order[1].Chosen {
		t.Fatalf("unexpected relief and victim order: %d, %+v", need, order)
	}
	in.NowMS += p.CriticalStepMS
	_, out = Step(p, next, in)
	if len(out.Actions) != 0 {
		t.Fatalf("already stopping the browser: %+v", out.Actions)
	}
	p.Mode = ModeObserve
	_, out = Step(p, state, in)
	if len(out.Actions) != 0 || len(out.Would) != 1 || out.Would[0].Unit != "browser" {
		t.Fatalf("observe should only preview the browser termination: %+v", out)
	}

	p.Mode = ModeEnforce
	in.Machine.SwapUsed = 27 * GiB
	_, out = Step(p, state, in)
	if len(out.Actions) != 0 {
		t.Fatalf("light swap use should keep the existing relief target: %+v", out.Actions)
	}
}
