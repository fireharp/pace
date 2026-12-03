package policy

import "testing"

func TestPressureOrderYoungestFirstIgnoresVirtual(t *testing.T) {
	p := testParams()
	p.Mode = ModeObserve
	now := int64(10_000_000)
	in := Inputs{NowMS: now, ScopedUsedBytes: 14 * GiB}
	in.Machine.TotalBytes, in.Machine.AvailBytes, in.Machine.KernelLevel = 16*GiB, 1*GiB, 4
	in.Units = []UnitSample{
		{Key: "pg:10:1", PGID: 10, LeaderPID: 10, StartMS: 1, Comm: "build", UsedBytes: 9 * GiB, NProcs: 3},
		{Key: "pg:20:9000000", PGID: 20, LeaderPID: 20, StartMS: 9_000_000, Comm: "young", UsedBytes: 300 * MiB, NProcs: 1},
		{Key: "pg:30:5000000", PGID: 30, LeaderPID: 30, StartMS: 5_000_000, Comm: "mid", UsedBytes: 200 * MiB, NProcs: 1},
		{Key: "pg:40:5000001", PGID: 40, LeaderPID: 40, StartMS: 5_000_001, Comm: "tiny", UsedBytes: 1 * MiB, NProcs: 1},
	}
	// The young group was killed virtually in observe mode: enforce ignores that.
	s := State{Units: []Unit{{Key: "pg:20:9000000", PGID: 20, LeaderPID: 20, StartMS: 9_000_000, Comm: "young", Enf: Enforcement{Stage: StageKilled, Virtual: true}}}}
	need, got := PressureOrder(p, s, in, 10)
	if need <= 0 {
		t.Fatalf("need = %d", need)
	}
	want := []string{"young", "mid", "build"}
	if len(got) != len(want) {
		t.Fatalf("order = %+v, want %v (tiny is below min_victim)", got, want)
	}
	var freed int64
	for i, r := range got {
		if r.Comm != want[i] {
			t.Errorf("#%d = %s, want %s", i+1, r.Comm, want[i])
		}
		if r.Chosen != (freed < need) {
			t.Errorf("#%d chosen=%v with %d of %d freed before it", i+1, r.Chosen, freed, need)
		}
		freed += r.UsedBytes
	}
	if !got[0].Chosen || got[0].Unit != "pg:20:9000000" || got[0].PGID != 20 {
		t.Errorf("head = %+v", got[0])
	}
	if _, got := PressureOrder(p, s, in, 1); len(got) != 1 {
		t.Errorf("limit 1 gave %d", len(got))
	}
}
