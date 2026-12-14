package libops

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func (r *Runtime) bindPureHelpers(v *vm.VM, libObj value.Value) error {
	methods := []struct {
		name string
		fn   vm.HostFunc
	}{
		{"truncate", r.opTruncate},
		{"headTail", r.opHeadTail},
		{"numberLines", r.opNumberLines},
		{"__groupByKey", r.opGroupByKey},
		{"pick", r.opPick},
		{"__dedupeKey", r.opDedupeKey},
		{"compact", r.opCompact},
		{"text", r.opText},
	}
	for _, m := range methods {
		if err := setHostMethod(v, libObj, m.name, m.fn); err != nil {
			return err
		}
	}
	return nil
}

// lib.truncate(text, opts?)
// opts may be a number (maxChars) or { maxChars?, maxBytes?, suffix?, ellipsis? }.
func (r *Runtime) opTruncate(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) == 0 || args[0].IsUndefined() || args[0].IsNull() {
		return v.NewString("")
	}
	text := v.ToString(args[0])
	maxChars := 4000
	maxBytes := r.cfg.MaxOutputBytes
	suffix := "..."

	if len(args) >= 2 && !args[1].IsUndefined() && !args[1].IsNull() {
		if args[1].IsNumber() {
			n := int(args[1].AsFloat64())
			if n < 0 {
				n = 0
			}
			maxChars = n
		} else if args[1].IsObject() {
			opts, err := r.toGo(v, args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if m, ok := opts.(map[string]any); ok {
				if n, ok := optInt(m, "maxChars"); ok && n >= 0 {
					maxChars = n
				}
				if n, ok := optInt(m, "maxBytes"); ok && n >= 0 && n < maxBytes {
					maxBytes = n
				}
				if s, ok := optString(m, "suffix"); ok {
					suffix = s
				} else if s, ok := optString(m, "ellipsis"); ok {
					suffix = s
				}
			}
		}
	}

	out := truncateText(text, maxChars, maxBytes, suffix)
	return v.NewString(r.clampOutput(out))
}

func truncateText(text string, maxChars, maxBytes int, suffix string) string {
	runeCount := utf8.RuneCountInString(text)
	if runeCount <= maxChars && len(text) <= maxBytes {
		return text
	}
	if maxChars <= 0 || maxBytes <= 0 {
		return ""
	}
	suffixRunes := utf8.RuneCountInString(suffix)
	limitRunes := maxChars
	if suffixRunes < maxChars {
		limitRunes = maxChars - suffixRunes
	} else {
		suffix = ""
	}

	var sb strings.Builder
	usedRunes := 0
	for _, ru := range text {
		rl := utf8.RuneLen(ru)
		if usedRunes >= limitRunes {
			break
		}
		if sb.Len()+rl+len(suffix) > maxBytes {
			break
		}
		sb.WriteRune(ru)
		usedRunes++
	}
	if sb.Len()+len(suffix) <= maxBytes {
		sb.WriteString(suffix)
	}
	return sb.String()
}

// lib.headTail(text, opts?)
// opts: { head?: number (default 20), tail?: number (default 10), separator?: string }
func (r *Runtime) opHeadTail(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) == 0 || args[0].IsUndefined() || args[0].IsNull() {
		return v.NewString("")
	}
	text := v.ToString(args[0])
	head := 20
	tail := 10
	customSep := ""
	hasCustomSep := false

	if len(args) >= 2 && args[1].IsObject() {
		opts, err := r.toGo(v, args[1])
		if err != nil {
			return value.Undefined(), err
		}
		if m, ok := opts.(map[string]any); ok {
			if n, ok := optInt(m, "head"); ok && n >= 0 {
				head = n
			}
			if n, ok := optInt(m, "tail"); ok && n >= 0 {
				tail = n
			}
			if s, ok := optString(m, "separator"); ok {
				customSep = s
				hasCustomSep = true
			}
		}
	}

	lines := splitLines(text)
	if head > len(lines) {
		head = len(lines)
	}
	if tail > len(lines) {
		tail = len(lines)
	}
	if head >= len(lines)-tail {
		return v.NewString(r.clampOutput(text))
	}
	omitted := len(lines) - head - tail
	sep := fmt.Sprintf("... (%d lines omitted) ...", omitted)
	if hasCustomSep {
		sep = customSep
	}
	parts := make([]string, 0, head+tail+1)
	if head > 0 {
		parts = append(parts, lines[:head]...)
	}
	parts = append(parts, sep)
	if tail > 0 {
		parts = append(parts, lines[len(lines)-tail:]...)
	}
	return v.NewString(r.clampOutput(strings.Join(parts, "\n")))
}

// lib.numberLines(text, opts?)
// opts may be a number (start line) or { start?, startLine?, sep?, separator?, pad? }.
func (r *Runtime) opNumberLines(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) == 0 || args[0].IsUndefined() || args[0].IsNull() {
		return v.NewString("")
	}
	text := v.ToString(args[0])
	start := 1
	sep := ": "
	pad := false

	if len(args) >= 2 && !args[1].IsUndefined() && !args[1].IsNull() {
		if args[1].IsNumber() {
			start = int(args[1].AsFloat64())
		} else if args[1].IsObject() {
			opts, err := r.toGo(v, args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if m, ok := opts.(map[string]any); ok {
				if n, ok := optInt(m, "start"); ok {
					start = n
				} else if n, ok := optInt(m, "startLine"); ok {
					start = n
				}
				if s, ok := optString(m, "sep"); ok {
					sep = s
				} else if s, ok := optString(m, "separator"); ok {
					sep = s
				}
				if b, ok := optBool(m, "pad"); ok {
					pad = b
				}
			}
		}
	}

	lines := splitLines(text)
	out := formatNumberedLines(lines, start, sep, pad)
	return v.NewString(r.clampOutput(out))
}

func formatNumberedLines(lines []string, start int, sep string, pad bool) string {
	if len(lines) == 0 {
		return ""
	}
	width := 0
	if pad {
		lastNum := start + len(lines) - 1
		width = len(strconv.Itoa(lastNum))
	}
	var sb strings.Builder
	for i, line := range lines {
		if i > 0 {
			sb.WriteByte('\n')
		}
		numStr := strconv.Itoa(start + i)
		if pad && len(numStr) < width {
			sb.WriteString(strings.Repeat(" ", width-len(numStr)))
		}
		sb.WriteString(numStr)
		sb.WriteString(sep)
		sb.WriteString(line)
	}
	return sb.String()
}

// lib.__groupByKey(items, keyPath) — pure-Go @leaf backing lib.groupBy for string keys.
func (r *Runtime) opGroupByKey(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 2 {
		return value.Undefined(), v.ThrowTypeError("lib.groupBy(items, keyOrFn) requires 2 arguments")
	}
	rawItems, err := r.toGo(v, args[0])
	if err != nil {
		return value.Undefined(), err
	}
	items, ok := rawItems.([]any)
	if !ok {
		return value.Undefined(), v.ThrowTypeError("lib.groupBy: items must be an array")
	}
	keyPath := v.ToString(args[1])
	pathSegs := strings.Split(keyPath, ".")

	groupIdx := make(map[string]int)
	var groups host.OrderedObject
	for _, item := range items {
		kv, found := lookupPath(item, pathSegs)
		gk := "undefined"
		if found {
			gk = scalarKeyString(kv)
		}
		idx, exists := groupIdx[gk]
		if !exists {
			idx = len(groups)
			groupIdx[gk] = idx
			groups = append(groups, host.KV{Key: gk, Value: []any{item}})
		} else {
			groups[idx].Value = append(groups[idx].Value.([]any), item)
		}
	}
	if groups == nil {
		groups = host.OrderedObject{}
	}
	return r.toValue(v, groups)
}

// lib.pick(objOrArr, keys)
func (r *Runtime) opPick(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 2 {
		return value.Undefined(), v.ThrowTypeError("lib.pick(objOrArr, keys) requires 2 arguments")
	}
	if args[0].IsNull() || args[0].IsUndefined() {
		return args[0], nil
	}
	rawTarget, err := r.toGo(v, args[0])
	if err != nil {
		return value.Undefined(), err
	}
	rawKeys, err := r.toGo(v, args[1])
	if err != nil {
		return value.Undefined(), err
	}
	keysAny, ok := rawKeys.([]any)
	if !ok {
		return value.Undefined(), v.ThrowTypeError("lib.pick: keys must be an array of strings")
	}
	keys := make([]string, len(keysAny))
	for i, k := range keysAny {
		keys[i] = fmt.Sprint(k)
	}

	switch target := rawTarget.(type) {
	case map[string]any:
		return r.toValue(v, pickMap(target, keys))
	case []any:
		out := make([]any, len(target))
		for i, elem := range target {
			if m, ok := elem.(map[string]any); ok {
				out[i] = pickMap(m, keys)
			} else {
				out[i] = elem
			}
		}
		return r.toValue(v, out)
	default:
		return value.Undefined(), v.ThrowTypeError("lib.pick: target must be an object or array of objects")
	}
}

func pickMap(m map[string]any, keys []string) host.OrderedObject {
	out := make(host.OrderedObject, 0, len(keys))
	for _, k := range keys {
		if val, exists := m[k]; exists {
			out = append(out, host.KV{Key: k, Value: val})
		}
	}
	return out
}

// lib.__dedupeKey(items, keyPath?) — pure-Go @leaf backing lib.dedupe for value or string-key modes.
func (r *Runtime) opDedupeKey(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 {
		return value.Undefined(), v.ThrowTypeError("lib.dedupe(items, keyOrFn?) requires at least 1 argument")
	}
	rawItems, err := r.toGo(v, args[0])
	if err != nil {
		return value.Undefined(), err
	}
	items, ok := rawItems.([]any)
	if !ok {
		return value.Undefined(), v.ThrowTypeError("lib.dedupe: items must be an array")
	}

	var pathSegs []string
	if len(args) >= 2 && !args[1].IsUndefined() && !args[1].IsNull() {
		kp := v.ToString(args[1])
		if kp != "" {
			pathSegs = strings.Split(kp, ".")
		}
	}

	seen := make(map[string]struct{}, len(items))
	out := make([]any, 0, len(items))
	for _, item := range items {
		var keyVal any = item
		if len(pathSegs) > 0 {
			if kv, found := lookupPath(item, pathSegs); found {
				keyVal = kv
			} else {
				keyVal = nil
			}
		}
		canon, err := json.Marshal(keyVal)
		if err != nil {
			canon = []byte(fmt.Sprint(keyVal))
		}
		ks := string(canon)
		if _, dup := seen[ks]; dup {
			continue
		}
		seen[ks] = struct{}{}
		out = append(out, item)
	}
	return r.toValue(v, out)
}

// lib.compact(val) — recursively removes null, undefined, "", [], and {} while preserving 0 and false.
func (r *Runtime) opCompact(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) == 0 || args[0].IsUndefined() || args[0].IsNull() {
		return value.Null(), nil
	}
	raw, err := host.ValueToOrderedGo(v, args[0], r.cfg.Limits)
	if err != nil {
		return value.Undefined(), v.ThrowTypeError(err.Error())
	}
	compacted, ok := compactValue(raw)
	if !ok {
		switch raw.(type) {
		case []any:
			return r.toValue(v, []any{})
		case host.OrderedObject, map[string]any:
			return r.toValue(v, host.OrderedObject{})
		default:
			return value.Null(), nil
		}
	}
	return r.toValue(v, compacted)
}

func compactValue(val any) (any, bool) {
	switch x := val.(type) {
	case nil:
		return nil, false
	case string:
		if x == "" {
			return nil, false
		}
		return x, true
	case []any:
		out := make([]any, 0, len(x))
		for _, elem := range x {
			if cv, ok := compactValue(elem); ok {
				out = append(out, cv)
			}
		}
		if len(out) == 0 {
			return nil, false
		}
		return out, true
	case host.OrderedObject:
		out := make(host.OrderedObject, 0, len(x))
		for _, kv := range x {
			if cv, ok := compactValue(kv.Value); ok {
				out = append(out, host.KV{Key: kv.Key, Value: cv})
			}
		}
		if len(out) == 0 {
			return nil, false
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, v := range x {
			if cv, ok := compactValue(v); ok {
				out[k] = cv
			}
		}
		if len(out) == 0 {
			return nil, false
		}
		return out, true
	default:
		return x, true
	}
}

func lookupPath(item any, segs []string) (any, bool) {
	cur := item
	for _, seg := range segs {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[seg]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func scalarKeyString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	}
}

func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func optInt(m map[string]any, key string) (int, bool) {
	raw, ok := m[key]
	if !ok || raw == nil {
		return 0, false
	}
	switch n := raw.(type) {
	case float64:
		if math.IsNaN(n) {
			return 0, false
		}
		if n >= float64(math.MaxInt) {
			return math.MaxInt, true
		}
		if n <= float64(math.MinInt) {
			return math.MinInt, true
		}
		return int(n), true
	case int:
		return n, true
	default:
		return 0, false
	}
}

func optString(m map[string]any, key string) (string, bool) {
	raw, ok := m[key]
	if !ok || raw == nil {
		return "", false
	}
	s, ok := raw.(string)
	return s, ok
}

func optBool(m map[string]any, key string) (bool, bool) {
	raw, ok := m[key]
	if !ok || raw == nil {
		return false, false
	}
	b, ok := raw.(bool)
	return b, ok
}

// lib.text(value) formats a value as raw unescaped text.
func (r *Runtime) opText(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) == 0 {
		return r.toValue(v, "")
	}
	arg := args[0]
	if arg.IsString() {
		return r.toValue(v, r.clampOutput(v.Arena().ReadString(arg.RefOffset())))
	}
	if arg.IsUndefined() || arg.IsNull() {
		return r.toValue(v, "")
	}
	gv, err := r.toGo(v, arg)
	if err != nil {
		return value.Undefined(), err
	}
	switch x := gv.(type) {
	case string:
		return r.toValue(v, r.clampOutput(x))
	case []any:
		if blocks, ok := sliceTextBlocks(x); ok {
			return r.toValue(v, r.clampOutput(formatSliceTextBlocks(blocks)))
		}
		s, jerr := marshalIndentNoEscape(x)
		if jerr != nil {
			return r.toValue(v, r.clampOutput(v.ToString(arg)))
		}
		return r.toValue(v, r.clampOutput(s))
	case map[string]any:
		s, jerr := marshalIndentNoEscape(x)
		if jerr != nil {
			return r.toValue(v, r.clampOutput(v.ToString(arg)))
		}
		return r.toValue(v, r.clampOutput(s))
	default:
		return r.toValue(v, r.clampOutput(v.ToString(arg)))
	}
}

type textSliceBlock struct {
	path       string
	start, end string
	text       string
}

func sliceTextBlocks(gv []any) ([]textSliceBlock, bool) {
	if len(gv) == 0 {
		return nil, false
	}
	blocks := make([]textSliceBlock, 0, len(gv))
	for _, el := range gv {
		m, ok := el.(map[string]any)
		if !ok {
			return nil, false
		}
		p, okPath := optString(m, "path")
		rawText, okText := m["text"]
		if !okPath || !okText {
			return nil, false
		}
		start := ""
		if sv, ok := m["start"]; ok {
			start = scalarText(sv)
		}
		end := ""
		if ev, ok := m["end"]; ok {
			end = scalarText(ev)
		}
		blocks = append(blocks, textSliceBlock{
			path:  p,
			start: start,
			end:   end,
			text:  scalarText(rawText),
		})
	}
	return blocks, true
}

func scalarText(x any) string {
	switch t := x.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		return strconv.FormatBool(t)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	default:
		b, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprint(t)
		}
		return string(b)
	}
}

func formatSliceTextBlocks(blocks []textSliceBlock) string {
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		parts = append(parts, fmt.Sprintf("--- %s:%s-%s ---\n%s", b.path, b.start, b.end, b.text))
	}
	return strings.Join(parts, "\n\n")
}

func marshalIndentNoEscape(x any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(x); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}
