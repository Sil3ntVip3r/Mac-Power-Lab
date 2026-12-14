// Package config owns validated runtime configuration.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
)

// Config controls monitor sampling, persistence, attribution, and helpers.
//
// System powermetrics and process/task powermetrics intentionally have separate
// intervals. A full tasks/coalitions plist is much larger than a CPU/GPU/thermal
// sample and must not be streamed at dashboard refresh frequency.
type Config struct {
	DataDir        string
	Runtime        model.RuntimeSettings
	TopApps        int
	AppAttribution bool
	SQLite         bool
	SafeMode       bool
	LegacyDir      string
	NativeDir      string
	NativeBinDir   string
	NoColor        bool
}

// Default returns safe production defaults for a local interactive run.
func Default() Config {
	home, _ := os.UserHomeDir()
	data := filepath.Join(home, "Library", "Application Support", "MacPowerLab")
	if runtime.GOOS != "darwin" {
		data = filepath.Join(os.TempDir(), "MacPowerLab")
	}
	return Config{
		DataDir:        data,
		Runtime:        DefaultRuntimeSettings(),
		TopApps:        12,
		AppAttribution: true,
		SQLite:         true,
		LegacyDir:      "legacy",
		NativeDir:      "native",
		NativeBinDir:   "bin/native",
	}
}

// Validate rejects unsafe or nonsensical settings before collection begins.
func (c Config) Validate() error {
	if c.DataDir == "" {
		return errors.New("data directory must not be empty")
	}
	if err := ValidateRuntimeSettings(c.Runtime); err != nil {
		return fmt.Errorf("runtime settings: %w", err)
	}
	if c.TopApps < 1 || c.TopApps > 100 {
		return fmt.Errorf("top apps must be between 1 and 100: %d", c.TopApps)
	}
	if c.NativeDir == "" {
		return errors.New("native source directory must not be empty")
	}
	if c.NativeBinDir == "" {
		return errors.New("native binary directory must not be empty")
	}
	if filepath.Clean(c.DataDir) == string(filepath.Separator) {
		return errors.New("refusing to use filesystem root as data directory")
	}
	return nil
}

// Prepare creates the private data directory and validates permissions.
func (c Config) Prepare() error {
	if err := c.Validate(); err != nil {
		return err
	}
	// Use one lexical spelling for every filesystem operation. In particular,
	// Lstat follows a final symlink when its path retains a trailing separator on
	// POSIX systems, which would otherwise bypass the final-component check below.
	dataDir := filepath.Clean(c.DataDir)
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}

	expected, err := os.Lstat(dataDir)
	if err != nil {
		return fmt.Errorf("inspect data directory: %w", err)
	}
	if !expected.IsDir() || expected.Mode()&os.ModeSymlink != 0 {
		return errors.New("data directory must be a real directory, not a symlink or other file")
	}

	directory, err := os.Open(dataDir)
	if err != nil {
		return fmt.Errorf("open data directory: %w", err)
	}
	actual, err := directory.Stat()
	if err != nil {
		_ = directory.Close()
		return fmt.Errorf("stat opened data directory: %w", err)
	}
	if !actual.IsDir() || !os.SameFile(expected, actual) {
		_ = directory.Close()
		return errors.New("data directory changed while opening")
	}
	if err := directory.Chmod(0o700); err != nil {
		_ = directory.Close()
		return fmt.Errorf("set data directory permissions: %w", err)
	}
	actual, err = directory.Stat()
	if err != nil {
		_ = directory.Close()
		return fmt.Errorf("verify data directory permissions: %w", err)
	}
	if actual.Mode().Perm() != 0o700 {
		_ = directory.Close()
		return fmt.Errorf("data directory must be private (0700), got %04o", actual.Mode().Perm())
	}
	if err := directory.Close(); err != nil {
		return fmt.Errorf("close data directory: %w", err)
	}

	current, err := os.Lstat(dataDir)
	if err != nil {
		return fmt.Errorf("reinspect data directory: %w", err)
	}
	if !current.IsDir() || current.Mode()&os.ModeSymlink != 0 || !os.SameFile(actual, current) {
		return errors.New("data directory changed while securing permissions")
	}
	if current.Mode().Perm() != 0o700 {
		return fmt.Errorf("data directory must be private (0700), got %04o", current.Mode().Perm())
	}
	return nil
}
