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
	"reflect"
	"slices"
	"strings"

	"github.com/goplus/ixgo/internal/ssautil"
	"github.com/goplus/mod/modfile"
	"golang.org/x/tools/go/ssa"
)

// Additional imports in a classfile project are not framework bases and do
// not inherit its trust. Use only the first package to recognize receivers.
type classLayout struct {
	pkgPath string
	project *modfile.Project
	serial  bool
}

func layoutFor(p *modfile.Project, serial bool) classLayout {
	if p == nil || len(p.PkgPaths) == 0 {
		return classLayout{}
	}
	return classLayout{p.PkgPaths[0], p, serial}
}

type scriptClass struct {
	work   *modfile.Class // nil for the project itself
	fields []classField
}

type classField struct {
	name, typ string
	index     []int // nil when reading the field could race
}

type scriptClasses map[*types.Named]*scriptClass

func namedBase(t types.Type) *types.Named {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	n, _ := t.(*types.Named)
	return n
}

func methodReceiver(fn *ssa.Function) *types.Var {
	for fn.Parent() != nil {
		fn = fn.Parent()
	}
	return fn.Signature.Recv()
}

// XGo embeds the framework base first. Never traverse its implementation.
func (l classLayout) class(n *types.Named) *scriptClass {
	st, ok := n.Underlying().(*types.Struct)
	if !ok || st.NumFields() == 0 || !st.Field(0).Embedded() {
		return nil
	}
	base := namedBase(st.Field(0).Type())
	if base == nil || base.Obj().Pkg() == nil || base.Obj().Pkg().Path() != l.pkgPath {
		return nil
	}
	name := base.Obj().Name()
	if name == strings.TrimPrefix(l.project.Class, "*") {
		return &scriptClass{}
	}
	if !l.project.Flat {
		for _, w := range l.project.Works {
			if w != nil && name == strings.TrimPrefix(w.Class, "*") {
				return &scriptClass{work: w}
			}
		}
	}
	return nil
}

func inspectClasses(pkg *ssa.Package, funcs map[*ssa.Function]bool, layout classLayout) scriptClasses {
	if layout.pkgPath == "" {
		return nil
	}
	classes := make(scriptClasses)
	for _, member := range pkg.Members {
		if n, ok := member.Type().(*types.Named); ok {
			if class := layout.class(n); class != nil {
				classes[n] = class
			}
		}
	}
	var escaped map[*types.Var]bool
	if len(classes) != 0 && layout.serial {
		escaped = escapedClassFields(pkg, funcs, layout.pkgPath)
	}
	for n, c := range classes {
		classes.collect(n, n, escaped)
		if c.work != nil {
			for field := range n.Underlying().(*types.Struct).Fields() {
				if !field.Embedded() {
					continue
				}
				base := namedBase(field.Type())
				if parent := classes[base]; parent != nil && parent.work == nil {
					classes.collect(n, base, escaped)
				}
			}
		}
		slices.SortFunc(c.fields, func(a, b classField) int { return strings.Compare(a.name, b.name) })
	}
	return classes
}

// Resolve names from the actual receiver so shadowed project fields disappear
// and reflection indices include the embedded project pointer when needed.
func (classes scriptClasses) collect(receiver, owner *types.Named, escaped map[*types.Var]bool) {
	c := classes[receiver]
	st := receiver.Underlying().(*types.Struct)
	for field := range owner.Underlying().(*types.Struct).Fields() {
		if field.Embedded() || field.Name() == "_" {
			continue
		}
		if classes[owner].work == nil && classes.generatedLink(field) {
			continue
		}
		obj, index, _ := types.LookupFieldOrMethod(receiver, true, receiver.Obj().Pkg(), field.Name())
		if obj != field {
			continue
		}
		if escaped == nil || escaped[field] || escaped[st.Field(index[0])] {
			index = nil
		}
		c.fields = append(c.fields, classField{field.Name(), shortText(field.Type().String()), index})
	}
}

func (classes scriptClasses) generatedLink(field *types.Var) bool {
	if _, ok := types.Unalias(field.Type()).(*types.Pointer); !ok {
		return false
	}
	link := namedBase(field.Type())
	c := classes[link]
	return c != nil && c.work != nil && c.work.Embedded && field.Name() == link.Obj().Name()
}

// Even a serial host cannot prevent scripts from sharing memory via
// goroutines, channels or opaque native calls. Keep declarations visible
// without loading live memory when their addresses escape.
// A nil result means any field could be shared.
func escapedClassFields(pkg *ssa.Package, funcs map[*ssa.Function]bool, framework string) map[*types.Var]bool {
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
				if !serialCall(x, funcs, framework) {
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

func serialCall(ins ssa.CallInstruction, funcs map[*ssa.Function]bool, framework string) bool {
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
		case framework, statementPackage:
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

func (c *scriptClass) snapshot(values *valueSnapshot, self any) *Variable {
	v := reflect.ValueOf(self)
	if len(c.fields) == 0 || v.Kind() != reflect.Pointer {
		return nil
	}
	instance := v.Elem()
	if instance.Kind() != reflect.Struct || instance.Type().PkgPath() != values.scriptPackage {
		return nil
	}
	typ := shortText(v.Type().String())
	receiver := &Variable{Name: "this", Type: typ, Value: typ}
	for _, field := range c.fields {
		if values.remaining == 0 || len(receiver.Children) >= maxFrameVariables {
			break
		}
		values.remaining--
		item := Variable{Name: field.name, Type: field.typ, Value: "<unavailable>"}
		if field.index != nil {
			if value, err := instance.FieldByIndexErr(field.index); err == nil {
				item = values.variable(field.name, value, 0, false)
			}
		}
		receiver.Children = append(receiver.Children, item)
	}
	markTruncation(receiver, len(c.fields))
	return receiver
}
