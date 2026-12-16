package daemon

import (
	"testing"

	"github.com/fireharp/pace/internal/config"
	"github.com/fireharp/pace/internal/policy"
	"github.com/fireharp/pace/internal/proto"
)

func TestRunNowOnlySelectedJob(t *testing.T) {
	h := newHarness(t, hopt{fn: policy.Step, noStart: true, cfg: func(c *config.Resolved) {
		c.Params.UseKernelLevel = true
		c.Params.DiskCritFreeBytes = 1 << 30
	}})
	h.fake.Mach.KernelLevel = 4
	h.start()
	queue := func(name string, size int64) (string, *evStream) {
		t.Helper()
		s := h.openStream("/v1/jobs", proto.SubmitRequest{Argv: []string{name}, EstimateBytes: size})
		id := s.expect(proto.VerbAccepted).Job
		for e := s.next(); e.Verb != proto.VerbQueued; e = s.next() {
			if e.Verb != proto.VerbAccepted {
				t.Fatalf("expected queued, got %+v", e)
			}
		}
		return id, s
	}
	run := func(id string, want int) {
		t.Helper()
		resp, body := h.post("/v1/jobs/"+id+"/run-now", "{}")
		mustCode(t, resp, body, want)
	}
	first, _ := queue("first", 6<<30)
	second, stream := queue("second", 2<<30)
	run(second, 409) // Critical pressure.
	h.fake.Lock()
	h.fake.Mach.KernelLevel = 2
	h.fake.Unlock()
	eventually(t, "warning pressure", func() bool { return h.status().Pressure == proto.LevelWarn })
	if len(h.status().Queued) != 2 {
		t.Fatal("failed override must not persist when pressure drops")
	}
	h.fake.Lock()
	h.fake.Mach.DiskFreeBytes = 0
	h.fake.Unlock()
	if e := stream.expect(proto.VerbQueued); e.Reason != proto.ReasonDisk {
		t.Fatalf("expected disk pause, got %+v", e)
	}
	run(second, 409)
	h.fake.Lock()
	h.fake.Mach.DiskFreeBytes = 100 << 30
	h.fake.Unlock()
	stream.expect(proto.VerbQueued)
	run(second, 200)
	stream.expect(proto.VerbAdmitted)
	run(second, 409) // A repeated click cannot start it again.
	run(first, 409)  // Only 5 GiB remains after reservations.
	st := h.status()
	if len(st.Running) != 1 || st.Running[0].ID != second || len(st.Queued) != 1 || st.Queued[0].ID != first {
		t.Fatalf("running=%+v queued=%+v", st.Running, st.Queued)
	}
}
