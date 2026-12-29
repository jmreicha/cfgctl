package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"time"
)

// Prompter asks the user a yes/no question. Returns true for yes.
type Prompter interface {
	Confirm(msg string) bool
}

// Engine coordinates provider lifecycle: validation, backup, generation, error handling, and rollback.
type Engine struct {
	registry      *Registry
	backupManager *BackupManager
	config        *Config
	logger        *slog.Logger
	status        StatusUpdater
	prompter      Prompter
}

// NewEngine creates a new engine with the provided components.
func NewEngine(registry *Registry, backupManager *BackupManager, config *Config, logger *slog.Logger) *Engine {
	if logger == nil {
		logger = slog.Default()
	}

	return &Engine{
		registry:      registry,
		backupManager: backupManager,
		config:        config,
		logger:        logger,
		status:        NoopStatus{},
	}
}

// SetStatus sets the status updater for user-facing progress messages.
func (e *Engine) SetStatus(s StatusUpdater) {
	if s != nil {
		e.status = s
	}
}

// SetPrompter sets the prompter for interactive confirmations.
func (e *Engine) SetPrompter(p Prompter) {
	if p != nil {
		e.prompter = p
	}
}

// ExecuteOptions contains options for executing generation.
type ExecuteOptions struct {
	// Providers lists the specific providers to run.
	// If empty, all registered providers will be executed.
	Providers []string

	// DryRun simulates generation without making changes.
	DryRun bool

	// Force overwrites existing configurations.
	Force bool

	// Replace discards manually-added content in existing configs and writes
	// only cfgctl-managed entries.
	Replace bool

	// NoBackup skips backup creation before generation.
	NoBackup bool

	// Verbose enables detailed logging.
	Verbose bool
}

// Execute runs the generation process for the specified providers.
// Returns a map of provider names to their results, or an error if the process fails.
func (e *Engine) Execute(ctx context.Context, opts *ExecuteOptions) (map[string]*Result, error) {
	if opts == nil {
		opts = &ExecuteOptions{}
	}

	// Determine which providers to run
	providers, err := e.resolveProviders(opts.Providers)
	if err != nil {
		return nil, err
	}

	if len(providers) == 0 {
		return nil, errors.New("no providers to execute")
	}

	e.logger.Info("starting generation", "provider_count", len(providers))

	results := make(map[string]*Result)

	// Execute each provider
	total := len(providers)
	for i, provider := range providers {
		providerName := provider.Name()
		e.logger.Info("processing provider", "provider", providerName)

		if skipped := e.skipProvider(providerName); skipped != nil {
			results[providerName] = skipped
			continue
		}

		e.status.UpdateStatus(fmt.Sprintf("[%d/%d] Generating %s configuration...", i+1, total, providerName))

		result, err := e.runProvider(ctx, provider, opts)
		if err != nil {
			return results, err
		}
		results[providerName] = result

		e.logger.Info("provider completed", "provider", providerName, "files_created", len(result.FilesCreated))
	}

	e.logger.Info("generation complete", "provider_count", len(results))
	return results, nil
}

// skipProvider returns the result for a provider that is disabled, or that misses tools the user
// won't continue without. It returns nil for a provider that should run.
func (e *Engine) skipProvider(name string) *Result {
	if !e.providerEnabled(name) {
		return &Result{
			Provider: name,
			Warnings: []string{name + " provider is disabled"},
		}
	}

	missingTools := e.providerMissingTools(name)
	if len(missingTools) == 0 {
		return nil
	}
	tools := strings.Join(missingTools, ", ")
	msg := fmt.Sprintf("%s provider is missing tools: %s. Continue anyway?", name, tools)
	if e.prompter != nil && e.prompter.Confirm(msg) {
		return nil
	}
	return &Result{
		Provider: name,
		Warnings: []string{fmt.Sprintf("%s provider skipped: missing tools %s", name, tools)},
	}
}

// runProvider validates, backs up, and generates one provider, and restores the backup when generation fails.
func (e *Engine) runProvider(ctx context.Context, provider Provider, opts *ExecuteOptions) (*Result, error) {
	name := provider.Name()

	if err := e.validateProvider(ctx, provider); err != nil {
		return nil, fmt.Errorf("validation failed for provider %q: %w", name, err)
	}

	backupPath, err := e.backupIfNeeded(ctx, provider, opts)
	if err != nil {
		return nil, err
	}

	result, err := e.generateProvider(ctx, provider, opts)
	if err != nil {
		e.logger.Error("generation failed", "provider", name, "error", err)
		e.rollback(ctx, provider, backupPath)
		return nil, fmt.Errorf("generation failed for provider %q: %w", name, friendlyError(err))
	}

	result.BackupPath = backupPath
	result.DryRun = opts.DryRun
	return result, nil
}

// backupIfNeeded returns the backup's path, or "" when there is none. A failed backup only logs a warning.
func (e *Engine) backupIfNeeded(ctx context.Context, provider Provider, opts *ExecuteOptions) (string, error) {
	if opts.NoBackup || opts.DryRun {
		return "", nil
	}

	name := provider.Name()
	if decider, ok := provider.(BackupDecider); ok {
		needed, err := decider.NeedsBackup(&GenerateOptions{
			DryRun:  opts.DryRun,
			Force:   opts.Force,
			Replace: opts.Replace,
			Verbose: opts.Verbose,
			Config:  e.config.GetProviderConfig(name),
		})
		if err != nil {
			return "", fmt.Errorf("backup check failed for provider %q: %w", name, err)
		}
		if !needed {
			return "", nil
		}
	}

	backupPath, err := e.backupProvider(ctx, provider)
	if err != nil {
		e.logger.Warn("backup failed", "provider", name, "error", err)
		return "", nil
	}
	if backupPath != "" {
		e.logger.Info("backup created", "provider", name, "path", backupPath)
	}
	return backupPath, nil
}

func (e *Engine) rollback(ctx context.Context, provider Provider, backupPath string) {
	if backupPath == "" {
		return
	}
	name := provider.Name()
	e.logger.Info("attempting rollback", "provider", name)
	if err := provider.Restore(ctx, backupPath); err != nil {
		e.logger.Error("rollback failed", "provider", name, "error", err)
		return
	}
	// Only errors print by default, and the user needs to know the file was put back.
	e.logger.Error("config is back to its backup; if it had changed, that version is next to the backup, ending in .failed.bak",
		"provider", name, "backup", backupPath)
}

// ValidateAll validates all providers without generating anything.
func (e *Engine) ValidateAll(ctx context.Context) error {
	providers := e.registry.GetAll()

	for _, provider := range providers {
		if err := e.validateProvider(ctx, provider); err != nil {
			return fmt.Errorf("validation failed for provider %q: %w", provider.Name(), err)
		}
	}

	return nil
}

// CleanProvider removes all configuration files for a specific provider.
func (e *Engine) CleanProvider(ctx context.Context, providerName string) error {
	provider, err := e.registry.Get(providerName)
	if err != nil {
		return err
	}

	e.logger.Info("cleaning provider", "provider", providerName)

	if err := provider.Clean(ctx); err != nil {
		return fmt.Errorf("clean failed for provider %q: %w", providerName, err)
	}

	e.logger.Info("clean complete", "provider", providerName)
	return nil
}

// resolveProviders determines which providers to execute based on the input list.
func (e *Engine) resolveProviders(providerNames []string) ([]Provider, error) {
	uniqueNames := deduplicateStrings(providerNames)

	if len(uniqueNames) == 0 {
		// Return all registered providers
		allProviders := e.registry.GetAll()
		return reorderProvidersForDependencies(allProviders), nil
	}

	providers := make([]Provider, 0, len(uniqueNames))
	for _, name := range uniqueNames {
		provider, err := e.registry.Get(name)
		if err != nil {
			return nil, err
		}
		providers = append(providers, provider)
	}

	return reorderProvidersForDependencies(providers), nil
}

func deduplicateStrings(ss []string) []string {
	seen := make(map[string]bool)
	result := make([]string, 0, len(ss))
	for _, s := range ss {
		if !seen[s] {
			seen[s] = true
			result = append(result, s)
		}
	}
	return result
}

// reorderProvidersForDependencies ensures AWS provider runs first when present.
// Other providers (kubernetes, steampipe, etc.) depend on AWS config being generated.
func reorderProvidersForDependencies(providers []Provider) []Provider {
	if len(providers) <= 1 {
		return providers
	}

	var awsProvider Provider
	remaining := make([]Provider, 0, len(providers))

	for _, p := range providers {
		if p.Name() == "aws" {
			awsProvider = p
		} else {
			remaining = append(remaining, p)
		}
	}

	if awsProvider == nil {
		return providers
	}

	result := make([]Provider, 0, len(providers))
	result = append(result, awsProvider)
	result = append(result, remaining...)
	return result
}

// validateProvider runs validation for a single provider.
func (e *Engine) validateProvider(ctx context.Context, provider Provider) error {
	e.logger.Debug("validating provider", "provider", provider.Name())

	if err := provider.Validate(ctx); err != nil {
		return err
	}

	e.logger.Debug("validation passed", "provider", provider.Name())
	return nil
}

// backupProvider creates a backup for a provider.
// Returns empty string and nil error if no backup is needed.
func (e *Engine) backupProvider(ctx context.Context, provider Provider) (string, error) {
	e.logger.Debug("creating backup", "provider", provider.Name())

	backupPath, err := provider.Backup(ctx)
	if err != nil {
		return "", err
	}

	return backupPath, nil
}

// generateProvider runs generation for a single provider.
func (e *Engine) generateProvider(ctx context.Context, provider Provider, opts *ExecuteOptions) (*Result, error) {
	e.logger.Debug("generating configuration", "provider", provider.Name())

	// Get provider-specific configuration
	providerCfg := e.config.GetProviderConfig(provider.Name())

	genOpts := &GenerateOptions{
		DryRun:   opts.DryRun,
		Force:    opts.Force,
		Replace:  opts.Replace,
		NoBackup: opts.NoBackup,
		Verbose:  opts.Verbose,
		Config:   providerCfg,
		Status:   e.status,
	}

	result, err := provider.Generate(ctx, genOpts)
	if err != nil {
		return nil, err
	}

	result.Provider = provider.Name()
	return result, nil
}

func (e *Engine) providerMissingTools(providerName string) []string {
	switch providerName {
	case "aws":
		return MissingExecutables("aws")
	case "granted":
		return MissingExecutables("granted")
	case "kubernetes":
		return MissingExecutables("kubectl")
	case "ssh":
		return MissingExecutables("ssh")
	case "steampipe":
		return MissingExecutables("steampipe")
	default:
		return nil
	}
}

func (e *Engine) providerEnabled(providerName string) bool {
	providerCfg := e.config.GetProviderConfig(providerName)
	if providerCfg == nil {
		return true
	}

	if enabledCfg, ok := providerCfg.(EnabledProviderConfig); ok {
		return enabledCfg.IsEnabled()
	}

	return true
}

// CheckOptions configures a Check run.
type CheckOptions struct {
	Providers []string
	Timeout   time.Duration
}

// ProviderCheckResults aggregates check results for one provider.
type ProviderCheckResults struct {
	Provider string
	Results  []CheckResult
	Err      error
}

// Check runs live connectivity checks for all providers that implement Checker.
// Providers run concurrently; results are sorted by provider name.
func (e *Engine) Check(ctx context.Context, opts *CheckOptions) []ProviderCheckResults {
	if opts == nil {
		opts = &CheckOptions{}
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 10 * time.Second
	}

	providers, err := e.resolveProviders(opts.Providers)
	if err != nil {
		return []ProviderCheckResults{{Err: err}}
	}

	type entry struct {
		name    string
		checker Checker
	}

	var entries []entry
	for _, p := range providers {
		if c, ok := p.(Checker); ok {
			entries = append(entries, entry{p.Name(), c})
		}
	}

	out := make([]ProviderCheckResults, len(entries))
	var wg sync.WaitGroup

	for i, ent := range entries {
		wg.Add(1)
		go func(idx int, name string, c Checker) {
			defer wg.Done()
			checkCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
			defer cancel()

			// Disabled providers are skipped silently (nil Results), consistent
			// with each provider's own Check() return for Enabled=false.
			if !e.providerEnabled(name) {
				out[idx] = ProviderCheckResults{Provider: name, Results: nil}
				return
			}

			if missing := e.providerMissingTools(name); len(missing) > 0 {
				out[idx] = ProviderCheckResults{
					Provider: name,
					Results: []CheckResult{{
						Target: name,
						Status: CheckStatusWarn,
						Note:   "tools not installed: " + strings.Join(missing, ", "),
					}},
				}
				return
			}

			results, checkErr := c.Check(checkCtx)
			out[idx] = ProviderCheckResults{Provider: name, Results: results, Err: checkErr}
		}(i, ent.name, ent.checker)
	}

	wg.Wait()

	sort.Slice(out, func(i, j int) bool {
		return out[i].Provider < out[j].Provider
	})

	return out
}

// friendlyError wraps known infrastructure errors with short, actionable messages.
// The original error is preserved in the chain for --debug output.
func friendlyError(err error) error {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return fmt.Errorf("DNS lookup failed for %q (check your network/VPN connection): %w", dnsErr.Name, err)
	}

	var netOpErr *net.OpError
	if errors.As(err, &netOpErr) {
		return fmt.Errorf("network error (check your network/VPN connection): %w", err)
	}

	return err
}
