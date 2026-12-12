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
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// The expansion budget is shared by all frames in a stopped event.
const (
	maxValueDepth    = 4
	maxValueChildren = 32
	maxSnapshotNodes = 256
	maxValueText     = 256
)

// Every array and slice uses the same bounded set of display names.
var indexNames = func() (names [maxValueChildren]string) {
	for i := range names {
		names[i] = "[" + strconv.Itoa(i) + "]"
	}
	return names
}()

type valueSnapshot struct {
	scriptPackage string
	remaining     int
}

func newValueSnapshot(scriptPackage string) *valueSnapshot {
	return &valueSnapshot{scriptPackage: scriptPackage, remaining: maxSnapshotNodes}
}

func (s *valueSnapshot) receiver(fields []classField, self any) *Variable {
	v := reflect.ValueOf(self)
	if len(fields) == 0 || v.Kind() != reflect.Pointer {
		return nil
	}
	instance := v.Elem()
	if instance.Kind() != reflect.Struct || instance.Type().PkgPath() != s.scriptPackage {
		return nil
	}
	typ := shortText(v.Type().String())
	receiver := &Variable{Name: receiverName, Type: typ, Value: typ}
	s.children(receiver, len(fields), maxFrameVariables, func(i int) Variable {
		field := fields[i]
		if field.index != nil {
			if value, err := instance.FieldByIndexErr(field.index); err == nil {
				return s.variable(field.name, value, 0, false)
			}
		}
		return Variable{Name: field.name, Type: field.typ, Value: "<unavailable>"}
	})
	return receiver
}

func (s *valueSnapshot) describeRef(name string, value any, address, private bool) Variable {
	v := reflect.ValueOf(value)
	if address && v.Kind() == reflect.Pointer {
		// ixgo returns the address operand itself. Reading the cell here
		// would introduce a load the script never made.
		if v.IsNil() || !private {
			return Variable{Name: name, Type: shortText(v.Type().Elem().String()), Value: "<unavailable>"}
		}
		v = v.Elem()
		// Owning a cell proves nothing about the storage its value points to.
		private = false
	}
	return s.variable(name, v, 0, private)
}

// Read scalars with reflect's kind-specific accessors, including private script
// fields. Calling Interface or formatting a value could invoke user code.
func (s *valueSnapshot) variable(name string, v reflect.Value, depth int, private bool) Variable {
	for v.Kind() == reflect.Interface && !v.IsNil() {
		v = v.Elem()
	}
	result := Variable{Name: name, Type: "nil", Value: "nil"}
	if !v.IsValid() {
		return result
	}
	result.Type = shortText(v.Type().String())
	if text, _ := scalarText(v); text != "" {
		result.Value = text
		return result
	}
	result.Value = result.Type
	switch v.Kind() {
	case reflect.Float32, reflect.Float64:
		result.Value = strconv.FormatFloat(v.Float(), 'g', -1, v.Type().Bits())
	case reflect.Complex64, reflect.Complex128:
		result.Value = strconv.FormatComplex(v.Complex(), 'g', -1, v.Type().Bits())
	case reflect.Pointer, reflect.Slice, reflect.Map:
		switch {
		case v.IsNil():
			result.Value = "nil"
		case private:
			if v.Kind() == reflect.Map {
				s.expandMap(&result, v)
			} else {
				s.expand(&result, v, depth)
			}
		case v.Kind() == reflect.Slice:
			// The observed slice header belongs to this observation. Its
			// backing array may still be changing on another goroutine.
			result.Value += " (len=" + strconv.Itoa(v.Len()) + ", elements not captured)"
		case v.Kind() == reflect.Map:
			result.Value += " (entries not captured)"
		default:
			result.Value += " (pointee not captured)"
		}
	case reflect.Struct, reflect.Array:
		s.expand(&result, v, depth)
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.UnsafePointer:
		if v.IsZero() {
			result.Value = "nil"
		}
	}
	return result
}

func (s *valueSnapshot) expand(result *Variable, v reflect.Value, depth int) {
	if v.Kind() == reflect.Pointer && v.Type().Elem().Kind() == reflect.Struct {
		v = v.Elem()
	}

	limit := maxValueChildren
	if depth >= maxValueDepth {
		limit = 0
	}
	switch v.Kind() {
	case reflect.Struct:
		if pkg := v.Type().PkgPath(); pkg != "" && pkg != s.scriptPackage {
			// Host code may update its state while the script is paused.
			result.Value += " (host)"
			return
		}
		s.children(result, v.NumField(), limit, func(i int) Variable {
			return s.variable(v.Type().Field(i).Name, v.Field(i), depth+1, false)
		})
	case reflect.Array, reflect.Slice:
		result.Indexed = true
		result.Value += " (len=" + strconv.Itoa(v.Len()) + ")"
		s.children(result, v.Len(), limit, func(i int) Variable {
			return s.variable(indexNames[i], v.Index(i), depth+1, false)
		})
	case reflect.Pointer:
		s.children(result, 1, limit, func(int) Variable {
			return s.variable("*", v.Elem(), depth+1, false)
		})
	}
}

// Reserve only the visible prefix. Charge each child before descending
// because a nested value can consume the rest of the stop's budget.
func (s *valueSnapshot) children(result *Variable, count, limit int, read func(int) Variable) {
	n := min(count, limit, s.remaining)
	result.Children = slices.Grow(result.Children, n)
	for i := 0; i < n && s.remaining > 0; i++ {
		s.remaining--
		result.Children = append(result.Children, read(i))
	}
	markTruncation(result, count)
}

func markTruncation(result *Variable, count int) {
	if shown := len(result.Children); shown < count {
		result.Value += " (showing " + strconv.Itoa(shown) + " of " + strconv.Itoa(count) + ")"
	}
}

func shortText(text string) string {
	prefix, suffix := textPreview(text)
	return prefix + suffix
}

// Limit the number of runes inspected even for very large script strings.
func textPreview(text string) (prefix, suffix string) {
	if len(text) > maxValueText {
		n := 0
		for i := range text {
			if n == maxValueText {
				return text[:i], "…"
			}
			n++
		}
	}
	return text, ""
}

func (s *valueSnapshot) expandMap(result *Variable, v reflect.Value) {
	count := v.Len()
	result.Value = result.Type + " (len=" + strconv.Itoa(count) + ")"
	iter := v.MapRange()
	s.children(result, count, maxValueChildren, func(i int) Variable {
		iter.Next() // Only private maps are expanded, so count is stable.
		key := iter.Key()
		if label, ok := scalarText(key); ok {
			return s.variable("["+label+"]", iter.Value(), 1, false)
		}
		// A key without a unique literal (e.g. NaN) needs its own row.
		entry := Variable{Name: "entry " + strconv.Itoa(i), Value: "map entry"}
		if s.remaining >= 2 {
			s.remaining -= 2
			entry.Children = []Variable{s.variable("key", key, 2, false), s.variable("value", iter.Value(), 2, false)}
		} else {
			markTruncation(&entry, 2)
		}
		return entry
	})
	slices.SortStableFunc(result.Children, func(a, b Variable) int { return strings.Compare(a.Name, b.Name) })
}

// scalarText returns an empty string for unsupported kinds. Only complete
// literals can also appear verbatim in map index expressions.
func scalarText(v reflect.Value) (string, bool) {
	switch v.Kind() {
	case reflect.String:
		prefix, suffix := textPreview(v.String())
		return strconv.Quote(prefix) + suffix, suffix == ""
	case reflect.Bool:
		return strconv.FormatBool(v.Bool()), true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(v.Uint(), 10), true
	}
	return "", false
}
