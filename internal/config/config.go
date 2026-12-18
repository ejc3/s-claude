// Package config holds s-claude's settings, in ~/.config/s-claude/config.json.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ejc3/s-claude/internal/registry"
)

// Config is every setting s-claude reads. Zero values take the defaults in Defaults.
type Config struct {
	// ArchilProfile is the `archil` CLI profile to use; empty means the CLI's current one.
	ArchilProfile string `json:"archil_profile,omitempty"`
	// Template is the stopped sandbox new sessions fork from (set by `s-claude template build`).
	Template   string `json:"template,omitempty"`
	TemplateID string `json:"template_id,omitempty"` // its sandbox id: setup deletes only this one when it replaces it
	// TemplateAssets is the version of the sandbox scripts the template was built with.
	TemplateAssets string `json:"template_assets,omitempty"`
	// BaseImage is the image a template is built from.
	BaseImage string `json:"base_image,omitempty"`
	VCPU      int    `json:"vcpu,omitempty"`
	MemMiB    int    `json:"mem_mib,omitempty"`
	// IdlePause is how long a session may sit unused before its sandbox is let pause.
	IdlePause Duration `json:"idle_pause,omitempty"`

	// Keeper is the sandbox that holds the Claude login and runs the proxy sessions use.
	Keeper string `json:"keeper,omitempty"`
}

// Duration is a time.Duration written as a string like "15m".
type Duration struct{ time.Duration }

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	d.Duration = v
	return err
}

// Dir is ~/.config/s-claude.
func Dir() (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "s-claude"), nil
}

// Path is the config file.
func Path() (string, error) {
	d, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "config.json"), nil
}

// Load reads the config, filling defaults.
func Load() (*Config, error) {
	c := &Config{}
	p, err := Path()
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, c); err != nil {
			return nil, fmt.Errorf("config %s: %w", p, err)
		}
	}
	c.defaults()
	return c, nil
}

func (c *Config) defaults() {
	if c.BaseImage == "" {
		c.BaseImage = "node:24-bookworm"
	}
	if c.VCPU == 0 {
		c.VCPU = 2
	}
	if c.MemMiB == 0 {
		c.MemMiB = 4096
	}
	if c.IdlePause.Duration == 0 {
		c.IdlePause.Duration = 15 * time.Minute
	}
	if c.Keeper == "" {
		c.Keeper = "s-claude-keeper"
	}
}

// Save writes the config atomically, mode 0600.
func (c *Config) Save() error {
	p, err := Path()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return registry.WriteAtomic(p, append(raw, '\n'), 0o600)
}
