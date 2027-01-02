package cmd

import (
	"strings"
	"testing"
	"time"

	"sbam/pkg/optimize"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const optCfgTestSurcharge = "0.52,0.52,0.52,0.52,0.52,0.52,0.78,0.78,0.78,0.78,0.78,0.78,0.78,0.78,0.78,0.78,0.78,2.04,2.04,2.04,2.04,0.78,0.78,0.78"

// Three-band time-of-use tariff: cheap 09-15, peak 15-21, shoulder otherwise.
const (
	optCfgTestBuy  = "0.236916,0.236916,0.236916,0.236916,0.236916,0.236916,0.236916,0.236916,0.236916,0.086151,0.086151,0.086151,0.086151,0.086151,0.086151,0.538446,0.538446,0.538446,0.538446,0.538446,0.538446,0.236916,0.236916,0.236916"
	optCfgTestSell = "0.02,0.02,0.02,0.02,0.02,0.02,0.02,0.02,0.02,0.02,0.02,0.02,0.02,0.02,0.02,0.10,0.10,0.10,0.10,0.10,0.10,0.02,0.02,0.02"
)

// optCfgNoEnv is a getenv that never finds SUPERVISOR_TOKEN.
func optCfgNoEnv(string) string { return "" }

// optCfgSupervisorEnv simulates an add-on with homeassistant_api: true.
func optCfgSupervisorEnv(k string) string {
	if k == "SUPERVISOR_TOKEN" {
		return "test-sup-token"
	}
	return ""
}

// optCfgValidBase sets a minimal valid optimize configuration in viper.
func optCfgValidBase(t *testing.T) {
	t.Helper()
	resetViper(t)
	viper.Set("optimizer.ha_url", "http://homeassistant.local:8123")
	viper.Set("optimizer.ha_token", "test-ha-token")
	viper.Set("optimizer.price_entity", "sensor.nordpool_kwh_dk2_dkk_3_10_025")
	viper.Set("optimizer.consumption_entity", "sensor.solarnet_power_load_consumed")
	viper.Set("pw_consumption", 12000.0)
}

// optCfgStaticBase sets a valid static-tariff configuration without a price
// entity.
func optCfgStaticBase(t *testing.T) {
	t.Helper()
	optCfgValidBase(t)
	viper.Set("optimizer.price_entity", "")
	viper.Set("optimizer.price_source", "static")
	viper.Set("optimizer.static.buy_price", optCfgTestBuy)
	viper.Set("optimizer.static.sell_price", optCfgTestSell)
}

func optCfgProblems(t *testing.T, err error) []string {
	t.Helper()
	require.Error(t, err)
	var ce *optimizeConfigError
	require.ErrorAs(t, err, &ce)
	return ce.Problems
}

// T-0120: accepted surcharge forms.
func TestParseSurcharge_T0120_Valid(t *testing.T) {
	want := [24]float64{0.52, 0.52, 0.52, 0.52, 0.52, 0.52, 0.78, 0.78, 0.78, 0.78, 0.78, 0.78, 0.78, 0.78, 0.78, 0.78, 0.78, 2.04, 2.04, 2.04, 2.04, 0.78, 0.78, 0.78}
	list := make([]any, 24)
	for i := range list {
		list[i] = want[i]
	}
	strs := strings.Split(optCfgTestSurcharge, ",")
	spaced := " " + strings.ReplaceAll(optCfgTestSurcharge, ",", " , ") + " "

	cases := []struct {
		name string
		in   any
	}{
		{"comma string", optCfgTestSurcharge},
		{"comma string with spaces", spaced},
		{"yaml list", list},
		{"string slice", strs},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseSurcharge(tc.in)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}

	t.Run("yaml list of ints and strings", func(t *testing.T) {
		mixed := make([]any, 24)
		for i := range mixed {
			if i%2 == 0 {
				mixed[i] = 1
			} else {
				mixed[i] = "-0.5"
			}
		}
		got, err := parseSurcharge(mixed)
		require.NoError(t, err)
		assert.Equal(t, 1.0, got[0])
		assert.Equal(t, -0.5, got[1])
	})

	t.Run("unset yields zeros", func(t *testing.T) {
		for _, in := range []any{nil, "", "  "} {
			got, err := parseSurcharge(in)
			require.NoError(t, err)
			assert.Equal(t, [24]float64{}, got)
		}
	})
}

// T-0120: wrong count, decimal comma, bad items, out-of-range (S-016).
func TestParseSurcharge_T0120_Errors(t *testing.T) {
	n := func(count int, v string) string {
		return strings.TrimSuffix(strings.Repeat(v+",", count), ",")
	}
	cases := []struct {
		name string
		in   any
		want string
	}{
		{"23 values", n(23, "0.5"), "expected exactly 24 comma-separated numbers (hour 00..23), got 23; use '.' as decimal separator"},
		{"25 values", n(25, "0.5"), "got 25"},
		{"decimal comma", n(23, "0.5") + ",1,5", "got 25; use '.' as decimal separator"},
		{"empty item", n(22, "0.5") + ",,0.5", `item 23 ("") is not a number`},
		{"decimal comma inside 24 items", n(6, "0.5") + ",0,78x," + n(16, "0.5"), `item 8 ("78x") is not a number`},
		{"letters", n(23, "0.5") + ",abc", `item 24 ("abc") is not a number`},
		{"NaN", n(23, "0.5") + ",NaN", "must be a finite number"},
		{"Inf", "Inf," + n(23, "0.5"), "must be a finite number"},
		{"above 10", n(23, "0.5") + ",10.5", `item 24 ("10.5") must be a finite number between -5 and 10`},
		{"below -5", "-5.1," + n(23, "0.5"), "item 1"},
		{"list of 23", optCfgAnyList(23), "got 23"},
		{"list with bool", append(optCfgAnyList(23), true), "item 24 (true) is not a number"},
		{"unsupported type", 42, "unsupported value type int"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseSurcharge(tc.in)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "optimizer.purchase_surcharge: ")
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// T-0120: the 7th item "0,78x" form from UX §2.2 is reported per item when
// the count happens to be 24.
func TestParseSurcharge_T0120_ItemMessage(t *testing.T) {
	items := strings.Split(optCfgTestSurcharge, ",")
	items[6] = "0.78x"
	_, err := parseSurcharge(strings.Join(items, ","))
	require.Error(t, err)
	assert.Equal(t, `optimizer.purchase_surcharge: item 7 ("0.78x") is not a number`, err.Error())
}

func TestLoadOptimizeConfig_Expected(t *testing.T) {
	optCfgValidBase(t)
	viper.Set("optimizer.ev_entity", "sensor.tesla_wall_connector_total_power")
	viper.Set("optimizer.purchase_surcharge", optCfgTestSurcharge)
	viper.Set("fronius_ip", "192.0.2.10")
	viper.Set("url", "https://example.invalid/a, https://example.invalid/b,")
	viper.Set("apikey", "test-api-key")
	viper.Set("cache_file_prefix", "pfx")
	viper.Set("cache_time", 172800)

	cfg, warns, err := optCfgLoad(optCfgNoEnv)
	require.NoError(t, err)
	assert.Empty(t, warns)

	assert.Equal(t, "sensor.nordpool_kwh_dk2_dkk_3_10_025", cfg.PriceEntity)
	assert.Equal(t, "sensor.tesla_wall_connector_total_power", cfg.EVEntity)
	assert.Equal(t, 0.52, cfg.Surcharge[0])
	assert.Equal(t, 2.04, cfg.Surcharge[17])
	assert.Equal(t, 12000.0, cfg.StaticDailyWh)
	assert.Equal(t, "192.0.2.10", cfg.FroniusIP)
	assert.Equal(t, []string{"https://example.invalid/a", "https://example.invalid/b"}, cfg.SolcastURLs)
	assert.Equal(t, "test-api-key", cfg.SolcastAPIKey)
	assert.Equal(t, "pfx", cfg.CacheFilePref)
	assert.Equal(t, int32(172800), cfg.CacheTime)
	assert.Equal(t, 48*time.Hour, cfg.ForecastMaxAge, "max(cache_time, 24h)")
	assert.Equal(t, time.Local, cfg.Location)
}

func TestLoadOptimizeConfig_Defaults(t *testing.T) {
	optCfgValidBase(t)

	cfg, _, err := optCfgLoad(optCfgNoEnv)
	require.NoError(t, err)

	assert.Equal(t, 10, cfg.HistoryDays)
	assert.Equal(t, 0.83, cfg.Efficiency)
	assert.Equal(t, 4500.0, cfg.MaxChargeW)
	assert.Equal(t, 4500.0, cfg.MaxDischargeW)
	assert.Equal(t, 7.0, cfg.MinSocPct)
	assert.Equal(t, 0.25, cfg.VATRate)
	assert.Equal(t, 0.0, cfg.SellMargin)
	assert.Equal(t, 0.0, cfg.FeedInPrice)
	assert.Equal(t, [24]float64{}, cfg.Surcharge)
	assert.True(t, cfg.DryRun, "optimizer.dry_run defaults to true for every target")
	assert.Equal(t, "", cfg.EVEntity)
	assert.Equal(t, "cached_forecast", cfg.CacheFilePref)
	assert.Equal(t, int32(7200), cfg.CacheTime)
	assert.Equal(t, 24*time.Hour, cfg.ForecastMaxAge, "cache_time below 24h is floored to 24h")
}

// Defaults are identical whether they come from registered flag defaults or
// from loadOptimizeConfig's own fallbacks.
func TestLoadOptimizeConfig_FlagDefaultsMatch(t *testing.T) {
	optCfgValidBase(t)
	c := &cobra.Command{Use: "probe", Run: func(*cobra.Command, []string) {}}
	registerOptimizeFlags(c)
	c.Flags().Int32("cache_time", 7200, "")
	c.Flags().String("cache_file_prefix", "cached_forecast", "")
	require.NoError(t, bindFlags(c))

	fromFlags, _, err := optCfgLoad(optCfgNoEnv)
	require.NoError(t, err)

	optCfgValidBase(t)
	fromFallback, _, err := optCfgLoad(optCfgNoEnv)
	require.NoError(t, err)

	assert.Equal(t, fromFallback, fromFlags)
}

// T-0121 / TC-016a/b (S-016): numeric bounds.
func TestLoadOptimizeConfig_T0121_Bounds(t *testing.T) {
	cases := []struct {
		key  string
		val  any
		want string
	}{
		{"optimizer.battery_efficiency", 0.0, "optimizer.battery_efficiency: must be greater than 0 and at most 1, got 0"},
		{"optimizer.battery_efficiency", 1.2, "optimizer.battery_efficiency: must be greater than 0 and at most 1, got 1.2"},
		{"optimizer.battery_efficiency", "NaN", "optimizer.battery_efficiency: must be a finite number"},
		{"optimizer.max_charge_rate_w", 0.0, "optimizer.max_charge_rate_w: must be greater than 0"},
		{"optimizer.max_charge_rate_w", -1.0, "optimizer.max_charge_rate_w: must be greater than 0"},
		{"optimizer.max_charge_rate_w", 1e9, "optimizer.max_charge_rate_w: must be greater than 0 and at most 30000 W, got 1e+09"},
		{"optimizer.max_discharge_rate_w", 0.0, "optimizer.max_discharge_rate_w: must be greater than 0"},
		{"optimizer.max_discharge_rate_w", 30001.0, "optimizer.max_discharge_rate_w"},
		{"optimizer.min_soc_pct", 100.0, "optimizer.min_soc_pct: must be at least 0 and below 100, got 100"},
		{"optimizer.min_soc_pct", -1.0, "optimizer.min_soc_pct"},
		{"optimizer.vat_rate", 25.0, "optimizer.vat_rate: must be a fraction between 0 and 1, got 25; did you mean 0.25?"},
		{"optimizer.vat_rate", -0.1, "optimizer.vat_rate: must be a fraction between 0 and 1"},
		{"optimizer.sell_margin", 11.0, "optimizer.sell_margin: must be between -5 and 10, got 11"},
		{"optimizer.sell_margin", -5.5, "optimizer.sell_margin"},
		{"optimizer.sell_margin", "1,5", `optimizer.sell_margin: "1,5" is not a number; use '.' as decimal separator`},
		{"optimizer.feed_in_price", -0.01, "optimizer.feed_in_price: must be between 0 and 10, got -0.01"},
		{"optimizer.feed_in_price", 11.0, "optimizer.feed_in_price"},
		{"optimizer.history_days", 0, "optimizer.history_days: must be between 1 and 30, got 0"},
		{"optimizer.history_days", 31, "optimizer.history_days: must be between 1 and 30, got 31"},
		{"optimizer.history_days", "ten", `optimizer.history_days: "ten" is not a whole number`},
		{"pw_consumption", 0.0, "pw_consumption: must be greater than 0"},
		{"optimizer.purchase_surcharge", "1,5", "optimizer.purchase_surcharge: expected exactly 24 comma-separated numbers (hour 00..23), got 2"},
		{"optimizer.dry_run", "maybe", `optimizer.dry_run: "maybe" is not true or false`},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			optCfgValidBase(t)
			viper.Set(tc.key, tc.val)

			cfg, _, err := optCfgLoad(optCfgNoEnv)
			problems := optCfgProblems(t, err)
			require.Len(t, problems, 1)
			assert.Contains(t, problems[0], tc.want)
			assert.True(t, cfg.DryRun, "dry run must stay on when validation fails")
		})
	}
}

// T-0018 (AC-11b): opt_min_gain defaults to 0.50, accepts [0, 10] and
// rejects values outside it or non-numbers.
func TestLoadOptimizeConfig_T0018_MinGain(t *testing.T) {
	optCfgValidBase(t)
	cfg, _, err := optCfgLoad(optCfgNoEnv)
	require.NoError(t, err)
	assert.Equal(t, 0.50, cfg.MinGain, "default")
	assert.Equal(t, 0.50, optParams(cfg).MinGain, "passed to the solver")

	for _, ok := range []any{0.0, 0.5, 10.0} {
		optCfgValidBase(t)
		viper.Set("optimizer.min_gain", ok)
		cfg, _, err = optCfgLoad(optCfgNoEnv)
		require.NoError(t, err, "value %v", ok)
		assert.Equal(t, ok, cfg.MinGain)
	}
	for _, bad := range []any{-1.0, 11.0, "NaN", "0,5"} {
		optCfgValidBase(t)
		viper.Set("optimizer.min_gain", bad)
		_, _, err = optCfgLoad(optCfgNoEnv)
		problems := optCfgProblems(t, err)
		require.Len(t, problems, 1, "value %v", bad)
		assert.Contains(t, problems[0], "optimizer.min_gain")
	}
}

// T-0097 (AC-11b): opt_wear_cost defaults to 0, accepts [0, 5] and rejects
// values outside it or non-numbers.
func TestLoadOptimizeConfig_T0097_WearCost(t *testing.T) {
	optCfgValidBase(t)
	cfg, _, err := optCfgLoad(optCfgNoEnv)
	require.NoError(t, err)
	assert.Equal(t, 0.0, cfg.WearCost, "default")

	for _, ok := range []any{0.0, 0.15, "0.15", 5.0} {
		optCfgValidBase(t)
		viper.Set("optimizer.wear_cost", ok)
		cfg, _, err = optCfgLoad(optCfgNoEnv)
		require.NoError(t, err, "value %v", ok)
		assert.Contains(t, []float64{0, 0.15, 5}, cfg.WearCost)
	}
	assert.Equal(t, 5.0, optParams(cfg).WearCost, "passed to the solver")

	for _, bad := range []any{-0.1, 5.5, "NaN", "0,15"} {
		optCfgValidBase(t)
		viper.Set("optimizer.wear_cost", bad)
		_, _, err = optCfgLoad(optCfgNoEnv)
		problems := optCfgProblems(t, err)
		require.Len(t, problems, 1, "value %v", bad)
		assert.Contains(t, problems[0], "optimizer.wear_cost")
	}
}

// T-0211 (SPEC-0002 AC-11): opt_ev_guard_w defaults to 1000 W, accepts
// [0, 50000] and rejects values outside it or non-numbers.
func TestLoadOptimizeConfig_T0211_EVGuardW(t *testing.T) {
	optCfgValidBase(t)
	cfg, _, err := optCfgLoad(optCfgNoEnv)
	require.NoError(t, err)
	assert.Equal(t, 1000.0, cfg.EVGuardW, "default")

	for in, want := range map[any]float64{0.0: 0, 1500.0: 1500, 50000.0: 50000, "2500": 2500} {
		optCfgValidBase(t)
		viper.Set("optimizer.ev_guard_w", in)
		cfg, _, err = optCfgLoad(optCfgNoEnv)
		require.NoError(t, err, "value %v", in)
		assert.Equal(t, want, cfg.EVGuardW)
	}
	for _, bad := range []any{-1.0, 50001.0, "NaN", "1,5"} {
		optCfgValidBase(t)
		viper.Set("optimizer.ev_guard_w", bad)
		_, _, err = optCfgLoad(optCfgNoEnv)
		problems := optCfgProblems(t, err)
		require.Len(t, problems, 1, "value %v", bad)
		assert.Contains(t, problems[0], "optimizer.ev_guard_w")
	}
}

// T-0121 edge: inclusive bounds are accepted.
func TestLoadOptimizeConfig_T0121_InclusiveBounds(t *testing.T) {
	optCfgValidBase(t)
	viper.Set("optimizer.battery_efficiency", 1.0)
	viper.Set("optimizer.max_charge_rate_w", 30000.0)
	viper.Set("optimizer.min_soc_pct", 0.0)
	viper.Set("optimizer.vat_rate", 1.0)
	viper.Set("optimizer.sell_margin", -5.0)
	viper.Set("optimizer.feed_in_price", 10.0)
	viper.Set("optimizer.history_days", 30)
	viper.Set("optimizer.dry_run", "false")

	cfg, _, err := optCfgLoad(optCfgNoEnv)
	require.NoError(t, err)
	assert.False(t, cfg.DryRun)
	assert.Equal(t, 30, cfg.HistoryDays)
	assert.Equal(t, 10.0, optParams(cfg).FeedInPrice)
}

// T-0122 (AC-20): required entities and HA access.
func TestLoadOptimizeConfig_T0122_Required(t *testing.T) {
	t.Run("empty price entity", func(t *testing.T) {
		optCfgValidBase(t)
		viper.Set("optimizer.price_entity", "")
		_, _, err := optCfgLoad(optCfgNoEnv)
		assert.Equal(t, []string{"optimizer.price_entity: required when scheduler_mode=optimize (e.g. sensor.nordpool_kwh_dk2_dkk_3_10_025)"}, optCfgProblems(t, err))
	})
	t.Run("empty consumption entity", func(t *testing.T) {
		optCfgValidBase(t)
		viper.Set("optimizer.consumption_entity", "  ")
		_, _, err := optCfgLoad(optCfgNoEnv)
		problems := optCfgProblems(t, err)
		require.Len(t, problems, 1)
		assert.Contains(t, problems[0], "optimizer.consumption_entity: required")
	})
	t.Run("non-sensor domain", func(t *testing.T) {
		optCfgValidBase(t)
		viper.Set("optimizer.price_entity", "input_number.price")
		_, _, err := optCfgLoad(optCfgNoEnv)
		assert.Contains(t, optCfgProblems(t, err)[0], `optimizer.price_entity: "input_number.price" must match ^sensor\.[a-z0-9_]+$`)
	})
	t.Run("no HA access", func(t *testing.T) {
		optCfgValidBase(t)
		viper.Set("optimizer.ha_url", "")
		viper.Set("optimizer.ha_token", "")
		_, _, err := optCfgLoad(optCfgNoEnv)
		problems := optCfgProblems(t, err)
		require.Len(t, problems, 1)
		assert.Contains(t, problems[0], "home assistant access: no Supervisor token found and optimizer.ha_url/optimizer.ha_token are not set")
	})
	t.Run("ha_url without token", func(t *testing.T) {
		optCfgValidBase(t)
		viper.Set("optimizer.ha_token", "")
		_, _, err := optCfgLoad(optCfgNoEnv)
		assert.Equal(t, []string{"optimizer.ha_token: required when optimizer.ha_url is set"}, optCfgProblems(t, err))
	})
	t.Run("supervisor token suffices", func(t *testing.T) {
		optCfgValidBase(t)
		viper.Set("optimizer.ha_url", "")
		viper.Set("optimizer.ha_token", "")
		cfg, _, err := optCfgLoad(optCfgSupervisorEnv)
		require.NoError(t, err)
		assert.Empty(t, cfg.HAToken, "the Supervisor token must never be copied into the config")
	})
	t.Run("empty EV entity is OK", func(t *testing.T) {
		optCfgValidBase(t)
		viper.Set("optimizer.ev_entity", "")
		_, _, err := optCfgLoad(optCfgNoEnv)
		assert.NoError(t, err)
	})
	t.Run("invalid EV entity", func(t *testing.T) {
		optCfgValidBase(t)
		viper.Set("optimizer.ev_entity", "sensor.Tesla")
		_, _, err := optCfgLoad(optCfgNoEnv)
		assert.Contains(t, optCfgProblems(t, err)[0], "optimizer.ev_entity")
	})
}

// UX §5.2: all problems are aggregated into one message.
func TestLoadOptimizeConfig_AggregatesProblems(t *testing.T) {
	resetViper(t)
	viper.Set("optimizer.purchase_surcharge", strings.Repeat("0.5,", 22)+"0.5")
	viper.Set("optimizer.battery_efficiency", 0.0)
	viper.Set("pw_consumption", 1000.0)

	_, _, err := optCfgLoad(optCfgNoEnv)
	problems := optCfgProblems(t, err)
	assert.Len(t, problems, 5)
	msg := err.Error()
	assert.True(t, strings.HasPrefix(msg, "invalid configuration for scheduler_mode=optimize (5 problems):\n  - optimizer.price_entity: required"))
	assert.Contains(t, msg, "\n  - optimizer.purchase_surcharge: expected exactly 24 comma-separated numbers (hour 00..23), got 23")
	assert.Contains(t, msg, "\n  - optimizer.battery_efficiency: must be greater than 0 and at most 1, got 0")
	assert.Contains(t, msg, "\n  - home assistant access:")
}

func TestLoadOptimizeConfig_StaticTariff(t *testing.T) {
	t.Run("comma strings, no price entity", func(t *testing.T) {
		optCfgStaticBase(t)
		viper.Set("optimizer.static.currency", " AUD ")
		cfg, warns, err := optCfgLoad(optCfgNoEnv)
		require.NoError(t, err)
		assert.Empty(t, warns)
		assert.Equal(t, optPriceSourceStatic, cfg.PriceSource)
		assert.Equal(t, "AUD", cfg.Tariff.Currency)
		for h, want := range map[int][2]float64{0: {0.236916, 0.02}, 9: {0.086151, 0.02}, 14: {0.086151, 0.02}, 15: {0.538446, 0.10}, 20: {0.538446, 0.10}, 21: {0.236916, 0.02}, 23: {0.236916, 0.02}} {
			assert.Equal(t, want[0], cfg.Tariff.Buy[h], "buy at hour %d", h)
			assert.Equal(t, want[1], cfg.Tariff.Sell[h], "sell at hour %d", h)
		}
	})
	t.Run("yaml lists, no currency", func(t *testing.T) {
		optCfgStaticBase(t)
		viper.Set("optimizer.static.buy_price", optCfgAnyList(24))
		viper.Set("optimizer.static.sell_price", strings.Split(optCfgTestSell, ","))
		cfg, _, err := optCfgLoad(optCfgNoEnv)
		require.NoError(t, err)
		assert.Equal(t, 0.5, cfg.Tariff.Buy[12])
		assert.Equal(t, 0.10, cfg.Tariff.Sell[15])
		assert.Empty(t, cfg.Tariff.Currency)
	})
	t.Run("bounds are inclusive", func(t *testing.T) {
		optCfgStaticBase(t)
		viper.Set("optimizer.static.buy_price", strings.Repeat("50,", 23)+"50")
		viper.Set("optimizer.static.sell_price", strings.Repeat("-5,", 23)+"-5")
		_, _, err := optCfgLoad(optCfgNoEnv)
		assert.NoError(t, err)
	})
}

func TestLoadOptimizeConfig_PriceSource(t *testing.T) {
	const required = ": required when optimizer.price_source=static (24 comma-separated numbers, hour 00..23)"

	t.Run("default is nordpool", func(t *testing.T) {
		optCfgValidBase(t)
		cfg, _, err := optCfgLoad(optCfgNoEnv)
		require.NoError(t, err)
		assert.Equal(t, optPriceSourceNordpool, cfg.PriceSource)
		assert.Equal(t, optimize.Tariff{}, cfg.Tariff)
	})
	t.Run("nordpool still needs the price entity", func(t *testing.T) {
		optCfgStaticBase(t)
		viper.Set("optimizer.price_source", "nordpool")
		_, _, err := optCfgLoad(optCfgNoEnv)
		assert.Equal(t, []string{"optimizer.price_entity: required when scheduler_mode=optimize (e.g. sensor.nordpool_kwh_dk2_dkk_3_10_025)"}, optCfgProblems(t, err))
	})
	t.Run("nordpool does not read the tariff", func(t *testing.T) {
		optCfgValidBase(t)
		viper.Set("optimizer.static.buy_price", "not a tariff")
		cfg, warns, err := optCfgLoad(optCfgNoEnv)
		require.NoError(t, err)
		assert.Empty(t, warns)
		assert.Equal(t, optimize.Tariff{}, cfg.Tariff)
	})
	t.Run("unknown source", func(t *testing.T) {
		optCfgStaticBase(t)
		viper.Set("optimizer.price_source", "tibber")
		_, _, err := optCfgLoad(optCfgNoEnv)
		assert.Equal(t, []string{`optimizer.price_source: "tibber" must be nordpool or static`}, optCfgProblems(t, err))
	})
	t.Run("static without prices", func(t *testing.T) {
		optCfgStaticBase(t)
		viper.Set("optimizer.static.buy_price", "")
		viper.Set("optimizer.static.sell_price", "  ")
		_, _, err := optCfgLoad(optCfgNoEnv)
		assert.Equal(t, []string{"optimizer.static.buy_price" + required, "optimizer.static.sell_price" + required}, optCfgProblems(t, err))
	})
	t.Run("static without sell price", func(t *testing.T) {
		optCfgStaticBase(t)
		viper.Set("optimizer.static.sell_price", "")
		_, _, err := optCfgLoad(optCfgNoEnv)
		assert.Equal(t, []string{"optimizer.static.sell_price" + required}, optCfgProblems(t, err))
	})
	t.Run("23 sell values", func(t *testing.T) {
		optCfgStaticBase(t)
		viper.Set("optimizer.static.sell_price", strings.Repeat("0.02,", 22)+"0.02")
		_, _, err := optCfgLoad(optCfgNoEnv)
		assert.Equal(t, []string{"optimizer.static.sell_price: expected exactly 24 comma-separated numbers (hour 00..23), got 23; use '.' as decimal separator"}, optCfgProblems(t, err))
	})
	t.Run("price out of bounds", func(t *testing.T) {
		optCfgStaticBase(t)
		viper.Set("optimizer.static.buy_price", "50.5,"+strings.Repeat("0.2,", 22)+"0.2")
		viper.Set("optimizer.static.sell_price", strings.Repeat("0.02,", 23)+"-5.5")
		_, _, err := optCfgLoad(optCfgNoEnv)
		assert.Equal(t, []string{
			`optimizer.static.buy_price: item 1 ("50.5") must be a finite number between -5 and 50`,
			`optimizer.static.sell_price: item 24 ("-5.5") must be a finite number between -5 and 50`,
		}, optCfgProblems(t, err))
	})
	t.Run("currency", func(t *testing.T) {
		for _, bad := range []string{"AU D", "123456789"} {
			optCfgStaticBase(t)
			viper.Set("optimizer.static.currency", bad)
			_, _, err := optCfgLoad(optCfgNoEnv)
			assert.Equal(t, []string{`optimizer.static.currency: "` + bad + `" must be at most 8 characters without spaces, e.g. AUD`}, optCfgProblems(t, err))
		}
	})
}

// Static tariff warnings: spot-price settings that are not used, and lists that look swapped.
func TestLoadOptimizeConfig_StaticWarnings(t *testing.T) {
	const (
		marginWarn    = "optimizer.sell_margin is ignored when optimizer.price_source=static; optimizer.static.sell_price is the sell price"
		feedInWarn    = "optimizer.feed_in_price is ignored when optimizer.price_source=static; optimizer.static.sell_price is the sell price"
		surchargeWarn = "optimizer.purchase_surcharge is ignored when optimizer.price_source=static; include it in optimizer.static.buy_price"
		swappedWarn   = "optimizer.static.sell_price is on average higher than optimizer.static.buy_price; check that the two lists are not swapped"
	)
	t.Run("swapped lists", func(t *testing.T) {
		optCfgStaticBase(t)
		viper.Set("optimizer.static.buy_price", optCfgTestSell)
		viper.Set("optimizer.static.sell_price", optCfgTestBuy)
		_, warns, err := optCfgLoad(optCfgNoEnv)
		require.NoError(t, err)
		assert.Equal(t, []string{swappedWarn}, warns)
	})
	t.Run("an invalid list is not also reported as swapped", func(t *testing.T) {
		optCfgStaticBase(t)
		viper.Set("optimizer.static.buy_price", strings.Repeat("0.24,", 22)+"0.24")
		_, warns, err := optCfgLoad(optCfgNoEnv)
		assert.Len(t, optCfgProblems(t, err), 1)
		assert.Empty(t, warns)
	})
	t.Run("sell above buy in a few hours is silent", func(t *testing.T) {
		optCfgStaticBase(t)
		viper.Set("optimizer.static.buy_price", strings.Repeat("0.24,", 9)+strings.Repeat("0,", 6)+strings.Repeat("0.54,", 6)+"0.24,0.24,0.24")
		_, warns, err := optCfgLoad(optCfgNoEnv)
		require.NoError(t, err)
		assert.Empty(t, warns)
	})
	t.Run("sell margin and surcharge", func(t *testing.T) {
		optCfgStaticBase(t)
		viper.Set("optimizer.sell_margin", 0.3)
		viper.Set("optimizer.purchase_surcharge", optCfgTestSurcharge)
		_, warns, err := optCfgLoad(optCfgNoEnv)
		require.NoError(t, err)
		assert.Equal(t, []string{marginWarn, surchargeWarn}, warns)
	})
	t.Run("feed-in price", func(t *testing.T) {
		optCfgStaticBase(t)
		viper.Set("optimizer.feed_in_price", 0.03)
		cfg, warns, err := optCfgLoad(optCfgNoEnv)
		require.NoError(t, err)
		assert.Equal(t, []string{feedInWarn}, warns)
		assert.Zero(t, optParams(cfg).FeedInPrice, "the tariff's sell prices and export actions stay in use")
	})
	t.Run("vat rate and zero surcharge are silent", func(t *testing.T) {
		optCfgStaticBase(t)
		viper.Set("optimizer.vat_rate", 0.25)
		viper.Set("optimizer.purchase_surcharge", strings.Repeat("0,", 23)+"0")
		_, warns, err := optCfgLoad(optCfgNoEnv)
		require.NoError(t, err)
		assert.Empty(t, warns)
	})
	t.Run("nordpool is silent", func(t *testing.T) {
		optCfgValidBase(t)
		viper.Set("optimizer.sell_margin", 0.3)
		viper.Set("optimizer.purchase_surcharge", optCfgTestSurcharge)
		_, warns, err := optCfgLoad(optCfgNoEnv)
		require.NoError(t, err)
		assert.Empty(t, warns)
	})
}

func TestOptimizeConfigError_SingularNoun(t *testing.T) {
	err := &optimizeConfigError{Problems: []string{"ha_token: required when ha_url is set"}}
	assert.Equal(t, "invalid configuration for scheduler_mode=optimize (1 problem):\n  - ha_token: required when ha_url is set", err.Error())
}

// T-0123 (TC-006c): min SoC below 5 % warns but does not fail.
func TestLoadOptimizeConfig_T0123_MinSocWarning(t *testing.T) {
	optCfgValidBase(t)
	viper.Set("optimizer.min_soc_pct", 2.0)

	cfg, warns, err := optCfgLoad(optCfgNoEnv)
	require.NoError(t, err)
	assert.Equal(t, 2.0, cfg.MinSocPct)
	require.Len(t, warns, 1)
	assert.Contains(t, warns[0], "optimizer.min_soc_pct is 2")
}

// TC-014a (S-014): unsafe ha_url values fail validation without echoing secrets.
func TestLoadOptimizeConfig_TC014a_HAURL(t *testing.T) {
	cases := []string{"ftp://x", "http://user:test-pw@ha:8123", "http://ha:8123/?token=x", "http://ha:8123/#frag", "not a url"}
	for _, in := range cases {
		t.Run(in, func(t *testing.T) {
			optCfgValidBase(t)
			viper.Set("optimizer.ha_url", in)
			_, _, err := optCfgLoad(optCfgNoEnv)
			problems := optCfgProblems(t, err)
			require.Len(t, problems, 1)
			assert.True(t, strings.HasPrefix(problems[0], "optimizer.ha_url: "), problems[0])
			assert.NotContains(t, err.Error(), "test-pw")
			assert.NotContains(t, err.Error(), "test-ha-token")
		})
	}

	t.Run("entity id injection (TC-014c)", func(t *testing.T) {
		optCfgValidBase(t)
		viper.Set("optimizer.price_entity", "sensor.a&end_time=2000")
		_, _, err := optCfgLoad(optCfgNoEnv)
		assert.Contains(t, optCfgProblems(t, err)[0], "optimizer.price_entity")
	})
}

// S-014: plain http to a public host is allowed but warned.
func TestLoadOptimizeConfig_PlainHTTPPublicHostWarning(t *testing.T) {
	optCfgValidBase(t)
	viper.Set("optimizer.ha_url", "http://ha.example.com:8123")

	_, warns, err := optCfgLoad(optCfgNoEnv)
	require.NoError(t, err)
	require.Len(t, warns, 1)
	assert.Contains(t, warns[0], "plain http")
	assert.NotContains(t, warns[0], "test-ha-token")

	optCfgValidBase(t)
	viper.Set("optimizer.ha_url", "https://ha.example.com")
	_, warns, err = optCfgLoad(optCfgNoEnv)
	require.NoError(t, err)
	assert.Empty(t, warns)
}

// loadOptimizeConfig reads SUPERVISOR_TOKEN from the real environment.
func TestLoadOptimizeConfig_UsesProcessEnv(t *testing.T) {
	optCfgValidBase(t)
	viper.Set("optimizer.ha_url", "")
	viper.Set("optimizer.ha_token", "")
	t.Setenv("SUPERVISOR_TOKEN", "test-sup-token")

	_, _, err := loadOptimizeConfig()
	require.NoError(t, err)
	assert.NotContains(t, viper.AllKeys(), "supervisor_token")
}

// optCfgRegisteredKeys enumerates the ha_*/opt_* keys that
// registerOptimizeFlags registers, from a fresh cobra command, so tests never
// rely on a hand-written key list (T-0127, T-0172).
func optCfgRegisteredKeys(t *testing.T) []*pflag.Flag {
	t.Helper()
	c := &cobra.Command{Use: "probe"}
	registerOptimizeFlags(c)
	var out []*pflag.Flag
	c.Flags().VisitAll(func(f *pflag.Flag) { out = append(out, f) })
	require.NotEmpty(t, out)
	return out
}

// T-0127 (UX §2.4): on the real `sbam schedule` and `sbam optimize` commands
// there are no short-flag collisions (local or inherited), every ha_*/opt_*
// flag exists on both and is long-only, and --dry-run never becomes a viper
// key.
func TestRegisterOptimizeFlags_T0127(t *testing.T) {
	registered := optCfgRegisteredKeys(t)
	commands := []*cobra.Command{scdCmd, optCmd}

	for _, c := range commands {
		t.Run(c.Name()+"/no short-flag collisions", func(t *testing.T) {
			owner := map[string]string{}
			check := func(f *pflag.Flag) {
				if f.Shorthand == "" {
					return
				}
				if prev, dup := owner[f.Shorthand]; dup && prev != f.Name {
					t.Errorf("-%s is used by both --%s and --%s", f.Shorthand, prev, f.Name)
				}
				owner[f.Shorthand] = f.Name
			}
			c.LocalFlags().VisitAll(check)
			c.InheritedFlags().VisitAll(check)
			// cobra adds -h lazily; it must not be taken by any flag either.
			if name, taken := owner["h"]; taken {
				assert.Equal(t, "help", name, "-h is reserved for --help")
			}
		})

		t.Run(c.Name()+"/every opt_* flag present and long-only", func(t *testing.T) {
			for _, want := range registered {
				got := c.Flags().Lookup(want.Name)
				if !assert.NotNil(t, got, "--%s missing on %s", want.Name, c.Name()) {
					continue
				}
				assert.Empty(t, got.Shorthand, "--%s must be long-only", want.Name)
				assert.Equal(t, want.DefValue, got.DefValue, "--%s default", want.Name)
				assert.Equal(t, want.Value.Type(), got.Value.Type(), "--%s type", want.Name)
			}
			// No stray optimize-looking flags beyond the registered set
			// (dry-run excepted: command-local to optimize).
			names := map[string]bool{}
			for _, f := range registered {
				names[f.Name] = true
			}
			c.Flags().VisitAll(func(f *pflag.Flag) {
				if optCfgIsOptimizeFlag(f.Name) && f.Name != "dry-run" {
					assert.True(t, names[f.Name], "unexpected optimize flag --%s on %s", f.Name, c.Name())
				}
			})
		})

		t.Run(c.Name()+"/dry-run is not a viper key", func(t *testing.T) {
			resetViper(t)
			require.NoError(t, bindFlags(c))
			keys := viper.AllKeys()
			assert.NotContains(t, keys, "dry-run")
			assert.NotContains(t, keys, "dry_run")
			assert.Contains(t, keys, keyOptDryRun)
		})
	}

	t.Run("dry-run only on optimize", func(t *testing.T) {
		assert.Nil(t, scdCmd.Flags().Lookup("dry-run"), "schedule must not expose --dry-run")
		f := optCmd.Flags().Lookup("dry-run")
		require.NotNil(t, f)
		assert.Contains(t, f.Annotations, flagAnnotationNoViper)
	})

	t.Run("registered set", func(t *testing.T) {
		c := &cobra.Command{Use: "probe"}
		registerOptimizeFlags(c)
		assert.Nil(t, c.Flags().Lookup("dry-run"))
		assert.Equal(t, "true", c.Flags().Lookup("opt_dry_run").DefValue)
		assert.Equal(t, "string", c.Flags().Lookup("opt_purchase_surcharge").Value.Type())
		for _, f := range registered {
			assert.True(t, optCfgIsOptimizeFlag(f.Name), "--%s must use the ha_/opt_ prefix", f.Name)
		}
	})
}

func optCfgAnyList(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = 0.5
	}
	return out
}

func optCfgIsOptimizeFlag(name string) bool {
	return strings.HasPrefix(name, "opt_") || strings.HasPrefix(name, "ha_") || name == "dry-run"
}
