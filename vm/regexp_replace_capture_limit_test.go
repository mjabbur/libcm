package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
)

func TestRegExpReplaceCaptureLimit(t *testing.T) {
	cases := []struct{ name, src, want string }{
		{"at-limit-callback", `
   let reads = 0;
   let r = /a/;
   r.exec = function() {
     let m = {0:'a', index:0, length:10001};
     Object.defineProperty(m, '10000', {get() { reads++; return 'last'; }});
     return m;
   };
   let result = RegExp.prototype[Symbol.replace].call(r, 'a', function() {
     return arguments.length + ':' + arguments[10000];
   });
   result + ':' + reads;
  `, "10003:last:1"},
		{"over-limit-callback", `
   let called = false;
   let r = /a/;
   r.exec = function() { return {0:'a', index:0, length:10002}; };
   let threw = false;
   try { RegExp.prototype[Symbol.replace].call(r, 'a', function() { called = true; }); }
   catch (e) { threw = e instanceof RangeError; }
   [threw, called].join(',');
  `, "true,false"},
		{"over-limit-string", `
   let r = /a/;
   r.exec = function() { return {0:'a', index:0, length:10002}; };
   let threw = false;
   try { RegExp.prototype[Symbol.replace].call(r, 'a', '$1'); }
   catch (e) { threw = e instanceof RangeError; }
   threw;
  `, "true"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := evalWaveB(t, tc.src, libcm.DefaultConfig(), 0)
			if err != nil || got != tc.want {
				t.Fatalf("got %q, err %v; want %q", got, err, tc.want)
			}
		})
	}
}
