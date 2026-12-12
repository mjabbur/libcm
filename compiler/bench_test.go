package compiler_test

import (
	"testing"

	"github.com/mjabbur/libcm/compiler"
)

func BenchmarkCompiler_Resolve(b *testing.B) {
	src := `
		interface Item { id: number; name: string; score: number; }
		function processItems(items: Item[], threshold: number): number {
			let acc = 0;
			const fns: Array<() => number> = [];
			for (let i = 0; i < items.length; i++) {
				const it = items[i];
				if (it.score >= threshold) {
					fns.push(() => it.score + i);
				}
				try {
					acc += it.id;
				} finally {
					acc += 1;
				}
			}
			for (const fn of fns) {
				acc += fn();
			}
			return acc;
		}
		processItems([{ id: 1, name: "a", score: 10 }], 5);
	`
	opts := compiler.CompileOptions{Mode: compiler.ModeScript, Filename: "bench.ts"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := compiler.Compile(src, opts); err != nil {
			b.Fatalf("Compile: %v", err)
		}
	}
}
