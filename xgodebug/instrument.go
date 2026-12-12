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
	"slices"
	"strconv"
)

// These names exist only in the in-memory debug AST; Go identifiers cannot
// contain '$'. User declarations, including shadowed builtins, stay untouched.
const (
	markerImport  = "$xgodebug"
	firstVisit    = "$xgoFirst"
	receiverAlias = "$xgoReceiver"
	caseValue     = "$xgoCaseValue"
)

type fileInstrumenter struct {
	sources      sourceMap
	entries      map[token.Pos]location
	typeSwitches []*ast.TypeSwitchStmt
}

type functionInstrumenter struct {
	*fileInstrumenter
	labels map[string]labelUses
}

type labelUses struct{ jump, control bool }

// instrumentFile maps inserted entry calls back to script locations.
// Type-switch guards must be checked before their case bindings are rewritten.
func instrumentFile(file *ast.File, sources sourceMap, frameworkPath string) (map[token.Pos]location, []*ast.TypeSwitchStmt) {
	if len(sources.lines) == 0 {
		return nil, nil
	}
	m := fileInstrumenter{sources: sources, entries: make(map[token.Pos]location)}
	hasFramework := frameworkPath != "" && slices.ContainsFunc(file.Imports, func(imp *ast.ImportSpec) bool {
		path, err := strconv.Unquote(imp.Path.Value)
		return err == nil && path == frameworkPath
	})
	// Function bodies own their nested closures. Stop here to avoid walking
	// the instrumentation added while visiting a declaration or initializer.
	ast.Inspect(file, func(n ast.Node) bool {
		switch fn := n.(type) {
		case *ast.FuncDecl:
			captureReceiver := hasFramework && fn.Recv != nil && len(fn.Recv.List[0].Names) == 1 && fn.Recv.List[0].Names[0].Name == receiverName
			m.rewriteFunction(fn.Recv, fn.Type, fn.Body, captureReceiver)
		case *ast.FuncLit:
			m.rewriteFunction(nil, fn.Type, fn.Body, false)
		default:
			return true
		}
		return false
	})
	return m.entries, m.typeSwitches
}

func (m *fileInstrumenter) rewriteFunction(recv *ast.FieldList, signature *ast.FuncType, body *ast.BlockStmt, captureReceiver bool) {
	if body == nil {
		return
	}
	beforeNested, beforeSwitches := len(m.entries), len(m.typeSwitches)
	f := functionInstrumenter{fileInstrumenter: m}
	f.scanBody(body, captureReceiver)
	beforeBody := len(m.entries)
	body.List = f.rewriteList(body.List, location{})
	if len(m.entries) == beforeNested {
		m.typeSwitches = m.typeSwitches[:beforeSwitches]
		return
	}

	var prologue []ast.Stmt
	if recv != nil && captureReceiver {
		// Even when only a nested handler has entries, it captures this
		// alias independently of local variables named this.
		prologue = append(prologue, assignment(receiverAlias, token.DEFINE, ast.NewIdent(receiverName)))
	}
	if len(m.entries) != beforeBody {
		if captureReceiver {
			prologue = append(prologue, debugRead(ast.NewIdent(receiverAlias)))
		}
		prologue = appendParameterReads(prologue, recv, signature.Params, signature.Results)
	}
	if len(prologue) > 0 {
		body.List = append(prologue, body.List...)
	}
}

// Nested functions have their own labels. Within this function separate goto
// targets from break/continue targets before inserting any statement entries.
func (f *functionInstrumenter) scanBody(body *ast.BlockStmt, captureReceiver bool) {
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			f.rewriteFunction(nil, n.Type, n.Body, captureReceiver)
			return false
		case *ast.BranchStmt:
			if n.Label == nil {
				break
			}
			if f.labels == nil {
				f.labels = make(map[string]labelUses)
			}
			name := n.Label.Name
			uses := f.labels[name]
			if n.Tok == token.GOTO {
				uses.jump = true
			} else {
				uses.control = true
				n.Label.Name = "$" + name
			}
			f.labels[name] = uses
		}
		return true
	})
}

// Read arguments and named results on entry so ixgo emits their DebugRefs
// even when the body never uses them.
func appendParameterReads(out []ast.Stmt, lists ...*ast.FieldList) []ast.Stmt {
	for _, fields := range lists {
		if fields == nil {
			continue
		}
		for _, field := range fields.List {
			for _, name := range field.Names {
				if name.Name != "_" {
					out = append(out, debugRead(&ast.Ident{NamePos: name.Pos(), Name: name.Name}))
				}
			}
		}
	}
	return out
}

func (f *functionInstrumenter) rewriteList(stmts []ast.Stmt, previous location) []ast.Stmt {
	result := make([]ast.Stmt, 0, len(stmts))
	for _, stmt := range stmts {
		result, previous = f.appendStatement(result, stmt, previous)
	}
	return result
}

func (f *functionInstrumenter) appendStatement(out []ast.Stmt, stmt ast.Stmt, previous location) ([]ast.Stmt, location) {
	target := stmt
	before := len(out)
	out, stmt = f.moveGotoLabels(out, &target)
	if len(out) != before {
		previous = location{} // A goto can skip the preceding statement.
	}
	pos := stmt.Pos()
	loc := f.sources.at(pos)
	switch s := stmt.(type) {
	case *ast.ForStmt, *ast.RangeStmt:
		loop, loc := f.rewriteLoop(stmt, target, loc, previous)
		return append(out, loop), loc
	case *ast.BlockStmt:
		s.List = f.rewriteList(s.List, previous)
		return append(out, target), loc
	case *ast.EmptyStmt:
		return append(out, target), previous
	case *ast.DeclStmt:
		if s.Decl.(*ast.GenDecl).Tok != token.VAR {
			return append(out, target), previous
		}
	case *ast.IfStmt:
		s.Body.List = f.rewriteList(s.Body.List, loc)
		switch otherwise := s.Else.(type) {
		case *ast.BlockStmt:
			otherwise.List = f.rewriteList(otherwise.List, loc)
		case *ast.IfStmt:
			parts, _ := f.appendStatement(nil, otherwise, loc)
			s.Else = &ast.BlockStmt{Lbrace: otherwise.Pos(), List: parts, Rbrace: otherwise.End() - 1}
		}
	case *ast.SwitchStmt:
		f.rewriteClauses(s.Body, loc)
	case *ast.TypeSwitchStmt:
		f.rewriteClauses(s.Body, loc)
		if _, ok := s.Assign.(*ast.AssignStmt); ok {
			f.typeSwitches = append(f.typeSwitches, s)
		}
	case *ast.SelectStmt:
		f.rewriteClauses(s.Body, loc)
	}
	if loc.source != "" && loc != previous {
		out = append(out, &ast.ExprStmt{X: f.entryCall(pos, loc)})
	}
	return append(out, target), loc
}

// Move goto targets ahead of the entry. Keep break/continue labels attached
// to the original statement and return the statement beneath the labels.
func (f *functionInstrumenter) moveGotoLabels(out []ast.Stmt, link *ast.Stmt) ([]ast.Stmt, ast.Stmt) {
	for {
		label, ok := (*link).(*ast.LabeledStmt)
		if !ok {
			return out, *link
		}
		name := label.Label.Name
		uses := f.labels[name]
		if uses.jump {
			out = append(out, &ast.LabeledStmt{Label: label.Label, Colon: label.Colon, Stmt: &ast.EmptyStmt{Semicolon: label.Colon}})
			if !uses.control {
				*link = label.Stmt
				continue
			}
		}
		if uses.control {
			label.Label = ast.NewIdent("$" + name)
		}
		link = &label.Stmt
	}
}

func (f *functionInstrumenter) rewriteClauses(body *ast.BlockStmt, loc location) {
	for _, clause := range body.List {
		var stmts *[]ast.Stmt
		var colon token.Pos
		switch c := clause.(type) {
		case *ast.CaseClause:
			stmts, colon = &c.Body, c.Colon
		case *ast.CommClause:
			stmts, colon = &c.Body, c.Colon
		}
		// XGo maps the case keyword. The colon marks entry into the selected
		// branch, after any receive variables have been assigned.
		if branch := f.sources.at(clause.Pos()); branch.source != "" && branch != loc {
			*stmts = append([]ast.Stmt{&ast.ExprStmt{X: f.entryCall(colon, branch)}}, f.rewriteList(*stmts, branch)...)
		} else {
			*stmts = f.rewriteList(*stmts, loc)
		}
	}
}

// Type-switch variables have different types and lifetimes in each case, but
// all their implicit declarations share the guard position. Make each binding
// explicit at its colon so SSA reports its initial value before the case stop
// and an address taken in another clause cannot hide it.
func rewriteTypeSwitch(s *ast.TypeSwitchStmt) {
	guard := s.Assign.(*ast.AssignStmt)
	name := guard.Lhs[0].(*ast.Ident)
	guard.Lhs[0] = &ast.Ident{NamePos: name.Pos(), Name: caseValue}
	for _, stmt := range s.Body.List {
		c := stmt.(*ast.CaseClause)
		variable := &ast.Ident{NamePos: c.Colon, Name: name.Name}
		declare := &ast.AssignStmt{Lhs: []ast.Expr{variable}, Tok: token.DEFINE, Rhs: []ast.Expr{ast.NewIdent(caseValue)}}
		// A guard need only be used in one case, unlike an ordinary local.
		use := debugRead(ast.NewIdent(name.Name))
		c.Body = append([]ast.Stmt{declare, use}, c.Body...)
	}
}

// Display the first mapped part of the header on every visit. The lexical
// position starts at 'for', before the initializer or iterable is evaluated.
func (f *functionInstrumenter) rewriteLoop(stmt, target ast.Stmt, loc, previous location) (ast.Stmt, location) {
	var body *ast.BlockStmt
	forLoop, _ := stmt.(*ast.ForStmt)
	if forLoop != nil {
		body = forLoop.Body
		if loc.source == "" && forLoop.Init != nil {
			loc = f.sources.at(forLoop.Init.Pos())
		}
		if loc.source == "" && forLoop.Cond != nil {
			loc = f.sources.at(forLoop.Cond.Pos())
		}
	} else {
		r := stmt.(*ast.RangeStmt)
		body = r.Body
		if loc.source == "" {
			loc = f.sources.at(r.Range)
		}
	}
	body.List = f.rewriteList(body.List, loc)
	if loc.source == "" {
		return target, loc
	}
	// Use untyped constants from the instrumentation package so user declarations
	// can shadow true, false and bool, including a loop condition of a defined type.
	var initial ast.Expr = markerMember("True")
	if loc != previous {
		initial = f.entryCall(stmt.Pos(), loc)
	}
	var prologue []ast.Stmt
	before := []ast.Stmt{assignment(firstVisit, token.DEFINE, initial)}
	if forLoop == nil {
		// A range-over-func yield captures this invocation's first-visit
		// flag. Observe its address on both sides to identify its caller,
		// including when an iterator reenters the same source loop.
		cell := func() ast.Stmt {
			return debugRead(&ast.UnaryExpr{Op: token.AND, X: ast.NewIdent(firstVisit)})
		}
		before = append(before, cell())
		prologue = append(prologue, cell())
	}
	// On later visits the loop variables are in scope, even when the
	// condition or opening brace has no source directive of its own.
	if forLoop != nil && forLoop.Cond != nil {
		repeat := f.entryCall(forLoop.Cond.Pos(), loc)
		check := &ast.BinaryExpr{X: ast.NewIdent(firstVisit), Op: token.LOR, Y: repeat}
		test := &ast.BinaryExpr{X: forLoop.Cond, Op: token.EQL, Y: markerMember("True")}
		forLoop.Cond = &ast.BinaryExpr{X: check, Op: token.LAND, Y: test}
	} else {
		repeat := f.entryCall(body.Lbrace, loc)
		check := &ast.IfStmt{
			Cond: &ast.UnaryExpr{Op: token.NOT, X: ast.NewIdent(firstVisit)},
			Body: &ast.BlockStmt{List: []ast.Stmt{&ast.ExprStmt{X: repeat}}},
		}
		prologue = append(prologue, check)
	}
	prologue = append(prologue, assignment(firstVisit, token.ASSIGN, markerMember("False")))
	body.List = append(prologue, body.List...)
	return &ast.BlockStmt{Lbrace: stmt.Pos(), List: append(before, target), Rbrace: target.End() - 1}, loc
}

func (m *fileInstrumenter) entryCall(pos token.Pos, loc location) *ast.CallExpr {
	m.entries[pos] = loc
	return &ast.CallExpr{
		Fun: markerMember("Entry"), Lparen: pos,
		Args:   []ast.Expr{&ast.BasicLit{Kind: token.INT, Value: strconv.Itoa(int(pos))}},
		Rparen: pos, // an empty case ends at this call, just after its colon
	}
}

func assignment(name string, op token.Token, value ast.Expr) *ast.AssignStmt {
	return &ast.AssignStmt{Lhs: []ast.Expr{ast.NewIdent(name)}, Tok: op, Rhs: []ast.Expr{value}}
}

func debugRead(value ast.Expr) ast.Stmt {
	return assignment("_", token.ASSIGN, value)
}

func markerMember(name string) *ast.SelectorExpr {
	return &ast.SelectorExpr{X: ast.NewIdent(markerImport), Sel: ast.NewIdent(name)}
}
