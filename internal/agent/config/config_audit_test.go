package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAddRootNamesAreUnique(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a", "Projects")
	b := filepath.Join(dir, "b", "Projects")
	for _, d := range []string{a, b} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Default()
	if err := cfg.AddRoot(a); err != nil {
		t.Fatal(err)
	}
	if err := cfg.AddRoot(b); err != nil {
		t.Fatal(err)
	}
	if cfg.Roots[0].Name == cfg.Roots[1].Name {
		t.Fatalf("duplicate root name %q would shadow snapshot paths", cfg.Roots[0].Name)
	}
}

func TestUpdateDoesNotOverwriteAnotherProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	one, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	one.DeviceName = "first"
	if err := one.Save(); err != nil {
		t.Fatal(err)
	}
	two, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	// First process changes the device name after second loaded its copy.
	if err := one.Update(func(c *Config) error { c.DeviceName = "renamed"; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := two.Update(func(c *Config) error { c.Paused = true; return nil }); err != nil {
		t.Fatal(err)
	}
	fresh, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.DeviceName != "renamed" || !fresh.Paused {
		t.Fatalf("stale copy overwrote a change: %+v", fresh)
	}
}
