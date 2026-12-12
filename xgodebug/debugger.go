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
// pipeline can [Install] the hooks before [Debugger.LoadScript], then bind
// the optimized program once compilation succeeds. Unbind before replacing
// the program. Close ends the session permanently.
package xgodebug

import (
	"context"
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

	// Pause suspends host execution accounting while waiting for a stop,
	// including time behind another paused goroutine. Its return value
	// restores accounting on the same goroutine.
	Pause func() func()
}

// Debugger tracks one program at a time. Breakpoint changes, resume and
// shutdown are safe to call from another goroutine or from a callback.
// A stop suspends the goroutine that hit it. Other goroutines continue
// running and queue behind the current stop if they hit a breakpoint.
type Debugger struct {
	config      Config
	mu          sync.Mutex
	breakpoints map[location]bool
	functions   map[*ssa.Function]*scriptFunction
	pkg         *types.Package
	stacks      map[uint64]*invocation
	paused      *pause
	step        *pause // origin of the pending step
	closed      bool
}

type pause struct {
	goroutine uint64
	frame     *invocation
	resume    chan struct{}
	command   string // set when the editor steps from this pause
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
// events. This leaves any execution tracker on ctx in place.
func Install(ctx *ixgo.Context, observer Observer) {
	ctx.SetDebug(observer.Debug)
	if hooks, ok := observer.(interface {
		Enter(*ixgo.FuncInfo)
		Leave(*ixgo.FuncInfo)
	}); ok {
		ctx.SetFuncHook(hooks.Enter, hooks.Leave)
	}
}

// RunFile builds and runs one XGo file on a dedicated context, replacing
// its debug and function hooks. Breakpoints survive subsequent runs.
func (d *Debugger) RunFile(ctx *ixgo.Context, filename string, src any, args []string) (int, error) {
	Install(ctx, d)
	compiler := xgobuild.NewContext(ctx)
	compiler.LookupClass = d.lookupClass
	source, err := compiler.BuildFile(filename, src)
	if err != nil {
		return 2, err
	}
	root := d.config.SourceRoot
	if root == "" && filepath.IsAbs(filename) {
		root = filepath.Dir(filename)
	}
	pkg, bind, err := d.loadScript(ctx, source, root)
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

// SetBreakpoints replaces the complete set of source paths and line numbers.
// Paths are relative to the source root and use slash separators.
func (d *Debugger) SetBreakpoints(points map[string][]int) {
	set := make(map[location]bool)
	for file, lines := range points {
		for _, line := range lines {
			set[location{file, line}] = true
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.closed {
		d.breakpoints = set
	}
}

// Resume continues a stop or starts a step. Unknown commands and commands
// received while running are ignored.
func (d *Debugger) Resume(command string) {
	if !model.IsResume(command) {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.resumeLocked(command)
}

// Close releases the current program and prevents future bindings.
func (d *Debugger) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	d.breakpoints = nil
	d.unbindLocked()
}

// Unbind releases suspended goroutines and program state. Breakpoints
// survive so they can be reused when the program is rebuilt.
func (d *Debugger) Unbind() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.unbindLocked()
}

// Enter tracks invocations with mapped script source. A native
// callback can reenter ixgo on the same goroutine, or start a separate one.
func (d *Debugger) Enter(info *ixgo.FuncInfo) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if fn := d.functions[info.Function]; fn != nil {
		id := ixgo.GoroutineID()
		d.stacks[id] = &invocation{caller: d.stacks[id], fn: fn}
	}
}

// Leave pops a mapped invocation and expires steps from completed callbacks.
func (d *Debugger) Leave(info *ixgo.FuncInfo) {
	d.mu.Lock()
	defer d.mu.Unlock()
	fn := d.functions[info.Function]
	if fn == nil {
		return
	}
	id := ixgo.GoroutineID()
	frame := d.stacks[id]
	if frame == nil || frame.fn != fn {
		return
	}
	if frame.caller != nil {
		d.stacks[id] = frame.caller
		return
	}
	delete(d.stacks, id)
	if d.step != nil && d.step.goroutine == id {
		d.step = nil
	}
}

// Debug observes SSA debug references. Only statement entries can suspend execution.
func (d *Debugger) Debug(info *ixgo.DebugInfo) {
	d.mu.Lock()
	defer d.mu.Unlock()
	frame := d.stacks[ixgo.GoroutineID()]
	if frame == nil || frame.fn.name != info.FunctionName() {
		return
	}
	object := info.Object()
	site, ok := frame.fn.refs[debugRefKey{info.Expr, object, info.IsAddr}]
	if !ok {
		return
	}
	if site.call.IsValid() {
		frame.scopePos = site.call
	}
	if site.ref == nil {
		if obj, ok := object.(*types.Var); ok {
			delete(frame.values, obj)
		}
		return
	}
	if obj, value, ok := info.AsVar(); ok {
		frame.observe(obj, observation{site.ref, value})
	}
}

func (d *Debugger) unbindLocked() {
	d.step = nil
	d.resumeLocked(Continue)
	d.stacks = nil
	d.functions = nil
	d.pkg = nil
}

func (d *Debugger) bind(pkg *ssa.Package, entries map[token.Pos]location, layout classLayout) {
	functions, locations := bindStatements(entries, pkg, layout)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.unbindLocked()
	d.functions = functions
	d.pkg = pkg.Pkg
	d.stacks = make(map[uint64]*invocation)
	d.mu.Unlock()
	if load := d.config.OnLoad; load != nil {
		load(locations)
	}
}

func (d *Debugger) resumeLocked(command string) {
	if p := d.paused; p != nil {
		if command != Continue {
			p.command = command
			d.step = p
		}
		d.paused = nil
		close(p.resume)
	}
}

func (d *Debugger) stopReasonLocked(loc location, id uint64, current *invocation) string {
	if d.stacks[id] != current {
		return ""
	}
	if d.breakpoints[loc] {
		return "breakpoint"
	}
	if d.step != nil && d.step.goroutine == id && d.step.reached(current) {
		return "step"
	}
	return ""
}

func (s *pause) reached(current *invocation) bool {
	if s.command == StepIn {
		return current.hasAncestorOrSelf(s.frame) || s.frame.hasAncestorOrSelf(current)
	}
	from, to := s.frame.sourceFrame(), current.sourceFrame()
	if s.command == StepOver && from == to {
		return true
	}
	// An iterator can yield back into its caller before it returns. A step
	// over or out must wait for the origin to leave the physical stack.
	if current.hasAncestorOrSelf(from) {
		return false
	}
	for caller := from.sourceCaller(); caller != nil; caller = caller.sourceCaller() {
		if caller.sourceFrame() == to {
			return true
		}
	}
	return false
}

func (d *Debugger) statement(site int) {
	id := ixgo.GoroutineID()
	d.mu.Lock()
	frame := d.stacks[id]
	loc, ok := frame.visit(token.Pos(site))
	if !ok {
		d.mu.Unlock()
		return
	}
	reason := d.stopReasonLocked(loc, id, frame)
	if reason == "" || d.config.OnStop == nil {
		d.mu.Unlock()
		return
	}
	// Count all waits as one suspension. Recheck the hit after each unlock
	// because a breakpoint or the entire binding can disappear meanwhile.
	if pause := d.config.Pause; pause != nil {
		d.mu.Unlock()
		defer pause()()
		d.mu.Lock()
		reason = d.stopReasonLocked(loc, id, frame)
	}
	for reason != "" && d.paused != nil {
		resume := d.paused.resume
		d.mu.Unlock()
		<-resume
		d.mu.Lock()
		reason = d.stopReasonLocked(loc, id, frame)
	}
	if reason == "" {
		d.mu.Unlock()
		return
	}
	p := &pause{goroutine: id, frame: frame, resume: make(chan struct{})}
	d.paused = p
	d.step = nil
	pkg := d.pkg
	d.mu.Unlock()

	stop := stopped(pkg, frame, reason)
	select {
	case <-p.resume:
		return
	default:
		d.config.OnStop(stop, p.resume)
		<-p.resume
	}
}
