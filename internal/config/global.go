// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// GlobalConfigDir returns the directory for global stringer configuration.
// It uses $XDG_CONFIG_HOME/stringer if set, otherwise ~/.config/stringer.
func GlobalConfigDir() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "stringer")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "stringer")
}

// GlobalConfigPath returns the path to the global config file.
func GlobalConfigPath() string {
	return filepath.Join(GlobalConfigDir(), "config.yaml")
}

// LoadGlobal loads the global config file.
// If the file does not exist, it returns a zero-value Config and nil error.
func LoadGlobal() (*Config, error) {
	path := GlobalConfigPath()
	data, err := os.ReadFile(path) //nolint:gosec // user config path
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &Config{}, nil
		}
		return nil, err
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// LoadEffective loads global user config (~/.config/stringer/config.yaml) and
// overlays the repository's .stringer.yaml on top so repo settings take
// precedence over global defaults.
func LoadEffective(repoPath string) (*Config, error) {
	globalCfg, err := LoadGlobal()
	if err != nil {
		return nil, err
	}
	repoCfg, err := Load(repoPath)
	if err != nil {
		return nil, err
	}
	return MergeConfigs(globalCfg, repoCfg), nil
}

// MergeConfigs merges an overlay Config (e.g. repo .stringer.yaml) on top of
// a base Config (e.g. global config.yaml). Non-zero overlay fields override
// base fields; per-collector maps are merged by collector name with field-level
// overlay precedence via YAML round-trip so every CollectorConfig field stays
// in sync automatically.
func MergeConfigs(base, overlay *Config) *Config {
	if base == nil && overlay == nil {
		return &Config{}
	}
	if base == nil {
		return cloneConfig(overlay)
	}
	if overlay == nil {
		return cloneConfig(base)
	}

	merged := cloneConfig(base)
	if overlay.OutputFormat != "" {
		merged.OutputFormat = overlay.OutputFormat
	}
	if overlay.MaxIssues > 0 {
		merged.MaxIssues = overlay.MaxIssues
	}
	if overlay.NoLLM {
		merged.NoLLM = true
	}
	if overlay.BeadsAware != nil {
		v := *overlay.BeadsAware
		merged.BeadsAware = &v
	}
	if len(overlay.PriorityOverrides) > 0 {
		merged.PriorityOverrides = append([]PriorityOverrideConfig(nil), overlay.PriorityOverrides...)
	}
	if len(overlay.Collectors) > 0 {
		if merged.Collectors == nil {
			merged.Collectors = make(map[string]CollectorConfig, len(overlay.Collectors))
		}
		for name, oc := range overlay.Collectors {
			bc, exists := merged.Collectors[name]
			if !exists {
				merged.Collectors[name] = oc
				continue
			}
			merged.Collectors[name] = mergeCollectorConfig(bc, oc)
		}
	}
	return merged
}

func cloneConfig(src *Config) *Config {
	data, err := yaml.Marshal(src)
	if err != nil {
		cp := *src
		return &cp
	}
	var dst Config
	if err := yaml.Unmarshal(data, &dst); err != nil {
		cp := *src
		return &cp
	}
	return &dst
}

// mergeCollectorConfig overlays non-zero YAML fields of overlay onto base.
func mergeCollectorConfig(base, overlay CollectorConfig) CollectorConfig {
	baseMap := structToYAMLMap(base)
	overMap := structToYAMLMap(overlay)
	for k, v := range overMap {
		baseMap[k] = v
	}
	data, err := yaml.Marshal(baseMap)
	if err != nil {
		return overlay
	}
	var out CollectorConfig
	if err := yaml.Unmarshal(data, &out); err != nil {
		return overlay
	}
	return out
}

func structToYAMLMap(c CollectorConfig) map[string]any {
	data, err := yaml.Marshal(c)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if err := yaml.Unmarshal(data, &m); err != nil || m == nil {
		return map[string]any{}
	}
	return m
}
