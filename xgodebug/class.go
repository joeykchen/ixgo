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
	"go/types"
	"slices"
	"strings"

	"github.com/goplus/mod/modfile"
	"golang.org/x/tools/go/ssa"
)

const receiverName = "this"

// Additional imports in a classfile project are not framework bases and do
// not inherit its trust. Use only the first package to recognize receivers.
type classLayout struct {
	frameworkPath   string
	project         *modfile.Project
	trustSerialHost bool
}

func newClassLayout(p *modfile.Project, trustSerialHost bool) classLayout {
	if p == nil || len(p.PkgPaths) == 0 {
		return classLayout{}
	}
	return classLayout{p.PkgPaths[0], p, trustSerialHost}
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

func (classes scriptClasses) receiverFields(t types.Type) []classField {
	if class := classes[namedBase(t)]; class != nil {
		return class.fields
	}
	return nil
}

func inspectClasses(pkg *ssa.Package, funcs map[*ssa.Function]bool, layout classLayout) scriptClasses {
	if layout.frameworkPath == "" {
		return nil
	}
	classes := make(scriptClasses)
	for _, member := range pkg.Members {
		if n, ok := member.Type().(*types.Named); ok {
			if class := layout.matchClass(n); class != nil {
				classes[n] = class
			}
		}
	}
	var escaped map[*types.Var]bool
	if len(classes) != 0 && layout.trustSerialHost {
		escaped = escapedClassFields(pkg, funcs, layout.frameworkPath)
	}
	for n, c := range classes {
		classes.collectFields(n, n, escaped)
		slices.SortFunc(c.fields, func(a, b classField) int { return strings.Compare(a.name, b.name) })
	}
	return classes
}

// XGo embeds the framework base first. Never traverse its implementation.
func (l classLayout) matchClass(n *types.Named) *scriptClass {
	st, ok := n.Underlying().(*types.Struct)
	if !ok || st.NumFields() == 0 || !st.Field(0).Embedded() {
		return nil
	}
	base := namedBase(st.Field(0).Type())
	if base == nil || base.Obj().Pkg() == nil || base.Obj().Pkg().Path() != l.frameworkPath {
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

// Direct script fields already have their reflection index. Resolve imported
// and promoted fields by name to preserve visibility and shadowing.
func (classes scriptClasses) collectFields(receiver, owner *types.Named, escaped map[*types.Var]bool) {
	c := classes[receiver]
	project := classes[owner].work == nil
	st := owner.Underlying().(*types.Struct)
	for i := range st.NumFields() {
		field := st.Field(i)
		if field.Embedded() {
			if project {
				continue
			}
			base := namedBase(field.Type())
			if parent := classes[base]; parent != nil && parent.work == nil {
				classes.collectFields(receiver, base, escaped)
			}
			continue
		}
		if field.Name() == "_" || project && classes.isGeneratedLink(field) {
			continue
		}
		var index []int
		readable := escaped != nil && !escaped[field]
		if receiver == owner && field.Pkg() == receiver.Obj().Pkg() {
			if readable {
				index = []int{i}
			}
		} else {
			obj, path, _ := types.LookupFieldOrMethod(receiver, true, receiver.Obj().Pkg(), field.Name())
			if obj != field {
				continue
			}
			if readable && !escaped[receiver.Underlying().(*types.Struct).Field(path[0])] {
				index = path
			}
		}
		c.fields = append(c.fields, classField{field.Name(), shortText(field.Type().String()), index})
	}
}

func (classes scriptClasses) isGeneratedLink(field *types.Var) bool {
	if _, ok := types.Unalias(field.Type()).(*types.Pointer); !ok {
		return false
	}
	link := namedBase(field.Type())
	c := classes[link]
	return c != nil && c.work != nil && c.work.Embedded && field.Name() == link.Obj().Name()
}

func namedBase(t types.Type) *types.Named {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	n, _ := t.(*types.Named)
	return n
}
