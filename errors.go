package libcm

import "errors"

var (
	// ErrOutOfMemory is returned when an arena allocation exceeds Config.MemoryLimitBytes
	// even after a safepoint mark-compact collection. It is uncatchable by guest JS/TS code.
	ErrOutOfMemory = errors.New("libcm: out of memory")

	// ErrOutOfFuel is returned when VM execution exhausts Config.FuelLimit.
	ErrOutOfFuel = errors.New("libcm: out of fuel")

	// ErrInterrupted is returned when VM execution is interrupted cooperatively
	// by the host via VM.Interrupt. It is uncatchable by guest JS/TS code.
	ErrInterrupted = errors.New("libcm: interrupted")

	// ErrDeadlock is returned when the microtask queue drains with zero pending host calls
	// while the top-level execution promise remains unsettled.
	ErrDeadlock = errors.New("libcm: unsettled promise deadlock")

	// ErrUnsupportedSyntax is returned when guest code uses an excluded JS/TS construct
	// from the fail-closed v1 cut-list (e.g. eval, new Function, Proxy, BigInt, runtime import/export).
	ErrUnsupportedSyntax = errors.New("libcm: unsupported syntax")

	// ErrSyntax is returned when guest code fails lexical or syntactic parsing.
	ErrSyntax = errors.New("libcm: syntax error")

	// ErrRuntime is returned when guest execution terminates with an uncaught runtime exception.
	ErrRuntime = errors.New("libcm: runtime error")

	// ErrSnapshotInvalid is returned when restoring an idle-point snapshot fails validation
	// (e.g. corrupt framing, incompatible version, source hash mismatch, or missing host binding).
	ErrSnapshotInvalid = errors.New("libcm: invalid snapshot")

	// ErrNotIdle is returned when attempting to snapshot a VM that is not paused at a clean StatusIdle point.
	ErrNotIdle = errors.New("libcm: vm is not idle")

	// ErrSnapshotCorrupt is returned when a serialized snapshot fails magic, framing, bounds, or checksum validation.
	ErrSnapshotCorrupt = errors.New("libcm: snapshot corrupt")

	// ErrSnapshotVersion is returned when a serialized snapshot has an unsupported format version.
	ErrSnapshotVersion = errors.New("libcm: unsupported snapshot version")

	// ErrSnapshotMismatch is returned when restoring a snapshot against a mismatched script source or missing host binding.
	ErrSnapshotMismatch = errors.New("libcm: snapshot mismatch")

	// ErrSnapshotUnsupported is returned when attempting to snapshot VM state that is not supported (e.g., loaded ES modules).
	ErrSnapshotUnsupported = errors.New("libcm: snapshot unsupported")
)
