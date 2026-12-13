package vm_test

import "testing"

func TestWave3D_RegExpExecIndexFlagsAndEscapes(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		const m1 = /ab[.]?c/.exec("abc");
		const m2 = /[a-c\d]+/.exec("\n\nabc324\n");
		const mAstral = /x/.exec("\u{1F600}x");

		let toStrCalled = false;
		const mCoerce = /\.14/.exec({ toString() { toStrCalled = true; return Math.PI; } });

		let gets = 0;
		const counter = { valueOf() { gets++; return 0; } };
		const r = /a/;
		r.lastIndex = counter;
		const mFail = r.exec("nbc");

		let nonRegExpThrew = false;
		try {
			({ test: RegExp.prototype.test }).test("abc");
		} catch (e) {
			nonRegExpThrew = e instanceof TypeError;
		}

		const customExec = { exec() { return null; } };
		const customTest = RegExp.prototype.test.call(customExec, "abc");

		const reU = /\u{10ffff}/u;
		const reEmpty = /[]/;
		const reAny = /[^]/;

		return {
			m1Index: m1.index,
			m1Input: m1.input,
			m1Val: m1[0],
			m2Index: m2.index,
			m2Val: m2[0],
			mAstralIndex: mAstral.index,
			toStrCalled,
			mCoerceIndex: mCoerce.index,
			mCoerceVal: mCoerce[0],
			mFailNull: mFail === null,
			lastIndexUnchanged: r.lastIndex === counter,
			gets,
			nonRegExpThrew,
			customTest,
			reUTest: reU.test("\u{10ffff}"),
			reUUnicode: reU.unicode,
			reDotAll: /a/s.dotAll,
			reEmptyTest: reEmpty.test("a"),
			reAnyTest: reAny.test("\n"),
		};
	})()`).(map[string]any)

	checks := map[string]any{
		"m1Index":            float64(0),
		"m1Input":            "abc",
		"m1Val":              "abc",
		"m2Index":            float64(2),
		"m2Val":              "abc324",
		"mAstralIndex":       float64(2),
		"toStrCalled":        true,
		"mCoerceIndex":       float64(1),
		"mCoerceVal":         ".14",
		"mFailNull":          true,
		"lastIndexUnchanged": true,
		"gets":               float64(1),
		"nonRegExpThrew":     true,
		"customTest":         false,
		"reUTest":            true,
		"reUUnicode":         true,
		"reDotAll":           true,
		"reEmptyTest":        false,
		"reAnyTest":          true,
	}
	for k, want := range checks {
		if got[k] != want {
			t.Fatalf("%s = %#v, want %#v", k, got[k], want)
		}
	}
}

func TestWave3D_TaggedTemplatesAndStringRaw(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		const sites = [];
		function capture(tpl, ...args) {
			sites.push(tpl);
			return {
				cooked0: tpl[0],
				cooked1: tpl[1],
				raw0: tpl.raw[0],
				raw1: tpl.raw[1],
				argsLen: args.length,
				arg0: args[0],
				frozenTpl: Object.isFrozen(tpl),
				frozenRaw: Object.isFrozen(tpl.raw),
				rawDesc: Object.getOwnPropertyDescriptor(tpl, "raw"),
			};
		}
		function runSite(x) {
			return capture` + "`a\\nb${x}\\u0065`" + `;
		}
		const r1 = runSite(42);
		const r2 = runSite(99);

		// Invalid escape in tagged template: cooked is undefined, raw is intact.
		const inv = capture` + "`\\00${1}\\u{xyz}`" + `;

		// Method receiver this binding for tagged templates.
		const obj = {
			prefix: "hi:",
			tag(tpl, v) { return this.prefix + tpl.raw[0] + v; },
		};

		// String.raw tests.
		const srTag = String.raw` + "`123\\u0065\\n${\"X\"}`" + `;
		const srObj = String.raw({ raw: { 0: "a", 1: "b", 2: "c", length: 3 } }, 1, 2);
		const srEmpty = String.raw({ raw: [] });
		let srNullThrew = false;
		try {
			String.raw(null);
		} catch (e) {
			srNullThrew = e instanceof TypeError;
		}

		return {
			sameSite: sites[0] === sites[1],
			r1Cooked0: r1.cooked0,
			r1Raw0: r1.raw0,
			r1Cooked1: r1.cooked1,
			r1Raw1: r1.raw1,
			r1Arg0: r1.arg0,
			r2Arg0: r2.arg0,
			frozenTpl: r1.frozenTpl,
			frozenRaw: r1.frozenRaw,
			rawWritable: r1.rawDesc.writable,
			rawEnumerable: r1.rawDesc.enumerable,
			rawConfigurable: r1.rawDesc.configurable,
			invCooked0Undef: inv.cooked0 === undefined,
			invCooked1Undef: inv.cooked1 === undefined,
			invRaw0: inv.raw0,
			invRaw1: inv.raw1,
			methodTag: obj.tag` + "`ok=${7}`" + `,
			srTag,
			srObj,
			srEmpty,
			srNullThrew,
			srLen: String.raw.length,
			srName: String.raw.name,
		};
	})()`).(map[string]any)

	checks := map[string]any{
		"sameSite":        true,
		"r1Cooked0":       "a\nb",
		"r1Raw0":          `a\nb`,
		"r1Cooked1":       "e",
		"r1Raw1":          `\u0065`,
		"r1Arg0":          float64(42),
		"r2Arg0":          float64(99),
		"frozenTpl":       true,
		"frozenRaw":       true,
		"rawWritable":     false,
		"rawEnumerable":   false,
		"rawConfigurable": false,
		"invCooked0Undef": true,
		"invCooked1Undef": true,
		"invRaw0":         `\00`,
		"invRaw1":         `\u{xyz}`,
		"methodTag":       "hi:ok=7",
		"srTag":           `123\u0065\nX`,
		"srObj":           "a1b2c",
		"srEmpty":         "",
		"srNullThrew":     true,
		"srLen":           float64(1),
		"srName":          "raw",
	}
	for k, want := range checks {
		if got[k] != want {
			t.Fatalf("%s = %#v, want %#v", k, got[k], want)
		}
	}
}

func TestWave3D_ClassEscapedASIAndDestructuringTargets(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		class C {
			\u0061sync
			#priv = 10;
			static acc\u0065ssor
			m() { return this.#priv; }
		}
		const c = new C();

		const log = [];
		function source() {
			log.push("source");
			return { get p() { log.push("get"); return 77; } };
		}
		function target() {
			log.push("target");
			return { set q(v) { log.push("set:" + v); } };
		}
		function sourceKey() {
			log.push("source-key");
			return { toString() { log.push("source-key-tostring"); return "p"; } };
		}
		function targetKey() {
			log.push("target-key");
			return { toString() { log.push("target-key-tostring"); return "q"; } };
		}
		({ [sourceKey()]: target()[targetKey()] } = source());

		class D extends class {} {
			#f = 0;
			constructor() {
				const init = () => super();
				const obj = { get a() { init(); return 1; } };
				({ a: this.#f } = obj);
			}
		}
		let privTdzThrew = false;
		try {
			new D();
		} catch (e) {
			privTdzThrew = e instanceof ReferenceError;
		}

		const box = {};
		[box.first, ...box.rest] = [1, 2, 3];

		return {
			cKeys: Object.keys(c).join(","),
			cHasOwnAsync: Object.prototype.hasOwnProperty.call(c, "async"),
			cPriv: c.m(),
			CHasOwnAccessor: Object.prototype.hasOwnProperty.call(C, "accessor"),
			log: log.join(","),
			privTdzThrew,
			boxFirst: box.first,
			boxRest: box.rest.join(","),
		};
	})()`).(map[string]any)

	checks := map[string]any{
		"cKeys":           "async",
		"cHasOwnAsync":    true,
		"cPriv":           float64(10),
		"CHasOwnAccessor": true,
		"log":             "source,source-key,source-key-tostring,target,target-key,get,target-key-tostring,set:77",
		"privTdzThrew":    true,
		"boxFirst":        float64(1),
		"boxRest":         "2,3",
	}
	for k, want := range checks {
		if got[k] != want {
			t.Fatalf("%s = %#v, want %#v", k, got[k], want)
		}
	}
}
