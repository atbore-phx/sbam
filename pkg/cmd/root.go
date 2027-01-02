package cmd

import (
	"errors"
	"fmt"
	"os"
	u "sbam/src/utils"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

var fronius_ip string
var appVersion = "dev"

// flagAnnotationNoViper marks a command-local flag that bindFlags skips
// (e.g. `sbam optimize --dry-run`).
const flagAnnotationNoViper = "sbam_no_viper"

// flagAnnotationEmptyEnv marks a flag whose environment variable counts even
// when it is set to an empty value.
const flagAnnotationEmptyEnv = "sbam_empty_env"

var rootCmd = &cobra.Command{
	Use:   "sbam",
	Short: "sbam",
	Long: `sbam - Smart Battery Advanced Manager.
	Charge Fronius© battery using weather forecast.
	Initiate parameters from command line, env variables or config.yaml file.`,
}

func Execute() error {
	u.Log.Debug("Debug Logs activated: true")
	err := rootCmd.Execute()
	if err != nil {
		var ec interface{ ExitCode() int }
		if errors.As(err, &ec) {
			os.Exit(ec.ExitCode())
		}
		os.Exit(1)
	}
	if _, err := os.Stat("config.yaml"); os.IsNotExist(err) {
		if len(os.Args) == 1 {
			// No command or arguments were provided, execute help command
			rootCmd.Help()
			os.Exit(0)
		}
	}
	return nil
}

func init() {
	viper.AutomaticEnv()
	// Nested keys map to env vars with "_" (optimizer.price_entity →
	// OPTIMIZER_PRICE_ENTITY). Flat keys have no dot and are unaffected.
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	bindOptimizeEnv()

	viper.SetConfigName("config")
	viper.SetConfigType("yaml")
	viper.AddConfigPath(".")

	err := viper.ReadInConfig()
	if err != nil {
		// If the config file is not present, log at debug level and continue.
		if errors.As(err, &viper.ConfigFileNotFoundError{}) {
			u.Log.Debug("Config file not found; proceeding without config.yaml")
		} else {
			u.HandleErrorPanic(err, "Error reading config file")
		}
	}

	// Register all subcommands. Per-file init() blocks were consolidated
	// here on purpose so the package has exactly one init() function and
	// the registration order is explicit (see issue #68).
	registerCfgCmd()
	registerEstCmd()
	registerScdCmd()
	registerOptCmd()
}

func SetVersionInfo(version, commit, date string) error {
	if len(version) > 0 {
		appVersion = version
	}
	rootCmd.Version = fmt.Sprintf("%s (Built on %s from Git SHA %s)", version, date, commit)
	return nil
}

// bindFlags binds every defined flag of cmd to viper using the flag's name as
// the viper key. It is intended to be called from each subcommand's
// PersistentPreRunE so the currently executing subcommand owns the binding.
// This restores Viper's documented precedence (flag > env > config > default)
// for keys shared across multiple subcommands. Flags annotated with
// flagAnnotationNoViper are command-local and are not bound.
func bindFlags(cmd *cobra.Command) error {
	var firstErr error
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		if firstErr != nil {
			return
		}
		if _, local := f.Annotations[flagAnnotationNoViper]; local {
			return
		}
		key := f.Name
		if ann, ok := f.Annotations[flagAnnotationViperKey]; ok && len(ann) == 1 {
			key = ann[0] // e.g. --opt_price_entity → optimizer.price_entity
		}
		if _, ok := f.Annotations[flagAnnotationEmptyEnv]; ok && !f.Changed && envSetEmpty(key) {
			if err := viper.BindFlagValue(key, emptyFlagValue(key)); err != nil {
				firstErr = err
			}
			return
		}
		if err := viper.BindPFlag(key, f); err != nil {
			firstErr = err
		}
	})
	return firstErr
}

// envSetEmpty reports whether key's environment variable is set to an empty
// (or blank) value.
func envSetEmpty(key string) bool {
	v, ok := os.LookupEnv(strings.ToUpper(key))
	return ok && strings.TrimSpace(v) == ""
}

// emptyFlagValue binds a key to an empty value with the precedence of a set
// flag. viper's AutomaticEnv ignores empty environment variables, so without
// it `PV_ENTITY_LAST_POLLED=` would fall through to config.yaml or the flag
// default.
type emptyFlagValue string

func (v emptyFlagValue) HasChanged() bool  { return true }
func (v emptyFlagValue) Name() string      { return string(v) }
func (emptyFlagValue) ValueString() string { return "" }
func (emptyFlagValue) ValueType() string   { return "string" }
