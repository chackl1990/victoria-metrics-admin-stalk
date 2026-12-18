// Merge a verified, patched reference tree into another release. Reject
// ambiguous or changed signatures. Never write into a live installation.
package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

type method struct {
	sig, body  string
	start, end int
}

func stop(path, reason string) {
	fmt.Fprintf(os.Stderr, "[ERROR] stage=adapt file=%s %s\n", path, reason)
	os.Exit(1)
}
func read(path string) []byte {
	b, e := os.ReadFile(path)
	if e != nil {
		stop(path, e.Error())
	}
	return b
}
func funcs(path string, b []byte) map[string]method {
	fs := token.NewFileSet()
	file, e := parser.ParseFile(fs, path, b, parser.SkipObjectResolution)
	if e != nil {
		stop(path, e.Error())
	}
	result := map[string]method{}
	for _, d := range file.Decls {
		f, ok := d.(*ast.FuncDecl)
		if !ok || f.Body == nil || f.Name.Name == "init" {
			continue
		}
		name := f.Name.Name
		if f.Recv != nil {
			var rec bytes.Buffer
			_ = format.Node(&rec, fs, f.Recv.List[0].Type)
			name = rec.String() + "." + name
		}
		a, h, z := fs.Position(f.Pos()).Offset, fs.Position(f.Body.Pos()).Offset, fs.Position(f.End()).Offset
		if _, ok := result[name]; ok {
			stop(path, "ambiguous function "+name)
		}
		result[name] = method{strings.TrimSpace(string(b[a:h])), string(b[a:z]), a, z}
	}
	return result
}

type edit struct {
	old  method
	next string
}

func replace(b []byte, edits []edit) []byte {
	sort.Slice(edits, func(i, j int) bool { return edits[i].old.start > edits[j].old.start })
	for _, e := range edits {
		b = append(b[:e.old.start:e.old.start], append([]byte(e.next), b[e.old.end:]...)...)
	}
	return b
}
func merge(path string, current, base, patch []byte) []byte {
	dir, err := os.MkdirTemp("", "vm-adapt-")
	if err != nil {
		stop(path, err.Error())
	}
	defer os.RemoveAll(dir)
	for file, data := range map[string][]byte{"current": current, "base": base, "patched": patch} {
		if err := os.WriteFile(filepath.Join(dir, file), data, 0600); err != nil {
			stop(path, err.Error())
		}
	}
	cmd := exec.Command("git", "merge-file", "--diff3", "-p", "current", "base", "patched")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		i := bytes.Index(out, []byte("<<<<<<<"))
		if i < 0 {
			i = 0
		}
		stop(path, fmt.Sprintf("three-way conflict: %s\n%s", err, out[i:min(len(out), i+900)]))
	}
	return out
}
func main() {
	if len(os.Args) < 5 {
		panic("usage: adapt BASE PATCHED TARGET FILE...")
	}
	for _, p := range os.Args[4:] {
		base := read(filepath.Join(os.Args[1], p))
		patch := read(filepath.Join(os.Args[2], p))
		target := filepath.Join(os.Args[3], p)
		current := read(target)
		orig, changed, up := funcs(p, base), funcs(p, patch), funcs(p, current)
		// Releases before the context-aware snapshot API used a non-cancellable
		// function. Move only the serialization guard to its verified counterpart.
		if p == "lib/storage/storage.go" && up["*Storage.CreateSnapshot"].body == "" {
			legacy := up["*Storage.MustCreateSnapshot"]
			newHook := changed["*Storage.CreateSnapshot"]
			oldHook := orig["*Storage.CreateSnapshot"]
			guard := "\n\ts.deleteMu.Lock()\n\tdefer s.deleteMu.Unlock()"
			if legacy.sig != "func (s *Storage) MustCreateSnapshot() string" || !strings.Contains(legacy.body, "s.snapshotLock.Lock()") || strings.Replace(newHook.body, guard, "", 1) != oldHook.body || !strings.Contains(newHook.body, guard) {
				stop(p, "unsupported snapshot implementation")
			}
			current = replace(current, []edit{{legacy, strings.Replace(legacy.body, "{", "{"+guard, 1)}})
			patch = replace(patch, []edit{{newHook, oldHook.body}})
			changed = funcs(p, patch)
			up = funcs(p, current)
			fmt.Println("[OK] stage=adapt snapshot=MustCreateSnapshot")
		}
		var a, b []edit
		for name, old := range orig {
			next, ok := changed[name]
			if !ok || next.body == old.body {
				continue
			}
			actual, found := up[name]
			if !found || actual.sig != old.sig {
				stop(p, fmt.Sprintf("function=%s expected=%q actual=%q", name, old.sig, actual.sig))
			}
			if actual.body == old.body {
				a = append(a, edit{old, next.body})
				b = append(b, edit{actual, next.body})
			}
		}
		for name := range changed {
			if _, present := orig[name]; !present {
				if _, collision := up[name]; collision {
					stop(p, "new upstream function collides with "+name)
				}
			}
		}
		out := merge(p, replace(current, b), replace(base, a), patch)
		got := funcs(p, out)
		for name, next := range changed {
			if old, ok := orig[name]; !ok || old.body != next.body {
				if got[name].sig != next.sig {
					stop(p, "missing or incompatible patched function "+name)
				}
			}
		}
		if err := os.WriteFile(target, out, 0644); err != nil {
			stop(p, err.Error())
		}
		fmt.Printf("[OK] stage=adapt file=%s AST_replacements=%d\n", p, len(a))
	}
}
