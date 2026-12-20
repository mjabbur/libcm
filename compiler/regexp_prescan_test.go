package compiler_test

import (
	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
	"testing"
)

func TestRegExpLookaheadScanners(t *testing.T) {
	cases := []string{
		`class C { r = /[^A-Za-z0-9_-]/g; }`,
		`class C { static r = /[^A-Za-z0-9_-]/g; }`,
		`class C { r = () => /[^A-Za-z0-9_-]/g; }`,
		`class C { r = /[})_,]/; other = 1; }`,
		`class C { r = /=foo/; }`,
		`class C { r = a / b / c; }`,
		`class C { r = (a / b / c); }`,
		`let f = (a = /[^A-Za-z0-9_-]/g) => a;`,
		`let f = (a = /[),]/) => a;`,
		`let { a = /[^A-Za-z0-9_-]/g, ...rest } = {};`,
		`let { a = /[},]/, ...rest } = {};`,
		`let f = (function() { return /[^A-Za-z0-9_-]/g; });`,
	}
	for _, src := range cases {
		t.Run(src, func(t *testing.T) {
			if _, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
				t.Fatalf("compile: %v", err)
			}
		})
	}
}

func TestRegExpLookaheadSemantics(t *testing.T) {
	cases := []struct{ name, src, want string }{
		{"control_headers", `class C { f = () => { let x=true; if (x) /[^A-Za-z0-9_-]/g.test("!") && (x=2); while (false) /a_1/g; for (;false;) /a_1/g; let a=12,b=3; const of=10; const y=of / 2; return [x,(a) / b,y].join(","); }; } new C().f();`, "2,4,5"},
		{"division_and_regexp", `let x=8; class C { r=/[^A-Za-z0-9_-]/g; div=24/3/2; post=x++/2; paren=(24)/3; } let c=new C(); [c.r.test("!"),c.r.test("a"),c.div,c.post,c.paren,x].join(",");`, "true,false,4,4,8,9"},
		{"for_of_regexp", `class C { f = () => { let out = ""; for (const x of /[)]/.exec("a)b")) out += x; return out; }; } new C().f();`, ")"},
		{"property_keyword_division", `class C { f = () => { let obj = {if(x){return x}}; return obj.if(8) / 2; }; } new C().f();`, "4"},
		{"of_identifier", `let of=24; class C { x = of / (2 / 3); } new C().x;`, "36"},
		{"block_regexp", `class C { f = () => { let ok = false; {} /[^A-Za-z0-9_-]/g.test("!") && (ok = true); return ok; }; } new C().f();`, "true"},
		{"object_division", `class C { f = () => ({valueOf(){return 24}}) / 3; } new C().f();`, "8"},
		{"defaults", `let {r=/[^A-Za-z0-9_-]/g,...rest}={}; let f=(a=/[^A-Za-z0-9_-]/g)=>a.test("!"); [r.test("!"),f(),Object.keys(rest).length].join(",");`, "true,true,0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, err := vm.New(libcm.DefaultConfig())
			if err != nil {
				t.Fatal(err)
			}
			got, err := v.Eval(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if err != nil {
				t.Fatal(err)
			}
			if s := v.ToString(got); s != tc.want {
				t.Fatalf("got %s want %s", s, tc.want)
			}
		})
	}
}

func TestRegExpLookaheadForAwaitOf(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	got, err := v.EvalJSON(`class C { f = async function() { let out = ""; for await (const x of /[)]/.exec("a)b")) out += x; return out; }; } return await new C().f();`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatal(err)
	}
	if got != ")" {
		t.Fatalf("got %v, want )", got)
	}
}
