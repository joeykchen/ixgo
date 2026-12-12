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

// Package model defines XGo debugger commands and snapshots. Front ends can
// use these data types without linking the interpreter or the SSA builder.
package model

// Execution commands use the corresponding Debug Adapter Protocol names.
const (
	Pause    = "pause"
	Continue = "continue"
	StepOver = "next"
	StepIn   = "stepIn"
	StepOut  = "stepOut"
)

// Stop holds the suspended script frames, innermost first.
type Stop struct {
	Reason string  `json:"reason,omitempty"`
	Frames []Frame `json:"frames,omitempty"`
}

// Frame identifies one script invocation and its visible bindings.
type Frame struct {
	Source    string     `json:"source"`
	Line      int        `json:"line"`
	Function  string     `json:"function,omitempty"`
	Variables []Variable `json:"variables,omitempty"`
	Receiver  *Variable  `json:"receiver,omitempty"`
}

// Variable is a bounded snapshot with no pointers to live script storage.
type Variable struct {
	Name     string     `json:"name"`
	Type     string     `json:"type"`
	Value    string     `json:"value"`
	Children []Variable `json:"children,omitempty"`
	Indexed  bool       `json:"indexed,omitempty"` // Children are array or slice elements.
}

// IsResume reports whether action continues or steps a paused script.
func IsResume(action string) bool {
	switch action {
	case Continue, StepOver, StepIn, StepOut:
		return true
	}
	return false
}
