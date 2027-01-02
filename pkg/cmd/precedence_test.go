package cmd

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// resetViper clears viper's global state between tests and re-enables
// AutomaticEnv. Tests in this file mutate the global viper, so they
// must not run with t.Parallel().
func resetViper(t *testing.T) {
	t.Helper()
	viper.Reset()
	viper.AutomaticEnv()
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_")) // as in root init
	bindOptimizeEnv()
	t.Cleanup(viper.Reset)
}

// writeConfig writes a config.yaml in a temp dir and points viper at it.
func writeConfig(t *testing.T, content string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	viper.SetConfigFile(path)
	require.NoError(t, viper.ReadInConfig())
}

// newFlagCmd returns a fresh cobra.Command with a single string flag named
// "url" and the given default. Used to isolate bindFlags semantics from the
// real subcommands.
func newFlagCmd(defaultURL string) *cobra.Command {
	c := &cobra.Command{Use: "probe", Run: func(cmd *cobra.Command, args []string) {}}
	c.Flags().String("url", defaultURL, "URL")
	return c
}

func TestBindFlags_FlagBeatsEnvAndYaml(t *testing.T) {
	resetViper(t)
	writeConfig(t, "url: from-yaml\n")
	t.Setenv("URL", "from-env")

	c := newFlagCmd("from-default")
	require.NoError(t, c.Flags().Set("url", "from-flag"))
	require.NoError(t, bindFlags(c))

	assert.Equal(t, "from-flag", viper.GetString("url"))
}

func TestBindFlags_EnvBeatsYaml(t *testing.T) {
	resetViper(t)
	writeConfig(t, "url: from-yaml\n")
	t.Setenv("URL", "from-env")

	c := newFlagCmd("from-default")
	require.NoError(t, bindFlags(c))

	assert.Equal(t, "from-env", viper.GetString("url"))
}

func TestBindFlags_YamlBeatsDefault(t *testing.T) {
	resetViper(t)
	writeConfig(t, "url: from-yaml\n")

	c := newFlagCmd("from-default")
	require.NoError(t, bindFlags(c))

	assert.Equal(t, "from-yaml", viper.GetString("url"))
}

func TestBindFlags_DefaultWhenNothingSet(t *testing.T) {
	resetViper(t)

	c := newFlagCmd("from-default")
	require.NoError(t, bindFlags(c))

	assert.Equal(t, "from-default", viper.GetString("url"))
}

// TestBindFlags_PerSubcommand verifies that the binding follows the
// most-recently-executed subcommand. This is the regression guard for
// issue #68 where a shared key was permanently bound to the last init()'d
// subcommand's pflag set.
func TestBindFlags_PerSubcommand(t *testing.T) {
	resetViper(t)

	a := &cobra.Command{Use: "a", Run: func(cmd *cobra.Command, args []string) {}}
	a.Flags().String("url", "", "URL")
	b := &cobra.Command{Use: "b", Run: func(cmd *cobra.Command, args []string) {}}
	b.Flags().String("url", "", "URL")

	require.NoError(t, a.Flags().Set("url", "from-a"))
	require.NoError(t, bindFlags(a))
	assert.Equal(t, "from-a", viper.GetString("url"))

	require.NoError(t, b.Flags().Set("url", "from-b"))
	require.NoError(t, bindFlags(b))
	assert.Equal(t, "from-b", viper.GetString("url"),
		"executing subcommand must own the viper binding")
}

// TestBindFlags_RealEstimateCmd exercises bindFlags against the actual
// estCmd to ensure its full key set (including url, apikey, fronius_ip,
// cache_*) honors flag precedence.
func TestBindFlags_RealEstimateCmd(t *testing.T) {
	resetViper(t)
	writeConfig(t, "url: from-yaml\napikey: yaml-key\nfronius_ip: 10.0.0.1\n")

	require.NoError(t, estCmd.Flags().Set("url", "flag-url"))
	require.NoError(t, estCmd.Flags().Set("apikey", "flag-key"))
	require.NoError(t, estCmd.Flags().Set("fronius_ip", "192.168.1.1"))
	t.Cleanup(func() {
		// reset Changed state on the shared estCmd flags so other tests
		// see a clean slate.
		_ = estCmd.Flags().Set("url", "")
		_ = estCmd.Flags().Set("apikey", "")
		_ = estCmd.Flags().Set("fronius_ip", "")
		estCmd.Flags().Lookup("url").Changed = false
		estCmd.Flags().Lookup("apikey").Changed = false
		estCmd.Flags().Lookup("fronius_ip").Changed = false
	})

	require.NoError(t, bindFlags(estCmd))

	assert.Equal(t, "flag-url", viper.GetString("url"))
	assert.Equal(t, "flag-key", viper.GetString("apikey"))
	assert.Equal(t, "192.168.1.1", viper.GetString("fronius_ip"))
}

// TestBindFlags_RealConfigureCmdDefaults guards against the latent bug in
// configure.go where `defaults` was bound to scdCmd's flag instead of
// cfgCmd's. After bindFlags(cfgCmd), the resolved value must come from
// cfgCmd's own flag.
func TestBindFlags_RealConfigureCmdDefaults(t *testing.T) {
	resetViper(t)

	require.NoError(t, cfgCmd.Flags().Set("defaults", "true"))
	t.Cleanup(func() {
		_ = cfgCmd.Flags().Set("defaults", "false")
		cfgCmd.Flags().Lookup("defaults").Changed = false
	})

	require.NoError(t, bindFlags(cfgCmd))

	assert.True(t, viper.GetBool("defaults"),
		"cfgCmd's --defaults flag must drive viper, not scdCmd's")
}

// TestBindFlags_RealScheduleCmd covers the subcommand-specific keys that
// only exist on scdCmd (start_hr, end_hr, crontab, pw_consumption, ...).
func TestBindFlags_RealScheduleCmd(t *testing.T) {
	resetViper(t)
	writeConfig(t, "start_hr: \"01:00\"\nend_hr: \"02:00\"\ncrontab: 0 0 * * *\n")

	require.NoError(t, scdCmd.Flags().Set("start_hr", "03:00"))
	t.Cleanup(func() {
		_ = scdCmd.Flags().Set("start_hr", const_sh)
		scdCmd.Flags().Lookup("start_hr").Changed = false
	})

	require.NoError(t, bindFlags(scdCmd))

	assert.Equal(t, "03:00", viper.GetString("start_hr"),
		"flag must beat yaml for scdCmd-only keys")
	assert.Equal(t, "02:00", viper.GetString("end_hr"),
		"yaml must beat default when no flag is set")
	assert.Equal(t, "0 0 * * *", viper.GetString("crontab"))
}

func TestBindFlags_RealScheduleCmdMQTTKeysPrecedence(t *testing.T) {
	setScheduleFlag := func(t *testing.T, key, value string) {
		t.Helper()
		flag := scdCmd.Flags().Lookup(key)
		require.NotNilf(t, flag, "flag %q must exist on schedule command", key)
		require.NoError(t, scdCmd.Flags().Set(key, value))
		t.Cleanup(func() {
			_ = scdCmd.Flags().Set(key, flag.DefValue)
			flag.Changed = false
		})
	}

	t.Run("string keys", func(t *testing.T) {
		cases := []struct {
			key     string
			env     string
			def     string
			yamlVal string
			envVal  string
			flagVal string
		}{
			{key: "mqtt_broker", env: "MQTT_BROKER", def: "", yamlVal: "yaml-broker", envVal: "env-broker", flagVal: "flag-broker"},
			{key: "mqtt_client_id", env: "MQTT_CLIENT_ID", def: "", yamlVal: "yaml-client", envVal: "env-client", flagVal: "flag-client"},
			{key: "mqtt_username", env: "MQTT_USERNAME", def: "", yamlVal: "yaml-user", envVal: "env-user", flagVal: "flag-user"},
			{key: "mqtt_password", env: "MQTT_PASSWORD", def: "", yamlVal: "yaml-pass", envVal: "env-pass", flagVal: "flag-pass"},
			{key: "mqtt_tls_ca_file", env: "MQTT_TLS_CA_FILE", def: "", yamlVal: "yaml-ca", envVal: "env-ca", flagVal: "flag-ca"},
			{key: "mqtt_tls_client_cert", env: "MQTT_TLS_CLIENT_CERT", def: "", yamlVal: "yaml-cert", envVal: "env-cert", flagVal: "flag-cert"},
			{key: "mqtt_tls_client_cert_key", env: "MQTT_TLS_CLIENT_CERT_KEY", def: "", yamlVal: "yaml-key", envVal: "env-key", flagVal: "flag-key"},
			{key: "mqtt_topic_prefix", env: "MQTT_TOPIC_PREFIX", def: const_mqtt_topic_prefix, yamlVal: "yaml-prefix", envVal: "env-prefix", flagVal: "flag-prefix"},
			{key: "mqtt_ha_discovery_prefix", env: "MQTT_HA_DISCOVERY_PREFIX", def: const_ha_discovery_prefix, yamlVal: "yaml-ha-prefix", envVal: "env-ha-prefix", flagVal: "flag-ha-prefix"},
		}

		for _, tc := range cases {
			tc := tc
			t.Run(tc.key+" default", func(t *testing.T) {
				resetViper(t)
				require.NoError(t, bindFlags(scdCmd))
				assert.Equal(t, tc.def, viper.GetString(tc.key))
			})

			t.Run(tc.key+" yaml", func(t *testing.T) {
				resetViper(t)
				writeConfig(t, tc.key+": \""+tc.yamlVal+"\"\n")
				require.NoError(t, bindFlags(scdCmd))
				assert.Equal(t, tc.yamlVal, viper.GetString(tc.key))
			})

			t.Run(tc.key+" env", func(t *testing.T) {
				resetViper(t)
				writeConfig(t, tc.key+": \""+tc.yamlVal+"\"\n")
				t.Setenv(tc.env, tc.envVal)
				require.NoError(t, bindFlags(scdCmd))
				assert.Equal(t, tc.envVal, viper.GetString(tc.key))
			})

			t.Run(tc.key+" flag", func(t *testing.T) {
				resetViper(t)
				writeConfig(t, tc.key+": \""+tc.yamlVal+"\"\n")
				t.Setenv(tc.env, tc.envVal)
				setScheduleFlag(t, tc.key, tc.flagVal)
				require.NoError(t, bindFlags(scdCmd))
				assert.Equal(t, tc.flagVal, viper.GetString(tc.key))
			})
		}
	})

	t.Run("bool keys", func(t *testing.T) {
		cases := []struct {
			key     string
			env     string
			def     bool
			yamlVal bool
			envVal  bool
			flagVal bool
		}{
			{key: "mqtt_enabled", env: "MQTT_ENABLED", def: false, yamlVal: true, envVal: false, flagVal: true},
			{key: "mqtt_tls_insecure_skip", env: "MQTT_TLS_INSECURE_SKIP", def: false, yamlVal: true, envVal: false, flagVal: true},
			{key: "mqtt_ha_discovery", env: "MQTT_HA_DISCOVERY", def: true, yamlVal: false, envVal: true, flagVal: false},
		}

		for _, tc := range cases {
			tc := tc
			t.Run(tc.key+" default", func(t *testing.T) {
				resetViper(t)
				require.NoError(t, bindFlags(scdCmd))
				assert.Equal(t, tc.def, viper.GetBool(tc.key))
			})

			t.Run(tc.key+" yaml", func(t *testing.T) {
				resetViper(t)
				writeConfig(t, tc.key+": "+strconv.FormatBool(tc.yamlVal)+"\n")
				require.NoError(t, bindFlags(scdCmd))
				assert.Equal(t, tc.yamlVal, viper.GetBool(tc.key))
			})

			t.Run(tc.key+" env", func(t *testing.T) {
				resetViper(t)
				writeConfig(t, tc.key+": "+strconv.FormatBool(tc.yamlVal)+"\n")
				t.Setenv(tc.env, strconv.FormatBool(tc.envVal))
				require.NoError(t, bindFlags(scdCmd))
				assert.Equal(t, tc.envVal, viper.GetBool(tc.key))
			})

			t.Run(tc.key+" flag", func(t *testing.T) {
				resetViper(t)
				writeConfig(t, tc.key+": "+strconv.FormatBool(tc.yamlVal)+"\n")
				t.Setenv(tc.env, strconv.FormatBool(tc.envVal))
				setScheduleFlag(t, tc.key, strconv.FormatBool(tc.flagVal))
				require.NoError(t, bindFlags(scdCmd))
				assert.Equal(t, tc.flagVal, viper.GetBool(tc.key))
			})
		}
	})
}

// newOptimizeFlagCmd returns a probe command carrying only the shared
// ha_*/opt_* flags, so the test does not depend on wave-3 wiring into scdCmd.
func newOptimizeFlagCmd() *cobra.Command {
	c := &cobra.Command{Use: "probe", Run: func(cmd *cobra.Command, args []string) {}}
	registerOptimizeFlags(c)
	return c
}

// T-0126: opt_max_charge_rate_w honours flag > env > yaml > default, both in
// viper and in loadOptimizeConfig.
func TestBindFlags_T0126_OptimizeRatePrecedence(t *testing.T) {
	cases := []struct {
		name    string
		yaml    bool
		env     bool
		flag    bool
		want    float64
		wantCfg float64
	}{
		{name: "default", want: 4500, wantCfg: 4500},
		{name: "yaml beats default", yaml: true, want: 1000, wantCfg: 1000},
		{name: "env beats yaml", yaml: true, env: true, want: 2000, wantCfg: 2000},
		{name: "flag beats env", yaml: true, env: true, flag: true, want: 3000, wantCfg: 3000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetViper(t)
			if tc.yaml {
				writeConfig(t, "optimizer:\n  max_charge_rate_w: 1000\n")
			}
			if tc.env {
				t.Setenv("OPTIMIZER_MAX_CHARGE_RATE_W", "2000")
			}
			c := newOptimizeFlagCmd()
			if tc.flag {
				require.NoError(t, c.Flags().Set("opt_max_charge_rate_w", "3000"))
			}
			require.NoError(t, bindFlags(c))

			assert.Equal(t, tc.want, viper.GetFloat64("optimizer.max_charge_rate_w"))

			viper.Set("optimizer.ha_url", "http://homeassistant.local:8123")
			viper.Set("optimizer.ha_token", "test-ha-token")
			viper.Set("optimizer.price_entity", "sensor.price")
			viper.Set("optimizer.consumption_entity", "sensor.load")
			viper.Set("pw_consumption", 12000.0)
			cfg, _, err := optCfgLoad(func(string) string { return "" })
			require.NoError(t, err)
			assert.Equal(t, tc.wantCfg, cfg.MaxChargeW)
		})
	}
}

// T-0126 / UX §2.2: opt_purchase_surcharge from a YAML list, an env string
// and the string flag all normalize to the same [24]float64, with the
// documented precedence.
func TestBindFlags_T0126_SurchargeSources(t *testing.T) {
	yamlList := "optimizer:\n  purchase_surcharge: [" + strings.TrimSuffix(strings.Repeat("0.1, ", 24), ", ") + "]\n"
	envVal := strings.TrimSuffix(strings.Repeat("0.2,", 24), ",")
	flagVal := strings.TrimSuffix(strings.Repeat("0.3,", 24), ",")

	cases := []struct {
		name string
		yaml bool
		env  bool
		flag bool
		want float64
	}{
		{name: "default zeros", want: 0},
		{name: "yaml list", yaml: true, want: 0.1},
		{name: "env string beats yaml", yaml: true, env: true, want: 0.2},
		{name: "flag string beats env", yaml: true, env: true, flag: true, want: 0.3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetViper(t)
			if tc.yaml {
				writeConfig(t, yamlList)
			}
			if tc.env {
				t.Setenv("OPTIMIZER_PURCHASE_SURCHARGE", envVal)
			}
			c := newOptimizeFlagCmd()
			if tc.flag {
				require.NoError(t, c.Flags().Set("opt_purchase_surcharge", flagVal))
			}
			require.NoError(t, bindFlags(c))

			got, err := parseSurcharge(viper.Get("optimizer.purchase_surcharge"))
			require.NoError(t, err)
			for h := 0; h < 24; h++ {
				assert.InDelta(t, tc.want, got[h], 1e-12, "hour %d", h)
			}
		})
	}
}

// T-0126: opt_dry_run defaults to true and can be overridden from env/yaml.
func TestBindFlags_T0126_DryRunPrecedence(t *testing.T) {
	t.Run("default true", func(t *testing.T) {
		resetViper(t)
		require.NoError(t, bindFlags(newOptimizeFlagCmd()))
		assert.True(t, viper.GetBool("optimizer.dry_run"))
	})
	t.Run("yaml false", func(t *testing.T) {
		resetViper(t)
		writeConfig(t, "optimizer:\n  dry_run: false\n")
		require.NoError(t, bindFlags(newOptimizeFlagCmd()))
		assert.False(t, viper.GetBool("optimizer.dry_run"))
	})
	t.Run("env beats yaml", func(t *testing.T) {
		resetViper(t)
		writeConfig(t, "optimizer:\n  dry_run: false\n")
		t.Setenv("OPTIMIZER_DRY_RUN", "true")
		require.NoError(t, bindFlags(newOptimizeFlagCmd()))
		assert.True(t, viper.GetBool("optimizer.dry_run"))
	})
	t.Run("flag beats env", func(t *testing.T) {
		resetViper(t)
		t.Setenv("OPTIMIZER_DRY_RUN", "true")
		c := newOptimizeFlagCmd()
		require.NoError(t, c.Flags().Set("opt_dry_run", "false"))
		require.NoError(t, bindFlags(c))
		assert.False(t, viper.GetBool("optimizer.dry_run"))
	})
}

// The static tariff keys, nested in the static: map, honour flag > env >
// yaml, both in viper and in loadOptimizeConfig.
func TestBindFlags_StaticTariffPrecedence(t *testing.T) {
	prices := func(v string) string { return strings.TrimSuffix(strings.Repeat(v+",", 24), ",") }
	cases := []struct {
		name            string
		yaml, env, flag bool
		wantBuy         float64
		wantCurrency    string
	}{
		{name: "yaml", yaml: true, wantBuy: 0.1, wantCurrency: "AUD"},
		{name: "env beats yaml", yaml: true, env: true, wantBuy: 0.2, wantCurrency: "NZD"},
		{name: "flag beats env", yaml: true, env: true, flag: true, wantBuy: 0.3, wantCurrency: "EUR"},
		{name: "env only", env: true, wantBuy: 0.2, wantCurrency: "NZD"},
		{name: "flag only", flag: true, wantBuy: 0.3, wantCurrency: "EUR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetViper(t)
			if tc.yaml {
				writeConfig(t, "optimizer:\n  price_source: static\n  static:\n    buy_price: \""+prices("0.1")+"\"\n    sell_price: ["+prices("0.01")+"]\n    currency: AUD\n")
			}
			if tc.env {
				t.Setenv("OPTIMIZER_PRICE_SOURCE", "static")
				t.Setenv("OPTIMIZER_STATIC_BUY_PRICE", prices("0.2"))
				t.Setenv("OPTIMIZER_STATIC_SELL_PRICE", prices("0.02"))
				t.Setenv("OPTIMIZER_STATIC_CURRENCY", "NZD")
			}
			c := newOptimizeFlagCmd()
			if tc.flag {
				require.NoError(t, c.Flags().Set("opt_price_source", "static"))
				require.NoError(t, c.Flags().Set("opt_static_buy_price", prices("0.3")))
				require.NoError(t, c.Flags().Set("opt_static_sell_price", prices("0.03")))
				require.NoError(t, c.Flags().Set("opt_static_currency", "EUR"))
			}
			require.NoError(t, bindFlags(c))

			cfg, warnings := optLoadWith(t, func(string) string { return "" })
			assert.Empty(t, warnings)
			assert.Equal(t, optPriceSourceStatic, cfg.PriceSource)
			assert.Equal(t, tc.wantBuy, cfg.Tariff.Buy[7])
			assert.Equal(t, tc.wantBuy/10, cfg.Tariff.Sell[7])
			assert.Equal(t, tc.wantCurrency, cfg.Tariff.Currency)
		})
	}

	// The tariff keys were added after the flat layout: neither a flat config
	// key nor an OPT_* variable sets them.
	t.Run("no flat key or OPT_ alias", func(t *testing.T) {
		resetViper(t)
		writeConfig(t, "opt_price_source: static\nopt_static_buy_price: \""+prices("0.1")+"\"\n")
		t.Setenv("OPT_PRICE_SOURCE", "static")
		t.Setenv("OPT_STATIC_SELL_PRICE", prices("0.02"))
		require.NoError(t, bindFlags(newOptimizeFlagCmd()))
		cfg, warnings := optLoadWith(t, os.Getenv)
		assert.Empty(t, warnings)
		assert.Equal(t, optPriceSourceNordpool, cfg.PriceSource)
		assert.Equal(t, [24]float64{}, cfg.Tariff.Buy)
	})
}

// optLoadWith loads the optimize config with the required keys set and the
// given getenv.
func optLoadWith(t *testing.T, getenv func(string) string) (OptimizeConfig, []string) {
	t.Helper()
	viper.Set("optimizer.ha_url", "http://homeassistant.local:8123")
	viper.Set("optimizer.ha_token", "test-ha-token")
	viper.Set("optimizer.price_entity", "sensor.price")
	viper.Set("optimizer.consumption_entity", "sensor.load")
	viper.Set("pw_consumption", 12000.0)
	cfg, warnings, err := optCfgLoad(getenv)
	require.NoError(t, err)
	return cfg, warnings
}

// Compatibility: the flat opt_* keys of the dev builds still work for one
// release when the optimizer: key is not set, with a deprecation warning;
// optimizer: wins when both are present.
func TestOptimizerGroup_DeprecatedFlatYAMLKeys(t *testing.T) {
	t.Run("flat key used with warning", func(t *testing.T) {
		resetViper(t)
		writeConfig(t, "opt_max_charge_rate_w: 1000\nopt_dry_run: false\n")
		require.NoError(t, bindFlags(newOptimizeFlagCmd()))
		cfg, warnings := optLoadWith(t, func(string) string { return "" })
		assert.Equal(t, 1000.0, cfg.MaxChargeW)
		assert.False(t, cfg.DryRun)
		assert.Contains(t, warnings, "config key opt_max_charge_rate_w is deprecated; move it to optimizer.max_charge_rate_w:")
		assert.Contains(t, warnings, "config key opt_dry_run is deprecated; move it to optimizer.dry_run:")
	})
	t.Run("nested key wins", func(t *testing.T) {
		resetViper(t)
		writeConfig(t, "opt_max_charge_rate_w: 1000\noptimizer:\n  max_charge_rate_w: 2500\n")
		require.NoError(t, bindFlags(newOptimizeFlagCmd()))
		cfg, warnings := optLoadWith(t, func(string) string { return "" })
		assert.Equal(t, 2500.0, cfg.MaxChargeW)
		assert.Empty(t, warnings)
	})
	t.Run("flag beats flat key", func(t *testing.T) {
		resetViper(t)
		writeConfig(t, "opt_max_charge_rate_w: 1000\n")
		c := newOptimizeFlagCmd()
		require.NoError(t, c.Flags().Set("opt_max_charge_rate_w", "3000"))
		require.NoError(t, bindFlags(c))
		cfg, _ := optLoadWith(t, func(string) string { return "" })
		assert.Equal(t, 3000.0, cfg.MaxChargeW)
	})
}

// Compatibility: OPT_* env vars still work with a warning; OPTIMIZER_* wins;
// HA_URL/HA_TOKEN stay the documented names without a warning.
func TestOptimizerGroup_EnvNames(t *testing.T) {
	t.Run("deprecated OPT_ env", func(t *testing.T) {
		resetViper(t)
		t.Setenv("OPT_MAX_CHARGE_RATE_W", "1200")
		require.NoError(t, bindFlags(newOptimizeFlagCmd()))
		cfg, warnings := optLoadWith(t, os.Getenv)
		assert.Equal(t, 1200.0, cfg.MaxChargeW)
		assert.Contains(t, warnings, "environment variable OPT_MAX_CHARGE_RATE_W is deprecated; use OPTIMIZER_MAX_CHARGE_RATE_W")
	})
	t.Run("OPTIMIZER_ env wins", func(t *testing.T) {
		resetViper(t)
		t.Setenv("OPT_MAX_CHARGE_RATE_W", "1200")
		t.Setenv("OPTIMIZER_MAX_CHARGE_RATE_W", "1300")
		require.NoError(t, bindFlags(newOptimizeFlagCmd()))
		cfg, warnings := optLoadWith(t, os.Getenv)
		assert.Equal(t, 1300.0, cfg.MaxChargeW)
		assert.Empty(t, warnings)
	})
	t.Run("HA_TOKEN maps to optimizer.ha_token", func(t *testing.T) {
		resetViper(t)
		t.Setenv("HA_URL", "http://homeassistant.local:8123")
		t.Setenv("HA_TOKEN", "env-token")
		require.NoError(t, bindFlags(newOptimizeFlagCmd()))
		assert.Equal(t, "env-token", viper.GetString("optimizer.ha_token"))
		assert.Equal(t, "http://homeassistant.local:8123", viper.GetString("optimizer.ha_url"))
		viper.Set("optimizer.price_entity", "sensor.price")
		viper.Set("optimizer.consumption_entity", "sensor.load")
		viper.Set("pw_consumption", 12000.0)
		cfg, warnings, err := optCfgLoad(os.Getenv)
		require.NoError(t, err)
		assert.Equal(t, "env-token", cfg.HAToken)
		assert.Empty(t, warnings)
	})
}

// The flat flags are bound to the nested keys.
func TestOptimizerGroup_FlagsBindNestedKeys(t *testing.T) {
	c := newOptimizeFlagCmd()
	for _, spec := range optKeySpecs {
		f := c.Flags().Lookup(spec.flag)
		require.NotNil(t, f, spec.flag)
		assert.Equal(t, []string{spec.key}, f.Annotations[flagAnnotationViperKey], spec.flag)
	}
}

// T-0322 (AC-11): flag > env > yaml > default for the four pv_* keys on
// schedule, estimate and optimize; estimate also takes --ha_url/--ha_token.
func TestPrecedence_PVSource_T0322(t *testing.T) {
	keys := []struct {
		key, env, def, yaml, envVal, flag string
	}{
		{keyPVSource, "PV_SOURCE", defPVSource, "ha_solcast", "solcast_api", "ha_solcast"},
		{keyPVEntityToday, "PV_ENTITY_TODAY", defPVEntityToday, "sensor.yaml_today", "sensor.env_today", "sensor.flag_today"},
		{keyPVEntityTomorrow, "PV_ENTITY_TOMORROW", defPVEntityTomorrow, "sensor.yaml_tomorrow", "sensor.env_tomorrow", "sensor.flag_tomorrow"},
		{keyPVEntityLastPolled, "PV_ENTITY_LAST_POLLED", defPVEntityLastPolled, "sensor.yaml_polled", "sensor.env_polled", ""},
	}
	layers := []struct {
		name            string
		yaml, env, flag bool
		pick            func(def, yaml, env, flag string) string
	}{
		{"default", false, false, false, func(d, _, _, _ string) string { return d }},
		{"yaml beats default", true, false, false, func(_, y, _, _ string) string { return y }},
		{"env beats yaml", true, true, false, func(_, _, e, _ string) string { return e }},
		{"flag beats env", true, true, true, func(_, _, _, f string) string { return f }},
	}
	for _, c := range []*cobra.Command{scdCmd, estCmd, optCmd} {
		for _, l := range layers {
			t.Run(c.Name()+"/"+l.name, func(t *testing.T) {
				resetViper(t)
				t.Cleanup(func() { pvPrecedenceResetFlags(c) })
				var yaml strings.Builder
				for _, k := range keys {
					if l.yaml {
						yaml.WriteString(k.key + ": " + k.yaml + "\n")
					}
					if l.env {
						t.Setenv(k.env, k.envVal)
					}
					if l.flag {
						require.NoError(t, c.Flags().Set(k.key, k.flag))
					}
				}
				if l.yaml {
					writeConfig(t, yaml.String())
				}
				require.NoError(t, bindFlags(c))
				for _, k := range keys {
					assert.Equal(t, l.pick(k.def, k.yaml, k.envVal, k.flag), viper.GetString(k.key), k.key)
				}
			})
		}
	}

	t.Run("estimate takes ha_url/ha_token but no opt_* flags", func(t *testing.T) {
		haURL, haToken := estCmd.Flags().Lookup("ha_url"), estCmd.Flags().Lookup("ha_token")
		require.NotNil(t, haURL)
		require.NotNil(t, haToken)
		assert.Nil(t, estCmd.Flags().Lookup("opt_price_entity"))
		assert.Equal(t, helpHAURL, haURL.Usage)
		assert.Equal(t, helpHAToken, haToken.Usage)
		assert.Equal(t, []string{keyHAURL}, haURL.Annotations[flagAnnotationViperKey], "bound to the nested key")
		assert.Equal(t, []string{keyHAToken}, haToken.Annotations[flagAnnotationViperKey], "bound to the nested key")
	})
}

// pvPrecedenceResetFlags restores the pv_* flags of a shared command.
func pvPrecedenceResetFlags(c *cobra.Command) {
	for _, k := range []string{keyPVSource, keyPVEntityToday, keyPVEntityTomorrow, keyPVEntityLastPolled} {
		f := c.Flags().Lookup(k)
		_ = f.Value.Set(f.DefValue)
		f.Changed = false
	}
}

// An explicitly empty PV_ENTITY_* variable beats config.yaml and the default:
// it disables the last-poll check and fails the required keys.
func TestPrecedence_PVEntityEmptyEnv(t *testing.T) {
	for _, c := range []*cobra.Command{scdCmd, estCmd, optCmd} {
		t.Run(c.Name()+"/empty env beats yaml and default", func(t *testing.T) {
			resetViper(t)
			t.Cleanup(func() { pvPrecedenceResetFlags(c) })
			writeConfig(t, "pv_source: ha_solcast\npv_entity_today: sensor.yaml_today\npv_entity_last_polled: sensor.yaml_polled\n")
			t.Setenv("PV_ENTITY_TODAY", "")
			t.Setenv("PV_ENTITY_TOMORROW", "")
			t.Setenv("PV_ENTITY_LAST_POLLED", "")
			require.NoError(t, bindFlags(c))

			cfg, problems, _ := loadPVSourceConfig(optCfgNoEnv, false)
			assert.Empty(t, cfg.Entities.LastPolled)
			require.Len(t, problems, 2)
			assert.Contains(t, problems[0], "pv_entity_today: required")
			assert.Contains(t, problems[1], "pv_entity_tomorrow: required")
		})
		t.Run(c.Name()+"/flag beats empty env", func(t *testing.T) {
			resetViper(t)
			t.Cleanup(func() { pvPrecedenceResetFlags(c) })
			t.Setenv("PV_ENTITY_LAST_POLLED", "")
			require.NoError(t, c.Flags().Set(keyPVEntityLastPolled, "sensor.flag_polled"))
			require.NoError(t, bindFlags(c))
			assert.Equal(t, "sensor.flag_polled", viper.GetString(keyPVEntityLastPolled))
		})
	}
}
