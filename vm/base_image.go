package vm

import (
	"fmt"
	"regexp"
	"time"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

// BaseImage holds an immutable, sealed VM base image (core JS stdlib, well-known
// prototypes/constructors, pre-interned hot atoms, and stdlib native table).
//
// A single BaseImage is safe for concurrent use by multiple goroutines calling
// NewFromBase, which clones the sealed arena prefix in microseconds without
// re-initializing the JS standard library.
type BaseImage struct {
	arena               *arena.Arena
	atoms               hotAtoms
	natives             []nativeEntry
	stdlibNativeCount   uint32
	boundNativeID       int32
	resolveNativeID     int32
	rejectNativeID      int32
	finallyPassNativeID int32
	revokeProxyNativeID int32
	capExecNativeID        int32
	combElemNativeID       int32
	promiseThenNativeID    int32
	promiseResolveNativeID int32
}

// ArenaBytes returns the size in bytes of the sealed base-image arena prefix.
func (img *BaseImage) ArenaBytes() uint32 {
	if img == nil || img.arena == nil {
		return 0
	}
	return img.arena.UsedBytes()
}

// BuildBaseImage initializes a fresh VM with the core JS standard library,
// pre-interned hot atoms, and well-known prototypes/constructors, then seals
// its arena via SealBaseImage() for fast cloning via NewFromBase.
func BuildBaseImage(cfg libcm.Config) (*BaseImage, error) {
	v, err := New(cfg)
	if err != nil {
		return nil, err
	}
	v.arena.SealBaseImage()

	nativesCopy := make([]nativeEntry, len(v.natives))
	copy(nativesCopy, v.natives)

	return &BaseImage{
		arena:               v.arena,
		atoms:               v.atoms,
		natives:             nativesCopy,
		stdlibNativeCount:   v.stdlibNativeCount,
		boundNativeID:       v.boundNativeID,
		resolveNativeID:     v.resolveNativeID,
		rejectNativeID:      v.rejectNativeID,
		finallyPassNativeID: v.finallyPassNativeID,
		revokeProxyNativeID: v.revokeProxyNativeID,
		capExecNativeID:        v.capExecNativeID,
		combElemNativeID:       v.combElemNativeID,
		promiseThenNativeID:    v.promiseThenNativeID,
		promiseResolveNativeID: v.promiseResolveNativeID,
	}, nil
}

// NewFromBase creates a new VM by cloning the sealed BaseImage arena and copying
// its hot-atom offsets and stdlib native table, bypassing stdlib initialization.
func NewFromBase(img *BaseImage, cfg libcm.Config, opts ...Option) (*VM, error) {
	if img == nil || img.arena == nil {
		return nil, fmt.Errorf("libcm: nil base image")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	cloned := img.arena.Clone()
	targetLimit := cfg.MemoryLimitBytes &^ 7
	if targetLimit != cloned.LimitBytes() {
		if targetLimit < cloned.UsedBytes() {
			return nil, fmt.Errorf("%w: configured memory limit %d < base image size %d",
				libcm.ErrOutOfMemory, cfg.MemoryLimitBytes, cloned.UsedBytes())
		}
		if err := cloned.SetLimit(targetLimit); err != nil {
			return nil, err
		}
	}

	natives := make([]nativeEntry, len(img.natives), len(img.natives)+16)
	copy(natives, img.natives)

	v := &VM{
		arena:               cloned,
		cfg:                 cfg,
		fuelLimit:           cfg.FuelLimit,
		nowFn:               defaultNowFn,
		frames:              make([]callFrame, 0, 16),
		stack:               make([]value.Value, 0, 128),
		tryStack:            make([]tryHandler, 0, 8),
		pending:             make([]pendingCompletion, 0, 4),
		natives:             natives,
		atoms:               img.atoms,
		unitCache:           make(map[string]cachedUnit),
		regexCache:          make(map[string]*regexp.Regexp),
		moduleResolver:      cfg.ModuleResolver,
		modules:             make(map[string]*moduleRecord),
		topPromiseID:        -1,
		lastResult:          value.Undefined(),
		stdlibNativeCount:   img.stdlibNativeCount,
		boundNativeID:       img.boundNativeID,
		resolveNativeID:     img.resolveNativeID,
		rejectNativeID:      img.rejectNativeID,
		finallyPassNativeID: img.finallyPassNativeID,
		revokeProxyNativeID: img.revokeProxyNativeID,
		capExecNativeID:        img.capExecNativeID,
		combElemNativeID:       img.combElemNativeID,
		promiseThenNativeID:    img.promiseThenNativeID,
		promiseResolveNativeID: img.promiseResolveNativeID,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(v)
		}
	}
	return v, nil
}

func defaultNowFn() time.Time {
	return time.Unix(0, 0).UTC()
}
