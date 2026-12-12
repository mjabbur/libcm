package libcm

import (
	"errors"
	"testing"
)

func TestDefaultConfigValid(t *testing.T) {
	cfg := DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() unexpected error: %v", err)
	}
	if cfg.MemoryLimitBytes == 0 || cfg.FuelLimit == 0 || cfg.MaxCallDepth == 0 || cfg.MaxJSONDepth <= 0 || cfg.MaxOutputBytes <= 0 {
		t.Fatalf("DefaultConfig() has zero/non-positive field: %+v", cfg)
	}
}

func TestConfigValidateRejectsZeroFields(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"MemoryLimitBytes", func(c *Config) { c.MemoryLimitBytes = 0 }},
		{"FuelLimit", func(c *Config) { c.FuelLimit = 0 }},
		{"MaxCallDepth", func(c *Config) { c.MaxCallDepth = 0 }},
		{"MaxJSONDepth", func(c *Config) { c.MaxJSONDepth = 0 }},
		{"MaxOutputBytes", func(c *Config) { c.MaxOutputBytes = 0 }},
	}
	for _, tc := range cases {
		cfg := DefaultConfig()
		tc.mutate(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s=0: expected validation error, got nil", tc.name)
		}
	}
}

func TestSentinelErrorsDistinct(t *testing.T) {
	sentinels := []error{
		ErrOutOfMemory,
		ErrOutOfFuel,
		ErrDeadlock,
		ErrUnsupportedSyntax,
		ErrSyntax,
		ErrRuntime,
		ErrSnapshotInvalid,
	}
	for i, a := range sentinels {
		if a == nil || a.Error() == "" {
			t.Fatalf("sentinel[%d] is nil or empty", i)
		}
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				t.Errorf("sentinels %d (%v) and %d (%v) must be distinct", i, a, j, b)
			}
		}
	}
}
