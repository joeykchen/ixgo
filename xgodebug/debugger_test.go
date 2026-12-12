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
	"context"
	"errors"
	"fmt"
	"go/token"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/goplus/ixgo"
	_ "github.com/goplus/ixgo/pkg/strings"
	"github.com/goplus/ixgo/xgobuild"
	_ "github.com/goplus/ixgo/xgobuild/pkg/gsh"
)

func ExampleNew() {
	const src = `package main
func main() {
    x := 1
    x++
}`
	var d *Debugger
	d = New(Config{
		OnStop: func(stop Stop, resumed <-chan struct{}) {
			top := stop.Frames[0]
			fmt.Println(stop.Reason, top.Source, top.Line)
			d.Resume(StepOver)
		},
	})
	defer d.Close()
	d.SetBreakpoints(map[string][]int{"main.xgo": {3}})
	if _, err := d.RunFile(ixgo.NewContext(0), "main.xgo", src, nil); err != nil {
		panic(err)
	}
	// Output:
	// breakpoint main.xgo 3
	// step main.xgo 4
}

type testSession struct {
	*Debugger
	t         *testing.T
	locations map[string][]int
	stops     chan Stop
	done      chan error
	run       func()
}

func startScript(t *testing.T, source string) *testSession {
	t.Helper()
	return prepareScript(t, ixgo.NewContext(0), source, Config{})
}

func prepareScript(t *testing.T, ctx *ixgo.Context, source string, config Config) *testSession {
	t.Helper()
	s := &testSession{t: t, stops: make(chan Stop), done: make(chan error, 1)}
	config.OnLoad = func(lines map[string][]int) { s.locations = lines }
	if config.OnStop == nil {
		config.OnStop = func(stop Stop, resumed <-chan struct{}) {
			select {
			case s.stops <- stop:
			case <-resumed:
			}
		}
	}
	s.Debugger = New(config)
	t.Cleanup(s.Close)
	Install(ctx, s)
	s.load(ctx, source)
	return s
}

func (s *testSession) load(ctx *ixgo.Context, source string) {
	s.t.Helper()
	pkg, bind, err := s.LoadScript(ctx, []byte(source))
	if err != nil {
		s.t.Fatal(err)
	}
	bind()
	s.run = func() {
		_, err := ctx.RunPkg(pkg, "main.go", nil)
		s.done <- err
	}
}

func (s *testSession) configure(points map[string][]int) map[string][]int {
	s.SetBreakpoints(points)
	go s.run()
	return s.locations
}

// Verify that the compiler retained every requested breakpoint.
func (s *testSession) breakAt(file string, lines ...int) {
	s.t.Helper()
	locations := s.configure(map[string][]int{file: lines})[file]
	for _, line := range lines {
		if !slices.Contains(locations, line) {
			s.t.Fatalf("%s:%d missing from executable lines %v", file, line, locations)
		}
	}
}

func (s *testSession) nextStop() Stop {
	s.t.Helper()
	select {
	case stop := <-s.stops:
		return stop
	case err := <-s.done:
		s.t.Fatalf("interpreter exited before the expected stop: %v", err)
	case <-time.After(5 * time.Second):
		s.t.Fatal("timed out waiting for a stop")
	}
	return Stop{}
}

func (s *testSession) expectStop(source string, line int, reason string) Frame {
	s.t.Helper()
	stop := s.nextStop()
	if len(stop.Frames) == 0 || stop.Frames[0].Source != source || stop.Frames[0].Line != line || stop.Reason != reason {
		s.t.Fatalf("stop = %+v, want %s at %s:%d", stop, reason, source, line)
	}
	return stop.Frames[0]
}

func (s *testSession) step(command, file string, line int) Frame {
	s.t.Helper()
	s.Resume(command)
	return s.expectStop(file, line, "step")
}

func (s *testSession) continueToExit() {
	s.t.Helper()
	s.Resume(Continue)
	s.wait()
}

func (s *testSession) wait() {
	s.t.Helper()
	select {
	case stop := <-s.stops:
		s.t.Fatalf("unexpected stop: %+v", stop)
	case err := <-s.done:
		if err != nil {
			s.t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		s.t.Fatal("interpreter did not finish")
	}
}

const twoStatements = `package main
var n int
func main() {
 //line main.xgo:1
 n++
 //line main.xgo:2
 n++
}`

func TestExecutionTrackerAlongsideDebugger(t *testing.T) {
	// Track actual debug references independently of the before-statement stops.
	const source = `package main
var n int
func main() {
//line main.xgo:1:1
    n++
//line main.xgo:2:1
    n++
}`
	ctx := ixgo.NewContext(0)
	var tracked []int
	tracker := ixgo.NewExecutionTracker(func(event ixgo.ExecutionPosition) {
		tracked = append(tracked, event.Position.Line) // zero on clear
	}, ixgo.ExecutionOptions{
		Filter: func(pos token.Position) bool { return pos.Filename == "main.xgo" },
	})
	defer tracker.Close()
	ctx.SetExecutionTracker(tracker)
	s := prepareScript(t, ctx, source, Config{})
	s.breakAt("main.xgo", 1)
	s.expectStop("main.xgo", 1, "breakpoint")
	s.step(StepOver, "main.xgo", 2)
	s.continueToExit()
	if !slices.Equal(tracked, []int{1, 2, 0}) {
		t.Fatalf("execution tracker positions = %v", tracked)
	}
}

func TestResumeFromStopCallback(t *testing.T) {
	var lines []int
	var s *testSession
	s = prepareScript(t, ixgo.NewContext(0), twoStatements, Config{
		OnStop: func(stop Stop, resumed <-chan struct{}) {
			lines = append(lines, stop.Frames[0].Line)
			s.Resume("unknown")
			select {
			case <-resumed:
				t.Error("unknown command resumed the interpreter")
			default:
			}
			s.Resume(StepOver)
			s.Resume(Continue) // A duplicate resume must leave the pending step intact.
			select {
			case <-resumed:
			default:
				t.Error("Resume did not release the stop")
			}
		},
	})
	s.breakAt("main.xgo", 1)
	s.wait()
	if !slices.Equal(lines, []int{1, 2}) {
		t.Fatalf("callback stops = %v", lines)
	}
}

func TestPauseAtNextStatement(t *testing.T) {
	s := startScript(t, twoStatements)
	s.Pause()
	s.Pause()
	go s.run()
	s.expectStop("main.xgo", 1, "pause")
	s.Pause() // A request at an existing stop must not survive resume.
	s.step(StepOver, "main.xgo", 2)
	s.continueToExit()
}

func TestPauseInterruptsStep(t *testing.T) {
	var s *testSession
	var reasons []string
	s = prepareScript(t, ixgo.NewContext(0), twoStatements, Config{
		OnStop: func(stop Stop, _ <-chan struct{}) {
			reasons = append(reasons, stop.Reason)
			s.Resume(StepOut)
			s.Pause()
		},
	})
	s.Pause()
	s.breakAt("main.xgo", 1)
	s.wait()
	if !slices.Equal(reasons, []string{"breakpoint", "pause"}) {
		t.Fatalf("stop reasons = %v", reasons)
	}
}

func TestBreakpointRemovedDuringPause(t *testing.T) {
	var s *testSession
	var pauses, restores int
	s = prepareScript(t, ixgo.NewContext(0), twoStatements, Config{
		Pause: func() func() {
			pauses++
			s.SetBreakpoints(nil)
			return func() { restores++ }
		},
	})
	s.breakAt("main.xgo", 1, 2)
	s.wait()
	if pauses != 1 || restores != 1 {
		t.Fatalf("pauses = %d, restores = %d", pauses, restores)
	}
}

func TestReleaseAndRebind(t *testing.T) {
	for _, action := range []string{"unbind", "close"} {
		t.Run(action, func(t *testing.T) {
			ctx := ixgo.NewContext(ixgo.SupportMultipleInterp)
			s := prepareScript(t, ctx, twoStatements, Config{})
			s.breakAt("main.xgo", 1, 2)
			s.expectStop("main.xgo", 1, "breakpoint")
			if action == "close" {
				s.Close()
			} else {
				s.Unbind()
			}
			s.wait() // The old program must finish without stopping on line 2.

			s.locations = nil
			s.load(ctx, twoStatements)
			go s.run()
			if action == "close" {
				s.wait()
				if s.locations != nil || s.functions != nil {
					t.Fatal("closed debugger retained the new program")
				}
				return
			}
			if !slices.Equal(s.locations["main.xgo"], []int{1, 2}) {
				t.Fatalf("reloaded locations = %v", s.locations)
			}
			s.expectStop("main.xgo", 1, "breakpoint")
			s.SetBreakpoints(nil)
			s.continueToExit()
		})
	}
}

func TestRunFileSources(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		name, root, filename, source string
	}{
		{"registered class", "", "example.gsh", "example.gsh"},
		{"absolute", "", filepath.Join(root, "folder", "main.xgo"), "main.xgo"},
		{"project root", root, filepath.Join(root, "folder", "main.xgo"), "folder/main.xgo"},
		{"outside root", root, filepath.Join(root+"-other", "main.xgo"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var locations map[string][]int
			var stops []int
			var d *Debugger
			d = New(Config{
				SourceRoot: tc.root,
				OnLoad:     func(lines map[string][]int) { locations = lines },
				OnStop: func(stop Stop, _ <-chan struct{}) {
					f := stop.Frames[0]
					if f.Source != tc.source {
						t.Errorf("source = %q", f.Source)
					}
					stops = append(stops, f.Line)
					d.Resume(StepOver)
				},
			})
			defer d.Close()
			d.SetBreakpoints(map[string][]int{tc.source: {1}})
			if _, err := d.RunFile(ixgo.NewContext(0), tc.filename, "n := 1\nn++\n", nil); err != nil {
				t.Fatal(err)
			}
			if tc.source == "" {
				if len(locations) != 0 || len(stops) != 0 {
					t.Fatalf("outside root: %v %v", locations, stops)
				}
			} else if !slices.Equal(locations[tc.source], []int{1, 2}) || !slices.Equal(stops, []int{1, 2}) {
				t.Fatalf("locations %v, stops %v", locations, stops)
			}
			if d.functions != nil {
				t.Fatal("RunFile retained finished program")
			}
		})
	}
}

func TestRunFileCancelAndReuse(t *testing.T) {
	ctx := ixgo.NewContext(0)
	var cancel context.CancelFunc
	ctx.RunContext, cancel = context.WithCancel(t.Context())
	defer cancel()
	project := &xgobuild.Project{Ext: ".local", Class: "App", PkgPaths: []string{"github.com/qiniu/x/gsh"}}
	var d *Debugger
	var stops int
	d = New(Config{
		Project: project,
		OnStop: func(stop Stop, resumed <-chan struct{}) {
			stops++
			if stops == 1 {
				cancel()
				return
			}
			d.Resume(Continue)
		},
	})
	defer d.Close()
	project.Ext = ".changed"
	project.PkgPaths[0] = "other"
	const src = "n := 1\nn++\n"
	d.SetBreakpoints(map[string][]int{"main.local": {1}})
	if _, err := d.RunFile(ctx, "main.local", src, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel while stopped: %v", err)
	}
	ctx.RunContext = nil
	if _, err := d.RunFile(ctx, "main.local", src, nil); err != nil {
		t.Fatal(err)
	}
	if stops != 2 {
		t.Fatalf("got %d stops across two runs", stops)
	}
	if _, ok := xgobuild.LookupClass(".local"); ok {
		t.Fatal("debugger registered a private project globally")
	}
}

func TestSourceProjectSelection(t *testing.T) {
	ctx := ixgo.NewContext(0)
	file, err := ctx.ParseFile("main.go", `package main
//line suite/Case_test.gox:2
var a int
//line task.gsh:3
var b int`)
	if err != nil {
		t.Fatal(err)
	}
	physical := ctx.FileSet.File(file.Pos())
	d := New(Config{TrustSerialHost: true})
	lines, layout := d.sourceLines(physical, file.Comments, "")
	if len(lines) != 2 || layout.project != nil {
		t.Fatalf("mixed frameworks must keep both locations without sharing fields: %v %+v", lines, layout)
	}
	project, _ := xgobuild.LookupClass("_test.gox")
	d = New(Config{Project: project})
	lines, layout = d.sourceLines(physical, file.Comments, "")
	if len(lines) != 1 || lines[3].source != "suite/Case_test.gox" || layout.project == nil {
		t.Fatalf("scoped project: %v %+v", lines, layout)
	}
}

func TestExtraSourceExtension(t *testing.T) {
	const source = `package main
var n int
func main() {
 //line pages\index.page:4:2
 n++
 //line main.xgo:7
 n++
}`
	s := startScript(t, source)
	if got := s.configure(nil); !reflect.DeepEqual(got, map[string][]int{"main.xgo": {7}}) {
		t.Fatalf("default locations = %v", got)
	}
	s.wait()
	s = prepareScript(t, ixgo.NewContext(0), source, Config{SourceExtensions: []string{".page"}})
	s.breakAt("pages/index.page", 4)
	s.expectStop("pages/index.page", 4, "breakpoint")
	s.step(StepOver, "main.xgo", 7)
	s.continueToExit()
}

func TestLineDirective(t *testing.T) {
	loc, ext := parseLineDirective("", `//line v1.2\docs\Case_test.gox:007:0`)
	if loc != (location{"v1.2/docs/Case_test.gox", 7}) || ext != ".gox" {
		t.Fatalf("got %v, %q", loc, ext)
	}
	for _, pos := range []string{"", "0", "-1", "+1", "18446744073709551616", "1:", "1:-2", "1:2:3", "1:2 "} {
		if loc, _ := parseLineDirective("", "//line main.xgo:"+pos); loc.source != "" {
			t.Errorf("accepted position %q", pos)
		}
	}
}

func TestSourceLinesIgnoreStringContentsAndKeepPaths(t *testing.T) {
	const source = "package main\nvar raw = `\n//line false.xgo:9:1\nstring contents\n`\n" +
		"func main() {\n\t//line left/Counter.xgo:2:1\n_ = raw\n\t//line right/Counter.xgo:3:1\n_ = raw\n" +
		"// generated helper\n//line ../outside.xgo:1\n_ = raw\n}"
	s := startScript(t, source)
	want := map[string][]int{"left/Counter.xgo": {2}, "right/Counter.xgo": {3}}
	if got := s.configure(nil); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	s.wait()
}

func TestStepThroughRecursiveCalls(t *testing.T) {
	const source = `package main
var sum int
func walk(n int) {
	//line Walker.xgo:2:1
	if n > 0 {
		//line Walker.xgo:3:1
		walk(n-1)
	}
	//line Walker.xgo:5:1
	sum += n
}
func main() {
	//line main.xgo:10:1
	walk(2)
	//line main.xgo:11:1
	sum++
}
`
	s := startScript(t, source)
	s.breakAt("main.xgo", 10)
	s.expectStop("main.xgo", 10, "breakpoint")
	s.step(StepIn, "Walker.xgo", 2)
	s.step(StepOver, "Walker.xgo", 3)
	s.step(StepIn, "Walker.xgo", 2)
	s.step(StepOver, "Walker.xgo", 3)
	s.step(StepOver, "Walker.xgo", 5)
	s.step(StepOut, "Walker.xgo", 5)
	s.step(StepOut, "main.xgo", 11)
	s.Resume(StepOut)
	s.wait()
}

func TestBreakpointInterruptsStepOver(t *testing.T) {
	const source = `package main
var sum int
func target(n int) {
	//line helper.gox:8:1
	sum += n
}
func main() {
	alias := target
	//line main.xgo:10:1
	alias(42)
	//line main.xgo:11:1
	sum++
}
`
	s := startScript(t, source)
	s.configure(map[string][]int{"main.xgo": {10}, "helper.gox": {8}})
	s.expectStop("main.xgo", 10, "breakpoint")
	s.Resume(StepOver)
	s.expectStop("helper.gox", 8, "breakpoint")
	s.continueToExit()
}

func TestStepIntoInstantiatedFunctionValue(t *testing.T) {
	const src = `package main
var sum int
func add[T ~int](x T) {
	//line helper.gox:4:1
	sum += int(x)
	return
	//line helper.gox:5:1
	sum++
}
func main() {
	callbacks := []func(int){add[int]}
	//line main.xgo:8:1
	callbacks[0](10)
	//line main.xgo:9:1
	sum++
}
`
	s := startScript(t, src)
	locations := s.configure(map[string][]int{"main.xgo": {8}})
	// The generic declaration and instance share a position; the SSA builder
	// discards the unreachable entry after return in both.
	if got := locations["helper.gox"]; !reflect.DeepEqual(got, []int{4}) {
		t.Fatalf("generic function locations = %v, want [4]", got)
	}
	s.expectStop("main.xgo", 8, "breakpoint")
	s.step(StepIn, "helper.gox", 4)
	s.step(StepOut, "main.xgo", 9)
	s.continueToExit()
}

func TestBreakpointInInterfaceDispatchedGenericMethod(t *testing.T) {
	const source = `package main
type Reader interface { Read() int }
type Box[T ~int | ~int64] struct { value T }
func (b Box[T]) Read() int {
	n := int(b.value)
	//line Box.xgo:4
	return n
}
func main() {
	for _, r := range []Reader{Box[int]{3}, &Box[int64]{7}} {
		r.Read()
	}
}`
	s := startScript(t, source)
	s.breakAt("Box.xgo", 4)
	for _, want := range []string{"3", "7"} {
		frame := s.expectStop("Box.xgo", 4, "breakpoint")
		checkFrameValue(t, frame, "n", want)
		s.Resume(Continue)
	}
	s.wait()
}

func TestStepBetweenHostCallbacksAndScript(t *testing.T) {
	const source = `package main
import "strings"
var text string
func main() {
	callback := func(ch rune) rune {
		//line helper.gox:5:1
		return ch+1
	}
	//line main.xgo:10:1
	text = strings.Map(callback, "abc")
	//line main.xgo:11:1
	text += "!"
}
`
	for _, command := range []string{StepIn, StepOver, StepOut} {
		t.Run(command, func(t *testing.T) {
			s := startScript(t, source)
			s.breakAt("main.xgo", 10)
			s.expectStop("main.xgo", 10, "breakpoint")
			s.step(StepIn, "helper.gox", 5)
			// Map invokes the same callback for 'b' and 'c' before returning.
			s.step(command, "main.xgo", 11)
			s.continueToExit()
		})
	}
}

func TestStepIgnoresOtherGoroutinesAndExpiresOnCallbackExit(t *testing.T) {
	const source = `package main
var sum int
func main() {
	start := make(chan int)
	done := make(chan int)
	go func() {
		<-start
		//line Other.xgo:8:1
		sum++
		done <- 1
	}()
	first := func() {
		//line First.xgo:2:1
		start <- 1
		<-done
		//line First.xgo:4:1
		sum++
	}
	second := func() {
		//line Second.xgo:2:1
		sum++
	}
	first()
	second()
}
`
	s := startScript(t, source)
	s.breakAt("First.xgo", 2)
	s.expectStop("First.xgo", 2, "breakpoint")
	s.step(StepIn, "First.xgo", 4)
	// Both callbacks are invoked on the same goroutine by an unmapped caller.
	s.Resume(StepIn)
	s.wait()
}

// Both goroutines reach the same breakpoint. The editor gets one stop at a
// time and can remove the other pending hit while it is inspecting the first.
func TestConcurrentBreakpoint(t *testing.T) {
	const src = `package main
func hit(done chan int, n int) {
	//line helper.gox:3:1
	done <- n
}
func main() {
	done := make(chan int)
	go hit(done, 1)
	go hit(done, 2)
	<-done
	<-done
}
`
	for _, remove := range []bool{false, true} {
		// Wait for both hits before changing the breakpoints. Otherwise the
		// second goroutine might only reach the line after removal.
		paused := make(chan struct{}, 2)
		restored := make(chan struct{}, 2)
		s := prepareScript(t, ixgo.NewContext(0), src, Config{
			Pause: func() func() {
				paused <- struct{}{}
				return func() { restored <- struct{}{} }
			},
		})
		s.breakAt("helper.gox", 3)
		s.expectStop("helper.gox", 3, "breakpoint")
		for range 2 {
			select {
			case <-paused:
			case <-time.After(5 * time.Second):
				t.Fatal("both goroutines must reach the breakpoint")
			}
		}
		if remove {
			s.SetBreakpoints(nil)
		}
		s.Resume(Continue)
		if !remove {
			s.expectStop("helper.gox", 3, "breakpoint")
			s.Resume(Continue)
		}
		s.wait()
		if len(restored) != 2 {
			t.Fatalf("restored %d of 2 paused goroutines", len(restored))
		}
	}
}
