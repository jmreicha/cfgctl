package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ManagedConfig extends ProviderConfig with the lifecycle metadata that
// BaseProvider needs to implement the boilerplate Provider methods.
type ManagedConfig interface {
	ProviderConfig        // Validate() error
	EnabledProviderConfig // IsEnabled() bool
	// GetConfigPath returns the path of the primary config file managed by
	// this provider. Used by Backup, NeedsBackup, and Clean.
	GetConfigPath() string
}

// BaseProvider supplies default implementations for the boilerplate Provider
// methods (Validate, Backup, Restore, NeedsBackup, Clean). Embed it in a
// concrete provider struct and implement Name() and Generate().
type BaseProvider struct {
	name   string
	config ManagedConfig
}

// ConfigPather is an optional interface providers can satisfy to expose their
// primary config file path. BaseProvider implements it automatically.
type ConfigPather interface {
	ConfigPath() string
}

// NewBaseProvider creates a BaseProvider for the given provider name and config.
func NewBaseProvider(name string, cfg ManagedConfig) *BaseProvider {
	return &BaseProvider{name: name, config: cfg}
}

// ConfigPath returns the primary config file path for this provider.
func (b *BaseProvider) ConfigPath() string {
	if b == nil || b.config == nil {
		return ""
	}
	return b.config.GetConfigPath()
}

// Validate checks nil config, skips disabled providers, then delegates to
// config.Validate().
func (b *BaseProvider) Validate(_ context.Context) error {
	if b == nil || b.config == nil {
		return errors.New("provider config is nil")
	}
	if !b.config.IsEnabled() {
		return nil
	}
	return b.config.Validate()
}

// Backup creates a timestamped backup of the config file. Returns an empty
// path if no file exists yet.
func (b *BaseProvider) Backup(_ context.Context) (string, error) {
	if b == nil || b.config == nil {
		return "", nil
	}
	return BackupFile(b.config.GetConfigPath())
}

// Restore copies a backup made by Backup over the config file. When the config
// has changed since the backup, the replaced version is kept as <config>.<timestamp>.failed.bak.
func (b *BaseProvider) Restore(_ context.Context, backupPath string) error {
	if b == nil || b.config == nil {
		return errors.New("provider config is nil")
	}
	if err := RestoreFile(backupPath, b.config.GetConfigPath()); err != nil {
		return fmt.Errorf("restore %q provider from %q: %w", b.name, backupPath, err)
	}
	return nil
}

// RestoreFile copies a backup made by BackupFile over path. When path has changed
// since the backup, the replaced version is kept as <path>.<timestamp>.failed.bak.
func RestoreFile(backupPath, path string) error {
	original, err := os.ReadFile(filepath.Clean(backupPath))
	if err != nil {
		return err
	}
	current, err := os.ReadFile(filepath.Clean(path))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		if bytes.Equal(original, current) {
			return nil
		}
		// Someone else, such as the AWS CLI, may have edited the config since the backup.
		// The name ends in .bak so that excludes for backups, such as kube merge's, cover it.
		kept := strings.TrimSuffix(backupPath, ".bak") + ".failed.bak"
		if err := copyNewFile(path, kept); err != nil {
			return err
		}
	}
	return copyFile(backupPath, path)
}

// NeedsBackup returns true when a backup is warranted: provider is enabled,
// not a dry-run, --force or --replace is set, and the config file already exists.
// If the file does not exist yet there is nothing to back up.
func (b *BaseProvider) NeedsBackup(opts *GenerateOptions) (bool, error) {
	if b == nil || b.config == nil {
		return false, nil
	}
	if opts != nil && opts.DryRun {
		return false, nil
	}
	if !b.config.IsEnabled() {
		return false, nil
	}
	// If generation will be skipped anyway (file exists, no --force, no --replace),
	// there's nothing to overwrite so no backup is needed.
	if opts == nil || (!opts.Force && !opts.Replace) {
		if _, err := os.Stat(b.config.GetConfigPath()); err == nil {
			return false, nil
		}
	}
	// Backup only if the file actually exists.
	_, err := os.Stat(b.config.GetConfigPath())
	return err == nil, nil
}

// Clean removes the primary config file. Missing files are silently ignored.
func (b *BaseProvider) Clean(_ context.Context) error {
	if b == nil || b.config == nil {
		return nil
	}
	path := b.config.GetConfigPath()
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %q config: %w", b.name, err)
	}
	return nil
}
