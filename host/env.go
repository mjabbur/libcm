package host

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

// OutputItem represents a structured item emitted by guest text() or image() calls.
type OutputItem struct {
	Kind     string // "text" or "image"
	Text     string // populated when Kind == "text"
	Data     string // base64 payload when Kind == "image"
	MimeType string // e.g. "image/png" when Kind == "image"
}

// LogEntry represents a structured log line emitted by console.{log,info,warn,error,debug}.
type LogEntry struct {
	Level   string
	Message string
}

// Store is the synchronous JSON KV persistence contract backing guest store(key, val) / load(key).
type Store interface {
	Get(key string) (any, bool, error)
	Set(key string, val any) error
	Delete(key string) error
}

// MemoryStore is a bounded in-memory JSON KV Store. Values must be plain
// JSON-encodable data or json.RawMessage; arbitrary marshal callbacks cannot
// be preflighted and are not accepted.
type MemoryStore struct {
	mu       sync.RWMutex
	maxKeys  int
	maxBytes int
	used     int
	entries  map[string][]byte
}

// NewMemoryStore creates a bounded MemoryStore (defaults: 256 keys, 2 MiB total key and JSON bytes).
func NewMemoryStore(maxKeys, maxBytes int) *MemoryStore {
	if maxKeys <= 0 {
		maxKeys = 256
	}
	if maxBytes <= 0 {
		maxBytes = 2 * 1024 * 1024
	}
	return &MemoryStore{
		maxKeys:  maxKeys,
		maxBytes: maxBytes,
		entries:  make(map[string][]byte),
	}
}

func (s *MemoryStore) Get(key string) (any, bool, error) {
	if len(key) > MaxStoreKeyBytes {
		return nil, false, fmt.Errorf("%w: store key too large", ErrLimitExceeded)
	}
	s.mu.RLock()
	raw, ok := s.entries[key]
	s.mu.RUnlock()
	if !ok {
		return nil, false, nil
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// MaxStoreKeyBytes is the maximum UTF-8 byte length of a MemoryStore key.
const MaxStoreKeyBytes = 4096

func (s *MemoryStore) Set(key string, val any) error {
	if len(key) > MaxStoreKeyBytes || len(key) >= s.maxBytes {
		return fmt.Errorf("%w: store key too large", ErrLimitExceeded)
	}
	budget := s.maxBytes - len(key)
	if err := checkStoreValue(val, budget); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, existed := s.entries[key]
	if !existed && len(s.entries) >= s.maxKeys {
		return fmt.Errorf("%w: store max keys (%d) exceeded", ErrLimitExceeded, s.maxKeys)
	}
	base := s.used - len(prev)
	if existed {
		base -= len(key)
	}
	if base >= budget {
		return fmt.Errorf("%w: store max bytes (%d) exceeded", ErrLimitExceeded, s.maxBytes)
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return err
	}
	if len(raw) > budget-base {
		return fmt.Errorf("%w: store max bytes (%d) exceeded", ErrLimitExceeded, s.maxBytes)
	}
	// Own the key bytes; a small substring can otherwise retain a large host buffer.
	s.entries[strings.Clone(key)] = raw
	s.used = base + len(key) + len(raw)
	return nil
}

func (s *MemoryStore) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if prev, ok := s.entries[key]; ok {
		s.used -= len(key) + len(prev)
		delete(s.entries, key)
	}
	return nil
}

// ToolSpec describes a host tool exposed under the guest `tools` namespace and `ALL_TOOLS`.
type ToolSpec struct {
	Name        string
	Description string
	// Async registers the tool as an async host call returning a Promise (StatusIdle).
	// When false, SyncHandler is invoked synchronously.
	Async       bool
	SyncHandler func(args []any) (any, error)
}

// EnvConfig configures the agent script environment bound onto a VM.
type EnvConfig struct {
	MaxOutputBytes int
	MaxOutputItems int
	MaxLogEntries  int
	MaxLogBytes    int
	Limits         ConvertLimits
	Store          Store
	Tools          []ToolSpec
}

// AgentEnv holds the host-side buffers and bindings installed on a VM.
type AgentEnv struct {
	vm             *vm.VM
	limits         ConvertLimits
	maxOutputBytes int
	maxOutputItems int
	maxLogEntries  int
	maxLogBytes    int
	outputBytes    int
	outputItems    int
	logBytes       int
	logEntries     int
	outputs        []OutputItem
	logs           []LogEntry
	store          Store
}

// Outputs returns a copy of the accumulated text/image output items.
func (e *AgentEnv) Outputs() []OutputItem {
	out := make([]OutputItem, len(e.outputs))
	copy(out, e.outputs)
	return out
}

// Logs returns a copy of the accumulated structured console log entries.
func (e *AgentEnv) Logs() []LogEntry {
	out := make([]LogEntry, len(e.logs))
	copy(out, e.logs)
	return out
}

func drainSlice[T any](s *[]T) []T {
	if len(*s) == 0 {
		return nil
	}
	out := append([]T(nil), *s...)
	clear(*s)
	*s = (*s)[:0]
	return out
}

// DrainOutputs returns pending text/image output items and clears the pending
// slice WITHOUT resetting cumulative per-run outputBytes/outputItems counters.
func (e *AgentEnv) DrainOutputs() []OutputItem { return drainSlice(&e.outputs) }

// DrainLogs returns pending structured console log entries and clears the
// pending slice WITHOUT resetting cumulative per-run logBytes/logEntries counters.
func (e *AgentEnv) DrainLogs() []LogEntry { return drainSlice(&e.logs) }

// ResetOutputs clears accumulated outputs, logs, and cumulative per-run counters
// (preserving Store state).
func (e *AgentEnv) ResetOutputs() {
	clear(e.outputs)
	e.outputs = e.outputs[:0]
	clear(e.logs)
	e.logs = e.logs[:0]
	e.outputBytes = 0
	e.outputItems = 0
	e.logBytes = 0
	e.logEntries = 0
}

// Store returns the backing KV Store.
func (e *AgentEnv) Store() Store { return e.store }

// DecodeCallArgs converts a PendingHostCall's arena arguments into Go values.
// The call must still be pending on the VM so its live GC-remapped Args slice
// is read; a copied call that is no longer pending holds unrooted arena offsets
// that collection may have remapped or reclaimed, so it is rejected.
func (e *AgentEnv) DecodeCallArgs(call vm.PendingHostCall) ([]any, error) {
	live, ok := e.vm.PendingHostCallByID(call.ID)
	if !ok {
		return nil, fmt.Errorf("libcm/host: unknown or already-resolved host call ID %d", call.ID)
	}
	out := make([]any, len(live.Args))
	for i, av := range live.Args {
		gv, err := ValueToGo(e.vm, av, e.limits)
		if err != nil {
			return nil, err
		}
		out[i] = gv
	}
	return out, nil
}

// DecodePendingCallArgs looks up the pending host call by callID and decodes its
// live GC-remapped arena arguments into Go values.
func (e *AgentEnv) DecodePendingCallArgs(callID uint32) ([]any, error) {
	call, ok := e.vm.PendingHostCallByID(callID)
	if !ok {
		return nil, fmt.Errorf("libcm/host: unknown pending host call ID %d", callID)
	}
	return e.DecodeCallArgs(call)
}

// ResolveToolCall converts goVal to an arena Value and resolves the pending host call.
// If conversion fails due to a payload limit (ErrLimitExceeded) or unsupported type/cycle
// (ErrType), the pending Promise is rejected with a catchable JS RangeError or TypeError
// instead of failing the host step loop.
func (e *AgentEnv) ResolveToolCall(callID uint32, goVal any) error {
	val, err := GoToValue(e.vm, goVal, e.limits)
	if err != nil {
		if errors.Is(err, libcm.ErrOutOfMemory) || errors.Is(err, libcm.ErrOutOfFuel) {
			return err
		}
		if errors.Is(err, ErrLimitExceeded) {
			return e.vm.RejectHostCallTypedError(callID, "RangeError", err.Error())
		}
		if errors.Is(err, ErrType) {
			return e.vm.RejectHostCallTypedError(callID, "TypeError", err.Error())
		}
		return err
	}
	return e.vm.ResolveHostCall(callID, val)
}

// RejectToolCall rejects the pending host call with a JS Error constructed from err.
func (e *AgentEnv) RejectToolCall(callID uint32, err error) error {
	return e.vm.RejectHostCallError(callID, err)
}

// NormalizeToolName converts a tool name into a valid JS identifier (replacing
// non-alphanumeric characters with '_' and prefixing '_' if it starts with a digit).
func NormalizeToolName(name string) string {
	if name == "" {
		return "_"
	}
	var sb strings.Builder
	sb.Grow(len(name))
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && isDigit {
			sb.WriteByte('_')
		}
		if isAlpha || isDigit {
			sb.WriteByte(c)
		} else {
			sb.WriteByte('_')
		}
	}
	return sb.String()
}

// BindAgentEnv installs the SPEC §3.5 agent script ergonomics onto v:
// text(), image(), console.{log,info,warn,error,debug}, exit(), store()/load(),
// tools namespace, and ALL_TOOLS metadata array.
func BindAgentEnv(v *vm.VM, cfg EnvConfig) (*AgentEnv, error) {
	maxOut := cfg.MaxOutputBytes
	if maxOut <= 0 {
		maxOut = 256 * 1024
	}
	maxOutItems := cfg.MaxOutputItems
	if maxOutItems <= 0 {
		maxOutItems = 100_000
	}
	maxLogEntries := cfg.MaxLogEntries
	if maxLogEntries <= 0 {
		maxLogEntries = 1000
	}
	maxLogBytes := cfg.MaxLogBytes
	if maxLogBytes <= 0 {
		maxLogBytes = 128 * 1024
	}
	st := cfg.Store
	if st == nil {
		st = NewMemoryStore(256, 2*1024*1024)
	}
	env := &AgentEnv{
		vm:             v,
		limits:         normalizeLimits(cfg.Limits),
		maxOutputBytes: maxOut,
		maxOutputItems: maxOutItems,
		maxLogEntries:  maxLogEntries,
		maxLogBytes:    maxLogBytes,
		store:          st,
	}

	// 1. text(val)
	if err := v.RegisterHostFunc("text", func(v *vm.VM, args []value.Value) (value.Value, error) {
		var s string
		if len(args) > 0 {
			s = v.ToString(args[0])
		}
		if env.outputItems >= env.maxOutputItems {
			return value.Undefined(), v.ThrowRangeError(fmt.Sprintf("text() output exceeds MaxOutputItems (%d)", env.maxOutputItems))
		}
		if env.outputBytes+len(s) > env.maxOutputBytes {
			return value.Undefined(), v.ThrowRangeError(fmt.Sprintf("text() output exceeds MaxOutputBytes (%d)", env.maxOutputBytes))
		}
		env.outputItems++
		env.outputBytes += len(s)
		env.outputs = append(env.outputs, OutputItem{
			Kind: "text",
			Text: s,
		})
		return value.Undefined(), nil
	}); err != nil {
		return nil, err
	}

	// 2. image(input) — accepts base64 data:image/... URL or {data, mimeType} MCP image block; rejects http(s):// fail-closed.
	if err := v.RegisterHostFunc("image", func(v *vm.VM, args []value.Value) (value.Value, error) {
		if len(args) == 0 {
			return value.Undefined(), v.ThrowTypeError("image() requires a data:image/... URL or {data, mimeType} object")
		}
		mime, b64, err := parseImageInput(v, args[0])
		if err != nil {
			return value.Undefined(), v.ThrowTypeError(err.Error())
		}
		if env.outputItems >= env.maxOutputItems {
			return value.Undefined(), v.ThrowRangeError(fmt.Sprintf("image() output exceeds MaxOutputItems (%d)", env.maxOutputItems))
		}
		if env.outputBytes+len(b64)+len(mime) > env.maxOutputBytes {
			return value.Undefined(), v.ThrowRangeError(fmt.Sprintf("image() output exceeds MaxOutputBytes (%d)", env.maxOutputBytes))
		}
		if _, decErr := base64.StdEncoding.DecodeString(b64); decErr != nil {
			return value.Undefined(), v.ThrowTypeError(fmt.Sprintf("image() invalid base64 payload: %v", decErr))
		}
		env.outputItems++
		env.outputBytes += len(b64) + len(mime)
		env.outputs = append(env.outputs, OutputItem{
			Kind:     "image",
			Data:     b64,
			MimeType: mime,
		})
		return value.Undefined(), nil
	}); err != nil {
		return nil, err
	}

	// 3. console.{log,info,warn,error,debug}
	consoleObj, err := v.NewObject()
	if err != nil {
		return nil, err
	}
	uCon := v.PinVal(&consoleObj)
	defer uCon()
	for _, lvl := range []string{"log", "info", "warn", "error", "debug"} {
		level := lvl
		fnVal, err := v.NewHostFunc(level, func(v *vm.VM, args []value.Value) (value.Value, error) {
			if env.logEntries >= env.maxLogEntries {
				return value.Undefined(), nil
			}
			parts := make([]string, len(args))
			for i, a := range args {
				parts[i] = v.ToString(a)
			}
			msg := strings.Join(parts, " ")
			if env.logBytes+len(msg) > env.maxLogBytes {
				remain := env.maxLogBytes - env.logBytes
				if remain <= 0 {
					return value.Undefined(), nil
				}
				msg = msg[:remain]
			}
			env.logEntries++
			env.logBytes += len(msg)
			env.logs = append(env.logs, LogEntry{Level: level, Message: msg})
			return value.Undefined(), nil
		})
		if err != nil {
			return nil, err
		}
		if err := v.ObjectSet(consoleObj, level, fnVal); err != nil {
			return nil, err
		}
	}
	if err := v.SetGlobal("console", consoleObj); err != nil {
		return nil, err
	}

	// 4. exit(code?)
	if err := v.RegisterHostFunc("exit", func(v *vm.VM, args []value.Value) (value.Value, error) {
		code := 0
		if len(args) > 0 && args[0].IsNumber() {
			code = int(args[0].AsFloat64())
		}
		return value.Undefined(), v.RequestExit(code)
	}); err != nil {
		return nil, err
	}

	// 5. store(key, val) / load(key)
	if err := v.RegisterHostFunc("store", func(v *vm.VM, args []value.Value) (value.Value, error) {
		if len(args) < 1 || !args[0].IsString() {
			return value.Undefined(), v.ThrowTypeError("store(key, val) requires a string key")
		}
		key, err := env.storeKey(v, args[0])
		if err != nil {
			return value.Undefined(), err
		}
		var goVal any
		if len(args) >= 2 {
			var err error
			goVal, err = ValueToGo(v, args[1], env.limits)
			if err != nil {
				return value.Undefined(), v.ThrowTypeError(err.Error())
			}
		}
		if err := env.store.Set(key, goVal); err != nil {
			return value.Undefined(), v.ThrowRangeError(err.Error())
		}
		return value.Undefined(), nil
	}); err != nil {
		return nil, err
	}

	if err := v.RegisterHostFunc("load", func(v *vm.VM, args []value.Value) (value.Value, error) {
		if len(args) < 1 || !args[0].IsString() {
			return value.Undefined(), v.ThrowTypeError("load(key) requires a string key")
		}
		key, err := env.storeKey(v, args[0])
		if err != nil {
			return value.Undefined(), err
		}
		goVal, ok, err := env.store.Get(key)
		if err != nil {
			return value.Undefined(), v.ThrowTypeError(err.Error())
		}
		if !ok {
			return value.Undefined(), nil
		}
		val, err := GoToValue(v, goVal, env.limits)
		if err != nil {
			return value.Undefined(), wrapGoToValueError(v, err)
		}
		return val, nil
	}); err != nil {
		return nil, err
	}

	// 6. tools namespace + ALL_TOOLS metadata array
	toolsObj, err := v.NewObject()
	if err != nil {
		return nil, err
	}
	uTools := v.PinVal(&toolsObj)
	defer uTools()

	allToolsArr, err := v.NewArray(uint32(len(cfg.Tools)))
	if err != nil {
		return nil, err
	}
	uAll := v.PinVal(&allToolsArr)
	defer uAll()

	for _, spec := range cfg.Tools {
		toolSpec := spec
		var fnVal value.Value
		if toolSpec.Async {
			fnVal, err = v.NewAsyncHostFunc(toolSpec.Name)
		} else {
			if toolSpec.SyncHandler == nil {
				return nil, fmt.Errorf("libcm/host: sync tool %q has nil SyncHandler", toolSpec.Name)
			}
			fnVal, err = v.NewHostFunc(toolSpec.Name, func(v *vm.VM, args []value.Value) (value.Value, error) {
				goArgs := make([]any, len(args))
				for i, a := range args {
					gv, err := ValueToGo(v, a, env.limits)
					if err != nil {
						return value.Undefined(), v.ThrowTypeError(err.Error())
					}
					goArgs[i] = gv
				}
				res, err := toolSpec.SyncHandler(goArgs)
				if err != nil {
					return value.Undefined(), v.ThrowTypeError(err.Error())
				}
				val, err := GoToValue(v, res, env.limits)
				if err != nil {
					return value.Undefined(), wrapGoToValueError(v, err)
				}
				return val, nil
			})
		}
		if err != nil {
			return nil, err
		}
		uFn := v.PinVal(&fnVal)
		normName := NormalizeToolName(toolSpec.Name)
		if err := v.ObjectSet(toolsObj, normName, fnVal); err != nil {
			uFn()
			return nil, err
		}
		if normName != toolSpec.Name {
			if err := v.ObjectSet(toolsObj, toolSpec.Name, fnVal); err != nil {
				uFn()
				return nil, err
			}
		}
		uFn()

		// Append {name, description} metadata entry to ALL_TOOLS.
		metaObj, err := v.NewObject()
		if err != nil {
			return nil, err
		}
		uMeta := v.PinVal(&metaObj)
		nameVal, err := v.NewString(toolSpec.Name)
		if err != nil {
			uMeta()
			return nil, err
		}
		if err := v.ObjectSet(metaObj, "name", nameVal); err != nil {
			uMeta()
			return nil, err
		}
		descVal, err := v.NewString(toolSpec.Description)
		if err != nil {
			uMeta()
			return nil, err
		}
		if err := v.ObjectSet(metaObj, "description", descVal); err != nil {
			uMeta()
			return nil, err
		}
		if err := v.ArrayPush(allToolsArr, metaObj); err != nil {
			uMeta()
			return nil, err
		}
		uMeta()
	}

	if err := v.SetGlobal("tools", toolsObj); err != nil {
		return nil, err
	}
	if err := v.SetGlobal("ALL_TOOLS", allToolsArr); err != nil {
		return nil, err
	}

	return env, nil
}

// storeKey checks the byte length and meters the copy before reading the string.
func (env *AgentEnv) storeKey(v *vm.VM, key value.Value) (string, error) {
	n := uint64(v.Arena().StringLen(key.RefOffset()))
	if store, ok := env.store.(*MemoryStore); ok && (n > MaxStoreKeyBytes || n >= uint64(store.maxBytes)) {
		return "", v.ThrowRangeError("store key too large")
	}
	if err := v.ChargeFuel(1 + n/32); err != nil {
		return "", err
	}
	return v.Arena().ReadString(key.RefOffset()), nil
}

func wrapGoToValueError(v *vm.VM, err error) error {
	if errors.Is(err, libcm.ErrOutOfMemory) || errors.Is(err, libcm.ErrOutOfFuel) {
		return err
	}
	if errors.Is(err, ErrLimitExceeded) {
		return v.ThrowRangeError(err.Error())
	}
	return v.ThrowTypeError(err.Error())
}

func parseImageInput(v *vm.VM, input value.Value) (mime string, b64 string, err error) {
	if input.IsString() {
		s := strings.TrimSpace(v.Arena().ReadString(input.RefOffset()))
		lower := strings.ToLower(s)
		if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
			return "", "", fmt.Errorf("image() rejects remote URLs; provide a base64 data:image/... URL or {data, mimeType} block")
		}
		if !strings.HasPrefix(lower, "data:image/") {
			return "", "", fmt.Errorf("image() data URL must start with data:image/")
		}
		commaIdx := strings.IndexByte(s, ',')
		if commaIdx < 0 {
			return "", "", fmt.Errorf("image() invalid data URL format")
		}
		header := s[len("data:"):commaIdx]
		if !strings.HasSuffix(strings.ToLower(header), ";base64") {
			return "", "", fmt.Errorf("image() data URL must be base64-encoded")
		}
		mime = strings.TrimSpace(header[:len(header)-len(";base64")])
		b64 = strings.TrimSpace(s[commaIdx+1:])
		if b64 == "" {
			return "", "", fmt.Errorf("image() empty base64 payload")
		}
		return mime, b64, nil
	}

	if input.IsObject() {
		dataVal, okData := v.ObjectGet(input, "data")
		mimeVal, okMime := v.ObjectGet(input, "mimeType")
		if !okData || !okMime || !dataVal.IsString() || !mimeVal.IsString() {
			return "", "", fmt.Errorf("image() object must contain string 'data' and 'mimeType' fields")
		}
		b64 = strings.TrimSpace(v.Arena().ReadString(dataVal.RefOffset()))
		mime = strings.TrimSpace(v.Arena().ReadString(mimeVal.RefOffset()))
		lowerData := strings.ToLower(b64)
		if strings.HasPrefix(lowerData, "http://") || strings.HasPrefix(lowerData, "https://") {
			return "", "", fmt.Errorf("image() rejects remote URLs in data field")
		}
		if !strings.HasPrefix(strings.ToLower(mime), "image/") {
			return "", "", fmt.Errorf("image() mimeType must start with 'image/'")
		}
		if b64 == "" {
			return "", "", fmt.Errorf("image() empty base64 payload")
		}
		return mime, b64, nil
	}

	return "", "", fmt.Errorf("image() expects a data:image/... URL or {data, mimeType} object")
}
