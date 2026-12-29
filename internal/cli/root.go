// Package cli provides the command-line interface for cfgctl.
package cli

import (
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/jmreicha/cfgctl/internal/core"
	"github.com/jmreicha/cfgctl/internal/providers/aws"
	"github.com/jmreicha/cfgctl/internal/providers/granted"
	"github.com/jmreicha/cfgctl/internal/providers/kubernetes"
	"github.com/jmreicha/cfgctl/internal/providers/ssh"
	"github.com/jmreicha/cfgctl/internal/providers/steampipe"
)

var (
	// Global flags.
	cfgFile  string
	dryRun   bool
	noBackup bool
	debug    bool
	verbose  bool

	// Kubernetes generate flags.
	kubeMerge     bool
	kubeMergeOnly bool
	eksRegions    string
	eksRoles      string

	// SSH generate flag (moved off root).
	sshConfigPath string

	// AWS generate flags.
	awsCredentialProcess bool
	awsCredentials       bool
	awsDemo              bool
	awsPrefix            string
	awsPrune             bool
	awsRoleFilters       string
	awsSSOStartURL       string
	awsSSORegion         string
	awsTemplate          string

	// Steampipe generate flags.
	steampipeIgnoreErrors bool
	steampipeRegions      string

	// Shared components.
	registry      *core.Registry
	backupManager *core.BackupManager
	config        *core.Config
	engine        *core.Engine
	logger        *slog.Logger
)

// NewRootCmd creates the root command for cfgctl.
func NewRootCmd(version string) *cobra.Command {
	rootCmd := &cobra.Command{
		Use:   "cfgctl",
		Short: "A tool for creating and managing configurations",

		Version:      version,
		SilenceUsage: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			viper.SetEnvPrefix("CFGCTL")
			viper.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
			viper.AutomaticEnv()

			if err := bindFlags(cmd.Root().PersistentFlags(), "config", "dry-run", "debug", "verbose", "no-backup"); err != nil {
				return err
			}

			// Apply env var overrides where the flag was not explicitly set.
			if !cmd.Root().PersistentFlags().Changed("config") {
				cfgFile = viper.GetString("config")
			}
			if err := applyEnvBools(cmd.Root().PersistentFlags(), map[string]*bool{
				"dry-run": &dryRun, "debug": &debug, "verbose": &verbose, "no-backup": &noBackup,
			}); err != nil {
				return err
			}

			return initializeComponents()
		},
	}

	helpTemplate := strings.ReplaceAll(rootCmd.HelpTemplate(), "Available Commands:", "Commands:")
	usageTemplate := strings.ReplaceAll(rootCmd.UsageTemplate(), "Available Commands:", "Commands:")
	rootCmd.SetHelpTemplate(helpTemplate)
	rootCmd.SetUsageTemplate(usageTemplate)

	// Global flags — ssh-config-path is on generate, not here.
	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file (default: search in standard locations)")
	rootCmd.PersistentFlags().BoolVar(&dryRun, "dry-run", false, "simulate actions without making changes")
	rootCmd.PersistentFlags().BoolVar(&debug, "debug", false, "enable debug logging")
	rootCmd.PersistentFlags().BoolVarP(&verbose, "verbose", "v", false, "verbose provider output")
	rootCmd.PersistentFlags().BoolVar(&noBackup, "no-backup", false, "skip backup creation before generation")

	// Add subcommands
	rootCmd.AddCommand(newCheckCmd())
	rootCmd.AddCommand(newCleanCmd())
	rootCmd.AddCommand(newGenerateCmd())
	rootCmd.AddCommand(newKubeCmd())
	rootCmd.AddCommand(newListCmd())
	rootCmd.AddCommand(newValidateCmd())

	return rootCmd
}

// bindFlags lets env vars set the named flags. It skips a flag the command doesn't have.
func bindFlags(flags *pflag.FlagSet, names ...string) error {
	for _, name := range names {
		flag := flags.Lookup(name)
		if flag == nil {
			continue
		}
		if err := viper.BindPFlag(name, flag); err != nil {
			return fmt.Errorf("bind --%s: %w", name, err)
		}
	}
	return nil
}

// applyEnvBools sets each option from its env var, unless its flag was set. It rejects a value that
// isn't a bool, because reading CFGCTL_DRY_RUN=yes as false would do a real run.
func applyEnvBools(flags *pflag.FlagSet, options map[string]*bool) error {
	for name, option := range options {
		if flags.Changed(name) {
			continue
		}
		value := viper.GetString(name)
		if value == "" {
			value = "false"
		}
		parsed, err := strconv.ParseBool(value)
		if err != nil {
			env := "CFGCTL_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
			return fmt.Errorf("%s is %q, want true or false", env, value)
		}
		*option = parsed
	}
	return nil
}

// initializeComponents sets up the core components needed by all commands.
func initializeComponents() error {
	var err error
	config, err = core.LoadConfig(cfgFile)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}
	if config == nil {
		config = core.NewConfig()
	}
	resolveOption("verbose", &verbose, &config.Verbose)
	resolveOption("dry-run", &dryRun, &config.DryRun)
	resolveOption("no-backup", &noBackup, &config.NoBackup)

	logLevel := slog.LevelError
	if verbose {
		logLevel = slog.LevelInfo
	}
	if debug {
		logLevel = slog.LevelDebug
	}
	logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: logLevel,
	}))

	registry = core.NewRegistry()
	backupManager = core.NewBackupManager("")
	engine = core.NewEngine(registry, backupManager, config, logger)

	return registerProviders()
}

// resolveOption makes the CLI option and the config file agree. A flag or env var wins over the file.
func resolveOption(name string, option, fromFile *bool) {
	// IsSet is false for a flag that only has its default.
	if !*option && !viper.IsSet(name) {
		*option = *fromFile
	}
	*fromFile = *option
}

// registerProviders registers every provider with its config, after the CLI flags are applied to it.
func registerProviders() error {
	sshConfig, _, err := providerConfig(ssh.ProviderName, ssh.DefaultConfig)
	if err != nil {
		return err
	}
	if sshConfigPath != "" {
		sshConfig.ConfigPath = sshConfigPath
	}

	grantedConfig, _, err := providerConfig(granted.ProviderName, granted.DefaultConfig)
	if err != nil {
		return err
	}

	awsConfig, err := storedProviderConfig(aws.ProviderName, aws.DefaultConfig)
	if err != nil {
		return err
	}
	applyAWSCLIOverrides(awsConfig)

	kubernetesConfig, err := storedProviderConfig(kubernetes.ProviderName, kubernetes.DefaultConfig)
	if err != nil {
		return err
	}
	applyKubernetesCLIOverrides(kubernetesConfig)

	steampipeConfig, err := storedProviderConfig(steampipe.ProviderName, steampipe.DefaultConfig)
	if err != nil {
		return err
	}
	applySteampipeCLIOverrides(steampipeConfig)

	for _, provider := range []core.Provider{
		ssh.NewProvider(sshConfig),
		granted.NewProvider(grantedConfig),
		aws.NewProvider(awsConfig),
		kubernetes.NewProvider(kubernetesConfig, kubernetes.WithLogger(logger)),
		steampipe.NewProvider(steampipeConfig),
	} {
		if err := registry.Register(provider); err != nil {
			return fmt.Errorf("failed to register %s provider: %w", provider.Name(), err)
		}
	}
	return nil
}

// providerConfig returns a provider's config from the config file, or its defaults and false when it has none.
func providerConfig[T core.ProviderConfig](name string, defaults func() T) (cfg T, found bool, err error) {
	raw := config.GetProviderConfig(name)
	if raw == nil {
		return defaults(), false, nil
	}
	cfg, ok := raw.(T)
	if !ok {
		return cfg, false, fmt.Errorf("%s provider config has unexpected type %T", name, raw)
	}
	return cfg, true, nil
}

// storedProviderConfig also saves the defaults, so the engine sees the CLI flags applied to them.
func storedProviderConfig[T core.ProviderConfig](name string, defaults func() T) (T, error) {
	cfg, found, err := providerConfig(name, defaults)
	if err == nil && !found {
		config.SetProviderConfig(name, cfg)
	}
	return cfg, err
}

func applyKubernetesCLIOverrides(cfg *kubernetes.Config) {
	if cfg == nil {
		return
	}

	if regions := parseCSVFlag(eksRegions); len(regions) > 0 {
		cfg.AWS.Regions = regions
	}

	if roles := parseCSVFlag(eksRoles); len(roles) > 0 {
		cfg.AWS.Roles = roles
	}

	if kubeMergeOnly {
		cfg.MergeOnly = true
		cfg.MergeEnabled = true
	} else if kubeMerge {
		cfg.MergeEnabled = true
	}
}

func applyAWSCLIOverrides(cfg *aws.Config) {
	if cfg == nil {
		return
	}

	if awsCredentialProcess {
		cfg.UseCredentialProcess = true
	}

	if awsCredentials {
		cfg.GenerateCredentials = true
	}

	if awsDemo {
		cfg.Demo = true
	}

	if strings.TrimSpace(awsPrefix) != "" {
		cfg.ProfilePrefix = strings.TrimSpace(awsPrefix)
	}

	if awsPrune {
		cfg.Prune = true
	}

	if strings.TrimSpace(awsTemplate) != "" {
		cfg.ProfileTemplate = strings.TrimSpace(awsTemplate)
	}

	if roles := parseCSVFlag(awsRoleFilters); len(roles) > 0 {
		cfg.Roles = roles
	}

	if strings.TrimSpace(awsSSOStartURL) != "" {
		cfg.SSO.StartURL = strings.TrimSpace(awsSSOStartURL)
	}

	if strings.TrimSpace(awsSSORegion) != "" {
		cfg.SSO.Region = strings.TrimSpace(awsSSORegion)
	}
}

func applySteampipeCLIOverrides(cfg *steampipe.Config) {
	if cfg == nil {
		return
	}

	if steampipeIgnoreErrors && len(cfg.IgnoreErrorCodes) == 0 {
		cfg.IgnoreErrorCodes = steampipe.DefaultIgnoreErrorCodes
	}

	if regions := parseCSVFlag(steampipeRegions); len(regions) > 0 {
		cfg.Regions = regions
	}
}

func parseCSVFlag(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}

	set := make(map[string]struct{})
	for _, part := range strings.Split(value, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		set[trimmed] = struct{}{}
	}

	if len(set) == 0 {
		return nil
	}

	values := make([]string, 0, len(set))
	for item := range set {
		values = append(values, item)
	}
	sort.Strings(values)
	return values
}
