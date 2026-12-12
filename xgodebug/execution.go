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

	"github.com/goplus/ixgo"
	"github.com/goplus/ixgo/xgodebug/model"
)

// A pending command is either a pause on any goroutine or a step from
// one invocation. A suspended invocation holds a channel instead.
type runControl struct {
	goroutine uint64
	origin    *invocation
	resumed   chan struct{}
	command   string
}

func (c *runControl) reset() {
	if c.resumed != nil {
		close(c.resumed)
	}
	*c = runControl{}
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

// Pause requests a stop before the next executable statement of the bound
// program, replacing any pending step. A breakpoint there takes precedence.
// Repeated requests and requests while stopped or unbound have no effect.
func (d *Debugger) Pause() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pkg != nil && d.control.resumed == nil {
		d.control = runControl{command: model.Pause}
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
	paused := d.control
	if paused.resumed == nil {
		return
	}
	d.control.reset()
	if command != Continue {
		d.control = runControl{goroutine: paused.goroutine, origin: paused.origin, command: command}
	}
}

// Enter tracks invocations with mapped script source. A native
// callback can reenter ixgo on the same goroutine, or start a separate one.
func (d *Debugger) Enter(info *ixgo.FuncInfo) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if fn := d.functions[info.Function]; fn != nil {
		id := ixgo.GoroutineID()
		d.stackTops[id] = &invocation{caller: d.stackTops[id], fn: fn}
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
	frame := d.stackTops[id]
	if frame == nil || frame.fn != fn {
		return
	}
	if frame.caller != nil {
		d.stackTops[id] = frame.caller
		return
	}
	delete(d.stackTops, id)
	if d.control.goroutine == id && d.control.command != "" {
		d.control.reset()
	}
}

// Debug observes SSA debug references. Only statement entries can suspend execution.
func (d *Debugger) Debug(info *ixgo.DebugInfo) {
	d.mu.Lock()
	defer d.mu.Unlock()
	frame := d.stackTops[ixgo.GoroutineID()]
	if frame == nil || frame.fn.name != info.FunctionName() {
		return
	}
	object := info.Object()
	site, ok := frame.fn.refs[debugRefKey{info.Expr, object, info.IsAddr}]
	if !ok {
		return
	}
	if site.callPos.IsValid() {
		frame.scopePos = site.callPos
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

func (d *Debugger) stopReasonLocked(loc location, id uint64, current *invocation) string {
	c := &d.control
	switch {
	case d.breakpoints[loc]:
		return "breakpoint"
	case c.command == model.Pause:
		return model.Pause
	case c.command != "" && c.goroutine == id && current.completesStep(c.command, c.origin):
		return "step"
	}
	return ""
}

func (d *Debugger) onStatement(pos token.Pos) {
	id := ixgo.GoroutineID()
	d.mu.Lock()
	frame := d.stackTops[id]
	loc, ok := frame.visit(pos)
	if !ok || d.config.OnStop == nil {
		d.mu.Unlock()
		return
	}

	// Pause host accounting once, including time behind another stop.
	// Recheck the binding and breakpoint after every unlock.
	pauseBudget := d.config.Pause
	var reason string
	for {
		reason = d.stopReasonLocked(loc, id, frame)
		if reason == "" {
			d.mu.Unlock()
			return
		}
		wait := d.control.resumed
		if pauseBudget == nil && wait == nil {
			break
		}
		d.mu.Unlock()
		if pauseBudget != nil {
			restore := pauseBudget()
			defer restore()
			pauseBudget = nil
		} else {
			<-wait
		}
		d.mu.Lock()
		if d.stackTops[id] != frame {
			d.mu.Unlock()
			return
		}
	}

	resumed := make(chan struct{})
	d.control = runControl{goroutine: id, origin: frame, resumed: resumed}
	pkg := d.pkg
	d.mu.Unlock()

	stop := snapshotStop(pkg, frame, reason)
	select {
	case <-resumed:
		return
	default:
		d.config.OnStop(stop, resumed)
		<-resumed
	}
}
