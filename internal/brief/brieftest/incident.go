// Package brieftest writes a synthetic decision log for brief tests: the
// shape of the 2026-11-26 22:40 incident on the MacBook, where an old
// launchd build (pg 4489) grew to 12G while the unmanaged victim order
// (youngest group first) named small young apps.
package brieftest

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/fireharp/pace/internal/dlog"
	"github.com/fireharp/pace/internal/platform"
	"github.com/fireharp/pace/internal/policy"
	"github.com/fireharp/pace/internal/proto"
)

const (
	GiB = int64(1) << 30
	MiB = int64(1) << 20
)

// Incident describes what WriteIncident wrote.
type Incident struct {
	Dir       string
	AnchorSeq int64 // the first record at kernel level 4
	AnchorTS  int64
	FirstTS   int64
	LastTS    int64
	Records   int
	BuildPGID int // the growing group
	YoungPGID int // the youngest small group (first in victim order)
}

// Params are observe-mode params of a 36G Mac with kernel levels on.
func Params() policy.Params {
	return policy.Params{
		Mode: policy.ModeObserve, UseKernelLevel: true, ReserveBytes: 4 * GiB,
		WarnAvailPermille: 150, CritAvailPermille: 70, PSIWarn10: 100, PSICrit10: 50,
		BudgetWarnPermille: 900, TolerancePermille: 100, WarnDeadlineMS: 20_000, GraceMS: 5_000,
		CriticalGraceMS: 1_000, StepMS: 2_000, CriticalStepMS: 500, RecoverHoldMS: 5_000,
		OrphanGraceMS: 10_000, MinVictimBytes: 64 * MiB, UnmanagedPriority: 2,
		DefaultQueueTimeoutMS: 1_800_000, CPUWarnPerCoreMilli: 1_500, CPUOKPerCoreMilli: 1_000,
		DiskWarnFreeBytes: 10 * GiB, DiskCritFreeBytes: 3 * GiB, MarginPermille: 100,
		HistorySize: 20, HistoryMinSamples: 3, HistoryMaxKeys: 256,
		Classes:      []policy.ClassParams{{Name: "default", EstimateBytes: GiB, BudgetBytes: 2 * GiB, WallLimitMS: 1_800_000, NoProgressMS: 600_000, Priority: 5}},
		DefaultClass: "default",
	}
}

// WriteIncident writes dir/decisions.jsonl (21 records 30s apart, then 6
// at 250ms around the kernel-critical moment) and dir/alerts.jsonl. The
// anchor (kernel level 4) is at start+10m. opts sets the dlog options
// (a small MaxBytes rotates into decisions.jsonl.1.gz).
func WriteIncident(dir string, start time.Time, opts dlog.Options) (Incident, error) {
	inc := Incident{Dir: dir, BuildPGID: 4489, YoungPGID: 28842}
	w, err := dlog.Open(dir, opts)
	if err != nil {
		return inc, err
	}
	af, err := os.OpenFile(filepath.Join(dir, "alerts.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return inc, err
	}
	defer af.Close()
	p := Params()
	t0 := start.UnixMilli()
	old := t0 - 3*24*3600_000
	unit := func(pg int, comm string, startMS, used int64) policy.UnitSample {
		return policy.UnitSample{Key: "pg:" + itoa(pg) + ":" + itoa64(startMS), PGID: pg, LeaderPID: pg, StartMS: startMS, Comm: comm, UsedBytes: used, NProcs: 1, PIDs: []int{pg}}
	}
	var s policy.State
	var times []int64
	for i := 0; i <= 20; i++ {
		times = append(times, t0+int64(i)*30_000)
	}
	anchor := t0 + 10*60_000 + 5_000
	for k := 0; k < 6; k++ {
		times = append(times, anchor+int64(k)*250)
	}
	sortInt64(times)
	for _, now := range times {
		frac := float64(now-t0) / float64(10*60_000)
		if frac > 1 {
			frac = 1
		}
		build := 3*GiB + int64(frac*float64(9*GiB))
		level := 2
		avail := 13*GiB - int64(frac*float64(1*GiB))
		if now >= anchor && now < anchor+1_000 {
			level = 4
		}
		if now < t0+60_000 {
			level = 1
		}
		in := policy.Inputs{
			NowMS: now,
			Machine: platform.Machine{NowMS: now, TotalBytes: 36 * GiB, AvailBytes: avail, KernelLevel: level,
				SwapTotal: 36 * GiB, SwapUsed: 34*GiB + int64(frac*float64(GiB)), PSIMemSome10: -1, PSIMemFull10: -1,
				Load1Milli: 9_500, NCPU: 12, DiskFreeBytes: 80 * GiB},
			Units: []policy.UnitSample{
				unit(3158, "Google Chrome", old, 18*GiB),
				unit(4489, "python3.12", old+20_000, build),
				unit(19408, "Telegram", t0-24*60_000, 187*MiB),
				unit(28842, "disclaimer", t0-3*60_000, 661*MiB),
				unit(8400, "ChatGPT", old+16*3600_000, 10*GiB),
			},
		}
		in.ScopedUsedBytes = 0
		for _, u := range in.Units {
			in.ScopedUsedBytes += u.UsedBytes
		}
		sortUnits(in.Units)
		before := s
		ns, out := policy.Step(p, s, in)
		kind := dlog.KindHeartbeat
		if !out.Empty() {
			kind = dlog.KindStep
		}
		pp := p
		w.Write(dlog.Record{Kind: kind, TS: now, Version: "test", Params: &pp, State: &before, In: &in, Out: &out, StateHash: dlog.StateHash(ns)})
		inc.Records++
		if level == 4 && inc.AnchorTS == 0 {
			inc.AnchorTS = now
			inc.AnchorSeq = int64(inc.Records)
		}
		for _, e := range out.Events {
			b, _ := json.Marshal(e)
			af.Write(append(b, '\n'))
		}
		s = ns
	}
	inc.FirstTS, inc.LastTS = times[0], times[len(times)-1]
	return inc, w.Close()
}

func itoa(n int) string { return itoa64(int64(n)) }

func itoa64(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func sortInt64(x []int64) {
	for i := 1; i < len(x); i++ {
		for j := i; j > 0 && x[j] < x[j-1]; j-- {
			x[j], x[j-1] = x[j-1], x[j]
		}
	}
}

func sortUnits(u []policy.UnitSample) {
	for i := 1; i < len(u); i++ {
		for j := i; j > 0 && u[j].Key < u[j-1].Key; j-- {
			u[j], u[j-1] = u[j-1], u[j]
		}
	}
}

// SecretArgv is a command line that carries secrets in the forms redaction
// must catch, quoted values, escaped quotes and backslashes included.
var SecretArgv = []string{
	"deploy", "--token", "abc def S3CRETONE",
	`--password=zz "q" S3CRETTWO`,
	"-H", "Authorization: Bearer S3CRETTHREE",
	`API_KEY=va\lue"S3CRETFOUR`,
	"sh", "-c", `PGPASSWORD="hunter2 S3CRETFIVE" psql -c 'select 1'`,
	"--data", `{"token":"S3CRETSIX \"x\""}`,
}

// SecretValues are the substrings of SecretArgv (and SecretCmdline) that
// no output of a brief may contain.
var SecretValues = []string{"S3CRETONE", "abc def", "S3CRETTWO", "S3CRETTHREE", "S3CRETFOUR", `va\lue`, "S3CRETFIVE", "hunter2", "S3CRETSIX", "S3CRETSEVEN", "S3CRETEIGHT"}

// SecretCmdline is a live command line with secrets as ps prints it: the
// argv joined by spaces, no quotes (the --token value was one element "abc
// def S3CRETSEVEN", the variable "PGPASSWORD=x S3CRETEIGHT").
const SecretCmdline = `python3 build.py --token abc def S3CRETSEVEN --check PGPASSWORD=x S3CRETEIGHT -v`

// InjectSubmit adds a submit event of argv to record seq of dir's
// decisions.jsonl (not rotated), with the job key pace derives from argv.
func InjectSubmit(dir string, seq int64, argv []string) error {
	path := filepath.Join(dir, "decisions.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var out []byte
	for _, line := range bytes.Split(bytes.TrimRight(data, "\n"), []byte("\n")) {
		var r dlog.Record
		if err := json.Unmarshal(line, &r); err != nil {
			return err
		}
		if r.Seq == seq && r.In != nil {
			r.In.Events = append(r.In.Events, policy.InEvent{Kind: policy.EvSubmit, Job: "j-secret", Submit: &proto.SubmitRequest{
				Argv: argv, Cwd: "/work", Key: policy.DeriveKey(argv),
			}})
			if line, err = json.Marshal(r); err != nil {
				return err
			}
		}
		out = append(append(out, line...), '\n')
	}
	return os.WriteFile(path, out, 0o600)
}
