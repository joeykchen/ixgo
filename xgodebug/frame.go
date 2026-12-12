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

	"golang.org/x/tools/go/ssa"
)

const (
	maxStackFrames    = 64
	maxFrameVariables = 64
)

// ixgo only exposes the operand of the DebugRef currently executing. Keep
// those values per invocation, never the pooled ixgo frame or its accessor.
type observation struct {
	ref   *ssa.DebugRef
	value any
}

type invocation struct {
	caller       *invocation
	rangeOwner   *invocation // invocation that owns this yield callback's range statement
	rangeCell    *bool       // first-visit flag of the active range-over-func loop
	fn           *scriptFunction
	statementPos token.Pos // last mapped statement
	scopePos     token.Pos // statement entry or the call where the caller is suspended
	values       map[*types.Var]observation
	receiver     any
}

func (f *invocation) visit(pos token.Pos) (location, bool) {
	if f == nil {
		return location{}, false
	}
	loc, ok := f.fn.entries[pos]
	if !ok {
		return location{}, false
	}
	// A call can change scopePos even when we revisit the same statement.
	f.scopePos = pos
	if f.statementPos != pos {
		// Keep shadowed outer bindings until their lexical scope ends.
		for v := range f.values {
			if scope := v.Parent(); scope != nil && !scope.Contains(pos) {
				delete(f.values, v)
			}
		}
		f.statementPos = pos
	}
	return loc, true
}

func (f *invocation) stackContains(target *invocation) bool {
	for ; f != nil; f = f.caller {
		if f == target {
			return true
		}
	}
	return false
}

func (f *invocation) sourceFrame() *invocation {
	for f.rangeOwner != nil {
		f = f.rangeOwner
	}
	return f
}

// A range body executes in its enclosing source function. Keep its current
// statement and locals, skipping the intervening yield and iterator calls.
func (f *invocation) sourceCaller() *invocation { return f.sourceFrame().caller }

// Step-in follows the physical stack. Step-over and step-out follow
// source frames, which hide the iterator calls around a range body.
func (current *invocation) completesStep(command string, origin *invocation) bool {
	if command == StepIn {
		return current.stackContains(origin) || origin.stackContains(current)
	}
	from, to := origin.sourceFrame(), current.sourceFrame()
	if command == StepOver && from == to {
		return true
	}
	// An iterator can yield back into its caller before it returns. A step
	// over or out must wait for the origin to leave the physical stack.
	if current.stackContains(from) {
		return false
	}
	for caller := from.sourceCaller(); caller != nil; caller = caller.sourceCaller() {
		if caller.sourceFrame() == to {
			return true
		}
	}
	return false
}

func (f *invocation) observe(obj *types.Var, o observation) {
	switch obj.Name() {
	case firstVisit:
		cell, ok := o.value.(*bool)
		if !ok || !o.ref.IsAddr {
			return
		}
		switch o.ref.X.(type) {
		case *ssa.Alloc:
			f.rangeCell = cell
		case *ssa.FreeVar:
			for caller := f.caller; caller != nil; caller = caller.caller {
				if caller.rangeCell == cell {
					f.rangeOwner = caller
					break
				}
			}
		}
		return
	case classReceiver:
		if !o.ref.IsAddr { // the prologue reads the receiver even when a closure captured its cell
			f.receiver = o.value
		}
		return
	}
	stable, local := f.fn.locals[obj]
	if !local {
		return
	}
	// An explicit address of one invocation-wide cell also follows changes
	// made through aliases. An allocation inside a loop can be recreated.
	if o.ref.IsAddr {
		switch v := o.ref.X.(type) {
		case *ssa.FreeVar:
			stable = true
		case *ssa.Alloc:
			stable = v.Block() == f.fn.Blocks[0]
		}
	}
	if !stable {
		return
	}
	if f.values == nil {
		f.values = make(map[*types.Var]observation)
	}
	f.values[obj] = o
}

func (f *invocation) snapshot(values *valueSnapshot, pkg *types.Package) Frame {
	loc := f.fn.entries[f.statementPos]
	source := f.sourceFrame()
	out := Frame{Source: loc.source, Line: loc.line, Function: source.fn.name}
	if source.fn.class != nil {
		out.Receiver = source.fn.class.snapshot(values, source.receiver)
	}
	var buf [maxFrameVariables]*types.Var
	locals := f.visibleLocals(buf[:0], pkg.Scope(), out.Receiver != nil)
	if len(locals) == 0 {
		return out
	}
	out.Variables = make([]Variable, len(locals))
	for i, obj := range locals {
		out.Variables[i] = f.variable(values, obj)
	}
	return out
}

func (f *invocation) variable(values *valueSnapshot, obj *types.Var) Variable {
	for ; f != nil; f = f.rangeOwner {
		if o, ok := f.values[obj]; ok {
			return values.describeRef(obj.Name(), o.value, o.ref.IsAddr, f.fn.private[o.ref.X])
		}
	}
	return Variable{Name: obj.Name(), Type: shortText(obj.Type().String()), Value: "<unavailable>"}
}

// Names is already sorted and unique within a scope. Merge only when
// multiple scopes contribute names, excluding the file's imports.
func localNames(scope, pkgScope *types.Scope) []string {
	var names []string
	merged := false
	for s := scope; s != nil && s.Parent() != pkgScope; s = s.Parent() {
		if len(names) == 0 {
			names = s.Names()
		} else if s.Len() != 0 {
			names = append(names, s.Names()...)
			merged = true
		}
	}
	if merged {
		slices.Sort(names)
		names = slices.Compact(names)
	}
	return names
}

// Resolve bindings before rendering so only visible variables use the budget.
func (f *invocation) visibleLocals(locals []*types.Var, pkgScope *types.Scope, hasReceiver bool) []*types.Var {
	scope := pkgScope.Innermost(f.scopePos)
	body := f.sourceFrame().fn.Syntax()
	for _, name := range localNames(scope, pkgScope) {
		if name == "_" || !token.IsIdentifier(name) {
			continue
		}
		// Resolve each name at the stop position so an unavailable inner
		// variable still shadows the outer binding.
		declaring, binding := scope.LookupParent(name, f.scopePos)
		obj, ok := binding.(*types.Var)
		if !ok || obj.IsField() || declaring == pkgScope || hasReceiver && name == "this" && obj.Pos() == f.fn.receiverPos {
			continue
		}
		if _, known := f.fn.locals[obj]; !known && (body == nil || obj.Pos() < body.Pos() || obj.Pos() >= body.End()) {
			continue
		}
		locals = append(locals, obj)
		if len(locals) == cap(locals) {
			break
		}
	}
	return locals
}

func snapshotStop(pkg *types.Package, frame *invocation, reason string) Stop {
	msg := Stop{Reason: reason}
	values := newValueSnapshot(pkg.Path())
	for ; frame != nil && len(msg.Frames) < maxStackFrames; frame = frame.sourceCaller() {
		if frame.statementPos.IsValid() {
			msg.Frames = append(msg.Frames, frame.snapshot(values, pkg))
		}
	}
	return msg
}
