package brief

import (
	"net/url"
	"strings"
	"testing"

	"github.com/fireharp/pace/internal/brief/brieftest"
	"github.com/fireharp/pace/internal/dlog"
	"github.com/fireharp/pace/internal/platform"
	"github.com/fireharp/pace/internal/policy"
	"github.com/fireharp/pace/internal/proto"
)

// The constraints and done criteria name this machine's services and keep
// the mode the daemon runs in, whatever it is.
func TestConstraintsFollowOSAndMode(t *testing.T) {
	inc := incident(t, dlog.Options{})
	for _, c := range []struct {
		goos, mode string
		want, not  []string
	}{
		{"darwin", "observe",
			[]string{"this Mac", "com.pace.daemon", "`launchctl`", "out of observe mode", "mode=observe"},
			[]string{"MacBook", "systemctl"}},
		{"linux", "enforce",
			[]string{"this machine", "pace.service", "`systemctl --user`", "mode=enforce now): do not change it", "may queue, refuse, freeze or kill", "still in mode=enforce"},
			[]string{"Mac", "launchctl", "out of observe mode", "mode=observe"}},
		{"linux", "warn-only",
			[]string{"mode=warn-only now", "stops nothing", "still in mode=warn-only"},
			[]string{"launchctl", "out of observe mode", "mode=observe"}},
	} {
		st := []byte(`{"v":1,"ts":1,"mode":"` + c.mode + `","pressure":"normal"}`)
		b := collect(t, Options{LogDir: inc.Dir, Seq: inc.AnchorSeq, GOOS: c.goos, StatusJSON: st})
		text := strings.Join(append(append([]string{}, b.Constraints...), b.Done...), "\n")
		for _, w := range c.want {
			if !strings.Contains(text, w) {
				t.Errorf("%s/%s: lacks %q:\n%s", c.goos, c.mode, w, text)
			}
		}
		for _, w := range c.not {
			if strings.Contains(text, w) {
				t.Errorf("%s/%s: says %q:\n%s", c.goos, c.mode, w, text)
			}
		}
	}
	// No mode known (daemon down, no records): nothing claims one.
	b := collect(t, Options{LogDir: t.TempDir(), At: "now", GOOS: "linux", StatusErr: "connection refused"})
	text := strings.Join(append(append([]string{}, b.Constraints...), b.Done...), "\n")
	if strings.Contains(text, "mode=") || !strings.Contains(text, "check `pace status` first") {
		t.Errorf("unknown mode:\n%s", text)
	}
}

// The fallback prompt never points at a file that was not written.
func TestPromptNotSaved(t *testing.T) {
	b := &Brief{Title: "memory pressure critical", Task: "fix it", Findings: []string{"grew"}, Constraints: []string{"never stress"}}
	md := "# pace brief: é\n\n" + strings.Repeat("evidence é line\n", 1000)
	for _, max := range []int{CLIPromptMax, DesktopPromptMax} {
		p, whole := Prompt(b, md, max)
		if whole || len(p) > max || !strings.Contains(p, "not saved") || !strings.Contains(p, "# pace brief: é") || strings.Contains(p, "first: .") || !strings.HasSuffix(p, "…") {
			t.Errorf("max %d: whole=%v len=%d prompt starts %q", max, whole, len(p), p[:min(len(p), 200)])
		}
	}
	f := &fakeSys{have: map[string]bool{"/Users/u/Applications/Claude Code URL Handler.app": true}}
	r, err := Deliver(f.sys("darwin"), b, md, ToCLI, "")
	if err != nil || r.Whole || !strings.Contains(r.Detail, "not saved") || strings.Contains(r.Detail, "points at") {
		t.Fatalf("cli not saved: %+v %v", r, err)
	}
	u, _ := url.Parse(strings.TrimPrefix(f.calls[0], "/usr/bin/open "))
	if q := u.Query().Get("q"); len(q) > CLIPromptMax || !strings.Contains(q, "evidence") {
		t.Errorf("prompt = %d bytes", len(q))
	}
	if len(f.stdin) < 2 || string(f.stdin[1]) != md {
		t.Error("the whole brief is not on the clipboard")
	}
	// Saved: the pointer prompt names the file and the brief's constraints.
	b.Path = "/logs/briefs/brief-1.md"
	if p, _ := Prompt(b, md, CLIPromptMax); !strings.Contains(p, b.Path) || !strings.Contains(p, "never stress") || len(p) > CLIPromptMax {
		t.Errorf("pointer prompt = %q", p)
	}
}

// exhaustEnts are records whose machine shows exhaustion: lowSwap marks
// the kernel's out-of-paging-space note (critical), else only the
// compressor holds 1.6x RAM (warn).
func exhaustEnts(lowSwap bool) []entry {
	p := brieftest.Params()
	p.ExhaustHoldMS, p.CompressedWarnPermille, p.CompressedCritPermille = 120_000, 1_500, 2_000
	var ents []entry
	for i := int64(0); i < 3; i++ {
		now := 1_000_000 + i*1_000
		m := platform.Machine{NowMS: now, TotalBytes: 36 * brieftest.GiB, AvailBytes: 12 * brieftest.GiB, CompressedBytes: 58 * brieftest.GiB, KernelLevel: 2}
		if lowSwap && i == 1 {
			m.LowSwapMS = now
		}
		pp := p
		ents = append(ents, entry{rec: dlog.Record{Kind: dlog.KindHeartbeat, Seq: i + 1, TS: now, Params: &pp, State: &policy.State{}, In: &policy.Inputs{NowMS: now, Machine: m}}})
	}
	return ents
}

// The title says "out of application memory" only when the incident it is
// about reached critical exhaustion, whatever status says now.
func TestTitleExhaustion(t *testing.T) {
	params := func(r dlog.Record) *policy.Params { return r.Params }
	crit := machineSnap(exhaustEnts(true), 2, params)
	if crit.ExhaustionLevel != proto.LevelCritical || crit.ExhaustionRecords != 1 || crit.ExhaustionTS != 1_001_000 || !strings.Contains(crit.ExhaustionMsg, "paging space") {
		t.Fatalf("critical window: %+v", crit)
	}
	warn := machineSnap(exhaustEnts(false), 2, params)
	if warn.ExhaustionLevel != proto.LevelWarn || warn.ExhaustionRecords != 0 {
		t.Fatalf("warn window: %+v", warn)
	}
	statusWarn := &StatusSnap{ExhaustionActive: true, ExhaustionLevel: proto.LevelWarn, ExhaustionMsg: "compressor"}
	statusCrit := &StatusSnap{ExhaustionActive: true, ExhaustionLevel: proto.LevelCritical}
	for _, c := range []struct {
		name string
		b    Brief
		oom  bool
	}{
		{"past incident, exhaustion warn now", Brief{Machine: &MachineSnap{Pressure: "warn"}, Status: statusWarn, Source: Source{Kind: "seq"}}, false},
		{"past incident, critical now", Brief{Machine: &MachineSnap{Pressure: "warn"}, Status: statusCrit, Source: Source{Kind: "at"}}, false},
		{"window reached critical, normal now", Brief{Machine: crit, Status: &StatusSnap{}, Source: Source{Kind: "seq"}}, true},
		{"window only warn", Brief{Machine: warn, Source: Source{Kind: "now"}}, false},
		{"now, no records, critical", Brief{Status: statusCrit, Source: Source{Kind: "now"}}, true},
		{"now, no records, warn", Brief{Status: statusWarn, Source: Source{Kind: "now"}}, false},
	} {
		got := title(&c.b)
		if strings.Contains(got, "out of application memory") != c.oom {
			t.Errorf("%s: title %q", c.name, got)
		}
	}
	b := Brief{Machine: crit, Source: Source{Records: 3}}
	if task := task(&b, ""); !strings.Contains(task, "out of application memory") {
		t.Errorf("task = %q", task)
	}
	if f := strings.Join(findings(&b), "\n"); !strings.Contains(f, "exhaustion critical) in 1 of 3 records") {
		t.Errorf("findings = %s", f)
	}
}
