// Package config loads the piholesync YAML configuration.
package config

import (
	"errors"
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// Instance is one Pi-hole.
type Instance struct {
	URL      string `yaml:"url"`
	Password string `yaml:"password"`
}

// Gravity selects which gravity database tables are copied.
type Gravity struct {
	Enabled    bool `yaml:"enabled"`
	Groups     bool `yaml:"groups"`
	Adlists    bool `yaml:"adlists"`
	Domainlist bool `yaml:"domainlist"`
	Clients    bool `yaml:"clients"`
	// RunGravity rebuilds gravity on the secondary after adlists change.
	RunGravity bool `yaml:"run_gravity"`
}

// Settings selects which pihole.toml settings are copied.
type Settings struct {
	Enabled bool `yaml:"enabled"`
	// Include lists top-level sections or dotted keys to sync, e.g. "dns" or "dns.hosts".
	Include []string `yaml:"include"`
	// Exclude lists dotted keys never touched on secondaries, e.g. "dns.interface".
	Exclude []string `yaml:"exclude"`
}

// Config is the whole configuration file.
type Config struct {
	Primary            Instance      `yaml:"primary"`
	Secondaries        []Instance    `yaml:"secondaries"`
	Interval           time.Duration `yaml:"interval"`
	FullSyncInterval   time.Duration `yaml:"full_sync_interval"`
	InsecureSkipVerify bool          `yaml:"insecure_skip_verify"`
	Gravity            Gravity       `yaml:"gravity"`
	Settings           Settings      `yaml:"settings"`
}

// Default returns the configuration used for any field the file leaves out.
func Default() Config {
	return Config{
		Interval:         time.Minute,
		FullSyncInterval: 24 * time.Hour,
		Gravity: Gravity{
			Enabled:    true,
			Groups:     true,
			Adlists:    true,
			Domainlist: true,
			Clients:    true,
			RunGravity: true,
		},
		Settings: Settings{
			Enabled: true,
			// Local DNS records (A + CNAME) and upstream servers live under "dns".
			Include: []string{"dns"},
			// Things that are usually host-specific.
			Exclude: []string{
				"dns.interface",
				"dns.listeningMode",
				"dns.reply",
			},
		},
	}
}

// Load reads a YAML file. ${VAR} references are expanded from the environment,
// so passwords can be kept out of the file.
func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	cfg := Default()
	expanded := os.Expand(string(raw), func(k string) string {
		if k == "$" {
			return "$"
		}
		return os.Getenv(k)
	})
	if err := yaml.Unmarshal([]byte(expanded), &cfg); err != nil {
		return Config{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return cfg, cfg.Validate()
}

// Validate checks the configuration for obvious mistakes.
func (c Config) Validate() error {
	var errs []error
	if c.Primary.URL == "" {
		errs = append(errs, errors.New("primary.url is required"))
	}
	if len(c.Secondaries) == 0 {
		errs = append(errs, errors.New("at least one entry in secondaries is required"))
	}
	for i, s := range c.Secondaries {
		if s.URL == "" {
			errs = append(errs, fmt.Errorf("secondaries[%d].url is required", i))
		}
		if s.URL != "" && s.URL == c.Primary.URL {
			errs = append(errs, fmt.Errorf("secondaries[%d].url is the same as primary.url", i))
		}
	}
	if c.Interval < 5*time.Second {
		errs = append(errs, errors.New("interval must be at least 5s"))
	}
	if !c.Gravity.Enabled && !c.Settings.Enabled {
		errs = append(errs, errors.New("both gravity and settings sync are disabled; nothing to do"))
	}
	return errors.Join(errs...)
}
