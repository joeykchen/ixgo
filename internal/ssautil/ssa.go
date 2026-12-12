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

// Package ssautil provides common SSA traversals for ixgo and its analysis passes.
package ssautil

import (
	"go/types"
	"iter"

	"golang.org/x/tools/go/ssa"
)

// VisitFunctionRoots visits package-level functions and the declared methods
// of named types. The caller decides how to follow nested and referenced functions.
func VisitFunctionRoots(pkg *ssa.Package, visit func(*ssa.Function)) {
	for _, member := range pkg.Members {
		switch m := member.(type) {
		case *ssa.Function:
			visit(m)
		case *ssa.Type:
			named, ok := m.Type().(*types.Named)
			if !ok {
				continue
			}
			for method := range named.Methods() {
				if fn := pkg.Prog.FuncValue(method); fn != nil {
					visit(fn)
				}
			}
		}
	}
}

// Instructions visits the instructions in block order, including DebugRef.
func Instructions(fn *ssa.Function) iter.Seq[ssa.Instruction] {
	return func(yield func(ssa.Instruction) bool) {
		for _, block := range fn.Blocks {
			for _, ins := range block.Instrs {
				if !yield(ins) {
					return
				}
			}
		}
	}
}

// NonDebugReferrers iterates over v's uses, skipping DebugRef instructions.
// It requires a non-nil v.Referrers().
func NonDebugReferrers(v ssa.Value) iter.Seq[ssa.Instruction] {
	return func(yield func(ssa.Instruction) bool) {
		for _, ref := range *v.Referrers() {
			if _, debug := ref.(*ssa.DebugRef); !debug && !yield(ref) {
				return
			}
		}
	}
}
