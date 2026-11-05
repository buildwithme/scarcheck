package main

// The process guard: git starts only at the git runner's two starts (gitx.go: gitExec and
// startGitBatchUntil), a command only in check.go:runCommand through startCommand, and other
// processes only in the functions named here. The fill (fill*.go, cancel*.go) reaches git only
// through listTree and its own batch reader, and the rest of hs hands it no value that reaches
// git. No build lane edits this file; the lead checks every merge leaves it alone.

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// processCalls start a process, or (exec.Cmd) build one to start.
var processCalls = map[string][]string{"os/exec": {"Command", "CommandContext", "Cmd"}, "os": {"StartProcess"},
	"syscall": {"ForkExec", "Exec", "StartProcess"}}

// processMethods start an exec.Cmd, whatever the selector's receiver.
var processMethods = []string{"Start", "Run", "Output", "CombinedOutput"}

// processAllowed start what they like.
var processAllowed = map[string]bool{"sync.go:sshHostName": true, "account.go:openBrowser": true}

// processSeeds reach a process, besides what uses a processCall, a processMethod or a runner internal.
var processSeeds = []string{"runCommand", "openBrowser", "sshHostName", "startCommand", "endCommand"}

func inGitx(file, _ string) bool { return file == "gitx.go" }

func inRunCommand(file, fn string) bool { return file == "check.go" && fn == "runCommand" }

func inGitStarts(file, fn string) bool {
	return file == "gitx.go" && (fn == "gitExec" || fn == "startGitBatchUntil")
}

// runnerInternals start git, or a binary or command their caller picks: each only where its rule says.
var runnerInternals = map[string]func(file, fn string) bool{
	"gitRun":             inGitx,
	"gitExec":            inGitx,
	"gitVersionCheck":    inGitx,
	"findGit":            inGitx,
	"gitCandidates":      inGitx,
	"gitCommand":         inGitStarts,
	"startGitBatchUntil": func(file, _ string) bool { return file == "repo.go" },
	"startCommand":       inRunCommand,
	"endCommand":         inRunCommand,
}

// onceCalls are what these functions call exactly once: the only process builds and starts hs has.
var onceCalls = map[string][]string{
	"gitx.go:gitCommand":         {"os/exec.CommandContext"},
	"gitx.go:gitExec":            {"gitCommand", ".Start"},
	"gitx.go:startGitBatchUntil": {"gitCommand", ".Start"},
	"check.go:runCommand":        {"os/exec.CommandContext", "startCommand"},
	"cancel.go:startCommand":     {".Start"},
}

// fillWays are the fill's only ways to git: listTree's one runner call, and the fill's own batch reader.
var fillWays = map[string][]string{"fill_write.go:listTree": {"git", "runGit", "gitEach"}, "fill.go:(*fill).write": {"objTree"}}

// runsOnce: these functions call these names, which run git, once: one call, in no loop, closure or goto.
var runsOnce = map[string]struct {
	names []string
	what  string
}{"fill_write.go:listTree": {[]string{"git", "runGit", "gitEach"}, "the runner"}, "fill.go:fillTree": {[]string{"listTree"}, "listTree"}}

// The raw system calls hs makes: syscall.SYS_ names, and macOS numbers Go's syscall package has no name for.
var (
	allowedSysNames  = []string{"FCNTL", "POLL", "PPOLL", "OPENAT", "UNLINKAT", "FSTATAT", "NEWFSTATAT", "FCHMODAT", "WAITID", "SETATTRLISTAT", "READLINKAT", "LINKAT"}
	allowedSysDarwin = map[int64]string{173: "waitid", 202: "sysctl", 336: "proc_info", 463: "openat", 465: "renameat", 467: "fchmodat", 470: "fstatat64", 471: "linkat", 472: "unlinkat", 473: "readlinkat", 475: "mkdirat", 524: "setattrlistat"}
)

// onlySys are syscall.SYS_ names only the functions named may use, each as the number of a raw
// system call whose second argument is the one request named (syscall.<request>, in a uintptr
// conversion or not). The trust question reads the terminal's foreground group with ioctl, and no
// other ioctl runs: TIOCSTI, say, types into the terminal.
var onlySys = map[string]struct {
	in      []string // "file:function"
	request string
}{"IOCTL": {[]string{"procparent_darwin.go:tcgetpgrp", "procparent_linux.go:tcgetpgrp"}, "TIOCGPGRP"}}

func onlySysMsg(where, name string) string {
	o := onlySys[name]
	return where + " uses syscall.SYS_" + name + ", which only " + strings.Join(o.in, " and ") + " may use, with syscall." + o.request + " as the request"
}

// rawSyscall matches the syscall package's functions that take a system call number.
var rawSyscall = regexp.MustCompile(`^(Raw|AllThreads)?Syscall(\d*|N|NoError)$`)

// isFillFile: the fill's files, which reach git only through fillWays.
func isFillFile(rel string) bool {
	return path.Dir(rel) == "." && (strings.HasPrefix(rel, "fill") || strings.HasPrefix(rel, "cancel"))
}

// darwinFile: Go builds a file so named only for macOS (and iOS), whatever its build line says.
var darwinFile = regexp.MustCompile(`_darwin(_amd64|_arm64)?\.go$`)

// deniedStd are the standard library's packages that start processes, load code, or (reflect) call
// what no name in the source shows (go list -deps std, Go 1.26).
var deniedStd = []string{"C", "plugin", "net/http/cgi", "net/http/fcgi", "go/build", "go/importer", "runtime/cgo", "reflect"}

// outsideStd are the only imports from outside the standard library.
var outsideStd = []string{"gopkg.in/yaml.v3", "github.com/BurntSushi/toml", "github.com/buildwithme/hindsight/cli/cloud"}

// builtExts are the files besides .go that Go builds into a package (go/build's fileListForExt, Go 1.26).
var builtExts = []string{".c", ".cc", ".cpp", ".cxx", ".m", ".h", ".hh", ".hpp", ".hxx", ".f", ".F", ".for", ".f90", ".s", ".S", ".sx", ".swig", ".swigcxx", ".syso"}

// cmdFields are exec.Cmd's fields: the cancel functions that take a command start or end it as runCommand built it.
var cmdFields = []string{"Path", "Args", "Env", "Dir", "Stdin", "Stdout", "Stderr", "ExtraFiles", "SysProcAttr", "Process", "ProcessState", "Err", "Cancel", "WaitDelay"}

// cmdShared are the fields a copy shares with the command: a cancel function does not touch them at all.
var cmdShared = []string{"Path", "Args", "Env", "ExtraFiles", "SysProcAttr"}

// cmdTargets pick what a command runs: runCommand and gitx.go build commands and leave them alone.
var cmdTargets = []string{"Path", "Args"}

func sysNameMsg(where, name string) string {
	return where + " uses syscall." + name + ", which processguard_test.go does not list: ask the lead to add it to allowedSysNames"
}

func rawSysMsg(where, fn string) string {
	return where + " calls syscall." + fn + " with a number the guard cannot check: pass syscall.SYS_<NAME>, or in a _darwin.go file a const set to the number, and ask the lead to list it in processguard_test.go"
}

var stdPaths sync.Map // import path -> bool

// stdPkg: p is a standard library package, a folder under $GOROOT/src with each part named exactly so.
func stdPkg(p string) bool {
	if v, ok := stdPaths.Load(p); ok {
		return v.(bool)
	}
	dir := filepath.Join(runtime.GOROOT(), "src")
	std := runtime.GOROOT() != "" && !strings.HasPrefix(p+"/", "cmd/") && !strings.HasPrefix(p+"/", "vendor/")
	for _, part := range strings.Split(p, "/") {
		if !std {
			break
		}
		ents, err := os.ReadDir(dir)
		std = err == nil && slices.ContainsFunc(ents, func(e fs.DirEntry) bool { return e.IsDir() && e.Name() == part })
		dir = filepath.Join(dir, part)
	}
	stdPaths.Store(p, std)
	return std
}

// guardFile is one parsed non-test file. Parsing resolves each file's own names, so an
// identifier with no Obj, or one whose Obj is a top-level declaration, is package-level.
type guardFile struct {
	rel   string // slash path under cli/
	file  *ast.File
	names map[string]string // local import name -> path
	top   map[any]bool      // top-level declarations, where a package-level Obj.Decl points
	bad   []string          // what the file breaks by its imports and directives alone
}

// guardDecl is one top-level declaration: a function or method, or a var, const, type or import group.
type guardDecl struct {
	gf   *guardFile
	key  string // "f", "(*T).f", "(T).f"; "(package level)" for a group
	recv string // a method's receiver type
	node ast.Node
}

// guardPkg is what the rules know of one package as a whole.
type guardPkg struct {
	reach      map[string]bool
	sysOK      map[string]bool     // every declaration of the name is a _darwin.go const set to a listed macOS number
	fill       map[string]string   // name -> "func", "var", "const" or "type": what the fill files declare, and types made as or aliasing their types
	fillSel    map[string]bool     // the fill files' methods, and their structs' fields of func type
	fillFields []string            // their structs' fields
	fieldTypes map[string][]string // a struct field's name -> the names in its type, over every struct of the package
}

// fillish: e is a value of the fill: a var of the fill files, a local declared or made as a fill
// type or by a fill function (kinds), or a field some struct declares with a fill type.
func (p *guardPkg) fillish(gf *guardFile, e ast.Expr, kinds map[*ast.Object][]string) bool {
	isFill := func(names []string) bool {
		return slices.ContainsFunc(names, func(s string) bool { return p.fill[s] == "type" || p.fill[s] == "func" })
	}
	switch x := e.(type) {
	case *ast.Ident:
		if x.Obj == nil || gf.top[x.Obj.Decl] {
			return p.fill[x.Name] == "var"
		}
		return isFill(kinds[x.Obj])
	case *ast.SelectorExpr:
		return isFill(p.fieldTypes[x.Sel.Name])
	case *ast.CallExpr:
		return isFill(namesIn(x.Fun))
	case *ast.TypeAssertExpr:
		return isFill(namesIn(x.Type)) || p.fillish(gf, x.X, kinds)
	case *ast.ParenExpr:
		return p.fillish(gf, x.X, kinds)
	case *ast.StarExpr:
		return p.fillish(gf, x.X, kinds)
	case *ast.IndexExpr:
		return p.fillish(gf, x.X, kinds)
	case *ast.SliceExpr:
		return p.fillish(gf, x.X, kinds)
	}
	return false
}

// namesIn is every name in n.
func namesIn(n ast.Node) []string {
	var names []string
	if n != nil {
		ast.Inspect(n, func(c ast.Node) bool {
			if id, ok := c.(*ast.Ident); ok {
				names = append(names, id.Name)
			}
			return true
		})
	}
	return names
}

// localKinds is, for each local of n, the names its declared type holds, or the type of the
// literal or the function it was first set from (made).
func localKinds(n ast.Node) map[*ast.Object][]string {
	kinds := map[*ast.Object][]string{}
	add := func(l ast.Expr, t ast.Node) {
		if id, ok := l.(*ast.Ident); ok && id.Obj != nil {
			kinds[id.Obj] = append(kinds[id.Obj], namesIn(t)...)
		}
	}
	// made is what names a value's type: a literal's type, or the function a call is of.
	made := func(e ast.Expr) ast.Node {
		if u, ok := ast.Unparen(e).(*ast.UnaryExpr); ok {
			e = u.X
		}
		switch x := ast.Unparen(e).(type) {
		case *ast.CompositeLit:
			return x.Type
		case *ast.CallExpr:
			return x.Fun
		}
		return nil
	}
	ast.Inspect(n, func(c ast.Node) bool {
		switch c := c.(type) {
		case *ast.Field:
			for _, id := range c.Names {
				add(id, c.Type)
			}
		case *ast.ValueSpec:
			for _, id := range c.Names {
				add(id, c.Type)
				for _, v := range c.Values {
					add(id, made(v))
				}
			}
		case *ast.AssignStmt:
			if c.Tok == token.DEFINE {
				for _, l := range c.Lhs {
					for _, r := range c.Rhs {
						add(l, made(r))
					}
				}
			}
		}
		return true
	})
	return kinds
}

var guardParsed sync.Map // rel + "\x00" + source -> *guardFile

func parseGuardFile(t *testing.T, rel, src string) *guardFile {
	if gf, ok := guardParsed.Load(rel + "\x00" + src); ok {
		return gf.(*guardFile)
	}
	f, err := parser.ParseFile(token.NewFileSet(), rel, src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	gf := &guardFile{rel: rel, file: f, names: map[string]string{}, top: map[any]bool{}}
	for _, im := range f.Imports {
		p, _ := strconv.Unquote(im.Path.Value)
		name := path.Base(p)
		if im.Name != nil {
			name = im.Name.Name
		}
		gf.names[name] = p
		std := stdPkg(p)
		switch {
		case name == ".":
			gf.bad = append(gf.bad, rel+" dot-imports "+p)
		case std && slices.Contains(deniedStd, p) || !std && !slices.Contains(outsideStd, p):
			gf.bad = append(gf.bad, rel+" imports "+p)
		}
	}
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			for _, d := range []string{"//go:linkname", "//go:cgo_"} {
				if strings.HasPrefix(c.Text, d) {
					gf.bad = append(gf.bad, rel+" has "+d)
				}
			}
		}
	}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				gf.top[d] = true
			}
		case *ast.GenDecl:
			for _, s := range d.Specs {
				gf.top[s] = true
			}
		}
	}
	guardParsed.Store(rel+"\x00"+src, gf)
	return gf
}

// guardTree reads the files under dir the guard judges: non-test .go files, go.mod and go.work
// with their source, and the other files Go builds by name. Folders Go does not build from are left out.
func guardTree(t *testing.T, dir string) map[string]string {
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != dir && (strings.HasPrefix(d.Name(), ".") || strings.HasPrefix(d.Name(), "_") || d.Name() == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		switch ext := path.Ext(rel); {
		case slices.Contains(builtExts, ext):
			files[rel] = ""
		case ext == ".go" && !strings.HasSuffix(rel, "_test.go"), d.Name() == "go.mod", d.Name() == "go.work":
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			files[rel] = string(b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// processStarts lists what breaks the guard in files (slash path under cli/ -> source), as
// "file:function uses name" and the like, in a stable order.
func processStarts(t *testing.T, files map[string]string) []string {
	var bad []string
	pkgs := map[string][]*guardFile{}
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		switch base := path.Base(rel); {
		case slices.Contains(builtExts, path.Ext(rel)):
			bad = append(bad, rel+" is not Go source, and Go builds it")
		case base == "go.mod":
			if slices.ContainsFunc(strings.Split(files[rel], "\n"), func(l string) bool { return strings.HasPrefix(strings.TrimSpace(l), "replace") }) {
				bad = append(bad, rel+" has a replace")
			}
		case base == "go.work":
			bad = append(bad, rel+" changes which code the build uses")
		case path.Ext(rel) == ".go" && !strings.HasSuffix(rel, "_test.go"):
			gf := parseGuardFile(t, rel, files[rel])
			bad = append(bad, gf.bad...)
			pkgs[path.Dir(rel)] = append(pkgs[path.Dir(rel)], gf)
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(pkgs)) {
		bad = append(bad, guardPackage(pkgs[dir])...)
	}
	return bad
}

// darwinNumber: e is an integer literal of a listed macOS system call number.
func darwinNumber(e ast.Expr) bool {
	b, ok := e.(*ast.BasicLit)
	if !ok || b.Kind != token.INT {
		return false
	}
	v, err := strconv.ParseInt(b.Value, 0, 64)
	return err == nil && allowedSysDarwin[v] != ""
}

func guardPackage(files []*guardFile) []string {
	pkg := &guardPkg{sysOK: map[string]bool{}, fill: map[string]string{}, fillSel: map[string]bool{}, fieldTypes: map[string][]string{}}
	var decls []guardDecl
	sysDecls := map[string][]bool{} // each top-level declaration of a name: a _darwin.go const set to a listed number
	for _, gf := range files {
		fillFile := isFillFile(gf.rel)
		for _, d := range gf.file.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok {
				key, recv := declKey(fd)
				decls = append(decls, guardDecl{gf, key, recv, fd})
				switch {
				case fd.Recv != nil && fillFile:
					pkg.fillSel[fd.Name.Name] = true
				case fd.Recv == nil:
					sysDecls[fd.Name.Name] = append(sysDecls[fd.Name.Name], false)
					if fillFile {
						pkg.fill[fd.Name.Name] = "func"
					}
				}
				continue
			}
			g := d.(*ast.GenDecl)
			decls = append(decls, guardDecl{gf, "(package level)", "", g})
			for _, s := range g.Specs {
				switch s := s.(type) {
				case *ast.ValueSpec:
					for i, id := range s.Names {
						ok := g.Tok == token.CONST && darwinFile.MatchString(gf.rel) && i < len(s.Values) && darwinNumber(s.Values[i])
						sysDecls[id.Name] = append(sysDecls[id.Name], ok)
						if fillFile {
							pkg.fill[id.Name] = g.Tok.String()
						}
					}
				case *ast.TypeSpec:
					sysDecls[s.Name.Name] = append(sysDecls[s.Name.Name], false)
					if fillFile {
						pkg.fill[s.Name.Name] = "type"
					}
				}
			}
			ast.Inspect(g, func(n ast.Node) bool {
				if st, ok := n.(*ast.StructType); ok {
					for _, f := range st.Fields.List {
						for _, id := range f.Names {
							pkg.fieldTypes[id.Name] = append(pkg.fieldTypes[id.Name], namesIn(f.Type)...)
							if !fillFile {
								continue
							}
							pkg.fillFields = append(pkg.fillFields, id.Name)
							if _, ok := f.Type.(*ast.FuncType); ok {
								pkg.fillSel[id.Name] = true
							}
						}
					}
				}
				return true
			})
		}
	}
	for name, oks := range sysDecls {
		pkg.sysOK[name] = !slices.Contains(oks, false)
	}
	// A type of the other files made as or aliasing a fill type builds fill values too.
	for changed := true; changed; {
		changed = false
		for _, d := range decls {
			if g, ok := d.node.(*ast.GenDecl); ok && g.Tok == token.TYPE && !isFillFile(d.gf.rel) {
				for _, s := range g.Specs {
					s := s.(*ast.TypeSpec)
					if pkg.fill[typeName(s.Type)] == "type" && pkg.fill[s.Name.Name] == "" {
						pkg.fill[s.Name.Name], changed = "type", true
					}
				}
			}
		}
	}
	pkg.reach = reaching(decls)
	var bad []string
	for _, d := range decls {
		bad = append(bad, checkDecl(d, pkg)...)
		if !isFillFile(d.gf.rel) {
			bad = append(bad, handsToFill(d, pkg)...)
		}
	}
	return bad
}

// declKey names a function "f" and a method "(*T).f" or "(T).f".
func declKey(fd *ast.FuncDecl) (key, recv string) {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name, ""
	}
	t := fd.Recv.List[0].Type
	star := ""
	if s, ok := t.(*ast.StarExpr); ok {
		t, star = s.X, "*"
	}
	switch x := t.(type) {
	case *ast.IndexExpr:
		t = x.X
	case *ast.IndexListExpr:
		t = x.X
	}
	if id, ok := t.(*ast.Ident); ok {
		recv = id.Name
	}
	return "(" + star + recv + ")." + fd.Name.Name, recv
}

// inspect walks n, giving fn each node with its parents, nearest last.
func inspect(n ast.Node, fn func(n ast.Node, parents []ast.Node)) {
	var parents []ast.Node
	ast.Inspect(n, func(c ast.Node) bool {
		if c == nil {
			parents = parents[:len(parents)-1]
			return false
		}
		fn(c, parents)
		parents = append(parents, c)
		return true
	})
}

// pkgIdent: id refers to a package-level declaration, not a local, a field, a label or a name being declared.
func pkgIdent(gf *guardFile, id *ast.Ident, parents []ast.Node) bool {
	if len(parents) == 0 || id.Name == "_" || id.Obj != nil && !gf.top[id.Obj.Decl] {
		return false
	}
	switch p := parents[len(parents)-1].(type) {
	case *ast.SelectorExpr:
		return p.Sel != id
	case *ast.Field:
		return !slices.Contains(p.Names, id)
	case *ast.FuncDecl:
		return p.Name != id
	case *ast.TypeSpec:
		return p.Name != id
	case *ast.ValueSpec:
		return !slices.Contains(p.Names, id)
	case *ast.AssignStmt:
		return p.Tok != token.DEFINE || !slices.Contains(p.Lhs, ast.Expr(id))
	case *ast.RangeStmt:
		return p.Tok != token.DEFINE || p.Key != ast.Expr(id) && p.Value != ast.Expr(id)
	case *ast.KeyValueExpr: // a composite literal's key is a field name, or a value no process starts from
		return p.Key != ast.Expr(id)
	case *ast.LabeledStmt, *ast.BranchStmt, *ast.ImportSpec, *ast.File:
		return false
	}
	return true
}

func calledAs(parents []ast.Node, fun ast.Expr) (*ast.CallExpr, bool) {
	if len(parents) == 0 {
		return nil, false
	}
	call, ok := parents[len(parents)-1].(*ast.CallExpr)
	return call, ok && call.Fun == fun
}

// importOf is the import path x names in gf, or "" when x is not an import's name.
func importOf(gf *guardFile, x ast.Expr) string {
	if id, ok := x.(*ast.Ident); ok && id.Obj == nil {
		return gf.names[id.Name]
	}
	return ""
}

// typeName is the type a type expression names, pointer or not.
func typeName(e ast.Expr) string {
	for {
		switch x := e.(type) {
		case *ast.StarExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		case *ast.Ident:
			return x.Name
		default:
			return ""
		}
	}
}

// chain is e, then what it selects, indexes, slices, dereferences, addresses or asserts from, down to its root.
func chain(e ast.Expr) []ast.Expr {
	var c []ast.Expr
	for e != nil {
		c = append(c, e)
		switch x := e.(type) {
		case *ast.SelectorExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.SliceExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		case *ast.UnaryExpr:
			e = x.X
		case *ast.TypeAssertExpr:
			e = x.X
		default:
			e = nil
		}
	}
	return c
}

// rootIdent is the name e's chain starts from, or nil.
func rootIdent(e ast.Expr) *ast.Ident {
	c := chain(e)
	id, _ := c[len(c)-1].(*ast.Ident)
	return id
}

// fieldIn is the first of fields e's chain selects (cmd.Args[2], cmd.SysProcAttr.Setpgid), or "".
func fieldIn(e ast.Expr, fields []string) string {
	for _, x := range chain(e) {
		if s, ok := x.(*ast.SelectorExpr); ok && slices.Contains(fields, s.Sel.Name) {
			return s.Sel.Name
		}
	}
	return ""
}

// stores calls fn with each place n stores values in, and the values: an assignment's left side, a
// var, a range's key and value, a send's channel, a method call's receiver (method), and copy's or
// append's first argument.
func stores(n ast.Node, fn func(dst ast.Expr, vals []ast.Expr, method bool)) {
	ast.Inspect(n, func(c ast.Node) bool {
		switch c := c.(type) {
		case *ast.AssignStmt:
			for _, l := range c.Lhs {
				fn(l, c.Rhs, false)
			}
		case *ast.ValueSpec:
			for _, id := range c.Names {
				fn(id, c.Values, false)
			}
		case *ast.RangeStmt:
			for _, l := range []ast.Expr{c.Key, c.Value} {
				if l != nil {
					fn(l, []ast.Expr{c.X}, false)
				}
			}
		case *ast.SendStmt:
			fn(c.Chan, []ast.Expr{c.Value}, false)
		case *ast.CallExpr:
			switch f := ast.Unparen(c.Fun).(type) {
			case *ast.SelectorExpr:
				fn(f.X, c.Args, true)
			case *ast.Ident:
				if (f.Name == "copy" || f.Name == "append") && f.Obj == nil && len(c.Args) > 0 {
					fn(c.Args[0], c.Args[1:], false)
				}
			}
		}
		return true
	})
}

var guardFlows sync.Map // declaration node -> its locals' flows

// localFlows is, for each local of n (a declaration), the package-level names in what it was set
// from, through other locals too. Only a name, a closure or a literal (or what its chain selects
// from one) carries its names: a call's result or arguments, a parameter or a var's type carry none.
func localFlows(gf *guardFile, n ast.Node) map[*ast.Object][]string {
	if f, ok := guardFlows.Load(n); ok {
		return f.(map[*ast.Object][]string)
	}
	type edge struct {
		to   *ast.Object
		from ast.Expr
	}
	var edges []edge
	stores(n, func(dst ast.Expr, vals []ast.Expr, method bool) {
		id := rootIdent(dst)
		if method || id == nil || id.Obj == nil || id.Obj.Kind != ast.Var || gf.top[id.Obj.Decl] {
			return
		}
		for _, v := range vals {
			c := chain(v)
			switch c[len(c)-1].(type) {
			case *ast.Ident, *ast.FuncLit, *ast.CompositeLit:
				edges = append(edges, edge{id.Obj, v})
			}
		}
	})
	flows := map[*ast.Object][]string{}
	for changed := true; changed; {
		changed = false
		for _, e := range edges {
			for _, name := range valueNames(gf, e.from, flows) {
				if !slices.Contains(flows[e.to], name) {
					flows[e.to], changed = append(flows[e.to], name), true
				}
			}
		}
	}
	guardFlows.Store(n, flows)
	return flows
}

// valueNames is the package-level names e refers to, directly or through the locals it reads.
func valueNames(gf *guardFile, e ast.Expr, flows map[*ast.Object][]string) []string {
	var names []string
	inspect(&ast.ParenExpr{X: e}, func(c ast.Node, parents []ast.Node) {
		id, ok := c.(*ast.Ident)
		switch {
		case !ok:
		case pkgIdent(gf, id, parents):
			names = append(names, id.Name)
		case id.Obj != nil && id.Obj.Kind == ast.Var:
			names = append(names, flows[id.Obj]...)
		}
	})
	return names
}

// reaching is every package-level name whose use can start a process: the seeds, then what
// refers to one. A method that reaches makes its type reach, and so does a type that aliases,
// is defined as or embeds one that reaches; a var reaches when code anywhere stores in it a
// value that reaches. Fill files do not count: every use there of a name that reaches is flagged
// where it is, and their own ways to git are allowed.
func reaching(decls []guardDecl) map[string]bool {
	reach, types := map[string]bool{}, map[string]bool{}
	for n := range runnerInternals {
		reach[n] = true
	}
	for _, n := range processSeeds {
		reach[n] = true
	}
	type node struct {
		name      string
		typ, seed bool
		deps      []string
	}
	var nodes []node
	vars := map[string]bool{}
	for _, d := range decls {
		if g, ok := d.node.(*ast.GenDecl); ok && g.Tok == token.VAR && !isFillFile(d.gf.rel) {
			for _, s := range g.Specs {
				for _, id := range s.(*ast.ValueSpec).Names {
					vars[id.Name] = true
				}
			}
		}
	}
	for _, d := range decls {
		if isFillFile(d.gf.rel) {
			continue
		}
		switch n := d.node.(type) {
		case *ast.FuncDecl:
			deps, seed := refs(d.gf, n)
			if d.recv != "" {
				nodes = append(nodes, node{d.recv, true, seed, deps})
			} else {
				nodes = append(nodes, node{n.Name.Name, false, seed, deps})
			}
		case *ast.GenDecl:
			for _, s := range n.Specs {
				switch s := s.(type) {
				case *ast.ValueSpec:
					if n.Tok == token.VAR {
						deps, seed := refs(d.gf, s)
						for _, id := range s.Names {
							nodes = append(nodes, node{id.Name, false, seed, deps})
						}
					}
				case *ast.TypeSpec:
					deps := []string{typeName(s.Type)}
					if st, ok := s.Type.(*ast.StructType); ok {
						for _, f := range st.Fields.List {
							if len(f.Names) == 0 {
								deps = append(deps, typeName(f.Type))
							}
						}
					}
					nodes = append(nodes, node{s.Name.Name, true, false, deps})
				}
			}
		}
		flows := localFlows(d.gf, d.node)
		stores(d.node, func(dst ast.Expr, vals []ast.Expr, _ bool) {
			if id := rootIdent(dst); id != nil && vars[id.Name] && (id.Obj == nil || d.gf.top[id.Obj.Decl]) {
				var deps []string
				for _, v := range vals {
					deps = append(deps, valueNames(d.gf, v, flows)...)
				}
				nodes = append(nodes, node{id.Name, false, false, deps})
			}
		})
	}
	for changed := true; changed; {
		changed = false
		for _, nd := range nodes {
			if reach[nd.name] && (!nd.typ || types[nd.name]) {
				continue
			}
			if nd.seed || slices.ContainsFunc(nd.deps, func(s string) bool { return reach[s] }) {
				reach[nd.name], changed = true, true
				if nd.typ {
					types[nd.name] = true
				}
			}
		}
	}
	return reach
}

// refs is what n refers to at package level, and whether n starts a process itself.
func refs(gf *guardFile, n ast.Node) (deps []string, starts bool) {
	inspect(n, func(c ast.Node, parents []ast.Node) {
		switch c := c.(type) {
		case *ast.SelectorExpr:
			p := importOf(gf, c.X)
			if slices.Contains(processMethods, c.Sel.Name) || slices.Contains(processCalls[p], c.Sel.Name) && !(p == "os/exec" && c.Sel.Name == "Cmd") {
				starts = true
			}
		case *ast.Ident:
			if pkgIdent(gf, c, parents) {
				deps = append(deps, c.Name)
			}
		}
	})
	return deps, starts
}

// typeOnly: id is T in *T, the type of a named struct field, a parameter or a result.
func typeOnly(parents []ast.Node, id *ast.Ident) bool {
	n := len(parents)
	if n < 4 {
		return false
	}
	star, ok1 := parents[n-1].(*ast.StarExpr)
	field, ok2 := parents[n-2].(*ast.Field)
	_, ok3 := parents[n-3].(*ast.FieldList)
	if !ok1 || !ok2 || !ok3 || star.X != ast.Expr(id) || field.Type != ast.Expr(star) {
		return false
	}
	switch parents[n-4].(type) {
	case *ast.FuncType:
		return true
	case *ast.StructType:
		return len(field.Names) > 0
	}
	return false
}

// cmdTypeOnly: n (exec.Cmd) is the whole type, as a pointer, of a parameter, a result, a struct field or a var.
func cmdTypeOnly(parents []ast.Node, n ast.Expr) bool {
	k := len(parents)
	if k < 2 {
		return false
	}
	star, ok := parents[k-1].(*ast.StarExpr)
	if !ok || star.X != n {
		return false
	}
	switch p := parents[k-2].(type) {
	case *ast.Field:
		return p.Type == ast.Expr(star)
	case *ast.ValueSpec:
		return p.Type == ast.Expr(star)
	}
	return false
}

// shCall: call is exec.CommandContext(ctx, "sh", ...).
func shCall(call *ast.CallExpr) bool {
	if len(call.Args) < 2 {
		return false
	}
	lit, ok := call.Args[1].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	prog, _ := strconv.Unquote(lit.Value)
	return prog == "sh"
}

// repeats: a node with these parents may run more than once, in a loop or a closure.
func repeats(parents []ast.Node) bool {
	return slices.ContainsFunc(parents, func(p ast.Node) bool {
		switch p.(type) {
		case *ast.ForStmt, *ast.RangeStmt, *ast.FuncLit:
			return true
		}
		return false
	})
}

// sysNumber: arg, a raw system call's number, is a syscall.SYS_ name (judged as a selector
// itself), or, in a _darwin.go file, a package const every declaration of which is a _darwin.go
// const set to an allowed macOS number: it builds only there.
func sysNumber(gf *guardFile, arg ast.Expr, sysOK map[string]bool) bool {
	switch a := arg.(type) {
	case *ast.SelectorExpr:
		return importOf(gf, a.X) == "syscall" && strings.HasPrefix(a.Sel.Name, "SYS_")
	case *ast.Ident:
		return sysOK[a.Name] && darwinFile.MatchString(gf.rel) && (a.Obj == nil || gf.top[a.Obj.Decl])
	}
	return false
}

// onlySysCall: n, syscall.SYS_<name>, is the number of a raw system call in a function onlySys
// names for it, with its request as the call's second argument.
func onlySysCall(gf *guardFile, where, name string, n *ast.SelectorExpr, parents []ast.Node) bool {
	o := onlySys[name]
	if !slices.Contains(o.in, where) || len(parents) == 0 {
		return false
	}
	call, ok := parents[len(parents)-1].(*ast.CallExpr)
	if !ok || len(call.Args) < 3 || call.Args[0] != ast.Expr(n) {
		return false
	}
	if f, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); !ok || importOf(gf, f.X) != "syscall" || !rawSyscall.MatchString(f.Sel.Name) {
		return false
	}
	req := ast.Unparen(call.Args[2])
	if c, ok := req.(*ast.CallExpr); ok && len(c.Args) == 1 {
		if id, ok := ast.Unparen(c.Fun).(*ast.Ident); ok && id.Name == "uintptr" && id.Obj == nil {
			req = ast.Unparen(c.Args[0])
		}
	}
	s, ok := req.(*ast.SelectorExpr)
	return ok && importOf(gf, s.X) == "syscall" && s.Sel.Name == o.request
}

func checkDecl(d guardDecl, pkg *guardPkg) []string {
	gf := d.gf
	rel, base := gf.rel, path.Base(gf.rel)
	where := rel + ":" + d.key
	fillFile := isFillFile(rel)
	fd, _ := d.node.(*ast.FuncDecl)
	// cmdTaker: a plain cancel*.go function, where exec.Cmd passes in the parameters; it starts
	// or ends the command runCommand built, as built.
	cmdTaker := fd != nil && fd.Recv == nil && strings.HasPrefix(base, "cancel")
	// pinned: runCommand and the git runner build commands; neither changes what one runs.
	pinned := where == "check.go:runCommand" || rel == "gitx.go"
	var setNo, useNo []string
	switch {
	case cmdTaker:
		setNo, useNo = cmdFields, cmdShared
	case pinned:
		setNo, useNo = cmdTargets, cmdTargets
	}
	var bad []string
	uses, calls := map[string]int{}, map[string]bool{}
	// once: name is one of where's onceCalls, and this use is its first, as a call.
	once := func(name string, called bool) bool {
		if !slices.Contains(onceCalls[where], name) {
			return false
		}
		uses[name]++
		if called && uses[name] == 1 {
			calls[name] = true
		}
		return calls[name] && uses[name] == 1
	}
	ro, runs := runsOnce[where]
	gitUses, again := 0, false
	written := map[ast.Node]bool{} // the chains of what is being written
	write := func(l ast.Expr) {
		if l == nil {
			return
		}
		for _, x := range chain(l) {
			written[x] = true
		}
		if setNo == nil {
			return
		}
		if _, whole := ast.Unparen(l).(*ast.StarExpr); whole {
			bad = append(bad, where+" sets a whole exec.Cmd")
		} else if f := fieldIn(l, setNo); f != "" {
			bad = append(bad, where+" sets ."+f)
		}
	}
	inspect(d.node, func(n ast.Node, parents []ast.Node) {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for _, l := range n.Lhs {
				write(l)
			}
		case *ast.IncDecStmt:
			write(n.X)
		case *ast.RangeStmt:
			if n.Tok == token.ASSIGN {
				write(n.Key)
				write(n.Value)
			}
		case *ast.SelectorExpr:
			call, called := calledAs(parents, n)
			p := importOf(gf, n.X)
			x, sel := fmt.Sprint(n.X), n.Sel.Name
			switch {
			case p == "" && slices.Contains(useNo, sel) && !written[n]:
				bad = append(bad, where+" uses ."+sel)
			case p == "syscall" && strings.HasPrefix(sel, "SYS_"):
				switch name := strings.TrimPrefix(sel, "SYS_"); {
				case onlySys[name].request != "":
					if !onlySysCall(gf, where, name, n, parents) {
						bad = append(bad, onlySysMsg(where, name))
					}
				case !slices.Contains(allowedSysNames, name):
					bad = append(bad, sysNameMsg(where, sel))
				}
			case p == "syscall" && rawSyscall.MatchString(sel):
				if !called || len(call.Args) == 0 || !sysNumber(gf, call.Args[0], pkg.sysOK) {
					bad = append(bad, rawSysMsg(where, sel))
				}
			case slices.Contains(processCalls[p], sel) && !processAllowed[where]:
				ok := false
				switch {
				case p == "os/exec" && sel == "Cmd":
					ok = pinned && cmdTypeOnly(parents, n) || cmdTaker && fd.Type.Params != nil && n.Pos() >= fd.Type.Params.Pos() && n.End() <= fd.Type.Params.End()
				case p == "os/exec" && sel == "CommandContext":
					ok = once(p+"."+sel, called) && (where != "check.go:runCommand" || shCall(call))
				}
				if !ok {
					bad = append(bad, where+" uses "+x+"."+sel)
				}
			}
			if slices.Contains(processMethods, sel) && !processAllowed[where] && !once("."+sel, called) {
				bad = append(bad, where+" uses ."+sel)
			}
		case *ast.Ident:
			if !pkgIdent(gf, n, parents) {
				return
			}
			_, called := calledAs(parents, n)
			if runs {
				if slices.Contains(ro.names, n.Name) {
					gitUses++
					again = again || !called || repeats(parents)
				}
				if n.Name == fd.Name.Name { // it calls itself
					again = true
				}
			}
			switch allow := runnerInternals[n.Name]; {
			case allow != nil && (!allow(rel, d.key) || slices.Contains(onceCalls[where], n.Name) && !once(n.Name, called)):
				bad = append(bad, where+" uses "+n.Name)
			case fillFile && (n.Name == "fillTree" || n.Name == "listTree" && !runs):
				bad = append(bad, where+" uses "+n.Name)
			case fillFile && pkg.reach[n.Name] && !slices.Contains(fillWays[where], n.Name) && !(n.Name == "objTree" && typeOnly(parents, n)):
				bad = append(bad, where+" uses "+n.Name)
			}
		case *ast.BranchStmt:
			if runs && n.Tok == token.GOTO {
				again = true
			}
		}
	})
	if runs && (gitUses > 1 || again) {
		bad = append(bad, where+" may call "+ro.what+" more than once")
	}
	for _, name := range onceCalls[where] {
		if !calls[name] {
			bad = append(bad, where+" does not call "+strings.TrimPrefix(name, "os/"))
		}
	}
	return bad
}

// handsToFill lists where code outside the fill hands it a value that reaches git: an argument
// (or type argument) to a function, var, type or method of the fill files;
// a value stored in one of their vars, or in a field of their structs of a fill value; an element
// of a literal of one of their types.
func handsToFill(d guardDecl, pkg *guardPkg) []string {
	gf := d.gf
	where := gf.rel + ":" + d.key
	flows, kinds := localFlows(gf, d.node), localKinds(d.node)
	var bad []string
	hand := func(to string, vals []ast.Expr) {
		for _, v := range vals {
			for _, name := range valueNames(gf, v, flows) {
				if pkg.reach[name] {
					bad = append(bad, where+" hands "+name+" to "+to)
					return
				}
			}
		}
	}
	pkgLevel := func(id *ast.Ident) bool { return id != nil && (id.Obj == nil || gf.top[id.Obj.Decl]) }
	stores(d.node, func(dst ast.Expr, vals []ast.Expr, method bool) {
		if id := rootIdent(dst); pkgLevel(id) && pkg.fill[id.Name] == "var" {
			hand(id.Name, vals)
			return
		}
		for _, x := range chain(dst) {
			if s, ok := x.(*ast.SelectorExpr); ok && !method && slices.Contains(pkg.fillFields, s.Sel.Name) && pkg.fillish(gf, s.X, kinds) {
				hand("."+s.Sel.Name, vals)
				return
			}
		}
	})
	ast.Inspect(d.node, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			fun, args := ast.Unparen(n.Fun), n.Args
			switch x := fun.(type) {
			case *ast.IndexExpr:
				fun, args = x.X, append([]ast.Expr{x.Index}, args...)
			case *ast.IndexListExpr:
				fun, args = x.X, append(slices.Clone(x.Indices), args...)
			}
			if s, ok := fun.(*ast.StarExpr); ok { // a conversion to *T
				fun = s.X
			}
			switch f := ast.Unparen(fun).(type) {
			case *ast.Ident:
				if k := pkg.fill[f.Name]; pkgLevel(f) && k != "" && k != "const" {
					hand(f.Name, args)
				}
			case *ast.SelectorExpr:
				if pkg.fillSel[f.Sel.Name] && pkg.fillish(gf, f.X, kinds) {
					hand("."+f.Sel.Name, args)
				}
			}
		case *ast.CompositeLit:
			if n.Type != nil {
				ast.Inspect(n.Type, func(c ast.Node) bool {
					if id, ok := c.(*ast.Ident); ok && pkg.fill[id.Name] == "type" {
						hand(id.Name, n.Elts)
						return false
					}
					return true
				})
			}
		}
		return true
	})
	return bad
}

// The guard reads the files Go builds into the package, by name, and skips what Go skips.
func TestGuardTreeReadsWhatGoBuilds(t *testing.T) {
	dir := t.TempDir()
	want := map[string]string{"a.go": "package main\n", "go.mod": "module x\n", "go.work": "go 1.25\n", "sub/b.go": "package sub\n"}
	for i, ext := range builtExts {
		want[fmt.Sprintf("x%d%s", i, ext)] = "" // x.f and x.F are one file on a disk that ignores case
	}
	for name, src := range want {
		putFile(t, filepath.Join(dir, filepath.FromSlash(name)), src)
	}
	for _, name := range []string{"a_test.go", "x.txt", "x.SYSO", "_skip/c.go", ".hidden/c.go", "testdata/c.go", "testdata/x.s"} {
		putFile(t, filepath.Join(dir, filepath.FromSlash(name)), "package main\n")
	}
	if got := guardTree(t, dir); !maps.Equal(got, want) {
		t.Errorf("guardTree read %q, want %q", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}
	dir = t.TempDir()
	putFile(t, filepath.Join(dir, "w", "go.work"), "go 1.25\n")
	if err := os.MkdirAll(filepath.Join(dir, "w", "m", "cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := goWorkAbove(filepath.Join(dir, "w", "m", "cli")); !slices.Equal(got, []string{filepath.Join(dir, "w", "go.work")}) {
		t.Errorf("goWorkAbove found %q, want the go.work two folders up", got)
	}
}

// goWorkAbove lists the go.work files in dir's parents: like a replace, one changes which code the build uses.
func goWorkAbove(dir string) []string {
	var found []string
	for d := filepath.Dir(dir); ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, "go.work")); err == nil {
			found = append(found, filepath.Join(d, "go.work"))
		}
		if filepath.Dir(d) == d {
			return found
		}
	}
}

func TestNoOtherProcessStarts(t *testing.T) {
	abs, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range goWorkAbove(abs) {
		t.Errorf("%s changes which code the build uses, like a replace", w)
	}
	base := guardTree(t, ".")
	if bad := processStarts(t, base); len(bad) > 0 {
		t.Fatalf("the process guard (processguard_test.go) refuses these. hs starts git and commands only where the guard names, so do not add a process start, in gitx.go or anywhere: ask the lead.\n%s", strings.Join(bad, "\n"))
	}
	// Each planted row breaks the guard exactly as wanted; one that is allowed breaks nothing. A
	// file name starting with "+" adds the source to the real file.
	type planted struct {
		files map[string]string
		want  string // the guard's lines, one per line
	}
	one := func(file, src string, want ...string) planted {
		return planted{map[string]string{file: src}, strings.Join(want, "\n")}
	}
	two := func(file1, src1, file2, src2 string, want ...string) planted {
		return planted{map[string]string{file1: src1, file2: src2}, strings.Join(want, "\n")}
	}
	const execFile = "package main\nimport \"os/exec\"\n"
	const sysFile = "package main\nimport \"syscall\"\n"
	const runCmd = "package main\nimport (\n\"context\"\n\"os\"\n\"os/exec\"\n)\n" +
		"func runCommand(command string) error {\n" +
		"\tcmd := exec.CommandContext(context.Background(), \"sh\", \"-c\", command)\n" +
		"\tvar _ *exec.Cmd = cmd\n%s\n" +
		"\tif err := startCommand(cmd); err != nil {\n\t\treturn err\n\t}\n" +
		"\tvar ee *exec.ExitError\n\t_ = ee\n\treturn cmd.Wait()\n}\n"
	run := func(extra string) string { return fmt.Sprintf(runCmd, extra) }
	// gitx is a git runner of the real one's shape: one build, two starts.
	const gitxSrc = "package main\nimport (\n\"context\"\n\"os/exec\"\n)\n" +
		"func gitCommand(ctx context.Context, bin string, args []string) *exec.Cmd {\n\tcmd := exec.CommandContext(ctx, bin, args...)\n\tcmd.Dir = \"/\"\n\treturn cmd\n}\n" +
		"func gitExec(bin string) error {\n\tcmd := gitCommand(nil, bin, nil)\n%s\n\treturn cmd.Start()\n}\n" +
		"func startGitBatchUntil() error {\n\tcmd := gitCommand(nil, \"git\", nil)\n\treturn cmd.Start()\n}\n"
	gitx := func(extra string) string { return fmt.Sprintf(gitxSrc, extra) }
	raw := func(file, fn string) string { return rawSysMsg(file+":planted", fn) }
	tcgetpgrp := func(body string) string {
		return "func tcgetpgrp(fd uintptr) (int, error) {\n\t" + body + "\n\treturn 0, nil\n}\n"
	}
	ioctlMsg := func(where string) string { return onlySysMsg(where, "IOCTL") }
	const hh = "package main\ntype hh struct{}\nfunc (hh) run() { runGit(\"x\") }\n"
	const lister = "func plantedList(run func(string, ...string) ([]byte, error)) { run(\"x\") }\n"
	rows := []planted{
		// runCommand: one exec.CommandContext of "sh", started by one startCommand, and nothing else.
		one("check.go", run("")),
		one("check.go", run(`exec.Command("git", "status")`), "check.go:runCommand uses exec.Command"),
		one("check.go", run(`go func() { os.StartProcess("/bin/sh", nil, nil) }()`), "check.go:runCommand uses os.StartProcess"),
		one("check.go", run(`exec.CommandContext(context.Background(), "sh")`), "check.go:runCommand uses exec.CommandContext"),
		one("check.go", strings.Replace(run(""), `"sh", "-c"`, `"bash", "-c"`, 1), "check.go:runCommand uses exec.CommandContext"),
		one("check.go", strings.Replace(run(""), "startCommand(cmd)", "error(nil)", 1), "check.go:runCommand does not call startCommand"),
		one("check.go", run("")+"type T struct{}\nfunc (T) runCommand() { _ = exec.CommandContext(nil, \"sh\") }\n", "check.go:(T).runCommand uses exec.CommandContext"),
		one("check.go", run("")+"type T struct{}\nfunc (T) runCommand() { var c exec.Cmd; _ = c }\n", "check.go:(T).runCommand uses exec.Cmd"),
		one("check.go", execFile+"func startCommand(cmd *exec.Cmd) error { return cmd.Start() }\n", "check.go:startCommand uses exec.Cmd", "check.go:startCommand uses .Start"),
		one("check.go", run(`_ = exec.CommandContext`), "check.go:runCommand uses exec.CommandContext"),
		one("check.go", strings.Replace(run(""), `exec.CommandContext(context.Background(), "sh", "-c", command)`, "exec.CommandContext()", 1), "check.go:runCommand uses exec.CommandContext"),
		one("check.go", run(`startCommand(cmd)`), "check.go:runCommand uses startCommand"),
		one("check.go", run(`start := startCommand; _ = start`), "check.go:runCommand uses startCommand", "check.go:runCommand uses startCommand", "check.go:runCommand does not call startCommand"),
		one("check.go", run(`c := &exec.Cmd{Path: "/bin/sh"}; _ = c`), "check.go:runCommand uses exec.Cmd"),
		one("check.go", run(`_ = new(exec.Cmd)`), "check.go:runCommand uses exec.Cmd"),
		one("check.go", run(`var c exec.Cmd; _ = c`), "check.go:runCommand uses exec.Cmd"),
		one("check.go", run(`_ = []*exec.Cmd{{}}`), "check.go:runCommand uses exec.Cmd"),
		one("check.go", run(`cmd.Path = "/bin/sh"`), "check.go:runCommand sets .Path"),
		one("check.go", run(`cmd.Args[2] = "x"`), "check.go:runCommand sets .Args"),
		one("check.go", run(`copy(cmd.Args, []string{"x"})`), "check.go:runCommand uses .Args"),
		one("check.go", run(`_ = &cmd.Path`), "check.go:runCommand uses .Path"),
		one("check.go", run(`other := exec.CommandContext; *cmd = *other(nil, "x")`), "check.go:runCommand uses exec.CommandContext", "check.go:runCommand sets a whole exec.Cmd"),
		one("check.go", run(`cmd.Dir, cmd.Env, cmd.WaitDelay = "/", nil, 0`)),
		one("x.go", execFile+"func planted() { (&exec.Cmd{Path: \"/usr/bin/git\"}).Run() }\n", "x.go:planted uses .Run", "x.go:planted uses exec.Cmd"),
		one("x.go", "package main\nimport x \"os/exec\"\nfunc planted() { _ = x.Command }\n", "x.go:planted uses x.Command"),
		one("x.go", "package main\nimport \"os\"\nfunc planted() { _ = os.StartProcess }\n", "x.go:planted uses os.StartProcess"),
		one("x.go", sysFile+"func planted() { syscall.StartProcess(\"/bin/sh\", nil, nil) }\n", "x.go:planted uses syscall.StartProcess"),
		one("x.go", sysFile+"func planted() { syscall.ForkExec(\"/bin/sh\", nil, nil) }\n", "x.go:planted uses syscall.ForkExec"),
		// The git runner: no process but its one build and two starts, and no change to what they run.
		one("gitx.go", gitx("")),
		one("+gitx.go", "func planted() { syscall.ForkExec(\"/bin/sh\", nil, nil) }\n", "gitx.go:planted uses syscall.ForkExec"),
		one("+gitx.go", "func planted() { _ = exec.Command(\"sh\") }\n", "gitx.go:planted uses exec.Command"),
		one("+gitx.go", "func planted() { exec.Command(\"sh\", \"-c\", \"x\").Run() }\n", "gitx.go:planted uses .Run", "gitx.go:planted uses exec.Command"),
		one("+gitx.go", "func planted() { os.StartProcess(\"/bin/sh\", nil, nil); syscall.Exec(\"/bin/sh\", nil, nil) }\n", "gitx.go:planted uses os.StartProcess", "gitx.go:planted uses syscall.Exec"),
		two("+gitx.go", "func newCmd(p string) *exec.Cmd { return exec.Command(p) }\n", "x.go", "package main\nfunc planted() { startCommand(newCmd(\"/bin/sh\")) }\n",
			"gitx.go:newCmd uses exec.Command", "x.go:planted uses startCommand", "x.go:planted hands newCmd to startCommand"),
		one("+gitx.go", "type gitCmd = exec.Cmd\n", "gitx.go:(package level) uses exec.Cmd"),
		one("+gitx.go", "type gitCmd = *exec.Cmd\n", "gitx.go:(package level) uses exec.Cmd"),
		one("+gitx.go", "func planted() *exec.Cmd { return &exec.Cmd{Path: \"/bin/sh\"} }\n", "gitx.go:planted uses exec.Cmd"),
		one("+gitx.go", "func planted() { _ = new(exec.Cmd) }\n", "gitx.go:planted uses exec.Cmd"),
		one("+gitx.go", "var plantedSeam func(*exec.Cmd)\ntype plantedT struct{ c *exec.Cmd }\nfunc planted(c *exec.Cmd) *exec.Cmd { var d *exec.Cmd = c; return d }\n"),
		one("+gitx.go", "func planted() { gitCommand(nil, \"/bin/sh\", \"\", nil, nil, 0).Start() }\n", "gitx.go:planted uses .Start", "gitx.go:planted uses gitCommand"),
		one("+gitx.go", "func planted() { startCommand(nil); endCommand(nil) }\n", "gitx.go:planted uses startCommand", "gitx.go:planted uses endCommand"),
		one("gitx.go", strings.Replace(gitx(""), "\tcmd.Dir = \"/\"\n", "\tcmd.Dir = \"/\"\n\t_ = exec.CommandContext(ctx, \"sh\")\n", 1), "gitx.go:gitCommand uses exec.CommandContext"),
		one("gitx.go", strings.Replace(gitx(""), "exec.CommandContext(ctx, bin, args...)", "exec.Command(bin, args...)", 1), "gitx.go:gitCommand uses exec.Command", "gitx.go:gitCommand does not call exec.CommandContext"),
		one("gitx.go", gitx("\tcmd.Start()"), "gitx.go:gitExec uses .Start"),
		one("gitx.go", strings.Replace(gitx(""), "return cmd.Start()\n}\nfunc startGitBatchUntil", "return cmd.Run()\n}\nfunc startGitBatchUntil", 1), "gitx.go:gitExec uses .Run", "gitx.go:gitExec does not call .Start"),
		one("gitx.go", gitx("\tcmd = gitCommand(nil, \"/bin/sh\", nil)"), "gitx.go:gitExec uses gitCommand"),
		one("gitx.go", gitx("\tcmd.Path = \"/bin/sh\""), "gitx.go:gitExec sets .Path"),
		one("gitx.go", gitx("\tcmd.Args[0] = \"sh\""), "gitx.go:gitExec sets .Args"),
		one("gitx.go", gitx("\tcopy(cmd.Args, []string{\"sh\"})"), "gitx.go:gitExec uses .Args"),
		one("gitx.go", gitx("\tother := gitCommand; *cmd = *other(nil, \"sh\", nil)"), "gitx.go:gitExec uses gitCommand", "gitx.go:gitExec sets a whole exec.Cmd"),
		// Account and sync keep their own process, by name, without a receiver.
		one("sync.go", execFile+"type T struct{}\nfunc (T) sshHostName() { _ = exec.Command(\"ssh\") }\n", "sync.go:(T).sshHostName uses exec.Command"),
		one("account.go", execFile+"func openBrowser() { exec.Command(\"open\").Start() }\ntype T struct{}\nfunc (T) openBrowser() { _ = exec.Command }\n", "account.go:(T).openBrowser uses exec.Command"),
		// Imports, directives and the build.
		one("dot.go", "package main\nimport . \"os/exec\"\nfunc planted() {}\n", "dot.go dot-imports os/exec"),
		one("cgo.go", "package main\nimport \"C\"\nfunc planted() {}\n", "cgo.go imports C"),
		one("x.go", "package main\nimport \"golang.org/x/sys/unix\"\n", "x.go imports golang.org/x/sys/unix"),
		one("x.go", "package main\nimport \"golang.org/x/sys/execabs\"\n", "x.go imports golang.org/x/sys/execabs"),
		one("x.go", "package main\nimport \"evil/exec\"\n", "x.go imports evil/exec"),
		one("x.go", "package main\nimport \"Math/bits\"\n", "x.go imports Math/bits"),
		one("x.go", "package main\nimport \"cmd/internal/objabi\"\n", "x.go imports cmd/internal/objabi"),
		one("x.go", "package main\nimport \"vendor/golang.org/x/net/dns/dnsmessage\"\n", "x.go imports vendor/golang.org/x/net/dns/dnsmessage"),
		one("x.go", "package main\nimport \"reflect\"\n", "x.go imports reflect"),
		one("x.go", "package main\nimport \"math/bits\"\n"),
		one("cloud/x.go", "package cloud\nimport \"gopkg.in/yaml.v3\"\n"),
		one("x.go", "package main\nimport _ \"unsafe\"\n//go:linkname planted os.startProcess\nfunc planted()\n", "x.go has //go:linkname"),
		one("x.go", "package main\n//go:cgo_import_dynamic planted planted \"libc.dylib\"\n", "x.go has //go:cgo_"),
		one("+go.mod", "replace gopkg.in/yaml.v3 => ./yaml\n", "go.mod has a replace"),
		one("+go.mod", "replace (\n\tgopkg.in/yaml.v3 => ./yaml\n)\n", "go.mod has a replace"),
		one("+go.mod", "// a comment that says replace\n"),
		one("go.work", "go 1.25\nuse .\n", "go.work changes which code the build uses"),
		one("x.c", "", "x.c is not Go source, and Go builds it"),
		one("x.m", "", "x.m is not Go source, and Go builds it"),
		one("x.swig", "", "x.swig is not Go source, and Go builds it"),
		one("x.sx", "", "x.sx is not Go source, and Go builds it"),
		one("x.syso", "", "x.syso is not Go source, and Go builds it"),
		one("x.txt", ""),
		// The runner's internals.
		one("x.go", "package main\nfunc planted() { gitRun(\"\", nil, nil, nil, nil, \"\") }\n", "x.go:planted uses gitRun"),
		one("x.go", "package main\nfunc planted() { gitExec(\"\", \"\", nil, nil, nil, nil, \"\") }\n", "x.go:planted uses gitExec"),
		one("x.go", "package main\nfunc planted() { gitCommand(nil, \"\", \"\", nil, nil, 0) }\n", "x.go:planted uses gitCommand"),
		one("x.go", "package main\nfunc planted() { startGitBatchUntil(\"\", time.Time{}) }\n", "x.go:planted uses startGitBatchUntil"),
		one("x.go", "package main\nfunc planted() { gitVersionCheck(\"/bin/sh\") }\n", "x.go:planted uses gitVersionCheck"),
		one("x.go", "package main\nfunc planted() { findGit([]string{\"/bin/sh\"}) }\n", "x.go:planted uses findGit"),
		one("x.go", "package main\nfunc planted() { gitCandidates = nil }\n", "x.go:planted uses gitCandidates"),
		one("x.go", "package main\nfunc planted() { startCommand(nil) }\n", "x.go:planted uses startCommand"),
		one("x.go", "package main\nfunc planted() { endCommand(nil) }\n", "x.go:planted uses endCommand"),
		one("+repo.go", "func planted() { startGitBatchUntil(\"\", time.Time{}) }\n"),
		one("x.go", "package main\nfunc planted(gitRun func()) { gitRun() }\n"),
		one("+learn.go", "func planted() { runGit(\"x\"); runCommand(\"\", \"\", 0, nil) }\n"),
		// The fill reaches git only through listTree and its own reader, also through helpers.
		one("+fill_links.go", "func planted(f *fill) { hooksFolder(f.dir) }\n", "fill_links.go:planted uses hooksFolder"),
		two("helper.go", "package main\nfunc helper() { runGit(\"x\") }\n", "+fill_write.go", "func planted() { helper() }\n", "fill_write.go:planted uses helper"),
		two("helper.go", "package main\nfunc h1() string { return h2() }\nfunc h2() string { s, _ := git(\".\", \"x\"); return s }\n",
			"+fill_write.go", "func planted() { h1() }\n", "fill_write.go:planted uses h1"),
		two("helper.go", "package main\nvar lister = runGit\n", "+fill_write.go", "func planted() { lister(\"x\") }\n", "fill_write.go:planted uses lister"),
		two("helper.go", "package main\ntype h struct{}\nfunc (h) run() { runGit(\"x\") }\n", "+fill_write.go", "func planted() { var x h; x.run() }\n", "fill_write.go:planted uses h"),
		two("helper.go", "package main\ntype tr = objTree\n", "+fill_write.go", "func planted() { _ = &tr{} }\n", "fill_write.go:planted uses tr"),
		two("helper.go", "package main\ntype emb struct{ *objTree }\n", "+fill_write.go", "func planted() { var e emb; e.Read(\"x\") }\n", "fill_write.go:planted uses emb"),
		two("+gitx.go", "func gitHelper() { exec.Command(\"sh\").Run() }\n", "+fill_links.go", "func planted() { gitHelper() }\n",
			"fill_links.go:planted uses gitHelper", "gitx.go:gitHelper uses .Run", "gitx.go:gitHelper uses exec.Command"),
		one("+fill_limits.go", "var planted = runGit\n", "fill_limits.go:(package level) uses runGit"),
		one("cancel_more.go", "package main\nfunc planted() { runGit(\"x\") }\n", "cancel_more.go:planted uses runGit"),
		one("+fill_links.go", "func planted(git func(string)) { git(\"x\") }\n"),
		one("+fill_links.go", "func planted() { git := func(string) {}; git(\"x\") }\n"),
		one("+fill_links.go", "type T struct{ git string }\nfunc planted(r T) string { return r.git + T{git: \"\"}.git }\n"),
		// A non-fill var that code anywhere sets to a value that reaches git.
		two("helper.go", "package main\nvar hook func()\nfunc init() { hook = func() { runGit(\"x\") } }\n", "+fill_write.go", "func planted() { hook() }\n", "fill_write.go:planted uses hook"),
		two("helper.go", "package main\nvar hook func()\nfunc init() { h := runGit; hook = func() { h(\"x\") } }\n", "+fill_write.go", "func planted() { hook() }\n", "fill_write.go:planted uses hook"),
		two("helper.go", "package main\nvar hooks sync.Map\nfunc init() { hooks.Store(\"k\", runGit) }\n", "+fill_write.go", "func planted() { hooks.Range(nil) }\n", "fill_write.go:planted uses hooks"),
		two("helper.go", "package main\nvar hook func()\nfunc init() { hook = func() {} }\n", "+fill_write.go", "func planted() { hook() }\n"),
		// Code outside the fill hands it no value that reaches git: arguments, stores, literals.
		two("helper.go", "package main\nfunc caller() { plantedList(runGit) }\n", "+fill_write.go", lister, "helper.go:caller hands runGit to plantedList"),
		two("helper.go", "package main\nfunc caller() { h := runGit; plantedList(h) }\n", "+fill_write.go", lister, "helper.go:caller hands runGit to plantedList"),
		two("helper.go", "package main\nfunc caller() { plantedList(func(string, ...string) ([]byte, error) { return git(\".\") }) }\n", "+fill_write.go", lister, "helper.go:caller hands git to plantedList"),
		one("helper.go", "package main\nfunc caller() { r, _ := openRepo(\".\"); fillTree(r.Root, \"\") }\n"),
		one("helper.go", hh+"func caller() { _ = (*fill)(unsafe.Pointer(&hh{})) }\n", "helper.go:caller hands hh to fill"),
		one("helper.go", "package main\nfunc caller() { r, _ := openRepo(\".\"); r.use(runGit); fillTree(r.Root, \"\") }\n"),
		two("helper.go", hh+"func caller() { planted(hh{}) }\n", "+fill_write.go", "func planted(r interface{ run() }) { r.run() }\n", "helper.go:caller hands hh to planted"),
		two("helper.go", hh+"func caller(r hh) { planted[hh](r) }\n", "+fill_write.go", "func planted[T interface{ run() }](r T) { r.run() }\n", "helper.go:caller hands hh to planted"),
		two("helper.go", hh+"func caller(f *fill) { x := &hh{}; f.plantedRun(x) }\n", "+fill_write.go", "func (f *fill) plantedRun(r interface{ run() }) { r.run() }\n", "helper.go:caller hands hh to .plantedRun"),
		one("helper.go", "package main\nfunc init() { fillBlobSeam = func(p string) { runGit(p) } }\n", "helper.go:init hands runGit to fillBlobSeam"),
		one("helper.go", "package main\nfunc caller(f *fill) { f.done = func() { runGit(\"x\") } }\n", "helper.go:caller hands runGit to .done"),
		one("helper.go", "package main\nfunc caller(f *fill) { f.tree = commitTree(\"\", \"\") }\n", "helper.go:caller hands commitTree to .tree"),
		one("helper.go", "package main\nfunc caller(cr *checkRun) { cr.fill.done = func() { runGit(\"x\") } }\n", "helper.go:caller hands runGit to .done"),
		one("helper.go", "package main\nfunc caller() { f, _ := fillTree(\"\", \"\"); f.done = func() { runGit(\"x\") } }\n", "helper.go:caller hands runGit to .done"),
		one("helper.go", "package main\nfunc caller(cr *checkRun, s *syncState) { cr.tree, _ = commitTree(\"\", \"\"); s.repo = gitRoot(\"\") }\n"),
		one("helper.go", "package main\nfunc caller() *fill { return &fill{done: func() { runGit(\"x\") }} }\n", "helper.go:caller hands runGit to fill"),
		one("helper.go", "package main\nfunc caller() []fill { return []fill{{done: func() { runGit(\"x\") }}} }\n", "helper.go:caller hands runGit to fill"),
		one("helper.go", "package main\ntype myFill = fill\nfunc caller() *myFill { return &myFill{done: func() { runGit(\"x\") }} }\n", "helper.go:caller hands runGit to myFill"),
		two("+fill_write.go", "var plantedCh = make(chan func())\n", "helper.go", "package main\nfunc caller() { plantedCh <- func() { runGit(\"x\") } }\n", "helper.go:caller hands runGit to plantedCh"),
		two("+fill_write.go", "var plantedHooks sync.Map\n", "helper.go", "package main\nfunc caller() { plantedHooks.Store(\"k\", runGit) }\n", "helper.go:caller hands runGit to plantedHooks"),
		// objTree only as *T in a field, parameter or result, or in the fill's own write; no other type that reaches git.
		one("+fill_write.go", "func planted() { _ = new(objTree) }\n", "fill_write.go:planted uses objTree"),
		one("+fill_write.go", "func planted() { var t objTree; _ = t }\n", "fill_write.go:planted uses objTree"),
		one("+fill_write.go", "func planted() { _ = []*objTree{{}} }\n", "fill_write.go:planted uses objTree"),
		one("+fill_write.go", "func planted(f *fill) { f.tree = &objTree{} }\n", "fill_write.go:planted uses objTree"),
		one("+fill_write.go", "type planted = objTree\n", "fill_write.go:(package level) uses objTree"),
		one("+fill_write.go", "func planted(t objTree) {}\n", "fill_write.go:planted uses objTree"),
		one("+fill_write.go", "func (t *objTree) planted() {}\n", "fill_write.go:(*objTree).planted uses objTree"),
		one("+fill_write.go", "func planted(t *objTree) *objTree { return t }\ntype plantedT struct{ t *objTree }\n"),
		two("helper.go", "package main\ntype hh struct{}\nfunc (*hh) run() { runGit(\"x\") }\n", "+fill_write.go", "func planted(h *hh) { h.run() }\ntype plantedT struct{ h *hh }\n",
			"fill_write.go:planted uses hh", "fill_write.go:(package level) uses hh"),
		one("+fill.go", "func (f *fill) write() { f.tree = &objTree{} }\n"),
		one("+fill.go", "func write(f *fill) { f.tree = &objTree{} }\n", "fill.go:write uses objTree"),
		one("+fill.go", "func (f *other) write() { f.tree = &objTree{} }\n", "fill.go:(*other).write uses objTree"),
		// listTree: one runner call, which runs once, and fillTree's one call of it.
		one("+fill_write.go", "func listTree() { runGit(\"x\") }\n"),
		one("+fill_write.go", "func listTree() { runGit(\"x\"); git(\"x\") }\n", "fill_write.go:listTree may call the runner more than once"),
		one("+fill_write.go", "func listTree() { for { runGit(\"x\") } }\n", "fill_write.go:listTree may call the runner more than once"),
		one("+fill_write.go", "func listTree() { for range 2 { git(\"x\") } }\n", "fill_write.go:listTree may call the runner more than once"),
		one("+fill_write.go", "func listTree() { f := func() { runGit(\"x\") }; f(); f() }\n", "fill_write.go:listTree may call the runner more than once"),
		one("+fill_write.go", "func listTree() { r := runGit; r(\"x\"); r(\"y\") }\n", "fill_write.go:listTree may call the runner more than once"),
		one("+fill_write.go", "func listTree() {\nagain:\n\trunGit(\"x\")\n\tgoto again\n}\n", "fill_write.go:listTree may call the runner more than once"),
		one("+fill_write.go", "func listTree() { runGit(\"x\"); listTree() }\n", "fill_write.go:listTree may call the runner more than once"),
		one("+fill_write.go", "func (f *fill) listTree() { runGit(\"x\") }\n", "fill_write.go:(*fill).listTree uses runGit"),
		one("+fill_write.go", "func writeFill() { git(\"\") }\n", "fill_write.go:writeFill uses git"),
		one("+fill_limits.go", "func listTree() { runGit(\"\") }\n", "fill_limits.go:listTree uses runGit"),
		one("fill.go", "package main\nfunc fillTree(repo, rev string) { listTree(repo, rev) }\n"),
		one("fill.go", "package main\nfunc fillTree(repo, rev string) { listTree(repo, rev); listTree(repo, rev) }\n", "fill.go:fillTree may call listTree more than once"),
		one("fill.go", "package main\nfunc fillTree(repo, rev string) { for range 2 { listTree(repo, rev) } }\n", "fill.go:fillTree may call listTree more than once"),
		one("fill.go", "package main\nfunc fillTree(repo, rev string) { l := listTree; l(repo, rev) }\n", "fill.go:fillTree may call listTree more than once"),
		one("+fill_links.go", "func planted() { listTree(\"\", \"\") }\n", "fill_links.go:planted uses listTree"),
		one("+fill_links.go", "func planted() { fillTree(\"\", \"\") }\n", "fill_links.go:planted uses fillTree"),
		// cancel.go starts and ends the command runCommand built, as built, and once.
		one("cancel.go", execFile+"func startCommand(cmd *exec.Cmd) error { return cmd.Start() }\nfunc endCommand(cmd *exec.Cmd) { cmd.Wait() }\nfunc reap(cmd *exec.Cmd) { cmd.Process.Kill() }\n"),
		one("cancel.go", execFile+"func startCommand(cmd *exec.Cmd) error { cmd.Start(); return cmd.Start() }\n", "cancel.go:startCommand uses .Start"),
		one("cancel.go", execFile+"func startCommand(cmd *exec.Cmd) error { return nil }\n", "cancel.go:startCommand does not call .Start"),
		one("cancel.go", execFile+"func startCommand(cmd *exec.Cmd) error { start := cmd.Start; return start() }\n", "cancel.go:startCommand uses .Start", "cancel.go:startCommand does not call .Start"),
		one("cancel.go", execFile+"func startCommand(cmd *exec.Cmd) error { c := *cmd; c.Args = nil; return c.Start() }\n", "cancel.go:startCommand sets .Args"),
		one("cancel.go", execFile+"func startCommand(cmd, other *exec.Cmd) error { *cmd = *other; return cmd.Start() }\n", "cancel.go:startCommand sets a whole exec.Cmd"),
		one("cancel.go", execFile+"func startCommand(cmd *exec.Cmd) error { endCommand(cmd); return cmd.Start() }\n", "cancel.go:startCommand uses endCommand"),
		one("cancel.go", execFile+"func startCommand(cmd *exec.Cmd) error { exec.CommandContext(nil, \"sh\").Start(); return cmd.Start() }\n", "cancel.go:startCommand uses exec.CommandContext", "cancel.go:startCommand uses .Start"),
		one("cancel.go", execFile+"func reap(cmd *exec.Cmd) { cmd.Run() }\n", "cancel.go:reap uses .Run"),
		one("cancel.go", execFile+"type T struct{}\nfunc (T) reap(cmd *exec.Cmd) {}\n", "cancel.go:(T).reap uses exec.Cmd"),
		one("cancel.go", execFile+"type T struct{}\nfunc (T) startCommand(c interface{ Start() error }) error { return c.Start() }\n", "cancel.go:(T).startCommand uses .Start"),
		one("cancel.go", execFile+"func reap() *exec.Cmd { return nil }\n", "cancel.go:reap uses exec.Cmd"),
		one("cancel.go", execFile+"func reap() { var c exec.Cmd; _ = c }\n", "cancel.go:reap uses exec.Cmd"),
		one("cancel.go", execFile+"func startCommand(cmd *exec.Cmd) error { cmd.Args[2] = \"x\"; return cmd.Start() }\n", "cancel.go:startCommand sets .Args"),
		one("cancel.go", execFile+"func startCommand(cmd *exec.Cmd) error { cmd.Env[0] = \"x\"; return cmd.Start() }\n", "cancel.go:startCommand sets .Env"),
		one("cancel.go", execFile+"func startCommand(cmd *exec.Cmd) error { cmd.SysProcAttr.Setpgid = false; return cmd.Start() }\n", "cancel.go:startCommand sets .SysProcAttr"),
		one("cancel.go", execFile+"func startCommand(cmd *exec.Cmd) error { copy(cmd.Args, []string{\"sh\"}); return cmd.Start() }\n", "cancel.go:startCommand uses .Args"),
		one("cancel.go", execFile+"func startCommand(cmd *exec.Cmd) error { _ = append(cmd.Args[:1], \"x\"); return cmd.Start() }\n", "cancel.go:startCommand uses .Args"),
		one("cancel.go", execFile+"func startCommand(cmd *exec.Cmd) error { a := cmd.Args; a[0] = \"sh\"; return cmd.Start() }\n", "cancel.go:startCommand uses .Args"),
		one("cancel.go", execFile+"func startCommand(cmd *exec.Cmd) error { p := &cmd.Path; _ = p; return cmd.Start() }\n", "cancel.go:startCommand uses .Path"),
		one("cancel.go", execFile+"func startCommand(cmd *exec.Cmd) error { cmd.WaitDelay++; return cmd.Start() }\n", "cancel.go:startCommand sets .WaitDelay"),
		one("fill_clean.go", execFile+"func planted(cmd *exec.Cmd) {}\n", "fill_clean.go:planted uses exec.Cmd"),
		// Raw system calls: a listed SYS_ name, or a listed macOS number in a _darwin.go const used in a _darwin.go file.
		one("x.go", sysFile+"func planted() { syscall.Syscall(59, 0, 0, 0) }\n", raw("x.go", "Syscall")),
		one("x.go", sysFile+"func planted() { f := syscall.Syscall; f(59, 0, 0, 0) }\n", raw("x.go", "Syscall")),
		one("x.go", sysFile+"func planted(n uintptr) { syscall.Syscall(n, 0, 0, 0) }\n", raw("x.go", "Syscall")),
		one("x.go", sysFile+"func planted() { syscall.Syscall(uintptr(syscall.SYS_FCNTL), 0, 0, 0) }\n", raw("x.go", "Syscall")),
		one("x.go", sysFile+"func planted() { syscall.Syscall(syscall.SIGKILL, 0, 0, 0) }\n", raw("x.go", "Syscall")),
		one("x.go", sysFile+"func planted() { _ = syscall.SYS_EXECVE }\n", sysNameMsg("x.go:planted", "SYS_EXECVE")),
		one("x_darwin.go", sysFile+"const sysX = 59\nfunc planted() { syscall.Syscall(sysX, 0, 0, 0) }\n", raw("x_darwin.go", "Syscall")),
		one("x_darwin.go", sysFile+"const sysX = 500 + 24\nfunc planted() { syscall.Syscall(sysX, 0, 0, 0) }\n", raw("x_darwin.go", "Syscall")),
		one("x_darwin.go", sysFile+"const sysX = 524\nfunc planted() {\n\tconst sysX = 59\n\tsyscall.Syscall(sysX, 0, 0, 0)\n}\n", raw("x_darwin.go", "Syscall")),
		one("x_linux.go", sysFile+"const sysX = 524\nfunc planted() { syscall.Syscall(sysX, 0, 0, 0) }\n", raw("x_linux.go", "Syscall")),
		one("x_darwin_foo.go", sysFile+"const sysX = 524\nfunc planted() { syscall.Syscall(sysX, 0, 0, 0) }\n", raw("x_darwin_foo.go", "Syscall")),
		one("x_darwin_arm64.go", sysFile+"const sysX = 524\nfunc planted() { syscall.RawSyscall6(sysX, 0, 0, 0, 0, 0, 0) }\n"),
		two("a_darwin.go", "package main\nconst sysY = 463\n", "b_darwin.go", sysFile+"func planted() { syscall.Syscall(sysY, 0, 0, 0) }\n"),
		two("a_darwin.go", "package main\nconst sysY = 463\n", "b.go", sysFile+"func planted() { syscall.Syscall(sysY, 0, 0, 0) }\n", raw("b.go", "Syscall")),
		{map[string]string{"a_darwin.go": "package main\nconst sysY = 463\n", "a_linux.go": "package main\nconst sysY = 221\n", "b.go": sysFile + "func planted() { syscall.Syscall(sysY, 0, 0, 0) }\n"}, raw("b.go", "Syscall")},
		{map[string]string{"a_darwin.go": "package main\nconst sysY = 463\n", "a_linux.go": "package main\nconst sysY = 221\n", "b_darwin.go": sysFile + "func planted() { syscall.Syscall(sysY, 0, 0, 0) }\n"}, raw("b_darwin.go", "Syscall")},
		{map[string]string{"a_darwin_arm64.go": "package main\nconst sysY = 463\n", "a_darwin_amd64.go": "package main\nconst sysY = 59\n", "b_darwin.go": sysFile + "func planted() { syscall.Syscall(sysY, 0, 0, 0) }\n"}, raw("b_darwin.go", "Syscall")},
		one("+gitx.go", "func planted() { syscall.Syscall(59, 0, 0, 0) }\n", raw("gitx.go", "Syscall")),
		// ioctl: only tcgetpgrp, and only TIOCGPGRP.
		one("procparent_linux.go", sysFile+tcgetpgrp("syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TIOCGPGRP), 0)")),
		one("procparent_darwin.go", sysFile+tcgetpgrp("syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TIOCGPGRP, 0)")),
		one("procparent_linux.go", sysFile+tcgetpgrp("syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TIOCSTI), 0)"), ioctlMsg("procparent_linux.go:tcgetpgrp")),
		one("procparent_linux.go", sysFile+tcgetpgrp("r := syscall.TIOCGPGRP; syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(r), 0)"), ioctlMsg("procparent_linux.go:tcgetpgrp")),
		one("procparent_linux.go", sysFile+tcgetpgrp("_ = syscall.SYS_IOCTL"), ioctlMsg("procparent_linux.go:tcgetpgrp")),
		one("procparent_other.go", sysFile+tcgetpgrp("syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TIOCGPGRP), 0)"), ioctlMsg("procparent_other.go:tcgetpgrp")),
		one("+procparent_linux.go", "func planted() { syscall.Syscall(syscall.SYS_IOCTL, 0, uintptr(syscall.TIOCGPGRP), 0) }\n", ioctlMsg("procparent_linux.go:planted")),
		one("+check.go", "func planted() { syscall.Syscall(syscall.SYS_IOCTL, 0, uintptr(syscall.TIOCGPGRP), 0) }\n", ioctlMsg("check.go:planted")),
	}
	// Every helper that reaches git or a command is off limits to the fill.
	for _, name := range []string{"git", "runGit", "runCommand", "startCommand", "endCommand", "openBrowser", "sshHostName", "commitTree", "indexTree",
		"gitConfigGet", "gitRepoOf", "gitRepoConfig", "gitRoot", "gitBinary", "gitVersionCheck", "findGit", "gitCandidates",
		"hasHead", "resolveCommit", "repoRoot", "openRepo", "stagedIndexErr", "gitUser", "hooksFolder", "fixCommitAfter", "originURL", "gitRun"} {
		rows = append(rows, one("+fill_links.go", "func planted() { _ = "+name+" }\n", "fill_links.go:planted uses "+name))
	}
	for _, m := range processMethods {
		rows = append(rows, one("check.go", run("cmd."+m+"()"), "check.go:runCommand uses ."+m),
			one("cancel.go", execFile+"func endCommand(cmd *exec.Cmd) { cmd."+m+"() }\n", "cancel.go:endCommand uses ."+m))
	}
	for _, f := range []string{"Path", "Args", "Env", "Dir"} {
		rows = append(rows, one("cancel.go", execFile+"func startCommand(cmd *exec.Cmd) error { cmd."+f+" = nil; return cmd.Start() }\n", "cancel.go:startCommand sets ."+f),
			one("cancel.go", execFile+"func endCommand(cmd *exec.Cmd) { cmd."+f+" = nil }\n", "cancel.go:endCommand sets ."+f))
	}
	for _, p := range deniedStd[1:] {
		rows = append(rows, one("x.go", "package main\nimport \""+p+"\"\n", "x.go imports "+p))
	}
	for _, ext := range builtExts {
		rows = append(rows, one("x"+ext, "", "x"+ext+" is not Go source, and Go builds it"))
	}
	for _, fn := range []string{"RawSyscall", "Syscall6", "RawSyscall6", "Syscall9", "AllThreadsSyscall", "AllThreadsSyscall6", "SyscallN"} {
		rows = append(rows, one("x.go", sysFile+"func planted() { syscall."+fn+"(59, 0, 0, 0) }\n", raw("x.go", fn)))
	}
	for _, name := range []string{"EXECVE", "EXECVEAT", "FORK", "VFORK", "CLONE", "CLONE3", "POSIX_SPAWN", "__MAC_EXECVE", "RFORK", "PDFORK", "FEXECVE", "__TFORK", "__CLONE"} {
		rows = append(rows, one("x.go", sysFile+"func planted() { syscall.Syscall(syscall.SYS_"+name+", 0, 0, 0) }\n", sysNameMsg("x.go:planted", "SYS_"+name)))
	}
	for _, name := range allowedSysNames {
		rows = append(rows, one("x.go", sysFile+"func planted() { syscall.Syscall6(syscall.SYS_"+name+", 0, 0, 0, 0, 0, 0) }\n"))
	}
	for n := range allowedSysDarwin {
		rows = append(rows, one("x_darwin.go", sysFile+fmt.Sprintf("const sysX = %#x\nfunc planted() { syscall.Syscall(sysX, 0, 0, 0) }\n", n)))
	}
	for _, p := range rows {
		files := maps.Clone(base)
		for name, src := range p.files {
			if real, ok := strings.CutPrefix(name, "+"); ok {
				if _, ok := base[real]; !ok {
					t.Fatalf("planted rows add to %s, which is gone", real)
				}
				files[real] = base[real] + "\n" + src
			} else {
				files[name] = src
			}
		}
		if got := strings.Join(processStarts(t, files), "\n"); got != p.want {
			t.Errorf("planted %q:\ngot  %q\nwant %q", p.files, got, p.want)
		}
	}
}
