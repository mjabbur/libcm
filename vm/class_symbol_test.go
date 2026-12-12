package vm_test

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func evalScript(t *testing.T, src string) (value.Value, *vm.VM) {
	t.Helper()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed:\n%s\nerror: %v", src, err)
	}
	return res, v
}

func evalExpectRuntimeErr(t *testing.T, src string, wantName string) {
	t.Helper()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	_, err = v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err == nil {
		t.Fatalf("expected runtime error %s, got nil for:\n%s", wantName, src)
	}
	var re *vm.RuntimeError
	if !errors.As(err, &re) {
		t.Fatalf("expected *vm.RuntimeError(%s), got %T: %v", wantName, err, err)
	}
	if re.Name != wantName {
		t.Fatalf("expected error name %q, got %q (%v)", wantName, re.Name, re)
	}
}

func TestSymbolPrimitiveAndRegistry(t *testing.T) {
	res, _ := evalScript(t, `
		const s1 = Symbol("alpha");
		const s2 = Symbol("alpha");
		const s3 = Symbol();
		const r1 = Symbol.for("shared");
		const r2 = Symbol.for("shared");

		const ok =
			typeof s1 === "symbol" &&
			s1 !== s2 &&
			s1 === s1 &&
			s1.description === "alpha" &&
			s3.description === undefined &&
			s1.toString() === "Symbol(alpha)" &&
			s3.toString() === "Symbol()" &&
			r1 === r2 &&
			Symbol.keyFor(r1) === "shared" &&
			Symbol.keyFor(s1) === undefined &&
			typeof Symbol.iterator === "symbol" &&
			typeof Symbol.asyncIterator === "symbol" &&
			typeof Symbol.toStringTag === "symbol" &&
			typeof Symbol.toPrimitive === "symbol" &&
			typeof Symbol.hasInstance === "symbol";
		ok;
	`)
	if !res.IsBool() || !res.AsBool() {
		t.Fatalf("expected true, got %v", res)
	}

	evalExpectRuntimeErr(t, `new Symbol("x");`, "TypeError")
	evalExpectRuntimeErr(t, `Symbol.keyFor("not-a-symbol");`, "TypeError")
	evalExpectRuntimeErr(t, `"" + Symbol("x");`, "TypeError")
}

func TestSymbolKeysIteratorsAndToStringTag(t *testing.T) {
	res, v := evalScript(t, `
		const k1 = Symbol("k1");
		const k2 = Symbol("k2");
		const obj = { a: 1, [k1]: 10 };
		obj[k2] = 20;

		const keys = Object.keys(obj);
		let forInKeys = [];
		for (const k in obj) forInKeys.push(k);
		const json = JSON.stringify(obj);
		const syms = Object.getOwnPropertySymbols(obj);

		// Custom iterable via [Symbol.iterator]
		const range = {
			from: 1,
			to: 4,
			[Symbol.iterator]() {
				let cur = this.from;
				const end = this.to;
				return {
					next() {
						if (cur <= end) return { value: cur++, done: false };
						return { value: undefined, done: true };
					}
				};
			},
			[Symbol.toStringTag]: "Range"
		};

		let sum = 0;
		for (const x of range) sum += x;
		const spread = [...range];
		const [first, second] = range;
		const fromArr = Array.from(range);

		function* delegator() {
			yield 0;
			yield* range;
			yield 5;
		}
		const delegated = [...delegator()];
		const tag = Object.prototype.toString.call(range);

		JSON.stringify({
			keys,
			forInKeys,
			json,
			symCount: syms.length,
			symMatch: syms[0] === k1 && syms[1] === k2,
			hasK1: k1 in obj,
			sum,
			spread,
			first,
			second,
			fromArr,
			delegated,
			tag
		});
	`)
	got := v.Arena().ReadString(res.RefOffset())
	want := `{"keys":["a"],"forInKeys":["a"],"json":"{\"a\":1}","symCount":2,"symMatch":true,"hasK1":true,"sum":10,"spread":[1,2,3,4],"first":1,"second":2,"fromArr":[1,2,3,4],"delegated":[0,1,2,3,4,5],"tag":"[object Range]"}`
	if got != want {
		t.Fatalf("mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}

func TestDescriptorsGettersSettersAndPrototypes(t *testing.T) {
	res, v := evalScript(t, `
		// Object literal getters/setters + computed accessors
		const dynKey = "computed";
		const box = {
			_v: 10,
			get val() { return this._v * 2; },
			set val(x) { this._v = x; },
			get [dynKey]() { return this._v + 1; }
		};
		const g1 = box.val;
		box.val = 25;
		const g2 = box.val;
		const g3 = box.computed;

		// Object.defineProperty (writable, enumerable, configurable, accessors)
		const target = {};
		Object.defineProperty(target, "ro", { value: 42, writable: false, enumerable: true, configurable: false });
		Object.defineProperty(target, "hidden", { value: 99, writable: true, enumerable: false, configurable: true });
		let accStore = 7;
		Object.defineProperty(target, "acc", {
			get() { return accStore; },
			set(v) { accStore = v * 10; },
			enumerable: true,
			configurable: true
		});
		target.acc = 3;

		const dRo = Object.getOwnPropertyDescriptor(target, "ro");
		const dAcc = Object.getOwnPropertyDescriptor(target, "acc");
		const visKeys = Object.keys(target);
		const allNames = Object.getOwnPropertyNames(target);

		// Object.create(null) & Object.create(proto, props)
		const nullProto = Object.create(null);
		nullProto.a = 1;
		const proto = { greet() { return "hi " + this.name; } };
		const child = Object.create(proto, {
			name: { value: "Jabbur", enumerable: true, writable: true, configurable: true }
		});

		// Object.setPrototypeOf / getPrototypeOf
		const p2 = { extra: 777 };
		Object.setPrototypeOf(child, p2);

		JSON.stringify({
			g1, g2, g3,
			ro: target.ro,
			acc: target.acc,
			dRoWritable: dRo.writable,
			dRoConf: dRo.configurable,
			dAccHasGet: typeof dAcc.get === "function",
			dAccHasSet: typeof dAcc.set === "function",
			visKeys,
			allNames,
			nullProtoIsNull: Object.getPrototypeOf(nullProto) === null,
			childProtoMatch: Object.getPrototypeOf(child) === p2,
			childExtra: child.extra
		});
	`)
	got := v.Arena().ReadString(res.RefOffset())
	want := `{"g1":20,"g2":50,"g3":26,"ro":42,"acc":30,"dRoWritable":false,"dRoConf":false,"dAccHasGet":true,"dAccHasSet":true,"visKeys":["ro","acc"],"allNames":["ro","hidden","acc"],"nullProtoIsNull":true,"childProtoMatch":true,"childExtra":777}`
	if got != want {
		t.Fatalf("mismatch:\ngot:  %s\nwant: %s", got, want)
	}

	// Strict mode write to non-writable throws TypeError
	evalExpectRuntimeErr(t, `
		const o = {};
		Object.defineProperty(o, "x", { value: 1, writable: false });
		o.x = 2;
	`, "TypeError")

	// Strict mode delete of non-configurable throws TypeError
	evalExpectRuntimeErr(t, `
		const o = {};
		Object.defineProperty(o, "x", { value: 1, configurable: false });
		delete o.x;
	`, "TypeError")

	// Getter-only property throws TypeError on write
	evalExpectRuntimeErr(t, `
		const o = { get x() { return 1; } };
		o.x = 2;
	`, "TypeError")

	// Prototype cycle detection throws TypeError
	evalExpectRuntimeErr(t, `
		const a = {};
		const b = Object.create(a);
		Object.setPrototypeOf(a, b);
	`, "TypeError")
}

func TestClassInheritanceSuperPrivateAndTS(t *testing.T) {
	res, v := evalScript(t, `
		interface Greetable<T> {
			greet(): string;
		}

		class Animal<T> implements Greetable<T> {
			static kind: string = "creature";
			static #secretCount: number = 0;
			static nextId(): number {
				Animal.#secretCount++;
				return Animal.#secretCount;
			}

			public readonly id: number = Animal.nextId();
			#name: string;

			constructor(name: string) {
				this.#name = name;
			}

			#format(prefix: string): string {
				return prefix + ":" + this.#name;
			}

			get name(): string { return this.#name; }
			set name(v: string) { this.#name = v; }

			greet(): string {
				return this.#format("Animal");
			}

			static hasBrand(obj: unknown): boolean {
				return #name in (obj as object);
			}

			get [Symbol.toStringTag](): string {
				return "Animal";
			}
		}

		class Dog extends Animal<string> {
			#tricks: string[] = [];
			breed: string;

			constructor(name: string, breed: string) {
				super(name);
				this.breed = breed;
			}

			addTrick(t: string): this {
				this.#tricks.push(t);
				return this;
			}

			greet(): string {
				return super.greet() + " (" + this.breed + ")";
			}

			*[Symbol.iterator]() {
				for (const t of this.#tricks) {
					yield t;
				}
			}

			static isDogLike(x: any): boolean {
				return #tricks in x;
			}
		}

		// Anonymous class expression + Symbol.hasInstance
		const CustomCheck = class {
			static [Symbol.hasInstance](inst: any) {
				return inst && inst.magic === true;
			}
		};

		const d = new Dog("Rex", "Husky");
		d.addTrick("sit").addTrick("roll");
		d.name = "Max";

		const d2 = new Dog("Bolt", "Collie");

		JSON.stringify({
			id1: d.id,
			id2: d2.id,
			staticKind: Dog.kind,
			greet: d.greet(),
			tricks: [...d],
			instDog: d instanceof Dog,
			instAnimal: d instanceof Animal,
			instObject: d instanceof Object,
			hasAnimalBrand: Animal.hasBrand(d),
			hasAnimalBrandPlain: Animal.hasBrand({}),
			isDogLike: Dog.isDogLike(d),
			isDogLikeAnimal: Dog.isDogLike(new Animal("Cat")),
			customInst: ({ magic: true } instanceof CustomCheck),
			customInstFalse: ({ magic: false } instanceof CustomCheck),
			tag: Object.prototype.toString.call(d),
			ownSyms: Object.getOwnPropertySymbols(d).length,
			ownKeys: Object.keys(d)
		});
	`)
	got := v.Arena().ReadString(res.RefOffset())
	want := `{"id1":1,"id2":2,"staticKind":"creature","greet":"Animal:Max (Husky)","tricks":["sit","roll"],"instDog":true,"instAnimal":true,"instObject":true,"hasAnimalBrand":true,"hasAnimalBrandPlain":false,"isDogLike":true,"isDogLikeAnimal":false,"customInst":true,"customInstFalse":false,"tag":"[object Animal]","ownSyms":0,"ownKeys":["id","breed"]}`
	if got != want {
		t.Fatalf("mismatch:\ngot:  %s\nwant: %s", got, want)
	}

	// Calling class constructor without `new` throws TypeError
	evalExpectRuntimeErr(t, `
		class Foo {}
		Foo();
	`, "TypeError")

	// Accessing `this` before `super()` throws ReferenceError
	evalExpectRuntimeErr(t, `
		class Base {}
		class Sub extends Base {
			constructor() {
				this.x = 1;
				super();
			}
		}
		new Sub();
	`, "ReferenceError")

	// Accessing private field on wrong brand throws TypeError
	evalExpectRuntimeErr(t, `
		class Secret {
			#val = 42;
			static peek(o) { return o.#val; }
		}
		Secret.peek({});
	`, "TypeError")

	// Non-callable RHS in instanceof throws TypeError
	evalExpectRuntimeErr(t, `({}) instanceof ({});`, "TypeError")

	// Private identifier outside enclosing class is a compile-time SyntaxError
	if _, err := compiler.Compile(`const x = obj.#secret;`, compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("expected ErrSyntax for undeclared #secret, got: %v", err)
	}
}

func TestClassSymbolGCStressAndBaseImageIsolation(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 * 1024
	img, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}

	// Clone 1: register a global symbol and stress GC with class instances + private fields + symbols.
	v1, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase v1: %v", err)
	}
	res1, err := v1.Eval(`
		const sym = Symbol.for("gc-stress-key");
		class Node {
			#v;
			constructor(v) {
				this.#v = v;
				this[sym] = "tag-" + v;
			}
			get value() { return this.#v; }
		}
		let total = 0;
		let last = null;
		for (let i = 0; i < 400; i++) {
			const n = new Node(i);
			total += n.value;
			last = n;
		}
		total + ":" + last[sym] + ":" + Symbol.keyFor(sym);
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("v1 Eval: %v", err)
	}
	got1 := v1.Arena().ReadString(res1.RefOffset())
	if got1 != "79800:tag-399:gc-stress-key" {
		t.Fatalf("v1 got %q, want 79800:tag-399:gc-stress-key", got1)
	}
	if v1.Arena().GCCount() == 0 {
		t.Fatalf("expected at least 1 GC cycle during stress loop")
	}

	// Clone 2: verify Symbol.for registry is isolated from Clone 1!
	v2, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase v2: %v", err)
	}
	res2, err := v2.Eval(`
		const s = Symbol.for("gc-stress-key");
		Symbol.keyFor(s) === "gc-stress-key" && typeof s === "symbol";
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("v2 Eval: %v", err)
	}
	if !res2.IsBool() || !res2.AsBool() {
		t.Fatalf("v2 expected true, got %v", res2)
	}
}
