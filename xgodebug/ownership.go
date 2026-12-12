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
	"go/token"
	"go/types"
	"slices"

	"github.com/goplus/ixgo/internal/ssautil"
	"golang.org/x/tools/go/ssa"
)

// storageOwnership is populated while binding a function and read-only once
// execution starts. Derived addresses share the proof for their allocation.
type storageOwnership map[ssa.Value]bool

func (ownership storageOwnership) inspect(v ssa.Value) bool {
	if private, ok := ownership[v]; ok {
		return private
	}
	var private bool
	switch x := v.(type) {
	case *ssa.FieldAddr:
		private = ownership.inspect(x.X)
	case *ssa.IndexAddr:
		private = ownership.inspect(x.X)
	case *ssa.Slice:
		private = ownership.inspect(x.X)
	case *ssa.Alloc, *ssa.MakeSlice, *ssa.MakeMap:
		private = localUses(v, make(map[ssa.Value]bool))
	default:
		return false
	}
	ownership[v] = private
	return private
}

func localUses(v ssa.Value, seen map[ssa.Value]bool) bool {
	if seen[v] {
		return true
	}
	seen[v] = true
	for use := range ssautil.NonDebugReferrers(v) {
		switch op := use.(type) {
		case *ssa.Lookup, *ssa.Index, *ssa.Range, *ssa.BinOp:
		case *ssa.UnOp:
			if op.Op != token.MUL {
				return false
			}
		case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice:
			if !localUses(use.(ssa.Value), seen) {
				return false
			}
		case *ssa.Store:
			if !storesOnlyThrough(op, v) {
				return false
			}
		case *ssa.MapUpdate:
			if op.Map != v || op.Value == v || op.Key == v {
				return false
			}
		case *ssa.Call:
			if !localCall(&op.Call, v, seen) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// A synchronous script helper can update a caller's local cell without
// sharing it. Native calls and dynamically dispatched calls have unknown uses.
func localCall(call *ssa.CallCommon, v ssa.Value, seen map[ssa.Value]bool) bool {
	if builtin, ok := call.Value.(*ssa.Builtin); ok {
		switch builtin.Name() {
		case "len", "cap", "clear", "delete":
			return len(call.Args) > 0 && call.Args[0] == v
		}
		return false
	}
	fn := call.StaticCallee()
	if fn == nil || fn.Pkg != v.Parent().Pkg || len(fn.Blocks) == 0 || len(fn.Params) != len(call.Args) {
		return false
	}
	for i, arg := range call.Args {
		if arg == v && !localUses(fn.Params[i], seen) {
			return false
		}
	}
	return true
}

// A closure often captures the address of its receiver. Its pointer value is
// still stable if the declaring cell is only initialized, and every closure
// that shares it only reads it. Check even closures without script lines.
func immutableCaptures(functions map[*ssa.Function]bool) map[token.Pos]bool {
	// Membership marks a candidate. Its value becomes true only when a
	// qualifying allocation is found. Any write disqualifies every copy.
	candidates := make(map[token.Pos]bool)
	for fn := range functions {
		for _, cell := range fn.FreeVars {
			candidates[cell.Pos()] = false
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	for fn := range functions {
		for _, cell := range fn.FreeVars {
			if _, candidate := candidates[cell.Pos()]; candidate && !onlyReadsCell(cell, nil, functions) {
				delete(candidates, cell.Pos())
			}
		}
		for _, b := range fn.Blocks {
			for i, ins := range b.Instrs {
				alloc, ok := ins.(*ssa.Alloc)
				if !ok {
					continue
				}
				if _, candidate := candidates[alloc.Pos()]; !candidate {
					continue
				}
				var init *ssa.Store
				if i+1 < len(b.Instrs) {
					init, _ = b.Instrs[i+1].(*ssa.Store)
				}
				// Only a single cell per invocation may be remembered.
				if b == fn.Blocks[0] && onlyReadsCell(alloc, init, functions) {
					candidates[alloc.Pos()] = true
				} else {
					delete(candidates, alloc.Pos())
				}
			}
		}
	}
	return candidates
}

func onlyReadsCell(cell ssa.Value, init *ssa.Store, functions map[*ssa.Function]bool) bool {
	for use := range ssautil.NonDebugReferrers(cell) {
		switch op := use.(type) {
		case *ssa.UnOp:
			if op.Op != token.MUL {
				return false
			}
		case *ssa.Store:
			if op != init || !storesOnlyThrough(op, cell) {
				return false
			}
		case *ssa.MakeClosure:
			fn, ok := op.Fn.(*ssa.Function)
			if !ok || !functions[fn] {
				return false
			}
			for i, binding := range op.Bindings {
				if binding == cell && fn.FreeVars[i].Pos() != cell.Pos() {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// A store through the address leaves it with its owner. Storing the address
// as the value can expose it to other code.
func storesOnlyThrough(store *ssa.Store, addr ssa.Value) bool {
	return store.Addr == addr && store.Val != addr
}

// Even a serial host cannot prevent scripts from sharing memory via
// goroutines, channels or opaque native calls. Keep declarations visible
// without loading live memory when their addresses escape.
// A nil result means any field could be shared.
func escapedClassFields(pkg *ssa.Package, funcs map[*ssa.Function]bool, frameworkPath string) map[*types.Var]bool {
	escaped := make(map[*types.Var]bool)
	var operands [8]*ssa.Value
	for fn := range funcs {
		for ins := range ssautil.Instructions(fn) {
			for _, op := range ins.Operands(operands[:0]) {
				if g, ok := (*op).(*ssa.Global); ok && g.Pkg != pkg && mayPublish(g, ins) {
					// Imported storage can publish a script pointer or callback.
					return nil
				}
			}
			switch x := ins.(type) {
			case *ssa.Go, *ssa.Send, *ssa.Select:
				return nil
			case ssa.CallInstruction:
				if !serialCall(x, funcs, frameworkPath) {
					return nil
				}
			case *ssa.FieldAddr:
				if fieldAddressEscapes(x) {
					st := x.X.Type().Underlying().(*types.Pointer).Elem().Underlying().(*types.Struct)
					escaped[st.Field(x.Field)] = true
				}
			}
		}
	}
	return escaped
}

// Loading or storing through the address leaves the field with its owner.
func fieldAddressEscapes(addr *ssa.FieldAddr) bool {
	for ins := range ssautil.NonDebugReferrers(addr) {
		switch use := ins.(type) {
		case *ssa.UnOp:
			if use.Op == token.MUL {
				continue
			}
		case *ssa.Store:
			if storesOnlyThrough(use, addr) {
				continue
			}
		}
		return true
	}
	return false
}

func serialCall(ins ssa.CallInstruction, funcs map[*ssa.Function]bool, frameworkPath string) bool {
	call := ins.Common()
	if _, ok := call.Value.(*ssa.Builtin); ok {
		return true
	}
	callee := call.StaticCallee()
	if callee == nil {
		return false // an indirect call can carry a receiver or closure
	}
	if funcs[callee] && len(callee.Blocks) > 0 {
		return true
	}
	if callee.Pkg != nil {
		switch callee.Pkg.Pkg.Path() {
		case frameworkPath, statementPackage:
			return true
		}
	}
	for _, arg := range call.Args {
		if !scalarArgument(arg, ins) {
			return false
		}
	}
	// An opaque native result can expose externally owned storage even
	// when the native call takes no arguments.
	result := ins.Value()
	return result == nil || !usedToPublish(result, nil)
}

func usedToPublish(v ssa.Value, except ssa.Instruction) bool {
	if scalarType(v.Type()) {
		return false
	}
	for _, use := range *v.Referrers() {
		if use != except && mayPublish(v, use) {
			return true
		}
	}
	return false
}

// Follow reads from external storage (e.g. os.Args[0]). Storing a script
// object or closure there lets native code reach it outside the scheduler.
func mayPublish(v ssa.Value, use ssa.Instruction) bool {
	switch op := use.(type) {
	case *ssa.DebugRef, *ssa.BinOp:
		return false
	case *ssa.Store:
		return op.Addr != v || !scalarValue(op.Val)
	case *ssa.MapUpdate:
		return op.Map != v || !scalarValue(op.Key) || !scalarValue(op.Value)
	case *ssa.Extract, *ssa.Field, *ssa.FieldAddr, *ssa.Index, *ssa.IndexAddr, *ssa.Lookup, *ssa.UnOp, *ssa.Slice:
		return usedToPublish(use.(ssa.Value), nil)
	default:
		return true
	}
}

func scalarType(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() != types.UnsafePointer && b.Kind() != types.Uintptr
}

func scalarValue(v ssa.Value) bool {
	if boxed, ok := v.(*ssa.MakeInterface); ok {
		v = boxed.X
	}
	c, ok := v.(*ssa.Const)
	return scalarType(v.Type()) || ok && c.IsNil()
}

// The compiler packs variadic arguments (including println's arguments) into
// a fresh array. A call can only receive the scalar values stored there.
func scalarArgument(v ssa.Value, call ssa.CallInstruction) bool {
	if scalarValue(v) {
		return true
	}
	s, ok := v.(*ssa.Slice)
	if !ok {
		return false
	}
	a, ok := s.X.(*ssa.Alloc)
	if !ok || a.Comment != "varargs" || !slices.Equal(*s.Referrers(), []ssa.Instruction{call}) {
		return false
	}
	// Exclude the view passed to this call and check every other use of
	// the backing array for stores of pointers or callbacks.
	return !usedToPublish(a, s)
}
