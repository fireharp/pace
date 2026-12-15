package policy

import (
	"fmt"
	"strings"

	"github.com/fireharp/pace/internal/proto"
	"github.com/fireharp/pace/internal/units"
)

// Exhaustion is macOS "out of application memory": the compressor and swap
// can take no more, while kern.memorystatus_level (AvailBytes) may still
// show a third of RAM as available, because it counts only reclaimable RAM
// pages. It is folded into the memory level (see memLevel) when
// UseKernelLevel, from these signals (platform.Machine, all zero on Linux):
//
//   - low_swap (critical): the kernel said it is out of paging space within
//     ExhaustHoldMS. This is the note behind macOS' dialog.
//   - swap_disk: the swap volume has less than twice SwapDiskCritFreeBytes
//     free while swap is in use, so swap cannot grow much. It only makes
//     memory that is short now worse: when avail, the kernel level, PSI or
//     a kernel note here is at least warn, it is critical below the line
//     and warn below twice it. With only the compressor at warn it is warn
//     too: neither is lowered by stopping young work. Alone it is reported
//     (in Reasons and Msg) but adds nothing: a nearly full disk is the disk
//     level's business, and stopping work gives no disk space back.
//   - kernel_critical: the kernel's pressure was critical within
//     ExhaustHoldMS. Critical when the compressor also holds at least
//     CompressedCritPermille of RAM (the 2026-11-26 incident: the dialog
//     came with critical pressure at about 2.1x RAM compressed, and two
//     critical blips at 1.5x and 1.7x passed without one); warn otherwise.
//     A critical KernelLevel in this sample is critical anyway (memLevel).
//   - compressor (warn): the compressor holds at least
//     CompressedWarnPermille of RAM.
//
// Only critical exhaustion drives the pressure ladder (see ladderLevel): at
// warn it pauses admission and is reported, but it stops nothing, since the
// compressor's total may be old data that stopping young work does not
// lower. A critical one is answered once: after a critical round has
// covered its deficit (Pressure.ExhaustAnsweredMS, enforce mode only), it
// counts as warn (Answered) until there is fresh evidence: a kernel note
// newer than the answer, or compressor excess that stalls or grows.
// The episode, and its answer, ends only after
// ExhaustHoldMS without a critical signal, so a signal that flaps across
// its line gets one answer, not one per crossing.
type Exhaustion struct {
	Level   string   // what it adds to the memory level: normal|warn|critical
	Reasons []string // proto.Exhaust* in the order above
	Msg     string   // one human line ("" when no signal holds)
	// Answered: a critical signal holds, but pace has already stopped
	// enough for it and nothing new came since, so Level is warn.
	Answered bool
}

// ExhaustionOf evaluates the signals in in.Machine at in.NowMS, before any
// answer (see ExhaustionAt).
func ExhaustionOf(p Params, in Inputs) Exhaustion { return exhaustion(&p, nil, &in) }

// ExhaustionAt evaluates the signals in in.Machine at in.NowMS, with the
// answer recorded in s (see Exhaustion): what a Step from s does with them.
func ExhaustionAt(p Params, s State, in Inputs) Exhaustion {
	return exhaustion(&p, &s.Pressure, &in)
}

// critical: a critical signal holds, answered or not.
func (ex *Exhaustion) critical() bool {
	return ex.Level == proto.LevelCritical || ex.Answered
}

func exhaustion(p *Params, pr *Pressure, in *Inputs) Exhaustion {
	m := &in.Machine
	ex := Exhaustion{Level: proto.LevelNormal}
	var parts []string
	add := func(level, reason, msg string) {
		ex.Level = maxLevel(ex.Level, level)
		ex.Reasons = append(ex.Reasons, reason)
		parts = append(parts, msg)
	}
	recent := func(ts int64) bool {
		return ts > 0 && p.ExhaustHoldMS > 0 && in.NowMS-ts <= p.ExhaustHoldMS && in.NowMS >= ts
	}
	ram := m.TotalBytes
	var ratio int64 // compressed per RAM, permille (0 = unknown)
	if ram > 0 && m.CompressedBytes > 0 {
		ratio = permilleOf(m.CompressedBytes, ram)
	}
	lowSwap := recent(m.LowSwapMS)
	kcrit := "" // level of a recent kernel critical note ("" = none)
	if recent(m.KernelCritMS) {
		kcrit = proto.LevelWarn
		if p.CompressedCritPermille > 0 && ratio >= p.CompressedCritPermille {
			kcrit = proto.LevelCritical
		}
	}
	comp := p.CompressedWarnPermille > 0 && ratio >= p.CompressedWarnPermille

	// What the other signals say, for swap_disk to make worse: those that
	// say memory is short now (not the compressor, see Exhaustion).
	others := baseMemLevel(p, in)
	if lowSwap {
		others = proto.LevelCritical
	}
	if kcrit != "" {
		others = maxLevel(others, kcrit)
	}

	if lowSwap {
		add(proto.LevelCritical, proto.ExhaustLowSwap, "macOS is out of application memory (no paging space left)")
	}
	if p.SwapDiskCritFreeBytes > 0 && m.SwapDiskFreeBytes > 0 && m.SwapUsed > 0 && m.SwapDiskFreeBytes < 2*p.SwapDiskCritFreeBytes {
		lvl := proto.LevelNormal // alone: reported, adds nothing
		switch {
		case levelRank(others) >= 1:
			lvl = proto.LevelWarn
			if m.SwapDiskFreeBytes < p.SwapDiskCritFreeBytes {
				lvl = proto.LevelCritical
			}
		case comp:
			lvl = proto.LevelWarn // as the compressor itself: stops nothing
		}
		add(lvl, proto.ExhaustSwapDisk, fmt.Sprintf("swap cannot grow: %s free on the swap volume", units.FormatBytes(m.SwapDiskFreeBytes)))
	}
	if kcrit != "" {
		ago := (in.NowMS - m.KernelCritMS) / 1000
		add(kcrit, proto.ExhaustKernelCritical, fmt.Sprintf("kernel memory pressure critical %ds ago", ago))
	}
	if comp {
		add(proto.LevelWarn, proto.ExhaustCompressor, fmt.Sprintf("%s compressed or swapped (%s RAM)",
			units.FormatBytes(m.CompressedBytes), ratioX(ratio)))
	}
	// One answer per critical episode: more only on fresh evidence.
	if ex.Level == proto.LevelCritical && pr != nil && pr.ExhaustAnsweredMS > 0 {
		answeredMS := pr.ExhaustAnsweredMS
		fresh := (lowSwap && m.LowSwapMS > answeredMS) ||
			(kcrit != "" && m.KernelCritMS > answeredMS) ||
			(compressorExcess(p, in) > 0 && !pr.recovering(p, in))
		if !fresh {
			ex.Level, ex.Answered = proto.LevelWarn, true
		}
	}
	if len(parts) > 0 {
		ex.Msg = strings.Join(parts, "; ")
	}
	return ex
}

// A group can exit before the compressor drains. Allow two critical
// intervals from the answer or last meaningful drop. A rebound of at
// least the growth threshold ends the wait, as does a new kernel note.
func (pr *Pressure) recovering(p *Params, in *Inputs) bool {
	if !p.TrackExhaustRecovery || pr.ExhaustProgressMS == 0 || pr.ExhaustBytes <= 0 {
		return false
	}
	drop := pr.ExhaustBytes - in.Machine.CompressedBytes
	minDrop := max(1, p.MinVictimBytes)
	return drop >= minDrop || (drop > -significantGrowth && in.NowMS-pr.ExhaustProgressMS < 2*p.CriticalStepMS)
}

// exhaustDeficit is what a critical-exhaustion victim round must free:
// the compressor's excess (compressorExcess), at least MinVictimBytes (one
// victim at a time when the compressor is unknown or below its line). 0
// when exhaustion is not critical.
func exhaustDeficit(p *Params, in *Inputs, ex Exhaustion) int64 {
	if ex.Level != proto.LevelCritical {
		return 0
	}
	return max(p.MinVictimBytes, 1, compressorExcess(p, in))
}

// compressorExcess is how much the compressor holds above the
// CompressedCritPermille line, plus MinVictimBytes (0 when below it or
// unknown).
func compressorExcess(p *Params, in *Inputs) int64 {
	m := &in.Machine
	if p.CompressedCritPermille <= 0 || m.CompressedBytes <= 0 || m.TotalBytes <= 0 {
		return 0
	}
	over := m.CompressedBytes - m.TotalBytes/1000*p.CompressedCritPermille
	if over <= 0 {
		return 0
	}
	return over + p.MinVictimBytes
}

// permilleOf is a*1000/b without overflow for byte counts (b > 0).
func permilleOf(a, b int64) int64 {
	return a/b*1000 + a%b*1000/b
}

// ratioX formats a permille ratio as "2.03x" (rounded to hundredths).
func ratioX(pm int64) string {
	h := (pm + 5) / 10
	return fmt.Sprintf("%d.%02dx", h/100, h%100)
}
