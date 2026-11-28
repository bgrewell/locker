// Package config loads the locker configuration shared by lockerd and the PAM module.
//
// The configuration file is security relevant: it names the lockfile and decides who bypasses a lock. It is
// therefore only read if it passes the same trust checks as the lockfile (see lock.ReadTrustedFile), and every
// failure to load it yields the secure defaults returned by Default.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"locker/internal/lock"
)

// DefaultPath is the location of the configuration file read by ReadConfiguration.
const DefaultPath = "/etc/locker/config.yaml"

// DefaultLockFileLocation is the default path of the lockfile.
const DefaultLockFileLocation = "/var/lib/locker/locker.lock"

// DefaultLogLevel is the default lockerd log level.
const DefaultLogLevel = "info"

// DefaultGRPCAddress is the default address lockerd listens on and the CLI connects to.
const DefaultGRPCAddress = "localhost:5128"

// MaxConfigSize is the largest configuration file Load accepts.
const MaxConfigSize = 64 << 10

// ErrInvalidConfig is returned (wrapped) by Load when the configuration file cannot be parsed or holds an
// invalid value.
var ErrInvalidConfig = errors.New("invalid configuration")

// ErrUntrustedConfig is returned (wrapped) by Load when the configuration file or its directory fails the trust
// checks, or the file is larger than MaxConfigSize.
var ErrUntrustedConfig = errors.New("untrusted configuration file")

// Configuration holds the settings shared by lockerd and the PAM module.
type Configuration struct {
	// LockFileLocation is the absolute path of the lockfile.
	LockFileLocation string `yaml:"lock_file_location"`
	// LogLevel is the minimum level lockerd logs at: debug, info, warn or error.
	LogLevel string `yaml:"log_level"`
	// FailOpen decides whether an unreadable lockfile lets everyone in (true) or keeps the system locked (false).
	FailOpen bool `yaml:"fail_open"`
	// GRPCAddress is the address lockerd listens on and the CLI connects to.
	GRPCAddress string `yaml:"grpc_address"`
	// BypassUsers may always log in, even when the system is locked.
	BypassUsers []string `yaml:"bypass_users"`
	// BypassGroups lists groups whose members may always log in. Groups that do not exist are ignored.
	BypassGroups []string `yaml:"bypass_groups"`
}

// Default returns the secure default configuration: the system fails closed, only root and members of the sudo,
// admin and wheel groups bypass a lock, and the lockfile lives at DefaultLockFileLocation.
func Default() *Configuration {
	return &Configuration{
		LockFileLocation: DefaultLockFileLocation,
		LogLevel:         DefaultLogLevel,
		FailOpen:         false,
		GRPCAddress:      DefaultGRPCAddress,
		BypassUsers:      []string{"root"},
		BypassGroups:     []string{"sudo", "admin", "wheel"},
	}
}

// Option configures Load.
type Option func(*loadOptions)

type loadOptions struct {
	trust []lock.TrustOption
}

// WithTrustedOwners replaces the set of uids allowed to own the configuration file and its directory. The default
// is root only.
func WithTrustedOwners(uids ...int) Option {
	return func(o *loadOptions) {
		o.trust = []lock.TrustOption{lock.WithTrustedOwners(uids...)}
	}
}

// ReadConfiguration loads the configuration from DefaultPath. It never consults the environment, so it is safe to
// call from the PAM module. See Load for how errors are reported.
func ReadConfiguration() (*Configuration, error) {
	return Load(DefaultPath)
}

// Load reads the YAML configuration file at path. It always returns a usable configuration:
//
//   - If the file does not exist, it returns Default() and a nil error.
//   - If the file exists but cannot be read, fails the trust checks (it must be a regular file, not a symlink,
//     owned by a trusted user, not writable by group or others, at most MaxConfigSize bytes, in a directory with
//     the same ownership and mode rules), cannot be parsed, holds an unknown key or holds an invalid value, it
//     returns Default() together with an error the caller should log. Untrusted files yield an error wrapping
//     ErrUntrustedConfig and bad contents one wrapping ErrInvalidConfig.
//
// Keys missing from the file keep their default values. An empty file yields the defaults.
func Load(path string, opts ...Option) (*Configuration, error) {
	o := loadOptions{trust: []lock.TrustOption{lock.WithTrustedOwners(0)}}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	data, err := lock.ReadTrustedFile(path, MaxConfigSize, o.trust...)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		return Default(), nil
	case errors.Is(err, lock.ErrUntrustedFile), errors.Is(err, lock.ErrFileTooLarge):
		return Default(), fmt.Errorf("%w: %v", ErrUntrustedConfig, err)
	default:
		return Default(), fmt.Errorf("read configuration %s: %w", path, err)
	}

	cfg, err := parse(data)
	if err != nil {
		return Default(), fmt.Errorf("%w: %s: %v", ErrInvalidConfig, path, err)
	}
	return cfg, nil
}

// parse decodes data over the defaults and validates the result.
func parse(data []byte) (*Configuration, error) {
	cfg := Default()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		if errors.Is(err, io.EOF) {
			// An empty file, or one holding only comments, keeps the defaults.
			return cfg, nil
		}
		return nil, err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("the file must hold a single YAML document")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate reports the first invalid value in c.
func (c *Configuration) Validate() error {
	if c.LockFileLocation == "" {
		return errors.New("lock_file_location must not be empty")
	}
	if !filepath.IsAbs(c.LockFileLocation) || filepath.Clean(c.LockFileLocation) != c.LockFileLocation ||
		filepath.Dir(c.LockFileLocation) == c.LockFileLocation {
		return fmt.Errorf("lock_file_location %q must be a clean absolute file path", c.LockFileLocation)
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("log_level %q must be one of debug, info, warn, error", c.LogLevel)
	}
	if strings.TrimSpace(c.GRPCAddress) == "" {
		return errors.New("grpc_address must not be empty")
	}
	for _, u := range c.BypassUsers {
		if strings.TrimSpace(u) == "" {
			return errors.New("bypass_users must not contain empty names")
		}
	}
	for _, g := range c.BypassGroups {
		if strings.TrimSpace(g) == "" {
			return errors.New("bypass_groups must not contain empty names")
		}
	}
	return nil
}
