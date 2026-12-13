package vm_test

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func TestWave6D_RegExpDescriptorsAndPrototypeGetters(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		const __re = new RegExp("a/b", "ygmi");
		const litRe = /abc/g;
		const emptyRe = new RegExp();

		const liDesc = Object.getOwnPropertyDescriptor(__re, "lastIndex");
		const litLiDesc = Object.getOwnPropertyDescriptor(litRe, "lastIndex");

		let deleteThrew = false;
		try {
			delete __re.lastIndex;
		} catch (e) {
			deleteThrew = e instanceof TypeError;
		}

		let reconfigThrew = false;
		try {
			Object.defineProperty(__re, "lastIndex", { configurable: true });
		} catch (e) {
			reconfigThrew = e instanceof TypeError;
		}

		Object.defineProperty(__re, "lastIndex", { value: 7 });

		const nonGlobalRe = /a/;
		Object.defineProperty(nonGlobalRe, "lastIndex", { value: 3, writable: false });
		const nonGlobalOk = nonGlobalRe.test("a");

		let frozenGlobalThrew = false;
		const frozenGlobalRe = /a/g;
		Object.defineProperty(frozenGlobalRe, "lastIndex", { writable: false });
		try {
			frozenGlobalRe.exec("a");
		} catch (e) {
			frozenGlobalThrew = e instanceof TypeError;
		}

		const srcDesc = Object.getOwnPropertyDescriptor(RegExp.prototype, "source");
		const flgDesc = Object.getOwnPropertyDescriptor(RegExp.prototype, "flags");
		const glbDesc = Object.getOwnPropertyDescriptor(RegExp.prototype, "global");
		const dotDesc = Object.getOwnPropertyDescriptor(RegExp.prototype, "dotAll");

		let srcNonReThrew = false;
		try {
			srcDesc.get.call({});
		} catch (e) {
			srcNonReThrew = e instanceof TypeError;
		}
		let glbNonReThrew = false;
		try {
			glbDesc.get.call({});
		} catch (e) {
			glbNonReThrew = e instanceof TypeError;
		}

		const enumKeys = [];
		for (const k in __re) enumKeys.push(k);

		return {
			hasLastIndex: __re.hasOwnProperty("lastIndex"),
			litHasLastIndex: litRe.hasOwnProperty("lastIndex"),
			protoHasLastIndex: RegExp.prototype.hasOwnProperty("lastIndex"),
			hasSourceOwn: __re.hasOwnProperty("source"),
			hasFlagsOwn: __re.hasOwnProperty("flags"),
			liDescOk: liDesc.value === 0 && liDesc.writable === true && liDesc.enumerable === false && liDesc.configurable === false,
			litLiDescOk: litLiDesc.value === 0 && litLiDesc.writable === true && litLiDesc.enumerable === false && litLiDesc.configurable === false,
			liUpdated: __re.lastIndex === 7,
			deleteThrew,
			reconfigThrew,
			nonGlobalOk,
			frozenGlobalThrew,
			enumKeysLen: enumKeys.length,
			ownNames: Object.getOwnPropertyNames(__re).join(","),
			srcDescOk: typeof srcDesc.get === "function" && srcDesc.set === undefined && srcDesc.enumerable === false && srcDesc.configurable === true,
			flgDescOk: typeof flgDesc.get === "function" && flgDesc.set === undefined && flgDesc.enumerable === false && flgDesc.configurable === true,
			dotDescOk: typeof dotDesc.get === "function" && dotDesc.configurable === true,
			protoSource: RegExp.prototype.source,
			protoFlags: RegExp.prototype.flags,
			protoGlobal: RegExp.prototype.global === undefined,
			protoToString: RegExp.prototype.toString(),
			emptySource: emptyRe.source,
			emptyToString: emptyRe.toString(),
			reSource: __re.source,
			reFlags: __re.flags,
			genericFlags: flgDesc.get.call({ global: true, sticky: true, unicode: true }),
			sameNoNew: RegExp(litRe) === litRe,
			diffWithNew: new RegExp(litRe) !== litRe,
			srcNonReThrew,
			glbNonReThrew,
		};
	})()`).(map[string]any)

	checks := map[string]any{
		"hasLastIndex":      true,
		"litHasLastIndex":   true,
		"protoHasLastIndex": false,
		"hasSourceOwn":      false,
		"hasFlagsOwn":       false,
		"liDescOk":          true,
		"litLiDescOk":       true,
		"liUpdated":         true,
		"deleteThrew":       true,
		"reconfigThrew":     true,
		"nonGlobalOk":       true,
		"frozenGlobalThrew": true,
		"enumKeysLen":       float64(0),
		"ownNames":          "lastIndex",
		"srcDescOk":         true,
		"flgDescOk":         true,
		"dotDescOk":         true,
		"protoSource":       "(?:)",
		"protoFlags":        "",
		"protoGlobal":       true,
		"protoToString":     "/(?:)/",
		"emptySource":       "(?:)",
		"emptyToString":     "/(?:)/",
		"reSource":          `a\/b`,
		"reFlags":           "gimy",
		"genericFlags":      "guy",
		"sameNoNew":         true,
		"diffWithNew":       true,
		"srcNonReThrew":     true,
		"glbNonReThrew":     true,
	}
	for k, want := range checks {
		if got[k] != want {
			t.Fatalf("%s = %#v, want %#v", k, got[k], want)
		}
	}
}

func TestWave6D_MapSetSizeDescriptorsAndWellKnownRegexSymbols(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		const m = new Map([["a", 1], ["b", 2]]);
		const s = new Set([10, 20, 30]);
		const mDesc = Object.getOwnPropertyDescriptor(Map.prototype, "size");
		const sDesc = Object.getOwnPropertyDescriptor(Set.prototype, "size");

		let mapBadRecv = false;
		try { mDesc.get.call({}); } catch (e) { mapBadRecv = e instanceof TypeError; }
		let setBadRecv = false;
		try { sDesc.get.call({}); } catch (e) { setBadRecv = e instanceof TypeError; }

		// String.prototype.search & RegExp.prototype[Symbol.search]
		const reSearch = /bc/g;
		reSearch.lastIndex = 5;
		const searchHit = "abcdef".search(reSearch);
		const searchRestored = reSearch.lastIndex;
		const searchMiss = "abcdef".search(/xyz/);
		const customSearch = "hello".search({ [Symbol.search](str) { return str.length; } });

		// RegExp.prototype[Symbol.replace] & String.prototype.replace / replaceAll
		const repCapture = "John Smith".replace(/(\w+)\s(\w+)/, "$2, $1 ($& / $$ / $\x60 / $')");
		const repNamed = "2026-12-13".replace(/(?<y>\d{4})-(?<m>\d{2})-(?<d>\d{2})/, "$<d>/$<m>/$<y>");
		const repFn = "a1b2".replace(/([a-z])(\d)/g, (m, c, d, pos, inp) => c.toUpperCase() + d + "@" + pos + ":" + inp.length);
		const repCustom = "abc".replace({ [Symbol.replace](str, r) { return str + ":" + r; } }, "ok");
		const repEmptyGlobal = "ab".replaceAll("", "-");
		const repStrSub = "abc".replace("b", "[$&]");

		// RegExp.prototype[Symbol.split] & String.prototype.split
		const splitCaps = "a,b;c".split(/([,;])/);
		const splitLim = "a-b-c-d".split(/-/, 2);
		const splitCustom = "xyz".split({ [Symbol.split](str, lim) { return [str, lim]; } }, 3);

		// String.prototype.match delegation
		const matchCustom = "abc".match({ [Symbol.match](str) { return [str.toUpperCase()]; } });

		return {
			mapSizeOk: typeof mDesc.get === "function" && mDesc.get.call(m) === 2 && !m.hasOwnProperty("size"),
			setSizeOk: typeof sDesc.get === "function" && sDesc.get.call(s) === 3 && !s.hasOwnProperty("size"),
			mapBadRecv,
			setBadRecv,
			hasSymbols: typeof Symbol.replace === "symbol" && typeof Symbol.search === "symbol" && typeof Symbol.split === "symbol",
			searchHit,
			searchRestored,
			searchMiss,
			customSearch,
			repCapture,
			repNamed,
			repFn,
			repCustom,
			repEmptyGlobal,
			repStrSub,
			splitCaps: splitCaps.join("|"),
			splitLim: splitLim.join("|"),
			splitCustom: splitCustom.join("|"),
			matchCustom: matchCustom.join(","),
		};
	})()`).(map[string]any)

	checks := map[string]any{
		"mapSizeOk":      true,
		"setSizeOk":      true,
		"mapBadRecv":     true,
		"setBadRecv":     true,
		"hasSymbols":     true,
		"searchHit":      float64(1),
		"searchRestored": float64(5),
		"searchMiss":     float64(-1),
		"customSearch":   float64(5),
		"repCapture":     "Smith, John (John Smith / $ /  / )",
		"repNamed":       "13/12/2026",
		"repFn":          "A1@0:4B2@2:4",
		"repCustom":      "abc:ok",
		"repEmptyGlobal": "-a-b-",
		"repStrSub":      "a[b]c",
		"splitCaps":      "a|,|b|;|c",
		"splitLim":       "a|b",
		"splitCustom":    "xyz|3",
		"matchCustom":    "ABC",
	}
	for k, want := range checks {
		if got[k] != want {
			t.Fatalf("%s = %#v, want %#v", k, got[k], want)
		}
	}
}

func TestWave6D_ScriptModeExportReturnsEarlySyntaxErrorNotRuntimeError(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	for _, src := range []string{
		`export var x;`,
		`export default 1;`,
		`import x from "./m.js";`,
	} {
		_, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript, Filename: "global.js"})
		if !errors.Is(err, libcm.ErrSyntax) {
			t.Fatalf("expected ErrSyntax for %q in ModeScript, got: %v", src, err)
		}
		if errors.Is(err, libcm.ErrRuntime) {
			t.Fatalf("must not compile %q to runtime error in ModeScript, got: %v", src, err)
		}
	}
}
