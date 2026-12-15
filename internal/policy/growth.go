package policy

import (
	"slices"

	"github.com/fireharp/pace/internal/proto"
	"github.com/fireharp/pace/internal/units"
)

const growthWindowMS = 60_000
const significantGrowth = 512 * units.MiB

// UnitGrowth measures footprint increases from the first samples in the
// current and previous minute. The daemon and historical previews use the
// same calculation. Process-group keys include the leader's start time.
type UnitGrowth struct {
	minute            int64
	current, previous map[string]int64
}

func (g *UnitGrowth) Annotate(in Inputs) Inputs {
	m := in.Machine
	if in.UnitGrowthSampled || in.Stale || m.NowMS <= 0 || m.KernelLevel == 0 || m.TotalBytes <= 0 {
		return in
	}
	minute := m.NowMS / growthWindowMS
	if g.current == nil || minute != g.minute {
		if g.current != nil && minute == g.minute+1 {
			g.previous = g.current
		} else {
			g.previous = nil
		}
		g.minute, g.current = minute, make(map[string]int64)
	}
	in.UnitGrowthSampled = true
	copied := false
	for i, group := range in.Units {
		if group.UsedBytes < m.TotalBytes/16 {
			continue
		}
		if _, ok := g.current[group.Key]; !ok {
			g.current[group.Key] = group.UsedBytes
		}
		baseline := g.previous[group.Key]
		if baseline == 0 {
			baseline = g.current[group.Key]
		}
		if growth := group.UsedBytes - baseline; group.UsedBytes >= m.TotalBytes/8 && growth >= significantGrowth {
			if !copied {
				in.Units = append([]UnitSample(nil), in.Units...)
				copied = true
			}
			in.Units[i].GrowthBytes = growth
		}
	}
	return in
}

// Substantial, nearly full allocated swap is enough to prefer growing groups
// during live critical macOS pressure. Keep the older, higher bar for raising
// the amount of memory the critical round tries to free.
func (c *stepCtx) prioritiseGrowth() bool {
	if c.level != proto.LevelCritical || !c.p.UseKernelLevel || c.in == nil {
		return false
	}
	m := c.in.Machine
	if m.TotalBytes <= 0 {
		return false
	}
	// LOW_SWAP can arrive before the sampled kernel level reaches critical.
	if c.p.TrackExhaustRecovery && c.exh.Level == proto.LevelCritical && slices.Contains(c.exh.Reasons, proto.ExhaustLowSwap) {
		return true
	}
	if m.KernelLevel < 4 {
		return false
	}
	return c.swapNearRAM() || (c.p.RankGrowthAtFullSwap && m.SwapTotal > 0 &&
		m.SwapUsed >= m.TotalBytes/5*2 && m.SwapUsed >= m.SwapTotal-m.SwapTotal/10)
}

func (c *stepCtx) swapNearRAM() bool {
	m := c.in.Machine
	return m.SwapUsed >= m.TotalBytes-m.TotalBytes/10
}
