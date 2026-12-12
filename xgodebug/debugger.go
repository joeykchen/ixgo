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
// Install [Debugger.Debug], [Debugger.Enter] and [Debugger.Leave] on the ixgo
// context before calling [Debugger.LoadScript] with the generated Go source.
// Call the returned bind function after any SSA optimization and before
// execution. Unbind before replacing or tearing down the program. Close
// ends the session permanently.
package xgodebug

import (
	"go/token"
	"go/types"
	"slices"
	"sync"

	"github.com/goplus/ixgo"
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
	// Project is the classfile configuration used by xgobuild. Its source
	// extensions and class bases are copied when the debugger is created.
	// Leave it nil for ordinary XGo programs.
	Project *modfile.Project

	// SourceExtensions adds file suffixes (including the leading dot)
	// to the project extensions and the built-in .xgo, .gox and .gop.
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
	extensions []string
	classes    classLayout
	onLoad     func(map[string][]int)
	onStop     func(Stop, <-chan struct{})
	pause      func() func()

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
	d := &Debugger{
		extensions: slices.Clone(config.SourceExtensions),
		onLoad:     config.OnLoad,
		onStop:     config.OnStop,
		pause:      config.Pause,
	}
	if config.Project != nil {
		d.configureProject(config.Project, config.TrustSerialHost)
	}
	return d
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

func (d *Debugger) bind(pkg *ssa.Package, entries map[token.Pos]location) {
	functions, locations := bindStatements(entries, pkg, d.classes)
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
	if load := d.onLoad; load != nil {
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
	if reason == "" || d.onStop == nil {
		d.mu.Unlock()
		return
	}
	// Count all waits as one suspension. Recheck the hit after each unlock
	// because a breakpoint or the entire binding can disappear meanwhile.
	if pause := d.pause; pause != nil {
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
		d.onStop(stop, p.resume)
		<-p.resume
	}
}
