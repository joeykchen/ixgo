/*
 * Copyright (c) 2026 The GoPlus Authors (goplus.org). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package xgodebug

import (
	"go/ast"
	"go/token"
	"go/types"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/goplus/ixgo/internal/ssautil"
	"github.com/goplus/ixgo/xgobuild"
	"github.com/goplus/mod/modfile"
	"golang.org/x/tools/go/ssa"
)

type location struct {
	source string
	line   int
}

// ixgo reports source expressions at runtime. Each bound SSA function owns
// its own index, including generic instances that share an expression.
type debugRefKey struct {
	expr   ast.Expr
	object types.Object
	isAddr bool
}

type debugSite struct {
	ref  *ssa.DebugRef
	call token.Pos
}

type scriptFunction struct {
	*ssa.Function
	name        string
	refs        map[debugRefKey]debugSite
	locals      map[*types.Var]bool // true when a value remains valid until the next assignment
	private     storageOwnership
	entries     map[token.Pos]location
	class       *scriptClass
	receiverPos token.Pos
}

var lineDirective = regexp.MustCompile(`^//line (.+(\.[^./\\:]+)):([0-9]+)(:[0-9]+)?$`)

// lookupClass is used both when compiling a single file and when reading
// the //line directives of a package compiled by the host.
func (d *Debugger) lookupClass(ext string) (*modfile.Project, bool) {
	p := d.config.Project
	if p == nil {
		return xgobuild.LookupClass(ext)
	}
	if p.Ext == ext || slices.ContainsFunc(p.Works, func(w *modfile.Class) bool {
		return w != nil && w.Ext == ext
	}) {
		return p, true
	}
	return nil, false
}

// Keep source identifiers portable and confined to the host's source root.
// The compiler can emit both native absolute paths and virtual FS paths.
func sourceName(root, name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if filepath.IsAbs(name) {
		if root == "" {
			return ""
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return ""
		}
		name = filepath.ToSlash(rel)
	}
	name = path.Clean(name)
	if !fs.ValidPath(name) || !filepath.IsLocal(name) || strings.Contains(name, ":") {
		return ""
	}
	return name
}

// XGo emits a //line comment immediately above each lowered statement. Some
// comments are indented, which the Go parser does not treat as directives.
// Match physical positions to the comments without changing the input to ixgo.
func (d *Debugger) sourceLines(file *token.File, comments []*ast.CommentGroup, root string) (map[int]location, classLayout) {
	lines := make(map[int]location)
	project := d.config.Project
	mixed := false
	for _, group := range comments {
		for _, comment := range group.List {
			m := lineDirective.FindStringSubmatch(comment.Text)
			if m == nil {
				continue
			}
			line, err := strconv.Atoi(m[3])
			name := sourceName(root, m[1])
			if err != nil || line <= 0 || name == "" {
				continue
			}
			if p, ok := d.lookupClass(modfile.ClassExt(path.Base(name))); ok {
				if project == nil {
					project = p
				} else if project != p {
					mixed = true
				}
			} else if !xgobuild.IsSourceExt(m[2]) && !slices.Contains(d.config.SourceExtensions, m[2]) {
				continue
			}
			lines[file.PositionFor(comment.Pos(), false).Line+1] = location{name, line}
		}
	}
	// Mixed projects share source mapping but have no common receiver layout.
	if mixed {
		return lines, classLayout{}
	}
	return lines, layoutFor(project, d.config.TrustSerialHost)
}

// Walk the local functions whose SSA can run in the interpreter. The host
// can invoke methods directly, and function operands include closures, method
// values and generic instantiations passed around without a static call.
func scriptFunctions(pkg *ssa.Package) map[*ssa.Function]bool {
	seen := make(map[*ssa.Function]bool)
	var visit func(*ssa.Function)
	visit = func(fn *ssa.Function) {
		if fn == nil || seen[fn] {
			return
		}
		seen[fn] = true
		for _, child := range fn.AnonFuncs {
			visit(child)
		}
		var operands [8]*ssa.Value
		for instr := range ssautil.Instructions(fn) {
			for _, operand := range instr.Operands(operands[:0]) {
				callee, ok := (*operand).(*ssa.Function)
				// Instances and bound methods have no SSA package. Their
				// declared object still identifies the defining package.
				if ok && (callee.Pkg == pkg || callee.Object() != nil && callee.Object().Pkg() == pkg.Pkg) {
					visit(callee)
				}
			}
		}
	}
	ssautil.VisitFunctionRoots(pkg, visit)
	// An interface call has no concrete function operand. Its receiver's
	// runtime method set supplies the implementation, including generic instances.
	for _, typ := range pkg.Prog.RuntimeTypes() {
		if types.IsInterface(typ) {
			continue
		}
		for sel := range pkg.Prog.MethodSets.MethodSet(typ).Methods() {
			if sel.Obj().Pkg() == pkg.Pkg {
				visit(pkg.Prog.MethodValue(sel))
			}
		}
	}
	return seen
}

// Index only entry calls retained in the compiled program. An instantiated
// generic function can share token positions with its declaration.
func bindStatements(entries map[token.Pos]location, pkg *ssa.Package, layout classLayout) (map[*ssa.Function]*scriptFunction, map[string][]int) {
	functions := make(map[*ssa.Function]*scriptFunction)
	locations := make(map[string][]int)
	if len(entries) == 0 {
		return functions, locations
	}
	all := scriptFunctions(pkg)
	immutable := immutableCaptures(all)
	classes := inspectClasses(pkg, all, layout)
	for fn := range all {
		var f *scriptFunction
		for instruction := range ssautil.Instructions(fn) {
			call, ok := instruction.(*ssa.Call)
			if !ok {
				continue
			}
			pos := call.Pos()
			loc, mapped := entries[pos]
			if !mapped || !isStatementEntry(call) {
				continue
			}
			if f == nil {
				f = inspectFunction(fn, immutable, classes)
				functions[fn] = f
			}
			f.entries[pos] = loc
			locations[loc.source] = append(locations[loc.source], loc.line)
		}
	}
	for name, rows := range locations {
		slices.Sort(rows)
		locations[name] = slices.Compact(rows)
	}
	return functions, locations
}

func inspectFunction(fn *ssa.Function, immutable map[token.Pos]bool, classes scriptClasses) *scriptFunction {
	f := &scriptFunction{
		Function: fn, name: fn.String(), refs: make(map[debugRefKey]debugSite),
		locals: make(map[*types.Var]bool), private: make(storageOwnership),
		entries: make(map[token.Pos]location),
	}
	if receiver := methodReceiver(fn); receiver != nil {
		f.class = classes[namedBase(receiver.Type())]
		f.receiverPos = receiver.Pos()
	}
	for _, p := range fn.Params {
		if v, ok := p.Object().(*types.Var); ok {
			f.locals[v] = true
		}
	}
	// A lifted local has a DebugRef for each assignment. A declaration
	// without one (e.g. a zero-initialized variable in a loop) can execute
	// again without reporting its new value. A captured or address-taken
	// local can also change in a different invocation or through an alias.
	memory := make(map[token.Pos]bool)
	for _, v := range fn.FreeVars {
		memory[v.Pos()] = true
	}
	var lastRef *ssa.DebugRef
	for inst := range ssautil.Instructions(fn) {
		switch v := inst.(type) {
		case *ssa.Alloc:
			memory[v.Pos()] = true
		case *ssa.Call:
			// ixgo reports DebugRefs but has no hook for the call instruction.
			// Record its lexical position on the preceding executed DebugRef.
			if lastRef != nil {
				var call token.Pos
				if lastRef.Block() == v.Block() && !isStatementEntry(v) {
					call = v.Pos()
				}
				f.bindRef(lastRef, call)
				lastRef = nil
			}
		case *ssa.DebugRef:
			f.bindRef(lastRef, token.NoPos)
			lastRef = v
			obj, ok := v.Object().(*types.Var)
			if !ok || obj.IsField() || obj.Pkg() == nil || obj.Parent() == obj.Pkg().Scope() {
				continue
			}
			f.private.inspect(v.X)
			f.locals[obj] = f.locals[obj] || v.Pos() == obj.Pos()
			if v.IsAddr {
				memory[obj.Pos()] = true
			}
		}
	}
	f.bindRef(lastRef, token.NoPos)
	for v := range f.locals {
		if memory[v.Pos()] {
			f.locals[v] = immutable[v.Pos()]
		}
	}
	return f
}

func (f *scriptFunction) bindRef(ref *ssa.DebugRef, call token.Pos) {
	if ref == nil {
		return
	}
	key := debugRefKey{ref.Expr, ref.Object(), ref.IsAddr}
	site := debugSite{ref, call}
	if prev, ok := f.refs[key]; ok {
		// A source event shared by multiple SSA references can only report
		// an operand or call site that all those references agree on.
		if prev.ref == nil || prev.ref.X != ref.X {
			site.ref = nil
		}
		if prev.call != call {
			site.call = token.NoPos
		}
	}
	f.refs[key] = site
}
