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
	"fmt"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/goplus/ixgo"
	_ "github.com/goplus/ixgo/pkg/embed"
	"github.com/goplus/ixgo/xgobuild"
)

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
	config := Config{TrustSerialHost: true}
	sources, layout := config.mapSources(ctx.FileSet, file, "")
	if len(sources.lines) != 2 || layout.project != nil {
		t.Fatalf("mixed frameworks must keep both locations without sharing fields: %v %+v", sources.lines, layout)
	}
	project, _ := xgobuild.LookupClass("_test.gox")
	config = Config{Project: project}
	sources, layout = config.mapSources(ctx.FileSet, file, "")
	if len(sources.lines) != 1 || sources.at(file.Decls[0].Pos()).source != "suite/Case_test.gox" || layout.project == nil {
		t.Fatalf("scoped project: %v %+v", sources.lines, layout)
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

func breakInXGo(t *testing.T, script string, lines ...int) *testSession {
	t.Helper()
	src, err := xgobuild.BuildFile(ixgo.NewContext(0), "main.xgo", script)
	if err != nil {
		t.Fatal(err)
	}
	s := startScript(t, string(src))
	s.breakAt("main.xgo", lines...)
	return s
}

func TestBreakpointBeforeIndexPanic(t *testing.T) {
	for _, tt := range []struct{ name, statement string }{
		{"assignment", "n := this.items[7]\n sink = n"},
		{"for initializer", "for i := this.items[7]; i < 3; i++ { sink += i }"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const script = `package main
type Counter struct { items []int }
var sink int
func (this *Counter) run() {
 %s
}
func main() {
 defer func(){ if recover() == nil {panic("wanted index panic")} }()
 (&Counter{items: []int{1}}).run()
}`
			s := breakInXGo(t, fmt.Sprintf(script, tt.statement), 5)
			s.expectStop("main.xgo", 5, "breakpoint")
			s.continueToExit()
		})
	}
}

func TestForHeaderBreakpointAndStep(t *testing.T) {
	const script = `package main
var total int
func count(start %s) {
 for i := %s; i < 3; i++ {
   total += i
 }
 total++
}
func main() { count(%s) }`
	for _, tt := range []struct {
		name, param, init, arg string
		continueFromInit       bool
	}{
		{"simple", "int", "start", "0", false},
		{"step over index", "[]int", "start[0]", "[]int{0}", false},
		{"continue from index", "[]int", "start[0]", "[]int{0}", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := breakInXGo(t, fmt.Sprintf(script, tt.param, tt.init, tt.arg), 4)
			for i := 0; i <= 3; i++ {
				top := s.expectStop("main.xgo", 4, "breakpoint")
				if i == 0 {
					// The initializer has not executed on the first visit.
					namedVariable(t, top.Variables, "start")
					for _, v := range top.Variables {
						if v.Name == "i" {
							t.Fatalf("loop variable already in scope before initializer: %+v", v)
						}
					}
				} else if v := namedVariable(t, top.Variables, "i"); v.Value != strconv.Itoa(i) {
					t.Fatalf("header visit %d: %+v", i, v)
				}
				if i == 0 && tt.continueFromInit {
					s.Resume(Continue)
					continue
				}
				s.Resume(StepOver)
				if i < 3 {
					s.expectStop("main.xgo", 5, "step")
					s.Resume(Continue)
				}
			}
			s.expectStop("main.xgo", 7, "step")
			s.continueToExit()
		})
	}
}

func TestLoopHeaderScope(t *testing.T) {
	const script = `package main
var sink int
func main() {
 i := 99
 %s {
  sink = i
  if i < 2 {
   continue
  }
  break
 }
 sink = i
}`
	// A function literal can move the condition or opening brace to a
	// different generated line. Only the initial stop sees the outer i.
	for _, header := range []string{
		"for i := 0; ; i++",
		"for i := func() int {\n return 0\n }(); i < 3; i++",
		"for _, i := range func() []int {\n return []int{0, 1, 2}\n }()",
	} {
		t.Run(header, func(t *testing.T) {
			body := 6 + strings.Count(header, "\n")
			s := breakInXGo(t, fmt.Sprintf(script, header), 5, body+6)
			for i, want := range []string{"99", "1", "2"} {
				checkFrameValue(t, s.expectStop("main.xgo", 5, "breakpoint"), "i", want)
				checkFrameValue(t, s.step(StepOver, "main.xgo", body), "i", strconv.Itoa(i))
				s.Resume(Continue)
			}
			checkFrameValue(t, s.expectStop("main.xgo", body+6, "breakpoint"), "i", "99")
			s.continueToExit()
		})
	}
}

func TestLoopWithOnlyConditionMapped(t *testing.T) {
	s := startScript(t, `package main
var sink int
func main() {
 i := 99
 for i := 0;
  //line main.xgo:5
  i < 2; i++ {
  sink = i
 }
 sink = i
}`)
	s.breakAt("main.xgo", 5)
	for _, want := range []string{"99", "1", "2"} {
		checkFrameValue(t, s.expectStop("main.xgo", 5, "breakpoint"), "i", want)
		s.Resume(Continue)
	}
	s.wait()
}

func TestObserveCallOperandsAtFirstExecutablePoint(t *testing.T) {
	const script = `package main
var total int
func add(a, b int) { total += a+b }
func use(a, b int) {
 add(a, b)
}
func main() { use(17, 23) }`
	s := breakInXGo(t, script, 5)
	top := s.expectStop("main.xgo", 5, "breakpoint")
	checkLocals(t, top, "main.xgo", 5, map[string]string{"a": "17", "b": "23"})
	s.continueToExit()
}

func TestUnmappedProgramRunsWithoutStops(t *testing.T) {
	s := startScript(t, "package main\nfunc main() {}")
	if files := s.configure(map[string][]int{"main.xgo": {1}}); len(files) != 0 {
		t.Fatalf("unmapped program advertised %v", files)
	}
	s.wait()
}

func TestConstantReturnStatement(t *testing.T) {
	const script = `package main
var sink int
func answer() int {
 return 42
}
func main() {
 n := answer()
 sink = n
}`
	t.Run("breakpoint", func(t *testing.T) {
		s := breakInXGo(t, script, 4)
		s.expectStop("main.xgo", 4, "breakpoint")
		s.continueToExit()
	})
	t.Run("step in", func(t *testing.T) {
		s := breakInXGo(t, script, 7)
		s.expectStop("main.xgo", 7, "breakpoint")
		s.step(StepIn, "main.xgo", 4)
		caller := s.step(StepOver, "main.xgo", 8)
		checkFrameValue(t, caller, "n", "42")
		s.continueToExit()
	})
}

func TestStepOverShowsValuesBeforeAssignment(t *testing.T) {
	const script = `package main
var sink int
func main() {
 n := 0
 n = 1
 n++
 sink = n
}`
	s := breakInXGo(t, script, 5)
	for i, want := range []string{"0", "1", "2"} {
		reason := "breakpoint"
		if i != 0 {
			s.Resume(StepOver)
			reason = "step"
		}
		frame := s.expectStop("main.xgo", 5+i, reason)
		checkFrameValue(t, frame, "n", want)
	}
	s.continueToExit()
}

func TestCallerScopeDuringIfCondition(t *testing.T) {
	const script = `package main
var sink int
func inside() bool {
 return true
}
func main() {
 x := 1
 if x := 42; inside() { sink = x }
 sink = x
}`
	s := breakInXGo(t, script, 4, 8, 9)
	checkFrameValue(t, s.expectStop("main.xgo", 8, "breakpoint"), "x", "1")
	s.Resume(Continue)
	stop := s.nextStop()
	if len(stop.Frames) != 2 || stop.Frames[0].Line != 4 || stop.Frames[1].Line != 8 {
		t.Fatalf("unexpected stack during inside(): %+v", stop.Frames)
	}
	checkFrameValue(t, stop.Frames[1], "x", "42")
	s.Resume(Continue)
	checkFrameValue(t, s.expectStop("main.xgo", 9, "breakpoint"), "x", "1")
	s.continueToExit()
}

func TestNamedResultsAtReturn(t *testing.T) {
	const script = `package main
var shared *int
func first() (out, escaped int) {
 out = 5
 escaped = 3
 shared = &escaped
 *shared = 7
 return
}
func main() { _, _ = first() }`
	s := breakInXGo(t, script, 4, 8)
	entry := s.expectStop("main.xgo", 4, "breakpoint")
	checkFrameValue(t, entry, "out", "0")
	s.Resume(Continue)
	result := s.expectStop("main.xgo", 8, "breakpoint")
	checkLocals(t, result, "main.xgo", 8, map[string]string{"out": "5", "escaped": "<unavailable>"})
	s.continueToExit()
}

func TestRangeHeaderOnEachIteration(t *testing.T) {
	const script = `package main
var sink int
func main() {
 items := []int{2, 3, 5}
 sum := 0
 for _, v := range items {
  if v == 3 {
   continue
  }
  sum += v
 }
 sink = sum
}`
	s := breakInXGo(t, script, 6, 12)
	for _, want := range []string{"2", "3", "5"} {
		s.expectStop("main.xgo", 6, "breakpoint")
		body := s.step(StepOver, "main.xgo", 7)
		checkFrameValue(t, body, "v", want)
		s.Resume(Continue)
	}
	done := s.expectStop("main.xgo", 12, "breakpoint")
	checkFrameValue(t, done, "sum", "7")
	s.continueToExit()
}

func TestStepIteratorLoop(t *testing.T) {
	const script = `package main
var sink int
func values(yield func(int) bool) {
 if !yield(7) { return }
 yield(11)
}
func loop(seed int) {
 sink = seed
 for n := range values {
  sink += n
 }
 sink++
}
func main() {
 loop(3)
 sink++
}`
	t.Run("from enclosing function", func(t *testing.T) {
		s := breakInXGo(t, script, 8)
		s.expectStop("main.xgo", 8, "breakpoint")
		for _, value := range []string{"7", "11"} {
			s.step(StepOver, "main.xgo", 9)
			checkFrameValue(t, s.step(StepOver, "main.xgo", 10), "n", value)
		}
		s.step(StepOver, "main.xgo", 12)
		s.continueToExit()
	})
	t.Run("from iterator", func(t *testing.T) {
		s := breakInXGo(t, script, 8)
		s.expectStop("main.xgo", 8, "breakpoint")
		s.step(StepOver, "main.xgo", 9)
		s.step(StepIn, "main.xgo", 4)
		s.step(StepOver, "main.xgo", 5)
		s.step(StepOut, "main.xgo", 12)
		s.continueToExit()
	})
	t.Run("out of range body", func(t *testing.T) {
		s := breakInXGo(t, script, 10)
		frames := s.nextStop().Frames
		if len(frames) != 2 || frames[0].Function != "main.loop" || frames[0].Line != 10 ||
			frames[1].Function != "main.main" || frames[1].Line != 15 {
			t.Fatalf("range body stack = %+v", frames)
		}
		checkFrameValue(t, frames[0], "n", "7")
		checkFrameValue(t, frames[0], "seed", "3")
		s.SetBreakpoints(nil)
		s.step(StepOut, "main.xgo", 16)
		s.continueToExit()
	})
}

func TestStepOverReentrantIterator(t *testing.T) {
	const script = `package main
var saved func(int) bool
var sink int
func iter(yield func(int) bool) {
 if saved == nil {
  saved = yield
  loop(2)
 } else {
  saved(1)
  yield(2)
 }
}
func loop(depth int) {
 sink = depth
 for n := range iter {
  sink += n
 }
}
func main() { loop(1) }`
	s := breakInXGo(t, script, 14)
	checkFrameValue(t, s.expectStop("main.xgo", 14, "breakpoint"), "depth", "1")
	s.Resume(Continue)
	checkFrameValue(t, s.expectStop("main.xgo", 14, "breakpoint"), "depth", "2")
	s.SetBreakpoints(nil)
	s.step(StepOver, "main.xgo", 15)
	// The iterator yields to the first loop while both invocations are
	// active. A step from the second loop must wait for its own value.
	checkFrameValue(t, s.step(StepOver, "main.xgo", 16), "n", "2")
	s.continueToExit()
}

func TestSingleLineIfElseStopsOnceOnEitherPath(t *testing.T) {
	const script = `package main
var sink int
func choose(b bool) int {
 n := 0
 if b { n = 12 } else { n = 34 }
 return n
}
func main() { sink = choose(true) + choose(false) }`
	s := breakInXGo(t, script, 5)
	for _, want := range []string{"12", "34"} {
		entry := s.expectStop("main.xgo", 5, "breakpoint")
		checkFrameValue(t, entry, "n", "0")
		done := s.step(StepOver, "main.xgo", 6)
		checkFrameValue(t, done, "n", want)
		s.Resume(Continue)
	}
	s.wait()
}

func TestSingleLineForRevisitsHeader(t *testing.T) {
	const script = `package main
var sink int
func main() {
 sum := 0
 for i := 1; i <= 3; i++ { sum += i }
 sink = sum
}`
	s := breakInXGo(t, script, 5, 6)
	for _, want := range []string{"0", "1", "3", "6"} {
		header := s.expectStop("main.xgo", 5, "breakpoint")
		for _, v := range header.Variables {
			if v.Name != "sum" && v.Name != "i" {
				t.Fatalf("unexpected loop variable %q", v.Name)
			}
		}
		checkFrameValue(t, header, "sum", want)
		s.Resume(Continue)
	}
	s.expectStop("main.xgo", 6, "breakpoint")
	s.continueToExit()
}

func TestGotoReentersSwitchAndSelect(t *testing.T) {
	const script = `package main
var sink int
func main() {
 n := 0
 c := make(chan int, 1)
 c <- 17
again:
 switch n {
 case 0:
  n++
  goto again
 default:
  select {
  case v := <-c:
   n += v
   goto again
  default:
   sink = n
  }
 }
}`
	s := breakInXGo(t, script, 8, 9, 10, 12, 13, 14, 15, 17, 18)
	for _, line := range []int{8, 9, 10, 8, 12, 13, 14, 15, 8, 12, 13, 17, 18} {
		frame := s.expectStop("main.xgo", line, "breakpoint")
		switch line {
		case 14:
			checkFrameValue(t, frame, "v", "17")
		case 18:
			checkFrameValue(t, frame, "n", "18")
		}
		s.Resume(Continue)
	}
	s.wait()
}

func TestMultilineCaseBreakpoints(t *testing.T) {
	const script = `package main
var sink int
func main() {
 switch 1 {
 case func() int {
  return 1
 }():
  sink++
 }
 ch := make(chan int, 1)
 ch <- 42
 select {
 case v := <-func() chan int {
  return ch
 }():
  sink += v
 }
}`
	s := breakInXGo(t, script, 5, 13)
	s.expectStop("main.xgo", 5, "breakpoint")
	s.step(StepOver, "main.xgo", 8)
	s.Resume(Continue)
	checkFrameValue(t, s.expectStop("main.xgo", 13, "breakpoint"), "v", "42")
	s.step(StepOver, "main.xgo", 16)
	s.continueToExit()
}

func TestTypeSwitchCaseBindings(t *testing.T) {
	const script = `package main
var sink any
var shared *float32
func main() {
 v := 99
 for _, value := range []any{2, 5, float32(0), "s", true, nil, 1.5} {
  switch v := value.(type) {
  case int:
   v++
   sink = v
  case float32:
   shared = &v
   *shared = 23
   sink = v
  case string, bool:
   sink = v
  case nil:
  default:
   sink = v
  }
 }
 switch sink.(type) {
 case float64:
  sink = v
 }
}`
	s := breakInXGo(t, script, 8, 10, 14, 15, 17, 18, 23)
	for _, want := range []struct {
		line int
		v    string
	}{
		{8, "2"}, {10, "3"}, {8, "5"}, {10, "6"}, {14, "<unavailable>"},
		{15, `"s"`}, {15, "true"}, {17, "nil"}, {18, "1.5"}, {23, "99"},
	} {
		frame := s.expectStop("main.xgo", want.line, "breakpoint")
		checkFrameValue(t, frame, "v", want.v)
		s.Resume(Continue)
	}
	s.wait()
}

func TestTypeSwitchUnusedGuard(t *testing.T) {
	const source = `package main
func check(x any) {
//line main.xgo:3:1
 switch v := x.(type) { case int: v = 1 }
}`
	_, _, err := New(Config{}).LoadScript(ixgo.NewContext(0), []byte(source))
	if err == nil || !strings.Contains(err.Error(), "v declared and not used") {
		t.Fatalf("unused type switch guard: got %v", err)
	}
}

func TestTypeSwitchWithEmbeddedAsset(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("asset.txt", []byte("from asset"), 0600); err != nil {
		t.Fatal(err)
	}
	const source = `package main
import _ "embed"
//go:embed asset.txt
var asset string
func main() {
//line main.xgo:6:1
 switch v := any(asset).(type) { case string: if v != "from asset" { panic(v) } }
}`
	for _, mode := range []ixgo.Mode{0, ixgo.EnableNoStrict} {
		ctx := ixgo.NewContext(mode)
		pkg, _, err := New(Config{}).LoadScript(ctx, []byte(source))
		if err != nil {
			t.Fatal(err)
		}
		if code, err := ctx.RunPkg(pkg, "main.go", nil); err != nil || code != 0 {
			t.Fatalf("mode %v: program exited with %d, %v", mode, code, err)
		}
	}
}

// ixgo also accepts generated Go with named boolean conditions.
func TestLoopWithDefinedBoolAndShadowedConstants(t *testing.T) {
	const source = `package main
type flag bool
func repeat(ok flag) int {
 true, false := 1, 2
 n := 0
 //line main.xgo:6:1
 for ok {
  //line main.xgo:7:1
  n += true + false
  //line main.xgo:8:1
  ok = !ok
 }
 //line main.xgo:10:1
 return n
}
func main() {
 if repeat(1 == 1) != 3 { panic("wrong loop result") }
}`
	s := startScript(t, source)
	s.breakAt("main.xgo", 6)
	s.expectStop("main.xgo", 6, "breakpoint")
	s.step(StepOver, "main.xgo", 7)
	s.Resume(Continue)
	s.expectStop("main.xgo", 6, "breakpoint")
	result := s.step(StepOver, "main.xgo", 10)
	checkFrameValue(t, result, "n", "3")
	s.continueToExit()
}

func TestLabelUsedByGotoAndLoopControl(t *testing.T) {
	const script = `package main
var sink int
func main() {
 n := 0
outer:
 for {
  n++
  if n == 1 {
   continue outer
  }
  if n == 2 {
   goto outer
  }
  break outer
 }
 sink = n
}`
	s := breakInXGo(t, script, 6, 16)
	for _, want := range []string{"0", "1", "2"} {
		top := s.expectStop("main.xgo", 6, "breakpoint")
		checkFrameValue(t, top, "n", want)
		s.Resume(Continue)
	}
	top := s.expectStop("main.xgo", 16, "breakpoint")
	checkFrameValue(t, top, "n", "3")
	s.continueToExit()
}

func TestInitializerClosureWithTypeSwitchAndElseIf(t *testing.T) {
	const source = `package main
var choose = func(input any) int {
 //line chooser.xgo:1
 const missing = -1
 //line chooser.xgo:2
 var n int
 //line chooser.xgo:3
 switch v := input.(type) {
 case int:
  n = v
 }
 //line chooser.xgo:4
 if n < 0 { return missing } else
 //line chooser.xgo:5
 if n > 0 {
  //line chooser.xgo:6
  return n
 }
 //line chooser.xgo:7
 return missing
}
func main() { if choose(3) != 3 || choose("x") != -1 { panic("wrong branch") } }`
	s := startScript(t, source)
	lines := []int{2, 3, 4, 5, 6, 7}
	locations := s.configure(map[string][]int{"chooser.xgo": lines})
	if got := locations["chooser.xgo"]; !slices.Equal(got, lines) {
		t.Fatalf("locations = %v, want %v", got, lines)
	}
	for _, line := range []int{2, 3, 4, 5, 6, 2, 3, 4, 5, 7} {
		s.expectStop("chooser.xgo", line, "breakpoint")
		s.Resume(Continue)
	}
	s.wait()
}

func TestLoadScriptWithoutSourceMappings(t *testing.T) {
	ctx := ixgo.NewContext(0)
	debugger := New(Config{})
	for _, invalid := range []string{"package main; func", "package main; func main() { missing() }"} {
		if _, bind, err := debugger.LoadScript(ctx, []byte(invalid)); err == nil || bind != nil {
			t.Fatalf("invalid program returned a binder or no error: %v", err)
		}
	}
	pkg, _, err := debugger.LoadScript(ctx, []byte("package main; func main() {}"))
	if err != nil {
		t.Fatal(err)
	}
	if ctx.SourcePackage(statementPackage) != nil {
		t.Fatal("installed a statement hook in a program without source mappings")
	}
	if _, err := ctx.RunPkg(pkg, "main.go", nil); err != nil {
		t.Fatal(err)
	}
}
