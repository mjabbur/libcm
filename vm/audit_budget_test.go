package vm

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

func auditVM(t *testing.T, cfg libcm.Config) *VM {
	t.Helper()
	v, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func auditEval(t *testing.T, v *VM, src string) value.Value {
	t.Helper()
	x, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func TestAuditRegExpNegativeCache(t *testing.T) {
	v := auditVM(t, libcm.DefaultConfig())
	for _, pattern := range []string{strings.Repeat("a", 1000) + "(", strings.Repeat("a", 56<<10)} {
		if p, err := v.compileJSRegExp(pattern, ""); p != nil || err == nil {
			t.Fatal("expected compile rejection")
		}
		entry := v.regexCache[regexCacheKey{pattern: pattern}]
		if entry.errMsg == "" || entry.prog != nil || entry.bytes == 0 {
			t.Fatalf("missing bounded negative cache entry for %d bytes", len(pattern))
		}
		v.ResetFuel(1 + uint64(len(pattern))/64 + 64)
		_, err := v.compileJSRegExp(pattern, "")
		var thrown jsThrowSignal
		if !errors.As(err, &thrown) {
			t.Fatalf("cache hit should throw SyntaxError without recompilation: %v", err)
		}
		v.ResetFuel(libcm.DefaultConfig().FuelLimit)
	}
}

func TestAuditTypedArrayScanFuel(t *testing.T) {
	v := auditVM(t, libcm.DefaultConfig())
	auditEval(t, v, `var a = new Uint8Array(65536), other = new Uint8Array(65536);`)
	for _, expr := range []string{
		"a.indexOf(1)", "a.lastIndexOf(1)", "a.includes(1)", "a.reverse()",
		"a.slice()", "a.copyWithin(1, 0)", "a.set(other)", "a.fill(0)", "a.with(10, 1)",
		"a.forEach(x => x)", "a.map(x => x)", "a.filter(x => false)",
		"a.reduce((x,y) => x, 0)", "a.reduceRight((x,y) => x, 0)",
		"a.find(x => x)", "a.findIndex(x => x)", "a.findLast(x => x)", "a.findLastIndex(x => x)",
		"a.every(x => true)", "a.some(x => x)",
	} {
		t.Run(expr, func(t *testing.T) {
			v.ResetFuel(128)
			if _, err := v.Eval(expr, compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrOutOfFuel) {
				t.Fatalf("unmetered scan: %v", err)
			}
		})
	}
}

func TestAuditBigIntOperandFuel(t *testing.T) {
	v := auditVM(t, libcm.DefaultConfig())
	mag := bytes.Repeat([]byte{0x99}, 8192)
	x, err := v.allocBigIntRaw(false, mag)
	if err != nil {
		t.Fatal(err)
	}
	y, err := v.allocBigIntRaw(false, mag[1:])
	if err != nil {
		t.Fatal(err)
	}
	for name, op := range map[string]func(value.Value, value.Value) (value.Value, error){
		"mul": v.opBigIntMul, "div": v.opBigIntDiv, "rem": v.opBigIntMod,
	} {
		v.ResetFuel(1000) // Fits the input/output length fees, not the limb product.
		if _, err := op(x, y); !errors.Is(err, libcm.ErrOutOfFuel) {
			t.Errorf("%s: %v", name, err)
		}
	}
	v.ResetFuel(1000)
	if _, err := v.bigIntToString(x, 10); !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Errorf("decimal conversion: %v", err)
	}
	v.ResetFuel(1000)
	if _, _, err := v.parseBigIntString(strings.Repeat("9", 12000)); !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Errorf("decimal parse: %v", err)
	}
	v.ResetFuel(libcm.DefaultConfig().FuelLimit)
	large, err := v.allocBigIntRaw(false, bytes.Repeat([]byte{0xff}, 128<<10))
	if err != nil {
		t.Fatal(err)
	}
	// This limb product exceeds the hard cap even with effectively unlimited fuel.
	v.ResetFuel(^uint64(0))
	if _, err := v.opBigIntMod(large, large); !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("operand work cap: %v", err)
	}
}

func TestAuditRegExpSubstitutionFuelAndLinearScan(t *testing.T) {
	v := auditVM(t, libcm.DefaultConfig())
	groups := auditEval(t, v, `({a: "x"})`)
	replacement := strings.Repeat("$<", 20000)
	v.ResetFuel(64)
	if _, err := v.getSubstitutionUTF16Bounded("", "", 0, 0, nil, nil, groups, replacement, len(replacement)); !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("unterminated named replacement scan: %v", err)
	}
	v.ResetFuel(100000)
	got, err := v.getSubstitutionUTF16Bounded("", "", 0, 0, nil, nil, groups, replacement, len(replacement))
	if err != nil || got != replacement {
		t.Fatalf("unterminated named replacements should be literal: len=%d, %v", len(got), err)
	}
	v.ResetFuel(64)
	if _, err := v.getSubstitutionUTF16Bounded("", "", 0, 0, nil, nil, groups, strings.Repeat("$&", 100), 0); !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("zero-byte replacement work: %v", err)
	}
}

func TestAuditNativeTextScanFuel(t *testing.T) {
	v := auditVM(t, libcm.DefaultConfig())
	auditEval(t, v, `var digits = "0".repeat(50000), spaces = " ".repeat(50000);
		var unicode = "é".repeat(25000), dst = new Uint8Array(50000);
		var enc = new TextEncoder(), p = new URLSearchParams("a=" + digits);
		var u = new URL("https://example.com/" + digits);`)
	for _, expr := range []string{
		"parseInt(digits)", "parseFloat(digits)", "Date.parse(spaces)", "encodeURI(digits)",
		"encodeURIComponent(digits)", "decodeURI(digits)", "decodeURIComponent(digits)",
		"escape(digits)", "unescape(digits)", "enc.encodeInto(digits, dst)",
		"new URLSearchParams(spaces)", "p.has('missing')", "u.protocol", "unicode.normalize()",
	} {
		t.Run(expr, func(t *testing.T) {
			v.ResetFuel(128)
			if _, err := v.Eval(expr, compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrOutOfFuel) {
				t.Fatalf("unmetered native text scan: %v", err)
			}
		})
	}
	if _, _, err := unicodeNormalizeWTF8WithBudget("ééé", "NFD", 64, 16, nil); !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Errorf("normalization rune scratch: %v", err)
	}
}

func TestAuditCollectionHashAndHoleScans(t *testing.T) {
	v := auditVM(t, libcm.DefaultConfig())
	mag := bytes.Repeat([]byte{1}, 96)
	a, err := v.allocBigIntRaw(false, mag)
	if err != nil {
		t.Fatal(err)
	}
	mag[48] = 2
	b, err := v.allocBigIntRaw(false, mag)
	if err != nil {
		t.Fatal(err)
	}
	if v.hashSameValueZero(a) == v.hashSameValueZero(b) {
		t.Fatal("BigInt hash ignored the middle of the magnitude")
	}
	auditEval(t, v, `var s = new Set(), holes = new Array(16000).fill(1);
		for (let i=0;i<3000;i++) s.add(i);
		for (let i=0;i<3000;i++) s.delete(i);
		for (let i=0;i<holes.length;i++) delete holes[i];
		Object.preventExtensions(holes);`)
	for _, expr := range []string{"s.forEach(() => {})", "Object.isSealed(holes)"} {
		v.ResetFuel(40)
		if _, err := v.Eval(expr, compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrOutOfFuel) {
			t.Errorf("%s: unmetered hole scan: %v", expr, err)
		}
	}
}

func TestAuditJSONReviverTrackingBudget(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 1 << 20
	v := auditVM(t, cfg)
	v.ResetFuel(cfg.FuelLimit)
	savedPins := len(v.pinVals)
	_, node, reserved, err := v.parseJSONStringWithSource(`[1,true,null,"ref"]`)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(v.pinVals) - savedPins; got != 1 || node.elems[0].original(v) != value.Int32(1) {
		t.Fatalf("expected exactly one reference pin, got %d", got)
	}
	v.pinVals = v.pinVals[:savedPins]
	v.releaseHeapScratch(reserved)
	raw := "[" + strings.Repeat("0,", 6000) + "0]"
	if _, err := v.parseJSONString(raw); err != nil {
		t.Fatalf("plain parse: %v", err)
	}
	if _, err := v.parseJSONWithReviver(raw, value.Undefined()); !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected reviver source tracking to exceed memory budget: %v", err)
	}
	if v.heapScratch != 0 || len(v.pinVals) != savedPins {
		t.Fatal("reviver failure leaked reservations or pins")
	}
}

func TestAuditESMGraphLimits(t *testing.T) {
	v := auditVM(t, libcm.DefaultConfig())
	v.SetModuleResolver(func(specifier, _ string) (string, string, error) {
		i, err := strconv.Atoi(specifier)
		if err != nil {
			return "", "", err
		}
		return specifier, fmt.Sprintf(`import "%d";`, i+1), nil
	})
	v.ResetFuel(libcm.DefaultConfig().FuelLimit)
	if _, err := v.loadModuleGraph("0", "", compiler.ImportPhaseEval, nil); !errors.Is(err, errModuleGraphLimit) {
		t.Fatalf("load depth cap: %v", err)
	}
	if len(v.modList) != 0 || len(v.modules) != 0 {
		t.Fatal("failed load retained an incomplete graph")
	}
	v.modList = make([]*moduleRecord, maxModuleGraphModules)
	if _, err := v.loadModuleGraph("0", "", compiler.ImportPhaseEval, nil); !errors.Is(err, errModuleGraphLimit) {
		t.Fatalf("module count cap: %v", err)
	}
	v.modList = nil
	root := &moduleRecord{}
	for i := 0; i < maxModuleGraphDepth; i++ {
		root = &moduleRecord{depOrder: []*moduleRecord{root}}
	}
	if err := v.instantiateModuleGraph(root); !errors.Is(err, errModuleGraphLimit) {
		t.Fatalf("link depth cap: %v", err)
	}
	var stack []*moduleRecord
	if _, err := v.innerModuleEvaluation(root, &stack, 0, 0); !errors.Is(err, errModuleGraphLimit) {
		t.Fatalf("evaluation depth cap: %v", err)
	}
}
