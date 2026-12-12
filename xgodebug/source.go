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
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/goplus/ixgo/xgobuild"
	"github.com/goplus/mod/modfile"
)

type location struct {
	source string
	line   int
}

// sourceMap resolves physical positions in the lowered Go file. Only the
// locations of inserted statement entries survive into SSA binding.
type sourceMap struct {
	file  *token.File
	lines map[int]location
}

func (m sourceMap) at(pos token.Pos) location {
	return m.lines[m.file.PositionFor(pos, false).Line]
}

// lookupClass is used both when compiling a single file and when reading
// the //line directives of a package compiled by the host.
func (c *Config) lookupClass(ext string) (*modfile.Project, bool) {
	p := c.Project
	if p == nil {
		return xgobuild.LookupClass(ext)
	}
	if p.Ext == ext || slices.ContainsFunc(p.Works, func(w *modfile.Class) bool {
		return w != nil && w.Ext == ext
	}) {
		return p, true
	}
	return nil, false
}

// XGo emits a //line comment immediately above each lowered statement. Some
// comments are indented, which the Go parser does not treat as directives.
// Match physical positions to the comments without changing the input to ixgo.
func (c *Config) mapSources(fset *token.FileSet, file *ast.File, root string) (sourceMap, classLayout) {
	m := sourceMap{file: fset.File(file.Pos()), lines: make(map[int]location)}
	project := c.Project
	mixed := false
	for _, group := range file.Comments {
		for _, comment := range group.List {
			loc, ext := parseLineDirective(root, comment.Text)
			if loc.source == "" {
				continue
			}
			if p, ok := c.lookupClass(modfile.ClassExt(path.Base(loc.source))); ok {
				if project == nil {
					project = p
				} else if project != p {
					mixed = true
				}
			} else if !xgobuild.IsSourceExt(ext) && !slices.Contains(c.SourceExtensions, ext) {
				continue
			}
			m.lines[m.file.PositionFor(comment.Pos(), false).Line+1] = loc
		}
	}
	// Mixed projects share source mapping but have no common receiver layout.
	if mixed {
		return m, classLayout{}
	}
	return m, newClassLayout(project, c.TrustSerialHost)
}

// parseLineDirective reads //line file.ext:line[:column]. Only a colon
// after the extension separates the position from a Windows path.
func parseLineDirective(root, text string) (location, string) {
	raw, ok := strings.CutPrefix(text, "//line ")
	if !ok {
		return location{}, ""
	}
	dot := strings.LastIndexByte(raw, '.')
	if dot <= 0 {
		return location{}, ""
	}
	ext, pos, ok := strings.Cut(raw[dot:], ":")
	if !ok || len(ext) < 2 || strings.ContainsAny(ext, "/\\") {
		return location{}, ""
	}
	row, col, hasCol := strings.Cut(pos, ":")
	if hasCol && (col == "" || strings.Trim(col, "0123456789") != "") {
		return location{}, ""
	}
	line, err := strconv.ParseUint(row, 10, strconv.IntSize-1)
	if err != nil || line == 0 {
		return location{}, ""
	}
	return location{relativeSourcePath(root, raw[:dot+len(ext)]), int(line)}, ext
}

// Keep source identifiers portable and confined to the host's source root.
// The compiler can emit both native absolute paths and virtual FS paths.
func relativeSourcePath(root, name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if filepath.IsAbs(name) {
		if root == "" {
			return ""
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return ""
		}
		name = filepath.ToSlash(rel)
	}
	name = path.Clean(name)
	if !fs.ValidPath(name) || !filepath.IsLocal(name) || strings.Contains(name, ":") {
		return ""
	}
	return name
}
