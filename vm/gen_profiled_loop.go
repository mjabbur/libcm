//go:build ignore

// gen_profiled_loop.go derives vm/ops_profiled_gen.go directly from runLoopImpl
// in vm/ops.go, injecting opcode histogram increments while keeping runLoopImpl
// completely untouched (0.0 ns/op overhead in ProfileOff and 0 semantic drift).
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"strings"
)

func main() {
	check := flag.Bool("check", false, "verify ops_profiled_gen.go is up to date without writing")
	flag.Parse()

	generated, err := generateProfiledLoop("ops.go")
	if err != nil {
		fmt.Fprintf(os.Stderr, "gen_profiled_loop: %v\n", err)
		os.Exit(1)
	}

	const outFile = "ops_profiled_gen.go"
	if *check {
		existing, err := os.ReadFile(outFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gen_profiled_loop: read %s: %v\n", outFile, err)
			os.Exit(1)
		}
		if !bytes.Equal(existing, generated) {
			fmt.Fprintf(os.Stderr, "gen_profiled_loop: %s is out of date; run `go generate ./vm`\n", outFile)
			os.Exit(1)
		}
		return
	}

	if err := os.WriteFile(outFile, generated, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "gen_profiled_loop: write %s: %v\n", outFile, err)
		os.Exit(1)
	}
}

func generateProfiledLoop(srcPath string) ([]byte, error) {
	srcBytes, err := os.ReadFile(srcPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", srcPath, err)
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, srcPath, srcBytes, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", srcPath, err)
	}

	var target *ast.FuncDecl
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == "runLoopImpl" && fn.Recv != nil {
			target = fn
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("runLoopImpl not found in %s", srcPath)
	}

	startOff := fset.Position(target.Pos()).Offset
	endOff := fset.Position(target.End()).Offset
	fnSrc := string(srcBytes[startOff:endOff])

	// 1. Rename runLoopImpl -> runLoopProfiled and cache vm.prof once at entry.
	const sigOld = "func (vm *VM) runLoopImpl(stopDepth int) (value.Value, error) {"
	const sigNew = "func (vm *VM) runLoopProfiled(stopDepth int) (value.Value, error) {\n\tprof := vm.prof\n\tprof.hasOpCounts = true"
	if strings.Count(fnSrc, sigOld) != 1 {
		return nil, fmt.Errorf("expected exactly 1 occurrence of runLoopImpl signature, found %d", strings.Count(fnSrc, sigOld))
	}
	fnSrc = strings.Replace(fnSrc, sigOld, sigNew, 1)

	// 2. Inject opcode count increment immediately after primary opcode fetch.
	const fetchOld = "op := compiler.Opcode(code[pc])\n\t\t\tpc++"
	const fetchNew = "op := compiler.Opcode(code[pc])\n\t\t\tpc++\n\t\t\tprof.opCounts[op]++"
	if strings.Count(fnSrc, fetchOld) != 1 {
		return nil, fmt.Errorf("expected exactly 1 primary opcode fetch in runLoopImpl, found %d", strings.Count(fnSrc, fetchOld))
	}
	fnSrc = strings.Replace(fnSrc, fetchOld, fetchNew, 1)

	// 3. Inject opcode counts for the guarded fused runtime lookahead ops (OpAdd / OpSub).
	const fuseAddOld = "if pc < len(code) && compiler.Opcode(code[pc]) == compiler.OpAdd && (stepCount+1)&0x3F != 0 && fuelRem >= 3 {\n\t\t\t\t\t\t\tif n := len(vm.stack); n > 0 {\n\t\t\t\t\t\t\t\tif top := vm.stack[n-1]; top.IsInt32() {\n\t\t\t\t\t\t\t\t\ts := int64(top.AsInt32()) + p\n\t\t\t\t\t\t\t\t\tif s >= math.MinInt32 && s <= math.MaxInt32 {\n\t\t\t\t\t\t\t\t\t\tfuelRem -= 3\n\t\t\t\t\t\t\t\t\t\tstepCount++\n\t\t\t\t\t\t\t\t\t\tpc++"
	const fuseAddNew = fuseAddOld + "\n\t\t\t\t\t\t\t\t\t\tprof.opCounts[compiler.OpAdd]++"
	if strings.Count(fnSrc, fuseAddOld) == 1 {
		fnSrc = strings.Replace(fnSrc, fuseAddOld, fuseAddNew, 1)
	}

	const fuseSubOld = "if pc < len(code) && compiler.Opcode(code[pc]) == compiler.OpSub && (stepCount+1)&0x3F != 0 && fuelRem >= 3 {\n\t\t\t\t\t\tif n := len(vm.stack); n > 0 {\n\t\t\t\t\t\t\tif top := vm.stack[n-1]; top.IsInt32() {\n\t\t\t\t\t\t\t\td := int64(top.AsInt32()) - int64(r)\n\t\t\t\t\t\t\t\tif d >= math.MinInt32 && d <= math.MaxInt32 {\n\t\t\t\t\t\t\t\t\tfuelRem -= 3\n\t\t\t\t\t\t\t\t\tstepCount++\n\t\t\t\t\t\t\t\t\tpc++"
	const fuseSubNew = fuseSubOld + "\n\t\t\t\t\t\t\t\t\tprof.opCounts[compiler.OpSub]++"
	if strings.Count(fnSrc, fuseSubOld) == 1 {
		fnSrc = strings.Replace(fnSrc, fuseSubOld, fuseSubNew, 1)
	}

	// 4. Collect only imports actually referenced inside runLoopImpl.
	usedPkgs := make(map[string]bool)
	ast.Inspect(target, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok {
			usedPkgs[id.Name] = true
		}
		return true
	})

	var stdImports, modImports []string
	for _, imp := range file.Imports {
		pathLit := strings.Trim(imp.Path.Value, `"`)
		pkgName := pathLit
		if idx := strings.LastIndex(pkgName, "/"); idx >= 0 {
			pkgName = pkgName[idx+1:]
		}
		if imp.Name != nil {
			pkgName = imp.Name.Name
		}
		if !usedPkgs[pkgName] {
			continue
		}
		line := fmt.Sprintf("\t%s", imp.Path.Value)
		if imp.Name != nil {
			line = fmt.Sprintf("\t%s %s", imp.Name.Name, imp.Path.Value)
		}
		if strings.Contains(pathLit, ".") {
			modImports = append(modImports, line)
		} else {
			stdImports = append(stdImports, line)
		}
	}

	var buf bytes.Buffer
	buf.WriteString("// Code generated by gen_profiled_loop.go from ops.go (runLoopImpl); DO NOT EDIT.\n\n")
	buf.WriteString("package vm\n\n")
	if len(stdImports) > 0 || len(modImports) > 0 {
		buf.WriteString("import (\n")
		for _, imp := range stdImports {
			buf.WriteString(imp + "\n")
		}
		if len(stdImports) > 0 && len(modImports) > 0 {
			buf.WriteString("\n")
		}
		for _, imp := range modImports {
			buf.WriteString(imp + "\n")
		}
		buf.WriteString(")\n\n")
	}
	buf.WriteString(fnSrc)
	buf.WriteString("\n")

	formatted, err := format.Source(buf.Bytes())
	if err != nil {
		return nil, fmt.Errorf("format generated source: %w", err)
	}
	return formatted, nil
}
