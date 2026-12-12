// Package libcm implements a pure-Go (CGO_ENABLED=0), arena-bounded, stackless VM
// for running agent-codemode JS/TS subset scripts with deterministic fuel metering,
// native TypeScript type erasure, and idle-point durable snapshots.
package libcm

import "errors"

const (
	defaultMemoryLimitBytes uint32 = 16 * 1024 * 1024 // 16 MiB
	defaultFuelLimit        uint64 = 10_000_000       // 10M VM instructions
	defaultMaxCallDepth     uint32 = 256
	defaultMaxJSONDepth     int    = 64
	defaultMaxOutputBytes   int    = 256 * 1024 // 256 KiB
)

// Config defines execution budgets and safety bounds for a libcm VM instance.
type Config struct {
	// MemoryLimitBytes caps the contiguous VM arena size in bytes.
	MemoryLimitBytes uint32

	// FuelLimit caps the maximum number of VM execution steps before ErrOutOfFuel.
	FuelLimit uint64

	// MaxCallDepth caps the guest call frame depth in the arena stack.
	MaxCallDepth uint32

	// MaxJSONDepth caps nesting depth when marshaling values between Go and the VM arena.
	MaxJSONDepth int

	// MaxOutputBytes caps accumulated guest output payloads (text/image/return JSON).
	MaxOutputBytes int
}

// DefaultConfig returns a conservative default Config calibrated for agent-codemode scripts.
func DefaultConfig() Config {
	return Config{
		MemoryLimitBytes: defaultMemoryLimitBytes,
		FuelLimit:        defaultFuelLimit,
		MaxCallDepth:     defaultMaxCallDepth,
		MaxJSONDepth:     defaultMaxJSONDepth,
		MaxOutputBytes:   defaultMaxOutputBytes,
	}
}

// Validate checks that all configured bounds are strictly positive.
func (c Config) Validate() error {
	if c.MemoryLimitBytes == 0 {
		return errors.New("libcm: MemoryLimitBytes must be > 0")
	}
	if c.FuelLimit == 0 {
		return errors.New("libcm: FuelLimit must be > 0")
	}
	if c.MaxCallDepth == 0 {
		return errors.New("libcm: MaxCallDepth must be > 0")
	}
	if c.MaxJSONDepth <= 0 {
		return errors.New("libcm: MaxJSONDepth must be > 0")
	}
	if c.MaxOutputBytes <= 0 {
		return errors.New("libcm: MaxOutputBytes must be > 0")
	}
	return nil
}
