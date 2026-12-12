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
	"strconv"

	"github.com/goplus/ixgo"
	"golang.org/x/tools/go/ast/astutil"
	"golang.org/x/tools/go/ssa"
)

const statementPackage = "ixgo.local/debug/statement"
const statementAPI = `package statement
const True = true
const False = false
func Entry(pos int) bool
`

// These names exist only in the in-memory debug AST; Go identifiers cannot
// contain '$'. User declarations, including shadowed builtins, stay untouched.
const markerImport = "$xgodebug"
const firstVisit = "$xgoFirst"
const classReceiver = "$xgoReceiver"
const caseValue = "$xgoCaseValue"

// LoadScript instruments the debug program. The returned callback binds only
// the entries that survive SSA construction and any subsequent optimization.
func (d *Debugger) LoadScript(ctx *ixgo.Context, source []byte) (*ssa.Package, func(), error) {
	return d.loadScript(ctx, source, d.config.SourceRoot)
}

func (d *Debugger) loadScript(ctx *ixgo.Context, source []byte, root string) (*ssa.Package, func(), error) {
	file, err := ctx.ParseFile("main.go", source)
	if err != nil {
		return nil, nil, err
	}
	physical := ctx.FileSet.File(file.Pos())
	lines, layout := d.sourceLines(physical, file.Comments, root)
	m := statementBuilder{file: physical, lines: lines}
	if len(m.lines) > 0 {
		m.entries = make(map[token.Pos]location)
		m.instrument(file, layout.pkgPath)
	}
	if len(m.entries) > 0 {
		if ctx.SourcePackage(statementPackage) == nil {
			if err := ctx.AddImportFile(statementPackage, "statement.go", statementAPI); err != nil {
				return nil, nil, err
			}
		}
		ctx.RegisterExternal(statementPackage+".Entry", func(pos int) bool { d.statement(pos); return true })
		astutil.AddNamedImport(ctx.FileSet, file, markerImport, statementPackage)
		if len(m.typeSwitches) != 0 {
			// Go checks whether the original guard is used across all its
			// cases. Keep that diagnostic before introducing debugger uses.
			if err := checkTypeSwitchGuards(ctx, file, source); err != nil {
				return nil, nil, err
			}
			for _, s := range m.typeSwitches {
				bindTypeSwitch(s)
			}
		}
	}
	pkg, err := ctx.LoadAstFile(file.Name.Name, file)
	if err != nil {
		return nil, nil, err
	}
	entries := m.entries
	return pkg, func() { d.bind(pkg, entries, layout) }, nil
}

func checkTypeSwitchGuards(ctx *ixgo.Context, file *ast.File, source []byte) error {
	name := file.Name.Name
	// A partial check in non-strict mode could print warnings again on retry.
	if ctx.Mode&ixgo.EnableNoStrict == 0 {
		check := ixgo.SourcePackage{Context: ctx, Package: types.NewPackage(name, name), Files: []*ast.File{file}}
		if err := check.Load(); err == nil {
			return nil
		}
	}
	// The full loader knows about custom builtins and embed data. It can add
	// initializers to the AST, so validate a fresh copy before instrumenting.
	original, err := ctx.ParseFile("main.go", source)
	if err != nil {
		return err
	}
	_, err = ctx.LoadAstFile(name, original)
	return err
}

func (m *statementBuilder) instrument(file *ast.File, framework string) {
	hasFramework := framework != "" && slices.ContainsFunc(file.Imports, func(imp *ast.ImportSpec) bool {
		return imp.Path.Value == strconv.Quote(framework)
	})
	// Function bodies own their nested closures. Stop here to avoid walking
	// the instrumentation added while visiting a declaration or initializer.
	ast.Inspect(file, func(n ast.Node) bool {
		switch fn := n.(type) {
		case *ast.FuncDecl:
			receiver := hasFramework && fn.Recv != nil && len(fn.Recv.List[0].Names) == 1 && fn.Recv.List[0].Names[0].Name == "this"
			m.function(fn.Recv, fn.Type, fn.Body, receiver)
		case *ast.FuncLit:
			m.function(nil, fn.Type, fn.Body, false)
		default:
			return true
		}
		return false
	})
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

type statementBuilder struct {
	file         *token.File
	lines        map[int]location
	entries      map[token.Pos]location
	typeSwitches []*ast.TypeSwitchStmt
}

type functionStatements struct {
	*statementBuilder
	labels map[string]labelUses
}

type labelUses struct{ jump, control bool }

func (m *statementBuilder) function(recv *ast.FieldList, signature *ast.FuncType, body *ast.BlockStmt, receiver bool) {
	if body == nil {
		return
	}
	beforeNested, beforeSwitches := len(m.entries), len(m.typeSwitches)
	f := functionStatements{statementBuilder: m}
	f.scan(body, receiver)
	beforeBody := len(m.entries)
	body.List = f.list(body.List, location{})
	if len(m.entries) == beforeNested {
		m.typeSwitches = m.typeSwitches[:beforeSwitches]
		return
	}

	var prologue []ast.Stmt
	if recv != nil && receiver {
		// Even when only a nested handler has entries, it captures this
		// alias independently of local variables named this.
		prologue = append(prologue, assignment(classReceiver, token.DEFINE, ast.NewIdent("this")))
	}
	if len(m.entries) != beforeBody {
		if receiver {
			prologue = append(prologue, debugRead(ast.NewIdent(classReceiver)))
		}
		prologue = appendParameterReads(prologue, recv, signature.Params, signature.Results)
	}
	if len(prologue) > 0 {
		body.List = append(prologue, body.List...)
	}
}

// Nested functions have their own labels. Within this function separate goto
// targets from break/continue targets before inserting any statement entries.
func (f *functionStatements) scan(body *ast.BlockStmt, receiver bool) {
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			f.function(nil, n.Type, n.Body, receiver)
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

func (f *functionStatements) loc(pos token.Pos) location {
	return f.lines[f.file.PositionFor(pos, false).Line]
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

func (f *functionStatements) entry(pos token.Pos, loc location) *ast.CallExpr {
	f.entries[pos] = loc
	return &ast.CallExpr{
		Fun: markerMember("Entry"), Lparen: pos,
		Args:   []ast.Expr{&ast.BasicLit{Kind: token.INT, Value: strconv.Itoa(int(pos))}},
		Rparen: pos, // an empty case ends at this call, just after its colon
	}
}

func (f *functionStatements) list(stmts []ast.Stmt, previous location) []ast.Stmt {
	result := make([]ast.Stmt, 0, len(stmts))
	for _, stmt := range stmts {
		result, previous = f.appendStatement(result, stmt, previous)
	}
	return result
}

// Move goto targets ahead of the entry. Keep break/continue labels attached
// to the original statement and return the statement beneath the labels.
func (f *functionStatements) moveGotoLabels(out []ast.Stmt, link *ast.Stmt) ([]ast.Stmt, ast.Stmt) {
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

func (f *functionStatements) appendStatement(out []ast.Stmt, stmt ast.Stmt, previous location) ([]ast.Stmt, location) {
	target := stmt
	before := len(out)
	out, stmt = f.moveGotoLabels(out, &target)
	if len(out) != before {
		previous = location{} // A goto can skip the preceding statement.
	}
	pos := stmt.Pos()
	loc := f.loc(pos)
	switch s := stmt.(type) {
	case *ast.ForStmt, *ast.RangeStmt:
		loop, loc := f.loop(stmt, target, previous)
		return append(out, loop), loc
	case *ast.BlockStmt:
		s.List = f.list(s.List, previous)
		return append(out, target), loc
	case *ast.EmptyStmt:
		return append(out, target), previous
	case *ast.DeclStmt:
		if s.Decl.(*ast.GenDecl).Tok != token.VAR {
			return append(out, target), previous
		}
	case *ast.IfStmt:
		s.Body.List = f.list(s.Body.List, loc)
		switch otherwise := s.Else.(type) {
		case *ast.BlockStmt:
			otherwise.List = f.list(otherwise.List, loc)
		case *ast.IfStmt:
			parts, _ := f.appendStatement(nil, otherwise, loc)
			s.Else = &ast.BlockStmt{Lbrace: otherwise.Pos(), List: parts, Rbrace: otherwise.End() - 1}
		}
	case *ast.SwitchStmt:
		f.clauses(s.Body, loc)
	case *ast.TypeSwitchStmt:
		f.clauses(s.Body, loc)
		if _, ok := s.Assign.(*ast.AssignStmt); ok {
			f.typeSwitches = append(f.typeSwitches, s)
		}
	case *ast.SelectStmt:
		f.clauses(s.Body, loc)
	}
	if loc.source != "" && loc != previous {
		out = append(out, &ast.ExprStmt{X: f.entry(pos, loc)})
	}
	return append(out, target), loc
}

// Type-switch variables have different types and lifetimes in each case, but
// all their implicit declarations share the guard position. Make each binding
// explicit at its colon so SSA reports its initial value before the case stop
// and an address taken in another clause cannot hide it.
func bindTypeSwitch(s *ast.TypeSwitchStmt) {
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

func (f *functionStatements) clauses(body *ast.BlockStmt, loc location) {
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
		if branch := f.loc(clause.Pos()); branch.source != "" && branch != loc {
			*stmts = append([]ast.Stmt{&ast.ExprStmt{X: f.entry(colon, branch)}}, f.list(*stmts, branch)...)
		} else {
			*stmts = f.list(*stmts, loc)
		}
	}
}

// XGo can place the source directive between 'for' and its header.
// Look for the first mapped part of the header and the repeat site.
func (f *functionStatements) loopPositions(stmt ast.Stmt) (pos, again token.Pos, body *ast.BlockStmt) {
	pos = stmt.Pos()
	switch s := stmt.(type) {
	case *ast.ForStmt:
		body = s.Body
		if s.Init != nil && f.loc(pos).source == "" {
			pos = s.Init.Pos()
		}
		if s.Cond != nil {
			again = s.Cond.Pos()
			if f.loc(pos).source == "" {
				pos = again
			}
		}
	case *ast.RangeStmt:
		body, again = s.Body, s.Body.Lbrace
		if f.loc(pos).source == "" {
			pos = s.Range
		}
	}
	return pos, again, body
}

// Visit the header before evaluating init or the iterable. Later visits
// happen at each condition check or successful range iteration.
func (f *functionStatements) loop(stmt, target ast.Stmt, previous location) (ast.Stmt, location) {
	pos, again, body := f.loopPositions(stmt)
	loc := f.loc(pos)
	body.List = f.list(body.List, loc)
	if loc.source == "" {
		return target, loc
	}
	// Use untyped constants from the instrumentation package so user declarations
	// can shadow true, false and bool, including a loop condition of a defined type.
	var initial ast.Expr = markerMember("True")
	if loc != previous {
		initial = f.entry(pos, loc)
	}
	var prologue []ast.Stmt
	before := []ast.Stmt{assignment(firstVisit, token.DEFINE, initial)}
	if _, ranged := stmt.(*ast.RangeStmt); ranged {
		// A range-over-func yield captures this invocation's first-visit
		// flag. Observe its address on both sides to identify its caller,
		// including when an iterator reenters the same source loop.
		cell := func() ast.Stmt {
			return debugRead(&ast.UnaryExpr{Op: token.AND, X: ast.NewIdent(firstVisit)})
		}
		before = append(before, cell())
		prologue = append(prologue, cell())
	}
	if !again.IsValid() {
		// A for without a condition repeats at the body, after init and post.
		// Resolve loop variables there while reporting the original header line.
		again = body.Lbrace
	} else if f.loc(again) != loc {
		again = pos
	}
	repeat := f.entry(again, loc)
	if s, ok := stmt.(*ast.ForStmt); ok && s.Cond != nil {
		check := &ast.BinaryExpr{X: ast.NewIdent(firstVisit), Op: token.LOR, Y: repeat}
		test := &ast.BinaryExpr{X: s.Cond, Op: token.EQL, Y: markerMember("True")}
		s.Cond = &ast.BinaryExpr{X: check, Op: token.LAND, Y: test}
	} else {
		check := &ast.IfStmt{
			Cond: &ast.UnaryExpr{Op: token.NOT, X: ast.NewIdent(firstVisit)},
			Body: &ast.BlockStmt{List: []ast.Stmt{&ast.ExprStmt{X: repeat}}},
		}
		prologue = append(prologue, check)
	}
	prologue = append(prologue, assignment(firstVisit, token.ASSIGN, markerMember("False")))
	body.List = append(prologue, body.List...)
	return &ast.BlockStmt{Lbrace: pos, List: append(before, target), Rbrace: target.End() - 1}, loc
}
