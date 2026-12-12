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
	"go/ast"
	"go/token"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goplus/ixgo"
	_ "github.com/goplus/ixgo/pkg/io"
	"github.com/goplus/mod/modfile"
	"golang.org/x/tools/go/ssa"
)

func field(t *testing.T, variable Variable, name string) Variable {
	t.Helper()
	return namedVariable(t, variable.Children, name)
}

func namedVariable(t *testing.T, vars []Variable, name string) Variable {
	t.Helper()
	for _, child := range vars {
		if child.Name == name {
			return child
		}
	}
	t.Fatalf("missing %q in %+v", name, vars)
	return Variable{}
}

func checkFrameValue(t *testing.T, frame Frame, name, want string) {
	t.Helper()
	if got := namedVariable(t, frame.Variables, name).Value; got != want {
		t.Errorf("%s:%d: %s = %q, want %q", frame.Source, frame.Line, name, got, want)
	}
}

type panicString string

func (panicString) String() string { panic("debugger called String") }

func TestSnapshotValueCopiesAndBounds(t *testing.T) {
	type node struct {
		msg   panicString
		next  *node
		clock time.Time
	}
	n := &node{msg: "hello"}
	n.next = n
	s := newValueSnapshot(reflect.TypeFor[node]().PkgPath())
	describe := func(name string, value any) Variable {
		return s.describeRef(name, value, false, false)
	}
	root := describe("copy", *n)
	if got := field(t, root, "msg").Value; got != `"hello"` {
		t.Fatalf("msg = %s", got)
	}
	if next := field(t, root, "next"); len(next.Children) != 0 || !strings.Contains(next.Value, "not captured") {
		t.Fatalf("nested pointer = %+v", next)
	}
	if host := field(t, root, "clock"); !strings.Contains(host.Value, "host") || len(host.Children) != 0 {
		t.Fatalf("host = %+v", host)
	}
	bounded := describe("matrix", [1][1][1][1][1]int{})
	for range maxValueDepth {
		bounded = field(t, bounded, "[0]")
	}
	if len(bounded.Children) != 0 || !strings.Contains(bounded.Value, "showing 0 of") {
		t.Fatalf("depth limit = %+v", bounded)
	}
	var items [100][maxValueChildren]int
	result := describe("items", items)
	if !result.Indexed || len(result.Children) >= len(items) || !strings.Contains(result.Value, "showing") || s.remaining != 0 {
		t.Fatalf("unexpected budget: remaining = %d, result = %s", s.remaining, result.Value)
	}
	if describe("next", [1]int{1}).Children != nil {
		t.Fatal("snapshot reset the stop-wide expansion budget")
	}
	s = newValueSnapshot("main")
	if got := describe("array", [2]int{1, 2}); !got.Indexed || field(t, got, "[1]").Value != "2" {
		t.Fatalf("array = %+v", got)
	}
	wide := describe("wide", [maxValueChildren + 1]int{})
	if len(wide.Children) != maxValueChildren || wide.Children[maxValueChildren-1].Name != fmt.Sprintf("[%d]", maxValueChildren-1) {
		t.Fatalf("array preview = %+v", wide)
	}
	if got := describe("nil", (*node)(nil)); got.Value != "nil" || got.Type == "nil" {
		t.Fatalf("typed nil = %+v", got)
	}
	if got := describe("nil", nil); got.Value != "nil" {
		t.Fatalf("nil = %+v", got)
	}
}

func TestSnapshotInterpretedLocalStorage(t *testing.T) {
	const source = `package main
type Counter struct{ score int }
var shared map[string]int
var sink int
func (this *Counter) run() {
	local := map[string]int{"z": 11, "a": this.score}
	escaped := map[string]int{"x": 3}
	shared = escaped
	point := &Counter{score: 8}
	items := []int{point.score, 9}
	nested := map[int][]int{0: items}
	own := []int{4, 6}
	sink = local["a"] + escaped["x"] + items[0] + nested[0][1] + own[1]
}
func main() { (&Counter{score: 7}).run() }
`
	ctx := ixgo.NewContext(0)
	observed := make(map[string]Variable)
	functions := make(map[string]*scriptFunction)
	ctx.SetDebug(func(info *ixgo.DebugInfo) {
		obj, value, ok := info.AsVar()
		if !ok {
			return
		}
		switch obj.Name() {
		case "local", "escaped", "this", "point", "items", "own", "nested":
			s := newValueSnapshot("main")
			fn := functions[info.FunctionName()]
			ref := fn.refs[debugRefKey{info.Expr, obj, info.IsAddr}].ref
			if ref == nil {
				t.Fatalf("missing unique reference for %s", obj)
			}
			observed[obj.Name()] = s.describeRef(obj.Name(), value, info.IsAddr, fn.private[ref.X])
		}
	})
	pkg, err := ctx.LoadFile("main.go", source)
	if err != nil {
		t.Fatal(err)
	}
	for fn := range collectScriptFunctions(pkg, nil) {
		f := &scriptFunction{Function: fn}
		f.inspect(nil, nil)
		functions[f.name] = f
	}
	if _, err := ctx.RunPkg(pkg, "main.go", nil); err != nil {
		t.Fatal(err)
	}
	if got := observed["this"]; got.Type != "*main.Counter" || len(got.Children) != 0 {
		t.Fatalf("receiver = %+v", got)
	}
	if got := field(t, observed["point"], "score"); got.Type != "int" || got.Value != "8" {
		t.Fatalf("private struct pointer = %+v", got)
	}
	if got := field(t, observed["own"], "[1]"); got.Value != "6" {
		t.Fatalf("private slice = %+v", got)
	}
	if got := field(t, observed["nested"], "[0]"); !strings.Contains(got.Value, "elements not captured") || len(got.Children) != 0 {
		t.Fatalf("slice reachable through private map = %+v", got)
	}
	local := observed["local"]
	if got := field(t, local, `["a"]`); got.Value != "7" || local.Children[0].Name != got.Name {
		t.Fatalf("local = %+v", local)
	}
	if got := observed["escaped"]; len(got.Children) != 0 || !strings.Contains(got.Value, "entries not captured") {
		t.Fatalf("escaped = %+v", got)
	}
}

func TestSharedDebugReference(t *testing.T) {
	expr := ast.NewIdent("value")
	a := &ssa.DebugRef{Expr: expr, X: new(ssa.Alloc)}
	same := *a
	b := &ssa.DebugRef{Expr: expr, X: new(ssa.Alloc)}
	key := debugRefKey{expr: expr}
	f := scriptFunction{refs: make(map[debugRefKey]debugRefSite)}
	for _, tt := range []struct {
		ref  *ssa.DebugRef
		call token.Pos
		want debugRefSite
	}{
		{a, 10, debugRefSite{a, 10}},
		{&same, 10, debugRefSite{&same, 10}},
		{a, 20, debugRefSite{ref: a}},
		{b, 20, debugRefSite{}},
		{b, 20, debugRefSite{}},
	} {
		f.bindRef(tt.ref, tt.call)
		if got := f.refs[key]; got != tt.want {
			t.Fatalf("bindRef(%p, %d) = %+v, want %+v", tt.ref, tt.call, got, tt.want)
		}
	}
}

// These writes run outside the interpreter hooks, as they can when a script
// hands storage to a native callback. The program itself never reads it here.
func TestSnapshotSharedReferences(t *testing.T) {
	m := map[int]int{}
	items := make([]int, 1)
	var array [2]int
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 10000 {
			m[i%10] = i
			items[0] = i
			array[0] = i
		}
	}()
	s := newValueSnapshot("main")
	var seen bool
	for range 1000 {
		for _, v := range []Variable{
			s.describeRef("m", m, false, false),
			s.describeRef("items", items, false, false),
			s.describeRef("ptr", &array, false, false),
			s.describeRef("address", &array, true, false),
			s.describeRef("element", &array[0], true, false),
		} {
			if len(v.Children) != 0 || !strings.Contains(v.Value, "not captured") && v.Value != "<unavailable>" {
				seen = true
			}
		}
	}
	<-done
	if seen {
		t.Fatal("read shared storage without an owning allocation")
	}
}

func TestSnapshotCompoundMapKeys(t *testing.T) {
	snapshot := newValueSnapshot("main")
	m := map[any]string{int(1): "one", int64(1): "sixty-four"}
	out := Variable{Type: "map[any]string"}
	snapshot.expandMap(&out, reflect.ValueOf(m))
	got := make(map[string]string)
	for _, entry := range out.Children {
		key := field(t, entry, "key")
		got[key.Type] = field(t, entry, "value").Value
	}
	if got["int"] != `"one"` || got["int64"] != `"sixty-four"` {
		t.Fatalf("compound entries = %+v", out)
	}
}

func TestSnapshotLiteralValues(t *testing.T) {
	s := newValueSnapshot("main")
	long := strings.Repeat("a", maxValueText+1)
	unicodeLimit := strings.Repeat("猫", maxValueText-1) + "🐈"
	for _, tt := range []struct {
		input any
		want  string
	}{
		{uint64(1<<63 + 1), "9223372036854775809"},
		{float32(1.25), "1.25"},
		{complex(-1, 2), "(-1+2i)"},
		{(chan int)(nil), "nil"},
		{(func())(nil), "nil"},
		{long, strconv.Quote(long[:maxValueText]) + "…"},
		{unicodeLimit, strconv.Quote(unicodeLimit)},
		{unicodeLimit + "尾", strconv.Quote(unicodeLimit) + "…"},
	} {
		v := s.describeRef("v", tt.input, false, false)
		if v.Value != tt.want {
			t.Errorf("%T: got %q, want %q", tt.input, v.Value, tt.want)
		}
	}
	const structPrefix = "struct { X"
	longType := reflect.StructOf([]reflect.StructField{{Name: "X" + strings.Repeat("猫", maxValueText), Type: reflect.TypeFor[int]()}})
	variable := s.variable("v", reflect.Zero(longType), 0, false)
	if want := structPrefix + strings.Repeat("猫", maxValueText-len(structPrefix)) + "…"; variable.Type != want {
		t.Errorf("type text = %q, want %q", variable.Type, want)
	}
	for _, tt := range []struct {
		input any
		key   string
	}{
		{map[bool]int{false: 123}, "[false]"},
		{map[string]int{unicodeLimit: 123}, "[" + strconv.Quote(unicodeLimit) + "]"},
		{map[uint16]int{50000: 123}, "[50000]"},
	} {
		m := s.describeRef("m", tt.input, false, true)
		if got := field(t, m, tt.key).Value; got != "123" {
			t.Errorf("%T: got %s", tt.input, got)
		}
	}
	var n uint16 = 42
	p := s.describeRef("p", &n, false, true)
	if got := field(t, p, "*").Value; got != "42" {
		t.Fatalf("private pointer = %+v", p)
	}
}

func TestCompoundMapEntryRespectsLastSnapshotNode(t *testing.T) {
	s := newValueSnapshot("main")
	s.remaining = 1
	result := s.describeRef("m", map[any]int{1: 42}, false, true)
	if len(result.Children) != 1 || s.remaining != 0 {
		t.Fatalf("remaining = %d, map = %+v", s.remaining, result)
	}
	entry := result.Children[0]
	if len(entry.Children) != 0 || entry.Value != "map entry (showing 0 of 2)" {
		t.Fatalf("truncated entry = %+v", entry)
	}
}

func TestSnapshotStorageAcrossScriptCalls(t *testing.T) {
	const source = `package main
var shared *int
var sharedSlice []int
func publish(p *int) { shared = p }
var callback = publish
func update(p *int, depth int) {
 if depth == 0 { *p = 17; return }
 update(p, depth-1)
}
func main() {
 values := [2]int{}
 local := &values[1]
 update(local, 2)
 escaped := new(int)
 publish(escaped)
 dynamic := new(int)
 callback(dynamic)
 items := make([]int, 2, 3)
 sharedSlice = append(items, 1)
 //line storage.xgo:2
 _ = *local + *escaped + *dynamic + items[0]
}`
	s := startScript(t, source)
	s.breakAt("storage.xgo", 2)
	frame := s.expectStop("storage.xgo", 2, "breakpoint")
	if cell := namedVariable(t, frame.Variables, "local"); field(t, cell, "*").Value != "17" {
		t.Fatalf("local element after recursive call = %+v", cell)
	}
	for _, name := range []string{"escaped", "dynamic"} {
		v := namedVariable(t, frame.Variables, name)
		if v.Value != "*int (pointee not captured)" || len(v.Children) != 0 {
			t.Errorf("%s = %+v", name, v)
		}
	}
	if items := namedVariable(t, frame.Variables, "items"); items.Value != "[]int (len=2, elements not captured)" || len(items.Children) != 0 {
		t.Errorf("slice sharing its backing array with a global = %+v", items)
	}
	s.continueToExit()
}

func TestSnapshotDuringNativeGoCall(t *testing.T) {
	const source = `package main
import "io"
var sink int
func main() {
	r, w := io.Pipe()
	buf := make([]byte, 2)
	go io.ReadFull(r, buf)
	w.Write([]byte{1})
	count := 2
	private := map[int]int{1: count}
	//line Native.xgo:2:1
	sink = len(buf) + private[1]
	w.Close()
}`
	s := startScript(t, source)
	s.breakAt("Native.xgo", 2)
	frame := s.expectStop("Native.xgo", 2, "breakpoint")
	if buf := namedVariable(t, frame.Variables, "buf"); len(buf.Children) != 0 || !strings.Contains(buf.Value, "elements not captured") {
		t.Fatalf("buffer being filled by io.ReadFull = %+v", buf)
	}
	checkFrameValue(t, frame, "count", "2")
	if v := field(t, namedVariable(t, frame.Variables, "private"), "[1]"); v.Value != "2" {
		t.Fatalf("private map entry = %+v", v)
	}
	s.continueToExit()
}

func TestStoppedFramesAndLexicalLocals(t *testing.T) {
	const source = `package main
var sink int
func use(a, b int) { sink += a+b }
func leaf(n, unused int) {
	double := n*2
	//line Leaf.xgo:3:1
	use(double,n)
}
func main() {
	a := 2
	b := 3
	{
		a := 7
		inside := 1
		//line main.xgo:6:1
		use(a,inside)
	}
	//line main.xgo:8:1
	leaf(a+b,10)
}`
	s := startScript(t, source)
	s.configure(map[string][]int{"main.xgo": {6}, "Leaf.xgo": {3}})
	stop := s.nextStop()
	if len(stop.Frames) != 1 {
		t.Fatalf("main frames = %+v", stop.Frames)
	}
	checkLocals(t, stop.Frames[0], "main.xgo", 6, map[string]string{"a": "7", "b": "3", "inside": "1"})
	s.Resume(Continue)
	stop = s.nextStop()
	if len(stop.Frames) != 2 {
		t.Fatalf("nested frames = %+v", stop.Frames)
	}
	checkLocals(t, stop.Frames[0], "Leaf.xgo", 3, map[string]string{"double": "10", "n": "5", "unused": "10"})
	checkLocals(t, stop.Frames[1], "main.xgo", 8, map[string]string{"a": "2", "b": "3"})
	s.continueToExit()
}

func TestLocalUpdatesThroughAliasesAndClosures(t *testing.T) {
	const source = `package main
var sink int
func change(x *int) { *x = 8 }
func main() {
	i := 3
	captured := 5
	callback := func() { captured++ }
	change(&i)
	callback()
	n := 7
	//line main.xgo:8:1
	sink += n
}`
	s := startScript(t, source)
	s.breakAt("main.xgo", 8)
	frame := s.expectStop("main.xgo", 8, "breakpoint")
	checkFrameValue(t, frame, "n", "7")
	checkFrameValue(t, frame, "i", "8")
	checkFrameValue(t, frame, "captured", "<unavailable>")
	s.continueToExit()
}

func checkLocals(t *testing.T, frame Frame, source string, line int, want map[string]string) {
	t.Helper()
	if frame.Source != source || frame.Line != line {
		t.Fatalf("frame = %+v, want %s:%d", frame, source, line)
	}
	got := make(map[string]string)
	for _, v := range frame.Variables {
		got[v.Name] = v.Value
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("locals at %s:%d = %v, want %v", source, line, got, want)
	}
}

func TestCallerRetainsReadOnlyCapturedReceiver(t *testing.T) {
	const source = `package main
type WorkBase struct { score int }
type Counter struct { WorkBase }
var total int
func (this *Counter) report(n int) {
	//line Counter.xgo:4:1
	total += n
}
func (this *Counter) start() {
	callback := func() {
		n := this.score
		//line Counter.xgo:2:1
		this.report(n)
	}
	callback()
}
func main() { (&Counter{WorkBase{score:12}}).start() }`
	s := prepareScript(t, ixgo.NewContext(0), source, Config{
		Project:         &modfile.Project{PkgPaths: []string{"test.local/framework"}, Works: []*modfile.Class{{Class: "WorkBase"}}},
		TrustSerialHost: true,
	})
	s.breakAt("Counter.xgo", 4)
	stop := s.nextStop()
	if len(stop.Frames) != 2 || stop.Frames[1].Line != 2 {
		t.Fatalf("frames = %+v", stop.Frames)
	}
	if stop.Frames[1].Receiver != nil {
		t.Fatalf("local WorkBase treated as a framework class: %+v", stop.Frames[1].Receiver)
	}
	receiver := namedVariable(t, stop.Frames[1].Variables, "this")
	if receiver.Type != "*main.Counter" || len(receiver.Children) != 0 || receiver.Value != "*main.Counter (pointee not captured)" {
		t.Fatalf("captured receiver = %+v", receiver)
	}
	s.continueToExit()
}

// The program only writes the shared objects after starting its goroutine. A
// debugger-induced read of any of them at the breakpoint is a real race.
func TestBreakpointWithConcurrentWriter(t *testing.T) {
	const source = `package main
type Counter struct { score int }
var sink int
func borrow(*int) {}
func write(value *int, items []int, obj *Counter, done chan struct{}) {
	for i := 0; i < 100; i++ { *value = i; items[0] = i; obj.score = i }
	close(done)
}
func main() {
	value := 1
	items := []int{2}
	obj := &Counter{score:3}
	done := make(chan struct{})
	go write(&value, items, obj, done)
	marker := 77
	//line main.xgo:8:1
	sink = marker + len(items)
	//line main.xgo:9:1
	borrow(&value)
	<-done
}`
	s := startScript(t, source)
	s.breakAt("main.xgo", 8, 9)
	stop := s.nextStop()
	checkLocals(t, stop.Frames[0], "main.xgo", 8, map[string]string{
		"done": "chan struct {}", "marker": "77", "value": "<unavailable>",
		"items": "[]int (len=1, elements not captured)", "obj": "*main.Counter (pointee not captured)",
	})
	s.Resume(Continue)
	top := s.expectStop("main.xgo", 9, "breakpoint")
	if v := namedVariable(t, top.Variables, "value"); v.Value != "<unavailable>" || len(v.Children) != 0 {
		t.Fatalf("shared address = %+v", v)
	}
	s.continueToExit()
}

func TestClosureDoesNotReadAnEscapedCell(t *testing.T) {
	const source = `package main
var shared *int
func publish(p *int) { shared = p }
func main() {
 n := 5
 callback := func() {
  publish(&n)
  //line callback.xgo:1
  *shared = 8
  //line callback.xgo:2
  if n != 8 { panic("write lost") }
 }
 callback()
}`
	s := startScript(t, source)
	s.breakAt("callback.xgo", 1, 2)
	for _, line := range []int{1, 2} {
		frame := s.expectStop("callback.xgo", line, "breakpoint")
		checkFrameValue(t, frame, "n", "<unavailable>")
		s.Resume(Continue)
	}
	s.wait()
}

func TestClassFieldStorageAtNativeBoundary(t *testing.T) {
	const host = `package host
var Args []string
var Hook func()
var Registry map[string]any
func Slot() *any
func Save(*int)
func Print(args ...any) (int, error)
`
	for _, tt := range []struct {
		name, body string
		readable   bool
	}{
		{"print scalars", `host.Print("id", id)`, true},
		{"print native argument", `host.Print(host.Args[0])`, true},
		{"pass script pointer", `host.Print("id", &id)`, false},
		{"pass pointer directly", `host.Save(&id)`, false},
		{"forward variadic slice", `args := []any{&id}; host.Print(args...)`, false},
		{"read map length", `m := map[int]int{id: id}; host.Print(len(m))`, true},
		{"store scalar in native map", `host.Registry["id"] = id`, true},
		{"publish pointer in native map", `host.Registry["id"] = &id`, false},
		{"install native callback", `host.Hook = func() { id++ }`, false},
		{"indirect callback", `callback = func() { host.Print(id) }; callback()`, false},
		{"pass native result onward", `host.Print(host.Slot())`, false},
		{"publish via native result", `*host.Slot() = &id`, false},
		{"compare native result", `_ = host.Slot() == nil`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := ixgo.NewContext(0)
			if err := ctx.AddImportFile("test.local/host", "host.go", host); err != nil {
				t.Fatal(err)
			}
			pkg, err := ctx.LoadFile("main.go", `package main
import "test.local/host"
var id int
var callback func()
func main() { `+tt.body+` }`)
			if err != nil {
				t.Fatal(err)
			}
			if got := escapedClassFields(pkg, collectScriptFunctions(pkg, nil), "") != nil; got != tt.readable {
				t.Errorf("field readable = %t, want %t", got, tt.readable)
			}
		})
	}
}

func TestConfiguredClassReceiver(t *testing.T) {
	const framework = `package notebook
type DocumentBase struct { Internal int }
type PageBase struct { Internal int }`
	const source = `package main
import %s
type Document struct { notebook.DocumentBase; Page *Page; count, index int }
type Page struct { notebook.PageBase; *Document; index int }
func (this *Page) check() {
	callback := func() {
		//line Page.page:3
		_ = 0
		//line Page.gox:4
		_ = 1
	}
	callback()
}
func main() {
	doc := &Document{count: 3, index: 42} // Page.index shadows the project field.
	doc.Page = &Page{Document: doc, index: 7}
	doc.Page.check()
}`
	project := &modfile.Project{
		PkgPaths: []string{"test.local/notebook"},
		Class:    "DocumentBase",
		Works:    []*modfile.Class{{Class: "CoverBase"}, {Class: "PageBase", Ext: ".page", Embedded: true}},
	}
	for _, tc := range []struct {
		name, importLiteral string
		config              Config
		count, index        string
	}{
		{"no framework", `"test.local/notebook"`, Config{}, "", ""},
		{"unknown concurrency", "`test.local/notebook`", Config{Project: project}, "<unavailable>", "<unavailable>"},
		{"serial callbacks", `"test.local/notebook"`, Config{Project: project, TrustSerialHost: true}, "3", "7"},
		{"escaped import", `"test.local/\x6eotebook"`, Config{Project: project, TrustSerialHost: true}, "3", "7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := ixgo.NewContext(0)
			if err := ctx.AddImportFile(project.PkgPaths[0], "notebook.go", framework); err != nil {
				t.Fatal(err)
			}
			s := prepareScript(t, ctx, fmt.Sprintf(source, tc.importLiteral), tc.config)
			if got := len(s.locations["Page.page"]) != 0; got != (tc.config.Project != nil) {
				t.Fatalf("configured extension: %v", s.locations)
			}
			s.breakAt("Page.gox", 4)
			receiver := s.expectStop("Page.gox", 4, "breakpoint").Receiver
			s.continueToExit()
			if tc.config.Project == nil {
				if receiver != nil {
					t.Fatalf("unexpected class receiver: %+v", receiver)
				}
				return
			}
			if receiver == nil || len(receiver.Children) != 2 || field(t, *receiver, "count").Value != tc.count ||
				field(t, *receiver, "index").Value != tc.index {
				t.Fatalf("class receiver: %+v", receiver)
			}
		})
	}
}

func TestScriptClassSnapshot(t *testing.T) {
	type project struct{ score int }
	type record struct {
		*project
		id int
	}
	fields := []classField{
		{name: "id", typ: "int", index: []int{1}},
		{name: "score", typ: "int", index: []int{0, 0}},
	}
	values := newValueSnapshot(reflect.TypeFor[record]().PkgPath())
	for _, self := range []any{record{}, (*record)(nil), new(struct{})} {
		if got := values.receiver(fields, self); got != nil {
			t.Errorf("unexpected receiver snapshot for %T: %+v", self, got)
		}
	}
	self := &record{id: 17} // The embedded project has not been attached yet.
	receiver := values.receiver(fields, self)
	if receiver == nil {
		t.Fatal("missing record receiver")
	}
	if field(t, *receiver, "id").Value != "17" || field(t, *receiver, "score").Value != "<unavailable>" {
		t.Fatalf("fields before project attachment: %+v", receiver.Children)
	}
	values.remaining = 1
	receiver = values.receiver(fields, self)
	if len(receiver.Children) != 1 || receiver.Children[0].Name != "id" || !strings.Contains(receiver.Value, "showing 1 of 2") || values.remaining != 0 {
		t.Errorf("truncated receiver = %+v, remaining budget = %d", receiver, values.remaining)
	}
}

func TestLocalsLimitUsesVisibleNames(t *testing.T) {
	var names, args []string
	for i := range 70 {
		names = append(names, fmt.Sprintf("v%02d", i))
		args = append(args, strconv.Itoa(i))
	}
	source := fmt.Sprintf(`package main
func main() {
 aOuter := 7
 _ = aOuter
 func(%s int) {
  //line main.xgo:1
  _ = v00
 }(%s)
}`, strings.Join(names, ","), strings.Join(args, ","))
	s := startScript(t, source)
	s.breakAt("main.xgo", 1)
	locals := s.expectStop("main.xgo", 1, "breakpoint").Variables
	if len(locals) != 64 {
		t.Fatalf("captured %d variables", len(locals))
	}
	for i, v := range locals {
		if v.Name != names[i] || v.Value != args[i] {
			t.Fatalf("variable %d = %+v, want %s = %s", i, v, names[i], args[i])
		}
	}
	s.continueToExit()
}
