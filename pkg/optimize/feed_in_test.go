package optimize

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With more PV surplus than the battery can take, the spot-based sell price
// makes the plan export in the morning (standby). With a fixed feed-in price
// it must charge first, whatever the start SoC and the time within the hour:
// the SoC steps alone must not make standby look cheaper.
func TestFeedInPrice_ChargesBeforeExport(t *testing.T) {
	hour := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	prices := []float64{.1843, .2378, .2265, .2274, .2245, .1546, .1697, .2012, .2399, .3422, .3434, .3496, .3523, .2528, .2237}
	load := []float64{2192, 1831, 2720, 2050, 1437, 1165, 1608, 1708, 2354, 2489, 2633, 2582, 2599, 2353, 2065}
	pv := []float64{3369, 6087, 8007, 8792, 8379, 6906, 4622, 1806, 285, 0, 0, 0, 0, 0, 0}
	solve := func(now time.Time, soc, feedIn float64) Plan {
		p := Params{Efficiency: .85, MaxChargeW: 6800, MaxDischargeW: 4500, MinSocPct: 15,
			VATRate: 1, SellMargin: .15, FeedInPrice: feedIn, MinGain: .05, WearCost: .02}
		var pts []HourPrice
		var prof Profile
		for i, v := range prices {
			s := hour.Add(time.Duration(i) * time.Hour)
			pts = append(pts, HourPrice{Start: s, PriceInclV: v})
			prof[s.Hour()] = load[i]
		}
		g, b, _, err := BuildGrid(GridInput{Now: now, Loc: time.UTC, Prices: pts, Profile: prof, SocPct: soc, CapacityWh: 33177, Params: p,
			PV: func(h []Hour) ([]float64, []Reason) { return pv[:len(h)], nil }})
		require.NoError(t, err)
		pl, err := Solve(context.Background(), g, b, p)
		require.NoError(t, err)
		require.NoError(t, ValidatePlan(pl, g, b, p, now))
		_, sim := Simulate(pl, g, b, p)
		require.Len(t, sim, len(pl.Hours)+1)
		for i, h := range pl.Hours {
			// Each slot and the initial rounding may add half a step.
			assert.InDelta(t, h.EndWh, sim[i+1], pl.StepWh/2*float64(i+2)+1, "%v", h.Start)
		}
		return pl
	}

	assert.Equal(t, ActionStandby, solve(hour, 12.1, 0).Hours[0].Action)

	for min := 0; min < 60; min++ {
		for _, soc := range []float64{12.1, 15, 21.7, 40, 63.3} {
			pl := solve(hour.Add(time.Duration(min)*time.Minute), soc, .03)
			for _, h := range pl.Hours {
				assert.Equal(t, .03, h.Sell)
				assert.NotContains(t, []Action{ActionStandby, ActionDischarge}, h.Action, "minute %d soc %v %v", min, soc, h.Start)
				if h.PVWh > h.ConsumptionWh {
					assert.GreaterOrEqual(t, h.EndWh, h.StartWh, "minute %d soc %v %v", min, soc, h.Start)
				}
			}
		}
	}
}
