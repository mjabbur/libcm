package compiler_test

import (
	"strings"
	"testing"

	"github.com/mjabbur/libcm/compiler"
)

// Compiler-internal bindings must use names unrepresentable in user source so
// user identifiers can neither collide with them nor be misclassified as
// internal. Previously "$result" collided with the script completion slot and
// "$tmpN" with destructuring temporaries.
func TestWave4InternalNamesDoNotCollideWithUserIdentifiers(t *testing.T) {
	for _, src := range []string{
		`let $result = 5; $result;`,
		`let $tmp1 = 0; let [x] = [1]; x;`,
		`var $tmp0 = 2; $tmp0;`,
		`let $args = 1; $args;`,
	} {
		if _, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
			t.Fatalf("Compile(%q): %v", src, err)
		}
	}
}

// User $-prefixed lexical declarations are ordinary globals; only the
// unrepresentable \x00-prefixed internal names may be excluded.
func TestWave4UserDollarIdentifiersAreGlobalLex(t *testing.T) {
	unit, err := compiler.Compile(`let $x = 1; const $y = 2;`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	joined := strings.Join(unit.Main.GlobalLex, ",")
	if !strings.Contains(joined, "$x") || !strings.Contains(joined, "$y") {
		t.Fatalf("GlobalLex = %q, want user $ identifiers included", joined)
	}
	for _, name := range unit.Main.GlobalLex {
		if strings.HasPrefix(name, "\x00") {
			t.Fatalf("internal name %q leaked into GlobalLex", name)
		}
	}
}
