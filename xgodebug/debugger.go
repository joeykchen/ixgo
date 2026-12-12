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

// Package xgodebug provides statement breakpoints, stepping and bounded
// variable snapshots for XGo programs interpreted by ixgo.
//
// Use [Debugger.RunFile] for a single XGo file. Hosts with their own build
// pipeline can [Install] an observer once, then call [LoadScript] for each
// build. Unbind before replacing the program. Close ends the session permanently.
package xgodebug

import (
	"context"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"slices"
	"sync"

	"github.com/goplus/ixgo"
	"github.com/goplus/ixgo/xgobuild"
	"github.com/goplus/ixgo/xgodebug/model"
	"github.com/goplus/mod/modfile"
	"golang.org/x/tools/go/ast/astutil"
	"golang.org/x/tools/go/ssa"
)

// Commands for Resume.
const (
	Continue = model.Continue
	StepOver = model.StepOver
	StepIn   = model.StepIn
	StepOut  = model.StepOut
)

type Stop = model.Stop
type Frame = model.Frame
type Variable = model.Variable

// Config describes the source files, class layout and callbacks for one
// debugger. All hooks are optional and run without the debugger lock.
type Config struct {
	// SourceRoot converts absolute source paths inside this directory to
	// relative paths. RunFile defaults to the directory of an absolute input.
	SourceRoot string

	// Project supplies the classfile definition of a single framework.
	// When omitted, the debugger uses xgobuild's registered projects.
	Project *modfile.Project

	// SourceExtensions adds file suffixes (including the leading dot)
	// for generated source maps outside the compiler's registered file types.
	SourceExtensions []string

	// TrustSerialHost permits reading class fields if the host serializes
	// script callbacks and never accesses the fields concurrently. By
	// default only their declarations are shown.
	TrustSerialHost bool

	// OnLoad receives executable lines by source path on each bind.
	OnLoad func(map[string][]int)

	// OnStop runs on the suspended goroutine. It may resume synchronously
	// or deliver the snapshot to a separate event loop. The channel closes
	// on Resume, Unbind or Close. Discard pending events once it closes.
	// Without OnStop, execution never suspends.
	OnStop func(Stop, <-chan struct{})

	// Pause suspends host time accounting during a debugger stop, including
	// time queued behind another stop. Its return value restores accounting
	// on the same goroutine. Use [Debugger.Pause] to request a stop.
	Pause func() func()
}

// Debugger tracks one program at a time. Breakpoint changes, pause, resume
// and shutdown are safe to call from another goroutine or from a callback.
// A stop suspends the goroutine that hit it. Other goroutines continue
// running and queue behind the current stop if they hit a breakpoint.
type Debugger struct {
	config      Config
	mu          sync.Mutex
	breakpoints map[location]bool
	functions   map[*ssa.Function]*scriptFunction
	pkg         *types.Package
	stackTops   map[uint64]*invocation
	control     runControl
	closed      bool
}

// New starts a session without any breakpoints.
func New(config Config) *Debugger {
	config.SourceExtensions = slices.Clone(config.SourceExtensions)
	if config.Project != nil {
		p := *config.Project
		p.PkgPaths = slices.Clone(p.PkgPaths)
		p.Works = cloneEntries(p.Works)
		p.Import = cloneEntries(p.Import)
		p.AutoLambdas = maps.Clone(p.AutoLambdas)
		config.Project = &p
	}
	return &Debugger{config: config}
}

// Class and import entries in a modfile.Project are mutable pointers.
func cloneEntries[T any](src []*T) []*T {
	entries := slices.Clone(src)
	for i, entry := range entries {
		if entry != nil {
			value := *entry
			entries[i] = &value
		}
	}
	return entries
}

// Observer receives expression events during interpreted execution.
type Observer interface {
	Debug(*ixgo.DebugInfo)
}

// Install enables debug metadata and registers the observer before loading
// source. An observer implementing Enter and Leave also receives function
// events. This leaves any execution tracker on ctx in place. A nil observer
// leaves ctx unchanged.
func Install(ctx *ixgo.Context, observer Observer) {
	if observer == nil {
		return
	}
	ctx.SetDebug(observer.Debug)
	if hooks, ok := observer.(interface {
		Enter(*ixgo.FuncInfo)
		Leave(*ixgo.FuncInfo)
	}); ok {
		ctx.SetFuncHook(hooks.Enter, hooks.Leave)
	}
}

const scriptFilename = "main.go"

// LoadScript loads Go source generated by XGo. An observer implementing
// [Debugger.LoadScript] owns loading and binding, even when it returns
// a nil callback.
//
// Otherwise LoadScript uses [ixgo.Context.LoadFile] and adapts the observer's
// optional Bind([]byte, *ssa.Package) method into a callback. A nil observer
// loads the source normally without a callback.
//
// Call a non-nil callback once after SSA transforms and interpreter creation
// succeed, before running the program.
func LoadScript(ctx *ixgo.Context, source []byte, observer Observer) (*ssa.Package, func(), error) {
	if loader, ok := observer.(interface {
		LoadScript(*ixgo.Context, []byte) (*ssa.Package, func(), error)
	}); ok {
		return loader.LoadScript(ctx, source)
	}
	pkg, err := ctx.LoadFile(scriptFilename, source)
	if err != nil {
		return nil, nil, err
	}
	if b, ok := observer.(interface{ Bind([]byte, *ssa.Package) }); ok {
		return pkg, func() { b.Bind(source, pkg) }, nil
	}
	return pkg, nil, nil
}

// RunFile builds and runs one XGo file on a dedicated context, replacing
// its debug and function hooks. Breakpoints survive subsequent runs.
func (d *Debugger) RunFile(ctx *ixgo.Context, filename string, src any, args []string) (int, error) {
	Install(ctx, d)
	compiler := xgobuild.NewContext(ctx)
	compiler.LookupClass = d.config.lookupClass
	source, err := compiler.BuildFile(filename, src)
	if err != nil {
		return 2, err
	}
	root := d.config.SourceRoot
	if root == "" && filepath.IsAbs(filename) {
		root = filepath.Dir(filename)
	}
	pkg, bind, err := d.instrumentAndLoad(ctx, source, root)
	if err != nil {
		return 2, err
	}
	interp, err := ctx.NewInterp(pkg)
	if err != nil {
		return 2, err
	}
	defer interp.UnsafeRelease()
	defer d.Unbind()
	bind()
	if run := ctx.RunContext; run != nil {
		// Abort alone cannot wake an interpreter waiting at a breakpoint.
		// A late cancellation must never release the next program.
		stop := context.AfterFunc(run, func() {
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.pkg == pkg.Pkg {
				interp.Abort()
				d.unbindLocked()
			}
		})
		defer stop()
	}
	return ctx.RunInterp(interp, filename, args)
}

// LoadScript instruments the debug program. The returned callback binds only
// the entries that survive SSA construction and any subsequent optimization.
func (d *Debugger) LoadScript(ctx *ixgo.Context, source []byte) (*ssa.Package, func(), error) {
	return d.instrumentAndLoad(ctx, source, d.config.SourceRoot)
}

func (d *Debugger) instrumentAndLoad(ctx *ixgo.Context, source []byte, root string) (*ssa.Package, func(), error) {
	file, err := ctx.ParseFile(scriptFilename, source)
	if err != nil {
		return nil, nil, err
	}
	sources, layout := d.config.mapSources(ctx.FileSet, file, root)
	entries, switches := instrumentFile(file, sources, layout.frameworkPath)
	if len(entries) != 0 {
		if err := d.installStatementHook(ctx, file); err != nil {
			return nil, nil, err
		}
	}
	if len(switches) != 0 {
		// Check the original guard before adding uses in each case.
		if err := checkTypeSwitchGuards(ctx, file, source); err != nil {
			return nil, nil, err
		}
		for _, s := range switches {
			rewriteTypeSwitch(s)
		}
	}
	pkg, err := ctx.LoadAstFile(file.Name.Name, file)
	if err != nil {
		return nil, nil, err
	}
	return pkg, func() { d.bind(pkg, entries, layout) }, nil
}

const statementPackage = "ixgo.local/debug/statement"
const statementAPI = `package statement
const True = true
const False = false
func Entry(pos int) bool
`

func (d *Debugger) installStatementHook(ctx *ixgo.Context, file *ast.File) error {
	if ctx.SourcePackage(statementPackage) == nil {
		if err := ctx.AddImportFile(statementPackage, "statement.go", statementAPI); err != nil {
			return err
		}
	}
	ctx.RegisterExternal(statementPackage+".Entry", func(pos int) bool {
		d.onStatement(token.Pos(pos))
		return true
	})
	astutil.AddNamedImport(ctx.FileSet, file, markerImport, statementPackage)
	return nil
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
	original, err := ctx.ParseFile(scriptFilename, source)
	if err != nil {
		return err
	}
	_, err = ctx.LoadAstFile(name, original)
	return err
}

func (d *Debugger) bind(pkg *ssa.Package, entries map[token.Pos]location, layout classLayout) {
	functions, locations := bindStatements(pkg, entries, layout)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.unbindLocked()
	d.functions = functions
	d.pkg = pkg.Pkg
	d.stackTops = make(map[uint64]*invocation)
	d.mu.Unlock()
	if load := d.config.OnLoad; load != nil {
		load(locations)
	}
}

// Unbind releases suspended goroutines and program state. Breakpoints
// survive so they can be reused when the program is rebuilt.
func (d *Debugger) Unbind() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.unbindLocked()
}

func (d *Debugger) unbindLocked() {
	d.control.reset()
	d.stackTops = nil
	d.functions = nil
	d.pkg = nil
}

// Close releases the current program and prevents future bindings.
func (d *Debugger) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	d.breakpoints = nil
	d.unbindLocked()
}
