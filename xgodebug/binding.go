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
	"go/constant"
	"go/token"
	"go/types"
	"slices"

	"github.com/goplus/ixgo/internal/ssautil"
	"golang.org/x/tools/go/ssa"
)

type scriptFunction struct {
	*ssa.Function
	name           string
	refs           map[debugRefKey]debugRefSite
	locals         map[*types.Var]bool // true when a value remains valid until the next assignment
	private        storageOwnership
	entries        map[token.Pos]location
	receiverFields []classField
	receiverPos    token.Pos
}

// ixgo reports source expressions at runtime. Each bound SSA function owns
// its own index, including generic instances that share an expression.
type debugRefKey struct {
	expr   ast.Expr
	object types.Object
	isAddr bool
}

type debugRefSite struct {
	ref     *ssa.DebugRef
	callPos token.Pos
}

// Index only entry calls retained in the compiled program. An instantiated
// generic function can share token positions with its declaration.
func bindStatements(pkg *ssa.Package, entries map[token.Pos]location, layout classLayout) (map[*ssa.Function]*scriptFunction, map[string][]int) {
	functions := make(map[*ssa.Function]*scriptFunction)
	locations := make(map[string][]int)
	if len(entries) == 0 {
		return functions, locations
	}
	all := collectScriptFunctions(pkg, func(fn *ssa.Function, call *ssa.Call) {
		pos := call.Pos()
		loc, mapped := entries[pos]
		if !mapped || !isStatementEntry(call) {
			return
		}
		f := functions[fn]
		if f == nil {
			f = &scriptFunction{Function: fn, entries: make(map[token.Pos]location)}
			functions[fn] = f
		}
		f.entries[pos] = loc
		locations[loc.source] = append(locations[loc.source], loc.line)
	})
	if len(functions) == 0 {
		return functions, locations
	}
	// Unmapped helpers can still mutate captured cells or publish fields.
	immutable := immutableCaptures(all)
	classes := inspectClasses(pkg, all, layout)
	for _, f := range functions {
		f.inspect(immutable, classes)
	}
	for name, rows := range locations {
		slices.Sort(rows)
		locations[name] = slices.Compact(rows)
	}
	return functions, locations
}

func isStatementEntry(call *ssa.Call) bool {
	fn := call.Common().StaticCallee()
	if fn == nil || fn.Pkg == nil || fn.Pkg.Pkg.Path() != statementPackage || fn.Name() != "Entry" {
		return false
	}
	id, ok := call.Call.Args[0].(*ssa.Const)
	if !ok {
		return false
	}
	value, exact := constant.Int64Val(id.Value)
	return exact && value == int64(call.Pos())
}

// Walk the local functions whose SSA can run in the interpreter. The host
// can invoke methods directly, and function operands include closures, method
// values and generic instantiations passed around without a static call.
// Report calls during discovery so binding does not rescan every function.
func collectScriptFunctions(pkg *ssa.Package, visitCall func(*ssa.Function, *ssa.Call)) map[*ssa.Function]bool {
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
			if call, ok := instr.(*ssa.Call); ok && visitCall != nil {
				visitCall(fn, call)
			}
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

func (f *scriptFunction) inspect(immutable map[token.Pos]bool, classes scriptClasses) {
	f.name = f.String()
	f.refs = make(map[debugRefKey]debugRefSite)
	f.locals = make(map[*types.Var]bool)
	f.private = make(storageOwnership)
	if receiver := enclosingReceiver(f.Function); receiver != nil {
		f.receiverFields = classes.receiverFields(receiver.Type())
		f.receiverPos = receiver.Pos()
	}
	for _, p := range f.Params {
		if v, ok := p.Object().(*types.Var); ok {
			f.locals[v] = true
		}
	}
	// A lifted local has a DebugRef for each assignment. A declaration
	// without one (e.g. a zero-initialized variable in a loop) can execute
	// again without reporting its new value. A captured or address-taken
	// local can also change in a different invocation or through an alias.
	inMemory := make(map[token.Pos]bool)
	for _, v := range f.FreeVars {
		inMemory[v.Pos()] = true
	}
	for _, block := range f.Blocks {
		f.inspectBlock(block, inMemory)
	}
	for v := range f.locals {
		if inMemory[v.Pos()] {
			f.locals[v] = immutable[v.Pos()]
		}
	}
}

func enclosingReceiver(fn *ssa.Function) *types.Var {
	for fn.Parent() != nil {
		fn = fn.Parent()
	}
	return fn.Signature.Recv()
}

// ixgo only reports DebugRefs. Walking backward within one block pairs a
// reference with the first call before the next reference or statement entry.
func (f *scriptFunction) inspectBlock(block *ssa.BasicBlock, inMemory map[token.Pos]bool) {
	var nextCall token.Pos
	for _, inst := range slices.Backward(block.Instrs) {
		switch v := inst.(type) {
		case *ssa.Alloc:
			inMemory[v.Pos()] = true
		case *ssa.Call:
			nextCall = token.NoPos
			if !isStatementEntry(v) {
				nextCall = v.Pos()
			}
		case *ssa.DebugRef:
			f.bindRef(v, nextCall)
			nextCall = token.NoPos
			obj, ok := v.Object().(*types.Var)
			if !ok || obj.IsField() || obj.Pkg() == nil || obj.Parent() == obj.Pkg().Scope() {
				continue
			}
			f.private.inspect(v.X)
			f.locals[obj] = f.locals[obj] || v.Pos() == obj.Pos()
			if v.IsAddr {
				inMemory[obj.Pos()] = true
			}
		}
	}
}

func (f *scriptFunction) bindRef(ref *ssa.DebugRef, callPos token.Pos) {
	key := debugRefKey{ref.Expr, ref.Object(), ref.IsAddr}
	site := debugRefSite{ref, callPos}
	if prev, ok := f.refs[key]; ok {
		// A source event shared by multiple SSA references can only report
		// an operand or call site that all those references agree on.
		if prev.ref == nil || prev.ref.X != ref.X {
			site.ref = nil
		}
		if prev.callPos != callPos {
			site.callPos = token.NoPos
		}
	}
	f.refs[key] = site
}
