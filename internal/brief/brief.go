// Package brief turns what pace observed into a self-contained Markdown
// brief that a coding agent can act on: the observation with timestamps,
// the evidence from pace's own data (decision log records, alerts, status,
// machine numbers, top units), what pace concluded and what enforce mode
// would have done (policy.Step re-run on the logged inputs), the files and
// how to replay them, the constraints, and what done looks like.
//
// Collect reads; it never talks to anything but the local files and the
// status JSON the caller passes. Render trims the evidence to a size that
// pastes (Options.MaxChars). Everything is redacted before it is written or
// delivered: the decoded strings of the brief, the status and the records
// (redactor), never their encoded JSON.
package brief

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fireharp/pace/internal/dlog"
	"github.com/fireharp/pace/internal/policy"
	"github.com/fireharp/pace/internal/proto"
	"github.com/fireharp/pace/internal/units"
)

// Defaults of Options.
const (
	DefaultBefore   = 10 * time.Minute
	DefaultAfter    = time.Minute
	DefaultRows     = 14
	DefaultTop      = 8
	DefaultMaxChars = 12000
	// burstGap: alerts closer than this belong to one burst (last-alert
	// anchors on the burst's first line).
	burstGap = 60 * time.Second
	// recentAlert: auto anchors on the last alert when it is this recent.
	recentAlert = 15 * time.Minute
)

// Options select the source of a brief and how much evidence it keeps.
type Options struct {
	LogDir string // the daemon's log directory (decisions.jsonl*, alerts.jsonl)
	// At is the anchor: "auto" (default), "now", "last-alert", a clock time
	// ("22:40", "22:40:26": today, or yesterday if that is in the future),
	// "2006-01-02 15:04[:05]", RFC 3339, or unix seconds / milliseconds.
	At     string
	Seq    int64         // anchor on this decision log record (overrides At)
	Before time.Duration // evidence window before the anchor (default 10m)
	After  time.Duration // and after it (default 1m; never past now)
	Rows   int           // timeline rows (default 14)
	Top    int           // units listed (default 8)
	// Task replaces the derived "what to do" line.
	Task string
	// MaxChars bounds the Markdown (default 12000, which fits a Claude
	// Desktop deep link); evidence is trimmed to fit.
	MaxChars int

	Now     time.Time
	Host    string
	Version string // the pace that makes the brief
	// StatusJSON is `pace status --json` now (nil when the daemon does not
	// answer; StatusErr says why).
	StatusJSON []byte
	StatusErr  string
	// Cmdlines returns live command lines of process group leaders (by
	// pgid); nil = do not look. Only groups whose leader still runs with the
	// same name are shown, marked as read when the brief was made.
	Cmdlines func(pgids []int) map[int]Cmdline
	// Folder is the source checkout the agent should work in ("" = none).
	Folder     string
	ConfigPath string // the daemon's config file, if it has one
	// GOOS is the machine the brief is about (default runtime.GOOS): the
	// constraints name its services and tools.
	GOOS string
}

// Cmdline is a live command line of a process group leader.
type Cmdline struct {
	Comm string // executable name, to check the group is the same one
	Args string
}

// Brief is the collected evidence. JSON field names are part of the
// contract of `pace brief --json` (docs/CONTRACT.md).
type Brief struct {
	V           int    `json:"v"`
	Title       string `json:"title"`
	GeneratedTS int64  `json:"generated_ts"`
	Host        string `json:"host"`
	Version     string `json:"version"`
	Source      Source `json:"source"`

	Observation []string     `json:"observation"`
	Machine     *MachineSnap `json:"machine,omitempty"`
	Timeline    []Row        `json:"timeline,omitempty"`
	Units       []UnitRow    `json:"units,omitempty"`
	Jobs        []JobRow     `json:"jobs,omitempty"`
	Alerts      []AlertGroup `json:"alerts,omitempty"`
	Concluded   []string     `json:"concluded,omitempty"` // pace's own lines in the window (observe: incl. "would")
	Status      *StatusSnap  `json:"status,omitempty"`
	WhatIf      *WhatIf      `json:"what_if,omitempty"`
	Order       *VictimOrder `json:"victim_order,omitempty"`
	Findings    []string     `json:"findings,omitempty"`

	Task        string      `json:"task"`
	Files       []FileRef   `json:"files"`
	KeyRecords  []KeyRecord `json:"key_records,omitempty"`
	Replay      []string    `json:"replay"`
	Constraints []string    `json:"constraints"`
	Done        []string    `json:"done"`
	Notes       []string    `json:"notes,omitempty"` // gaps in the evidence
	Redactions  int         `json:"redactions"`

	// Paths of the files written next to the brief (set by Save).
	Path        string `json:"path,omitempty"`
	RecordsPath string `json:"records_path,omitempty"`
	StatusPath  string `json:"status_path,omitempty"`

	// Not in JSON: raw material for Save.
	rawRecords [][]byte
	rawStatus  []byte
	opts       Options
	red        *redactor // set by redact; nil until then
	mdRed      int       // redactions the last Render counted
	// The window's submit argvs and job keys, for the job key rewrites
	// (redactor).
	seenArgv [][]string
	seenKeys []string
}

// Source says what the brief is about.
type Source struct {
	Kind     string `json:"kind"` // now|last-alert|at|seq
	AnchorTS int64  `json:"anchor_ts"`
	Seq      int64  `json:"seq,omitempty"` // the anchor record
	FromTS   int64  `json:"from_ts"`
	ToTS     int64  `json:"to_ts"`
	Records  int    `json:"records"` // decision log records in the window
	Why      string `json:"why,omitempty"`
}

// MachineSnap is the machine at the anchor record.
type MachineSnap struct {
	TS              int64   `json:"ts"`
	Seq             int64   `json:"seq"`
	TotalBytes      int64   `json:"total_bytes"`
	AvailBytes      int64   `json:"avail_bytes"`
	KernelLevel     int     `json:"kernel_level"`
	Pressure        string  `json:"pressure"`
	SwapUsedBytes   int64   `json:"swap_used_bytes"`
	SwapTotalBytes  int64   `json:"swap_total_bytes"`
	FootprintBytes  int64   `json:"footprint_bytes"` // sum of in-scope footprints
	FootprintXRAM   float64 `json:"footprint_x_ram"`
	Load1Milli      int64   `json:"load1_milli"`
	NCPU            int     `json:"ncpu"`
	DiskFreeBytes   int64   `json:"disk_free_bytes"`
	Mode            string  `json:"mode"`
	MinAvailBytes   int64   `json:"min_avail_bytes"` // over the window
	MinAvailTS      int64   `json:"min_avail_ts"`
	MaxSwapUsed     int64   `json:"max_swap_used_bytes"`
	MaxFootprintX   float64 `json:"max_footprint_x_ram"`
	MaxFootprintTS  int64   `json:"max_footprint_ts"`
	CriticalRecords int     `json:"critical_records"` // records at pressure critical
	// macOS exhaustion (policy.ExhaustionOf on each record of the window, as
	// the daemon assessed it): the worst level, how many records were at
	// critical, and the first critical one's message (else the worst one's).
	ExhaustionLevel   string `json:"exhaustion_level,omitempty"`
	ExhaustionRecords int    `json:"exhaustion_critical_records,omitempty"`
	ExhaustionTS      int64  `json:"exhaustion_ts,omitempty"`
	ExhaustionMsg     string `json:"exhaustion_msg,omitempty"`
}

// Row is one line of the timeline.
type Row struct {
	TS          int64   `json:"ts"`
	Seq         int64   `json:"seq"`
	Kind        string  `json:"kind"`
	Pressure    string  `json:"pressure"`
	KernelLevel int     `json:"kernel_level"`
	AvailBytes  int64   `json:"avail_bytes"`
	SwapUsed    int64   `json:"swap_used_bytes"`
	SwapTotal   int64   `json:"swap_total_bytes"`
	FootprintX  float64 `json:"footprint_x_ram"`
	Top         string  `json:"top"` // largest unit or job
	Events      string  `json:"events,omitempty"`
	Why         string  `json:"why,omitempty"` // why this row was kept
}

// UnitRow is one unmanaged process group (or job) at the anchor.
type UnitRow struct {
	Key        string `json:"key"`
	PGID       int    `json:"pgid"`
	Comm       string `json:"comm"`
	UsedBytes  int64  `json:"used_bytes"`
	NProcs     int    `json:"nprocs"`
	StartTS    int64  `json:"start_ts"`
	FirstBytes int64  `json:"first_bytes"` // at its first sample in the window
	PeakBytes  int64  `json:"peak_bytes"`
	PeakTS     int64  `json:"peak_ts"`
	GrowBytes  int64  `json:"grow_bytes"` // peak - first
	Cmdline    string `json:"cmdline,omitempty"`
	Stage      string `json:"stage,omitempty"` // enforcement stage in state
	Virtual    bool   `json:"virtual,omitempty"`
}

// JobRow is one governed job at the anchor.
type JobRow struct {
	ID        string `json:"id"`
	Class     string `json:"class"`
	Key       string `json:"key"`
	State     string `json:"state"`
	UsedBytes int64  `json:"used_bytes"`
	Budget    int64  `json:"budget_bytes"`
	PGID      int    `json:"pgid"`
	Stage     string `json:"stage,omitempty"`
}

// AlertGroup folds alert lines of one kind (memory pressure flapping is
// one group).
type AlertGroup struct {
	FirstTS int64    `json:"first_ts"`
	LastTS  int64    `json:"last_ts"`
	Count   int      `json:"count"`
	Line    string   `json:"line"`
	Levels  []string `json:"levels,omitempty"`
}

// StatusSnap is the daemon's status now (`pace status --json`), short.
type StatusSnap struct {
	TS                int64    `json:"ts"`
	Version           string   `json:"version"`
	Mode              string   `json:"mode"`
	Pressure          string   `json:"pressure"`
	AvailBytes        int64    `json:"avail_bytes"`
	HeadroomBytes     int64    `json:"headroom_bytes"`
	SwapUsedBytes     int64    `json:"swap_used_bytes"`
	SwapTotalBytes    int64    `json:"swap_total_bytes,omitempty"`
	CompressedBytes   int64    `json:"compressed_bytes,omitempty"`
	Admitting         bool     `json:"admitting"`
	Running           int      `json:"running"`
	Queued            int      `json:"queued"`
	Warnings          []string `json:"warnings,omitempty"`
	RecentAlerts      int      `json:"recent_alerts"`
	Faults            []string `json:"faults,omitempty"`
	ExhaustionMsg     string   `json:"exhaustion_msg,omitempty"`
	ExhaustionLevel   string   `json:"exhaustion_level,omitempty"`
	ExhaustionWould   string   `json:"exhaustion_would,omitempty"`
	ExhaustionActive  bool     `json:"exhaustion_active,omitempty"`
	ExhaustionReasons []string `json:"exhaustion_reasons,omitempty"`
	Error             string   `json:"error,omitempty"`
}

// FileRef is a file the agent may read.
type FileRef struct {
	Path string `json:"path"`
	What string `json:"what"`
}

// VictimOrder is the critical pressure ladder's victim order at one record
// (policy.PressureOrder): what enforce mode would stop, in order, if pressure
// were critical then.
type VictimOrder struct {
	Seq       int64        `json:"seq"`
	TS        int64        `json:"ts"`
	NeedBytes int64        `json:"need_bytes"` // deficit the chosen victims must cover
	Total     int          `json:"total"`      // candidates in the order
	Ranked    []RankedUnit `json:"ranked"`     // the head of the order, plus the largest grower
}

// RankedUnit is a candidate with its 1-based place in the victim order.
type RankedUnit struct {
	Rank int `json:"rank"`
	policy.Ranked
}

// KeyRecord is a decision log record kept whole in the records file.
type KeyRecord struct {
	Seq  int64  `json:"seq"`
	TS   int64  `json:"ts"`
	Kind string `json:"kind"`
	Why  string `json:"why"`
}

// statusExtra decodes status fields newer than this build's proto.Status
// (macOS exhaustion), so a brief uses them whenever the daemon sends them.
type statusExtra struct {
	SwapTotalBytes  int64 `json:"swap_total_bytes"`
	CompressedBytes int64 `json:"compressed_bytes"`
	Exhaustion      *struct {
		Active  bool     `json:"active"`
		Level   string   `json:"level"`
		Reasons []string `json:"reasons"`
		Msg     string   `json:"msg"`
		Would   string   `json:"would"`
	} `json:"exhaustion"`
}

// entry is one decision log record in the window, with its raw line.
type entry struct {
	rec dlog.Record
	raw []byte
}

// Collect gathers the evidence for o.
func Collect(o Options) (*Brief, error) {
	o = withDefaults(o)
	b := &Brief{V: 1, GeneratedTS: o.Now.UnixMilli(), Host: o.Host, Version: o.Version, opts: o}
	var st *proto.Status
	var ex statusExtra
	if len(o.StatusJSON) > 0 {
		var s proto.Status
		if err := json.Unmarshal(o.StatusJSON, &s); err == nil {
			st = &s
			_ = json.Unmarshal(o.StatusJSON, &ex)
			b.rawStatus = o.StatusJSON
		} else {
			b.Notes = append(b.Notes, "status JSON did not decode: "+err.Error())
		}
	}
	b.Status = statusSnap(st, ex, o.StatusErr)
	alerts := readAlerts(o.LogDir)

	files := dlog.LogFiles(o.LogDir)
	if len(files) == 0 {
		b.Notes = append(b.Notes, "no decision log in "+o.LogDir)
	}
	// Anchor.
	nowMS := o.Now.UnixMilli()
	src := Source{}
	switch {
	case o.Seq > 0:
		ts, ok := findSeq(files, o.Seq)
		if !ok {
			return nil, fmt.Errorf("record seq %d not found in %s", o.Seq, o.LogDir)
		}
		src.Kind, src.AnchorTS, src.Seq = "seq", ts, o.Seq
		src.Why = fmt.Sprintf("decision log record seq %d", o.Seq)
	default:
		kind, ts, why, err := resolveAt(o.At, o.Now, st, ex, alerts)
		if err != nil {
			return nil, err
		}
		src.Kind, src.AnchorTS, src.Why = kind, ts, why
	}
	src.FromTS = src.AnchorTS - o.Before.Milliseconds()
	src.ToTS = src.AnchorTS + o.After.Milliseconds()
	if src.Kind == "now" || src.ToTS > nowMS {
		src.ToTS = nowMS
	}
	if src.ToTS < src.AnchorTS {
		src.ToTS = src.AnchorTS
	}
	ents, lastParams, err := readWindow(files, src.FromTS, src.ToTS)
	if err != nil {
		return nil, err
	}
	src.Records = len(ents)
	b.Source = src
	b.seenArgv, b.seenKeys = keySources(ents)
	if len(ents) == 0 {
		b.Notes = append(b.Notes, fmt.Sprintf("no decision log records between %s and %s", stamp(src.FromTS), stamp(src.ToTS)))
	}
	paramsOf := func(r dlog.Record) *policy.Params {
		if r.Params != nil {
			return r.Params
		}
		return lastParams[r.Seq]
	}
	anchor := anchorIndex(ents, src)
	if anchor >= 0 && src.Seq == 0 {
		src.Seq = ents[anchor].rec.Seq
		b.Source.Seq = src.Seq
	}

	b.Alerts = groupAlerts(alerts, src.FromTS, src.ToTS)
	b.Concluded = concluded(ents)
	if anchor >= 0 {
		a := ents[anchor].rec
		b.Machine = machineSnap(ents, anchor, paramsOf)
		b.Units = unitRows(ents, anchor, o.Top*2)
		b.Jobs = jobRows(a)
		b.Timeline = timeline(ents, anchor, o.Rows)
		replay := records(ents)
		wi := whatIfEnforce(replay, paramsOf)
		b.WhatIf = &wi
		b.Order = victimOrder(replay, anchor, paramsOf, o.Top+4, growerKey(ents))
		b.KeyRecords, b.rawRecords = keyRecords(ents, anchor, wi)
	}
	if o.Cmdlines != nil && len(b.Units) > 0 {
		var pg []int
		for _, u := range b.Units {
			if u.PGID > 0 {
				pg = append(pg, u.PGID)
			}
		}
		live := o.Cmdlines(pg)
		for i := range b.Units {
			if c, ok := live[b.Units[i].PGID]; ok && sameComm(c.Comm, b.Units[i].Comm) {
				// ps drops the quotes: redacted as such (and again with
				// the rest below, for the job keys).
				var n int
				b.Units[i].Cmdline, n = RedactCmdline(c.Args)
				b.Redactions += n
			}
		}
	}
	b.Findings = findings(b)
	b.Observation = observation(b)
	b.Title = title(b)
	b.Task = task(b, o.Task)
	b.Files = fileRefs(b, files)
	b.Replay = replaySteps(b)
	b.Constraints = constraints(b)
	b.Done = done(b)
	b.redact()
	return b, nil
}

func withDefaults(o Options) Options {
	if o.Now.IsZero() {
		o.Now = time.Now()
	}
	if o.At == "" {
		o.At = "auto"
	}
	if o.Before <= 0 {
		o.Before = DefaultBefore
	}
	if o.After < 0 {
		o.After = 0
	} else if o.After == 0 {
		o.After = DefaultAfter
	}
	if o.Rows <= 0 {
		o.Rows = DefaultRows
	}
	if o.Top <= 0 {
		o.Top = DefaultTop
	}
	if o.MaxChars <= 0 {
		o.MaxChars = DefaultMaxChars
	}
	if o.GOOS == "" {
		o.GOOS = runtime.GOOS
	}
	return o
}

// ---- anchor ------------------------------------------------------------

// severe reports whether an alert is worth a brief on its own.
func severe(e proto.Event) bool {
	switch e.Verb {
	case proto.VerbWarn, proto.VerbKilled, proto.VerbFrozen, proto.VerbThrottled, proto.VerbRefused:
		return true
	}
	return e.Level == proto.LevelCritical || e.Policy != ""
}

// lastBurst returns the first ts of the newest burst of severe alerts.
func lastBurst(alerts []proto.Event) (int64, bool) {
	i := len(alerts) - 1
	for i >= 0 && !severe(alerts[i]) {
		i--
	}
	if i < 0 {
		return 0, false
	}
	start := alerts[i].TS
	for j := i - 1; j >= 0; j-- {
		if start-alerts[j].TS > burstGap.Milliseconds() {
			break
		}
		if severe(alerts[j]) {
			start = alerts[j].TS
		}
	}
	return start, true
}

func resolveAt(at string, now time.Time, st *proto.Status, ex statusExtra, alerts []proto.Event) (kind string, ts int64, why string, err error) {
	nowMS := now.UnixMilli()
	switch at {
	case "now":
		return "now", nowMS, "current status", nil
	case "last-alert":
		t, ok := lastBurst(alerts)
		if !ok {
			return "", 0, "", errors.New("no alert in alerts.jsonl to anchor on")
		}
		return "last-alert", t, "the newest burst of alerts", nil
	case "auto":
		if st != nil && (st.Pressure != proto.LevelNormal || (ex.Exhaustion != nil && ex.Exhaustion.Active)) {
			return "now", nowMS, "pressure is " + st.Pressure + " now", nil
		}
		if t, ok := lastBurst(alerts); ok && nowMS-t <= recentAlert.Milliseconds() {
			return "last-alert", t, fmt.Sprintf("the newest burst of alerts, %s ago", units.FormatMS(nowMS-t)), nil
		}
		return "now", nowMS, "current status (no alert in the last 15m)", nil
	}
	t, err := ParseTime(at, now)
	if err != nil {
		return "", 0, "", err
	}
	return "at", t.UnixMilli(), "the time asked for (" + at + ")", nil
}

// ParseTime parses the --at forms other than the keywords.
func ParseTime(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n > 1e11 {
			return time.UnixMilli(n), nil
		}
		return time.Unix(n, 0), nil
	}
	loc := now.Location()
	for _, l := range []string{"15:04:05", "15:04"} {
		if t, err := time.ParseInLocation(l, s, loc); err == nil {
			d := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), t.Second(), 0, loc)
			if d.After(now) {
				d = d.AddDate(0, 0, -1)
			}
			return d, nil
		}
	}
	for _, l := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if t, err := time.ParseInLocation(l, s, loc); err == nil {
			return t, nil
		}
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("cannot read time %q (use now, last-alert, auto, 22:40, 22:40:26, 2026-11-26 22:40, RFC 3339 or unix ms)", s)
}

// anchorIndex is the last record at or before the anchor (else the first).
func anchorIndex(ents []entry, src Source) int {
	if len(ents) == 0 {
		return -1
	}
	if src.Seq > 0 {
		for i, e := range ents {
			if e.rec.Seq == src.Seq {
				return i
			}
		}
	}
	best := 0
	for i, e := range ents {
		if e.rec.TS <= src.AnchorTS {
			best = i
		}
	}
	return best
}

// ---- reading -----------------------------------------------------------

func readAlerts(dir string) []proto.Event {
	var out []proto.Event
	for _, name := range []string{"alerts.jsonl.1", "alerts.jsonl"} {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64<<10), 4<<20)
		for sc.Scan() {
			var e proto.Event
			if json.Unmarshal(sc.Bytes(), &e) == nil && e.TS > 0 {
				out = append(out, e)
			}
		}
		f.Close()
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	return out
}

// openLog opens a plain or gzipped log file.
func openLog(path string) (*bufio.Reader, func(), error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	br := bufio.NewReaderSize(f, 256<<10)
	if m, _ := br.Peek(2); len(m) == 2 && m[0] == 0x1f && m[1] == 0x8b {
		zr, err := gzip.NewReader(br)
		if err != nil {
			f.Close()
			return nil, nil, err
		}
		return bufio.NewReaderSize(zr, 256<<10), func() { zr.Close(); f.Close() }, nil
	}
	return br, func() { f.Close() }, nil
}

// head reads seq and ts from the start of a record line without decoding
// it whole (Record's field order puts them first).
func head(line []byte) (seq, ts int64, ok bool) {
	num := func(key string) (int64, bool) {
		i := bytes.Index(line, []byte(key))
		if i < 0 {
			return 0, false
		}
		j := i + len(key)
		k := j
		for k < len(line) && line[k] >= '0' && line[k] <= '9' {
			k++
		}
		n, err := strconv.ParseInt(string(line[j:k]), 10, 64)
		return n, err == nil
	}
	seq, ok1 := num(`"seq":`)
	ts, ok2 := num(`"ts":`)
	return seq, ts, ok1 && ok2
}

// eachLine calls fn for every non-empty line of path; fn returns false to stop.
func eachLine(path string, fn func(line []byte) bool) error {
	r, done, err := openLog(path)
	if err != nil {
		return err
	}
	defer done()
	for {
		line, err := r.ReadBytes('\n')
		line = bytes.TrimRight(line, "\r\n")
		if len(line) > 0 && !fn(line) {
			return nil
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return nil // a damaged gzip tail ends the file, as in dlog
		}
	}
}

func firstTS(path string) int64 {
	var ts int64
	_ = eachLine(path, func(l []byte) bool {
		if _, t, ok := head(l); ok {
			ts = t
			return false
		}
		return true
	})
	return ts
}

// readWindow decodes the records with from <= ts <= to. lastParams maps the
// seq of an in-window record without params to the params last seen before
// it (records written by this daemon always carry them).
func readWindow(files []string, from, to int64) ([]entry, map[int64]*policy.Params, error) {
	firsts := make([]int64, len(files))
	for i, f := range files {
		firsts[i] = firstTS(f)
	}
	var out []entry
	lastParams := map[int64]*policy.Params{}
	var last *policy.Params
	for i, f := range files {
		if i+1 < len(files) && firsts[i+1] > 0 && firsts[i+1] < from {
			continue // the whole file is older than the window
		}
		if firsts[i] > to {
			break
		}
		err := eachLine(f, func(l []byte) bool {
			_, ts, ok := head(l)
			if !ok || ts > to {
				return !ok || ts <= to
			}
			if ts < from {
				return true
			}
			var r dlog.Record
			if json.Unmarshal(l, &r) != nil || r.Kind == "" {
				return true
			}
			if r.Params != nil {
				last = r.Params
			} else if last != nil {
				lastParams[r.Seq] = last
			}
			out = append(out, entry{rec: r, raw: append([]byte(nil), l...)})
			return true
		})
		if err != nil {
			return nil, nil, err
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].rec.Seq < out[j].rec.Seq })
	return out, lastParams, nil
}

// findSeq returns the ts of record seq, newest file first.
func findSeq(files []string, seq int64) (int64, bool) {
	for i := len(files) - 1; i >= 0; i-- {
		var ts int64
		found := false
		_ = eachLine(files[i], func(l []byte) bool {
			if s, t, ok := head(l); ok && s == seq {
				ts, found = t, true
				return false
			}
			return true
		})
		if found {
			return ts, true
		}
	}
	return 0, false
}

// keySources are the argvs of the submit (and attach) events in ents and
// the job keys in their state (jobs and history), each once.
func keySources(ents []entry) ([][]string, []string) {
	var argvs [][]string
	var keys []string
	seenArgv, seenKey := map[string]bool{}, map[string]bool{}
	key := func(k string) {
		if k != "" && !seenKey[k] {
			seenKey[k] = true
			keys = append(keys, k)
		}
	}
	for _, e := range ents {
		r := e.rec
		if r.In != nil {
			for _, ev := range r.In.Events {
				if ev.Submit == nil || len(ev.Submit.Argv) == 0 {
					continue
				}
				if id := strings.Join(ev.Submit.Argv, "\x00"); !seenArgv[id] {
					seenArgv[id] = true
					argvs = append(argvs, ev.Submit.Argv)
				}
			}
		}
		if r.State != nil {
			for _, j := range r.State.Jobs {
				key(j.Key)
			}
			for _, h := range r.State.History {
				key(h.Key)
			}
		}
	}
	return argvs, keys
}

func records(ents []entry) []dlog.Record {
	out := make([]dlog.Record, len(ents))
	var growth policy.UnitGrowth
	for i, e := range ents {
		out[i] = e.rec
		if e.rec.In != nil {
			in := growth.Annotate(*e.rec.In)
			out[i].In = &in
		}
	}
	return out
}

// ---- evidence ----------------------------------------------------------

// levelOf is the pressure level after a record's step.
func levelOf(r dlog.Record) string {
	lvl := ""
	if r.State != nil {
		lvl = r.State.Pressure.Level
	}
	if r.Out != nil {
		for _, e := range r.Out.Events {
			if e.Verb == proto.VerbInfo && strings.HasPrefix(e.Msg, "memory pressure ") && e.Level != "" {
				lvl = e.Level
			}
		}
	}
	if lvl == "" {
		lvl = proto.LevelNormal
	}
	return lvl
}

func footX(r dlog.Record) float64 {
	if r.In == nil || r.In.Machine.TotalBytes <= 0 {
		return 0
	}
	return float64(r.In.ScopedUsedBytes) / float64(r.In.Machine.TotalBytes)
}

func machineSnap(ents []entry, anchor int, params func(dlog.Record) *policy.Params) *MachineSnap {
	a := ents[anchor].rec
	if a.In == nil {
		return nil
	}
	m := a.In.Machine
	s := &MachineSnap{
		TS: a.TS, Seq: a.Seq, TotalBytes: m.TotalBytes, AvailBytes: m.AvailBytes, KernelLevel: m.KernelLevel,
		Pressure: levelOf(a), SwapUsedBytes: m.SwapUsed, SwapTotalBytes: m.SwapTotal,
		FootprintBytes: a.In.ScopedUsedBytes, FootprintXRAM: footX(a), Load1Milli: m.Load1Milli, NCPU: m.NCPU,
		DiskFreeBytes: m.DiskFreeBytes, MinAvailBytes: m.AvailBytes, MinAvailTS: a.TS,
	}
	if p := params(a); p != nil {
		s.Mode = p.Mode
	}
	for _, e := range ents {
		r := e.rec
		if r.In == nil {
			continue
		}
		if v := r.In.Machine.AvailBytes; v > 0 && v < s.MinAvailBytes {
			s.MinAvailBytes, s.MinAvailTS = v, r.TS
		}
		if r.In.Machine.SwapUsed > s.MaxSwapUsed {
			s.MaxSwapUsed = r.In.Machine.SwapUsed
		}
		if x := footX(r); x > s.MaxFootprintX {
			s.MaxFootprintX, s.MaxFootprintTS = x, r.TS
		}
		if levelOf(r) == proto.LevelCritical {
			s.CriticalRecords++
		}
		p := params(r)
		if p == nil || !p.UseKernelLevel {
			continue // the daemon folds exhaustion in only then
		}
		ex := policy.ExhaustionOf(*p, *r.In)
		if ex.Level == proto.LevelNormal {
			continue
		}
		if ex.Level == proto.LevelCritical {
			s.ExhaustionRecords++
		}
		if worse(ex.Level, s.ExhaustionLevel) { // the first record at the worst level
			s.ExhaustionLevel, s.ExhaustionTS, s.ExhaustionMsg = ex.Level, r.TS, ex.Msg
		}
	}
	return s
}

// worse reports whether level a is above b (normal < warn < critical).
func worse(a, b string) bool {
	rank := func(l string) int {
		switch l {
		case proto.LevelWarn:
			return 1
		case proto.LevelCritical:
			return 2
		}
		return 0
	}
	return rank(a) > rank(b)
}

func unitRows(ents []entry, anchor, n int) []UnitRow {
	a := ents[anchor].rec
	type track struct {
		first, peak int64
		peakTS      int64
	}
	tr := map[string]*track{}
	for _, e := range ents {
		if e.rec.In == nil {
			continue
		}
		for _, u := range e.rec.In.Units {
			t := tr[u.Key]
			if t == nil {
				t = &track{first: u.UsedBytes}
				tr[u.Key] = t
			}
			if u.UsedBytes > t.peak {
				t.peak, t.peakTS = u.UsedBytes, e.rec.TS
			}
		}
	}
	stage := map[string]policy.Enforcement{}
	if a.State != nil {
		for _, u := range a.State.Units {
			stage[u.Key] = u.Enf
		}
	}
	us := sortedUnits(a.In)
	// The biggest grower is always listed, even when it is not in the top n.
	grower := ""
	var best int64
	for k, t := range tr {
		if g := t.peak - t.first; g > best {
			grower, best = k, g
		}
	}
	var out []UnitRow
	for i, u := range us {
		if i >= n && u.Key != grower {
			continue
		}
		t := tr[u.Key]
		r := UnitRow{Key: u.Key, PGID: u.PGID, Comm: u.Comm, UsedBytes: u.UsedBytes, NProcs: u.NProcs, StartTS: u.StartMS}
		if t != nil {
			r.FirstBytes, r.PeakBytes, r.PeakTS, r.GrowBytes = t.first, t.peak, t.peakTS, t.peak-t.first
		}
		if e, ok := stage[u.Key]; ok && e.Stage != "" && e.Stage != policy.StageNone {
			r.Stage, r.Virtual = e.Stage, e.Virtual
		}
		out = append(out, r)
	}
	return out
}

func jobRows(a dlog.Record) []JobRow {
	if a.State == nil {
		return nil
	}
	used := map[string]int64{}
	if a.In != nil {
		for _, j := range a.In.Jobs {
			used[j.ID] = j.UsedBytes
		}
	}
	var out []JobRow
	for _, j := range a.State.Jobs {
		r := JobRow{ID: j.ID, Class: j.Class, Key: j.Key, State: j.State, UsedBytes: used[j.ID], Budget: j.BudgetBytes, PGID: j.PGID}
		if j.Enf.Stage != "" && j.Enf.Stage != policy.StageNone {
			r.Stage = j.Enf.Stage
			if j.Enf.Virtual {
				r.Stage += " (virtual)"
			}
		}
		out = append(out, r)
	}
	return out
}

func topName(r dlog.Record) string {
	if r.In == nil {
		return ""
	}
	us := sortedUnits(r.In)
	var name string
	var used int64
	if len(us) > 0 {
		name, used = fmt.Sprintf("%s pg:%d", us[0].Comm, us[0].PGID), us[0].UsedBytes
	}
	for _, j := range r.In.Jobs {
		if j.UsedBytes > used {
			name, used = "job "+j.ID, j.UsedBytes
		}
	}
	if name == "" {
		return ""
	}
	return name + " " + fmtBytes(used)
}

func eventsText(r dlog.Record) string {
	if r.Out == nil {
		return ""
	}
	var parts []string
	for _, e := range r.Out.Events {
		parts = append(parts, eventLine(e))
	}
	if n := len(r.Out.Would); n > 0 {
		parts = append(parts, fmt.Sprintf("%d would-actions", n))
	}
	if len(parts) > 2 {
		parts = append(parts[:2], fmt.Sprintf("+%d more", len(parts)-2))
	}
	return strings.Join(parts, "; ")
}

func rowOf(r dlog.Record, why string) Row {
	row := Row{TS: r.TS, Seq: r.Seq, Kind: r.Kind, Pressure: levelOf(r), Top: topName(r), Events: eventsText(r), Why: why}
	if r.In != nil {
		m := r.In.Machine
		row.KernelLevel, row.AvailBytes, row.SwapUsed, row.SwapTotal = m.KernelLevel, m.AvailBytes, m.SwapUsed, m.SwapTotal
		row.FootprintX = footX(r)
	}
	return row
}

// timeline keeps at most n rows: the key moments (anchor, first, last,
// lowest avail, highest footprint, each change of pressure level, records
// with actions), then evenly spaced records to fill.
func timeline(ents []entry, anchor, n int) []Row {
	if len(ents) == 0 {
		return nil
	}
	why := map[int]string{}
	order := []int{}
	mark := func(i int, w string) {
		if i < 0 || i >= len(ents) {
			return
		}
		if _, ok := why[i]; ok {
			if !strings.Contains(why[i], w) {
				why[i] += ", " + w
			}
			return
		}
		why[i] = w
		order = append(order, i)
	}
	mark(anchor, "anchor")
	mark(0, "window start")
	mark(len(ents)-1, "window end")
	minA, maxF := -1, -1
	for i, e := range ents {
		r := e.rec
		if r.In == nil {
			continue
		}
		if minA < 0 || r.In.Machine.AvailBytes < ents[minA].rec.In.Machine.AvailBytes {
			minA = i
		}
		if maxF < 0 || footX(r) > footX(ents[maxF].rec) {
			maxF = i
		}
	}
	mark(minA, "lowest avail")
	mark(maxF, "highest footprint")
	prev := ""
	var changes []int
	for i, e := range ents {
		l := levelOf(e.rec)
		if prev != "" && l != prev {
			changes = append(changes, i)
		}
		prev = l
		if o := e.rec.Out; o != nil && (len(o.Actions) > 0 || len(o.Would) > 0) {
			mark(i, "action")
		}
	}
	// Level changes: the first few and the last, when flapping.
	for k, i := range changes {
		if k < 3 || k == len(changes)-1 {
			mark(i, "level "+levelOf(ents[i].rec))
		}
	}
	if len(order) > n {
		order = order[:n]
	}
	// Fill with evenly spaced records.
	for k := 1; len(order) < n && len(order) < len(ents) && k <= n; k++ {
		i := k * (len(ents) - 1) / (n + 1)
		if _, ok := why[i]; !ok {
			mark(i, "")
		}
	}
	sort.Ints(order)
	rows := make([]Row, 0, len(order))
	for _, i := range order {
		rows = append(rows, rowOf(ents[i].rec, why[i]))
	}
	return rows
}

func alertKey(e proto.Event) string {
	msg := e.Msg
	if strings.HasPrefix(msg, "memory pressure ") {
		msg = "memory pressure"
	}
	return strings.Join([]string{e.Verb, e.Job, e.Unit, e.Policy, e.Reason, msg}, "|")
}

func groupAlerts(alerts []proto.Event, from, to int64) []AlertGroup {
	idx := map[string]int{}
	var out []AlertGroup
	for _, e := range alerts {
		if e.TS < from || e.TS > to {
			continue
		}
		k := alertKey(e)
		i, ok := idx[k]
		if !ok {
			ln := eventLine(e)
			if strings.HasPrefix(e.Msg, "memory pressure ") {
				ln = e.Verb + " memory pressure"
			}
			out = append(out, AlertGroup{FirstTS: e.TS, Line: ln})
			i = len(out) - 1
			idx[k] = i
		}
		g := &out[i]
		g.Count++
		g.LastTS = e.TS
		if e.Level != "" && !contains(g.Levels, e.Level) {
			g.Levels = append(g.Levels, e.Level)
		}
	}
	return out
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// concluded lists pace's own decisions in the window: non-INFO lines and
// observe mode's would-actions (memory pressure INFO lines are in Alerts).
func concluded(ents []entry) []string {
	seen := map[string]bool{}
	var out []string
	admitted := 0
	for _, e := range ents {
		r := e.rec
		if r.Out == nil {
			continue
		}
		for _, ev := range r.Out.Events {
			switch ev.Verb {
			case proto.VerbAccepted, proto.VerbAdmitted, proto.VerbQueued:
				admitted += btoi(ev.Verb == proto.VerbAdmitted)
				continue
			}
			if ev.Verb == proto.VerbInfo && strings.HasPrefix(ev.Msg, "memory pressure ") {
				continue
			}
			l := eventLine(ev)
			if !seen[l] {
				seen[l] = true
				out = append(out, clock(ev.TS)+" "+l)
			}
		}
		for _, a := range r.Out.Would {
			l := fmt.Sprintf("would %s %s%s policy=%s", a.Op, a.Job, a.Unit, a.Policy)
			if a.Signal != 0 {
				l += " signal=" + sigName(a.Signal)
			}
			if !seen[l] {
				seen[l] = true
				out = append(out, clock(r.TS)+" "+l)
			}
		}
	}
	if len(out) > 20 {
		out = append(out[:20], fmt.Sprintf("… %d more lines in the records", len(out)-20))
	}
	if admitted > 0 {
		out = append(out, fmt.Sprintf("(%d jobs admitted under pace run in the window; admission lines left out)", admitted))
	}
	return out
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func statusSnap(s *proto.Status, ex statusExtra, errText string) *StatusSnap {
	if s == nil {
		if errText == "" {
			return nil
		}
		return &StatusSnap{Error: errText}
	}
	out := &StatusSnap{
		TS: s.TS, Version: s.Version, Mode: s.Mode, Pressure: s.Pressure, AvailBytes: s.AvailBytes,
		HeadroomBytes: s.HeadroomBytes, SwapUsedBytes: s.SwapUsedBytes, SwapTotalBytes: ex.SwapTotalBytes,
		CompressedBytes: ex.CompressedBytes, Admitting: s.Admitting, Running: len(s.Running), Queued: len(s.Queued),
		RecentAlerts: len(s.RecentAlerts), Faults: s.Faults,
	}
	for _, w := range s.Warnings {
		out.Warnings = append(out.Warnings, eventLine(w))
	}
	if e := ex.Exhaustion; e != nil {
		out.ExhaustionActive, out.ExhaustionLevel, out.ExhaustionMsg = e.Active, e.Level, e.Msg
		out.ExhaustionWould, out.ExhaustionReasons = e.Would, e.Reasons
	}
	return out
}

// keyRecords picks the records kept whole: the anchor, the first critical
// step, the highest footprint and the first what-if kill.
func keyRecords(ents []entry, anchor int, wi WhatIf) ([]KeyRecord, [][]byte) {
	var keys []KeyRecord
	var raw [][]byte
	have := map[int]int{}
	add := func(i int, why string) {
		if i < 0 {
			return
		}
		if k, ok := have[i]; ok {
			keys[k].Why += ", " + why
			return
		}
		r := ents[i].rec
		have[i] = len(keys)
		keys = append(keys, KeyRecord{Seq: r.Seq, TS: r.TS, Kind: r.Kind, Why: why})
		raw = append(raw, ents[i].raw)
	}
	add(anchor, "anchor")
	for i, e := range ents {
		if levelOf(e.rec) == proto.LevelCritical {
			add(i, "first critical")
			break
		}
	}
	maxF := -1
	for i, e := range ents {
		if e.rec.In != nil && (maxF < 0 || footX(e.rec) > footX(ents[maxF].rec)) {
			maxF = i
		}
	}
	add(maxF, "highest footprint")
	for _, a := range wi.Actions {
		if a.Signal == "SIGTERM" || a.Signal == "SIGKILL" || a.Signal == "SIGSTOP" {
			for i, e := range ents {
				if e.rec.Seq == a.Seq {
					add(i, "first enforce-mode action (what-if)")
				}
			}
			break
		}
	}
	// Seq order, so that `pace replay` reads them in time order.
	idx := make([]int, len(keys))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool { return keys[idx[a]].Seq < keys[idx[b]].Seq })
	ok, or := make([]KeyRecord, len(keys)), make([][]byte, len(keys))
	for n, i := range idx {
		ok[n], or[n] = keys[i], raw[i]
	}
	return ok, or
}

// victimOrder is the ladder's order at the anchor when it is critical, else
// at the first critical record, else at the anchor.
func victimOrder(replay []dlog.Record, anchor int, params func(dlog.Record) *policy.Params, limit int, grower string) *VictimOrder {
	at := anchor
	if levelOf(replay[anchor]) != proto.LevelCritical {
		for i, record := range replay {
			if levelOf(record) == proto.LevelCritical {
				at = i
				break
			}
		}
	}
	r := replay[at]
	p := params(r)
	if p == nil || r.State == nil || r.In == nil {
		return nil
	}
	need, all := policy.PressureOrder(previewParams(*p, *r.In), *r.State, *r.In, 1<<20)
	vo := &VictimOrder{Seq: r.Seq, TS: r.TS, NeedBytes: need, Total: len(all)}
	for i, x := range all {
		if i < limit || x.Chosen || (grower != "" && x.Unit == grower) {
			vo.Ranked = append(vo.Ranked, RankedUnit{Rank: i + 1, Ranked: x})
		}
	}
	return vo
}

// growerKey is the unit key that grew most over the window.
func growerKey(ents []entry) string {
	first, peak := map[string]int64{}, map[string]int64{}
	for _, e := range ents {
		if e.rec.In == nil {
			continue
		}
		for _, u := range e.rec.In.Units {
			if _, ok := first[u.Key]; !ok {
				first[u.Key] = u.UsedBytes
			}
			peak[u.Key] = max(peak[u.Key], u.UsedBytes)
		}
	}
	best, key := int64(0), ""
	for k, p := range peak {
		if g := p - first[k]; g > best || (g == best && k < key) {
			best, key = g, k
		}
	}
	return key
}

func sameComm(live, logged string) bool {
	live, logged = strings.ToLower(filepath.Base(live)), strings.ToLower(logged)
	if live == "" || logged == "" {
		return false
	}
	// comm is truncated by the kernel (16 bytes on macOS).
	return strings.HasPrefix(live, logged) || strings.HasPrefix(logged, live)
}

// ---- formatting helpers -------------------------------------------------

func fmtBytes(n int64) string {
	if n <= 0 {
		return "0"
	}
	return units.FormatBytes(n)
}

func clock(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	return time.UnixMilli(ms).Format("15:04:05")
}

func stamp(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	return time.UnixMilli(ms).Format("2006-01-02 15:04:05 MST")
}
