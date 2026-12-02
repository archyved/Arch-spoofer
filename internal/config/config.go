// Package config persists app settings. API keys are encrypted at rest with
// Windows DPAPI (current user scope) on Windows.
package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/arm/assetmigrator/internal/migrate"
	"github.com/arm/assetmigrator/internal/project"
)

type Config struct {
	Port     int              `json:"port"`
	Settings migrate.Settings `json:"settings"`
	Scan     project.Options  `json:"scan"`
}

func Default() Config {
	return Config{Port: 38074, Settings: migrate.DefaultSettings(), Scan: project.DefaultOptions()}
}

type Store struct {
	mu   sync.Mutex
	Dir  string
	path string
	cfg  Config
}

// AppDir: %APPDATA%\ArchReuploader on Windows.
func AppDir() string {
	base, err := os.UserConfigDir()
	if err != nil {
		base = "."
	}
	return filepath.Join(base, "ArchReuploader")
}

func Open(dir string) (*Store, error) {
	s := &Store{Dir: dir, path: filepath.Join(dir, "config.json"), cfg: Default()}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(b, &s.cfg); err != nil {
		return nil, err
	}
	s.cfg.Settings.Destination.APIKey = unprotect(s.cfg.Settings.Destination.APIKey)
	for i := range s.cfg.Settings.Sources {
		s.cfg.Settings.Sources[i].APIKey = unprotect(s.cfg.Settings.Sources[i].APIKey)
	}
	if s.cfg.Port == 0 {
		s.cfg.Port = Default().Port
	}
	return s, nil
}

func (s *Store) Get() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.cfg
	c.Settings.Sources = append([]migrate.Credential(nil), s.cfg.Settings.Sources...)
	c.Settings.Kinds = append([]string(nil), s.cfg.Settings.Kinds...)
	return c
}

func (s *Store) Set(c Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = c
	disk := c
	disk.Settings.Destination.APIKey = protect(c.Settings.Destination.APIKey)
	disk.Settings.Sources = make([]migrate.Credential, len(c.Settings.Sources))
	for i, src := range c.Settings.Sources {
		src.APIKey = protect(src.APIKey)
		disk.Settings.Sources[i] = src
	}
	b, _ := json.MarshalIndent(disk, "", "  ")
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
