package main

// The process guard: processes start only in the git runner (gitx.go) and the functions named
// here, and the fill (fill*.go, cancel*.go) reaches git only through listTree and its own batch
// reader. No build lane edits this file; the lead checks every merge leaves it alone.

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

// runnerInternals start git past the allow-list: outside gitx.go only where noted.
var runnerInternals = map[string]func(file, fn string) bool{
	"gitRun":             func(string, string) bool { return false },
	"gitExec":            func(string, string) bool { return false },
	"gitCommand":         func(string, string) bool { return false },
	"startGitBatch":      func(file, _ string) bool { return file == "repo.go" },
	"startGitBatchUntil": func(file, _ string) bool { return file == "repo.go" },
	"gitWorktree":        func(file, fn string) bool { return file == "learn.go" && fn == "worktree" },
}

// fillWays are the fill's only ways to git: listTree's one runner call, and the fill's own batch reader.
var fillWays = map[string][]string{"fill_write.go:listTree": {"git", "runGit"}, "fill.go:(*fill).write": {"objTree"}}

// The raw system calls hs makes: syscall.SYS_ names, and macOS numbers Go's syscall package has no name for.
var (
	allowedSysNames  = []string{"FCNTL", "POLL", "PPOLL", "OPENAT", "UNLINKAT", "FSTATAT", "NEWFSTATAT", "FCHMODAT", "WAITID", "SETATTRLISTAT"}
	allowedSysDarwin = map[int64]string{173: "waitid", 336: "proc_info", 463: "openat", 467: "fchmodat", 470: "fstatat64", 472: "unlinkat", 524: "setattrlistat"}
)

// rawSyscall matches the syscall package's functions that take a system call number.
var rawSyscall = regexp.MustCompile(`^(Raw|AllThreads)?Syscall(\d*|N|NoError)$`)

// isFillFile: the fill's files, which reach git only through fillWays.
func isFillFile(rel string) bool {
	return path.Dir(rel) == "." && (strings.HasPrefix(rel, "fill") || strings.HasPrefix(rel, "cancel"))
}

// darwinFile: Go builds a file so named only for macOS (and iOS), whatever its build line says.
var darwinFile = regexp.MustCompile(`_darwin(_amd64|_arm64)?\.go$`)

// deniedStd are the standard library's packages that start processes or load code (go list -deps std, Go 1.26).
var deniedStd = []string{"C", "plugin", "net/http/cgi", "net/http/fcgi", "go/build", "go/importer", "runtime/cgo"}

// outsideStd are the only imports from outside the standard library.
var outsideStd = []string{"gopkg.in/yaml.v3", "github.com/BurntSushi/toml", "github.com/buildwithme/hindsight/cli/cloud"}

// cmdFields are exec.Cmd's fields: the cancel functions that take a command start or end it as runCommand built it.
var cmdFields = []string{"Path", "Args", "Env", "Dir", "Stdin", "Stdout", "Stderr", "ExtraFiles", "SysProcAttr", "Process", "ProcessState", "Err", "Cancel", "WaitDelay"}

func sysNameMsg(where, name string) string {
	return where + " uses syscall." + name + ", which processguard_test.go does not list: ask the lead to add it to allowedSysNames"
}

func rawSysMsg(where, fn string) string {
	return where + " calls syscall." + fn + " with a number the guard cannot check: pass syscall.SYS_<NAME>, or in a _darwin.go file a const set to the number, and ask the lead to list it in processguard_test.go"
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
		std := !strings.Contains(strings.Split(p, "/")[0], ".")
		switch {
		case name == ".":
			gf.bad = append(gf.bad, rel+" dot-imports "+p)
		case std && slices.Contains(deniedStd, p) || !std && !slices.Contains(outsideStd, p):
			gf.bad = append(gf.bad, rel+" imports "+p)
		}
	}
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//go:linkname") {
				gf.bad = append(gf.bad, rel+" has //go:linkname")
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

// guardTree reads the files under dir the guard judges: non-test .go files with their source,
// and assembly and object files by name. Folders Go does not build from are left out.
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
		switch path.Ext(rel) {
		case ".s", ".S", ".syso":
			files[rel] = ""
		case ".go":
			if !strings.HasSuffix(rel, "_test.go") {
				b, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				files[rel] = string(b)
			}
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
		switch path.Ext(rel) {
		case ".s", ".S", ".syso":
			bad = append(bad, rel+" is assembly or an object file")
			continue
		case ".go":
		default:
			continue
		}
		if strings.HasSuffix(rel, "_test.go") {
			continue
		}
		gf := parseGuardFile(t, rel, files[rel])
		bad = append(bad, gf.bad...)
		pkgs[path.Dir(rel)] = append(pkgs[path.Dir(rel)], gf)
	}
	for _, dir := range slices.Sorted(maps.Keys(pkgs)) {
		bad = append(bad, guardPackage(pkgs[dir])...)
	}
	return bad
}

func guardPackage(files []*guardFile) []string {
	var decls []guardDecl
	darwinConsts := map[string]bool{} // consts of _darwin.go files set to an allowed number
	for _, gf := range files {
		for _, d := range gf.file.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				decls = append(decls, guardDecl{gf, "(package level)", "", d})
				if g := d.(*ast.GenDecl); g.Tok == token.CONST && darwinFile.MatchString(gf.rel) {
					for _, s := range g.Specs {
						vs := s.(*ast.ValueSpec)
						for i, name := range vs.Names {
							if i < len(vs.Values) {
								if b, ok := vs.Values[i].(*ast.BasicLit); ok && b.Kind == token.INT {
									if v, err := strconv.ParseInt(b.Value, 0, 64); err == nil && allowedSysDarwin[v] != "" {
										darwinConsts[name.Name] = true
									}
								}
							}
						}
					}
				}
				continue
			}
			key, recv := declKey(fd)
			decls = append(decls, guardDecl{gf, key, recv, fd})
		}
	}
	reach, types := reaching(decls)
	var bad []string
	for _, d := range decls {
		bad = append(bad, checkDecl(d, reach, types, darwinConsts)...)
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

// reaching is every package-level name whose use can start a process: the seeds, then what
// refers to one. A method that reaches makes its type reach, and so does a type that aliases,
// is defined as or embeds one that reaches. Fill files do not count: every use there of a
// name that reaches is flagged where it is, and their own ways to git are allowed.
func reaching(decls []guardDecl) (reach, types map[string]bool) {
	reach, types = map[string]bool{}, map[string]bool{}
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
	return reach, types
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

// sysNumber: arg, a raw system call's number, is a syscall.SYS_ name (judged as a selector
// itself), or a package const a _darwin.go file sets to an allowed macOS number: it builds only there.
func sysNumber(gf *guardFile, arg ast.Expr, darwinConsts map[string]bool) bool {
	switch a := arg.(type) {
	case *ast.SelectorExpr:
		return importOf(gf, a.X) == "syscall" && strings.HasPrefix(a.Sel.Name, "SYS_")
	case *ast.Ident:
		return darwinConsts[a.Name] && (a.Obj == nil || gf.top[a.Obj.Decl])
	}
	return false
}

func checkDecl(d guardDecl, reach, types, darwinConsts map[string]bool) []string {
	gf := d.gf
	rel, base := gf.rel, path.Base(gf.rel)
	where := rel + ":" + d.key
	fillFile := isFillFile(rel)
	fd, _ := d.node.(*ast.FuncDecl)
	// cmdTaker: a plain cancel*.go function, where exec.Cmd passes in the parameters; it starts
	// or ends the command runCommand built, as built.
	cmdTaker := fd != nil && fd.Recv == nil && strings.HasPrefix(base, "cancel")
	var bad []string
	commands, runnerUses := 0, 0
	callsStart, callsStartCommand, runnerAgain := false, false, false
	inspect(d.node, func(n ast.Node, parents []ast.Node) {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			call, called := calledAs(parents, n)
			p := importOf(gf, n.X)
			x, sel := fmt.Sprint(n.X), n.Sel.Name
			switch {
			case p == "syscall" && strings.HasPrefix(sel, "SYS_"):
				if !slices.Contains(allowedSysNames, strings.TrimPrefix(sel, "SYS_")) {
					bad = append(bad, sysNameMsg(where, sel))
				}
			case p == "syscall" && rawSyscall.MatchString(sel):
				if !called || len(call.Args) == 0 || !sysNumber(gf, call.Args[0], darwinConsts) {
					bad = append(bad, rawSysMsg(where, sel))
				}
			case slices.Contains(processCalls[p], sel) && rel != "gitx.go" && !processAllowed[where]:
				ok := false
				switch {
				case p == "os/exec" && sel == "Cmd":
					ok = where == "check.go:runCommand" || cmdTaker && fd.Type.Params != nil && n.Pos() >= fd.Type.Params.Pos() && n.End() <= fd.Type.Params.End()
				case p == "os/exec" && sel == "CommandContext" && where == "check.go:runCommand":
					commands++
					if lit, isLit := call.Args[min(1, len(call.Args)-1)].(*ast.BasicLit); called && commands == 1 && isLit && lit.Kind == token.STRING {
						prog, _ := strconv.Unquote(lit.Value)
						ok = len(call.Args) > 1 && prog == "sh"
					}
				}
				if !ok {
					bad = append(bad, where+" uses "+x+"."+sel)
				}
			}
			if slices.Contains(processMethods, sel) && rel != "gitx.go" && !processAllowed[where] {
				if where == "cancel.go:startCommand" && sel == "Start" && called && !callsStart {
					callsStart = true
				} else {
					bad = append(bad, where+" uses ."+sel)
				}
			}
		case *ast.Ident:
			if !pkgIdent(gf, n, parents) {
				return
			}
			_, called := calledAs(parents, n)
			if where == "fill_write.go:listTree" && (n.Name == "git" || n.Name == "runGit") {
				runnerUses++
				runnerAgain = runnerAgain || !called || slices.ContainsFunc(parents, func(p ast.Node) bool {
					switch p.(type) {
					case *ast.ForStmt, *ast.RangeStmt, *ast.FuncLit:
						return true
					}
					return false
				})
			}
			if where == "fill_write.go:listTree" && n.Name == "listTree" {
				runnerAgain = true
			}
			if where == "check.go:runCommand" && n.Name == "startCommand" && called {
				callsStartCommand = true
			}
			if allow := runnerInternals[n.Name]; allow != nil && rel != "gitx.go" && !allow(rel, d.key) {
				bad = append(bad, where+" uses "+n.Name)
			} else if fillFile && reach[n.Name] && !slices.Contains(fillWays[where], n.Name) && !(types[n.Name] && typeOnly(parents, n)) {
				bad = append(bad, where+" uses "+n.Name)
			}
		case *ast.BranchStmt:
			if where == "fill_write.go:listTree" && n.Tok == token.GOTO {
				runnerAgain = true
			}
		case *ast.AssignStmt:
			if cmdTaker {
				for _, l := range n.Lhs {
					switch l := l.(type) {
					case *ast.SelectorExpr:
						if slices.Contains(cmdFields, l.Sel.Name) {
							bad = append(bad, where+" sets ."+l.Sel.Name)
						}
					case *ast.StarExpr:
						bad = append(bad, where+" sets a whole exec.Cmd")
					}
				}
			}
		}
	})
	switch where {
	case "cancel.go:startCommand":
		if !callsStart {
			bad = append(bad, where+" does not call .Start")
		}
	case "check.go:runCommand":
		if !callsStartCommand {
			bad = append(bad, where+" does not call startCommand")
		}
	case "fill_write.go:listTree":
		if runnerUses > 1 || runnerAgain {
			bad = append(bad, where+" may call the runner more than once")
		}
	}
	return bad
}

func TestNoOtherProcessStarts(t *testing.T) {
	base := guardTree(t, ".")
	if bad := processStarts(t, base); len(bad) > 0 {
		t.Fatalf("processes started outside the git runner and the allowed functions:\n%s", strings.Join(bad, "\n"))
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
	const execFile = "package main\nimport \"os/exec\"\n"
	const sysFile = "package main\nimport \"syscall\"\n"
	const runCmd = "package main\nimport (\n\"context\"\n\"os\"\n\"os/exec\"\n)\n" +
		"func runCommand(command string) error {\n" +
		"\tcmd := exec.CommandContext(context.Background(), \"sh\", \"-c\", command)\n" +
		"\tvar _ *exec.Cmd = cmd\n%s\n" +
		"\tif err := startCommand(cmd); err != nil {\n\t\treturn err\n\t}\n" +
		"\tvar ee *exec.ExitError\n\t_ = ee\n\treturn cmd.Wait()\n}\n"
	run := func(extra string) string { return fmt.Sprintf(runCmd, extra) }
	raw := func(file, fn string) string { return rawSysMsg(file+":planted", fn) }
	rows := []planted{
		// runCommand: one exec.CommandContext of "sh", started by startCommand, and nothing else.
		one("check.go", run("")),
		one("check.go", run(`exec.Command("git", "status")`), "check.go:runCommand uses exec.Command"),
		one("check.go", run(`go func() { os.StartProcess("/bin/sh", nil, nil) }()`), "check.go:runCommand uses os.StartProcess"),
		one("check.go", run(`exec.CommandContext(context.Background(), "sh")`), "check.go:runCommand uses exec.CommandContext"),
		one("check.go", strings.Replace(run(""), `"sh", "-c"`, `"bash", "-c"`, 1), "check.go:runCommand uses exec.CommandContext"),
		one("check.go", strings.Replace(run(""), "startCommand(cmd)", "error(nil)", 1), "check.go:runCommand does not call startCommand"),
		one("check.go", run("")+"type T struct{}\nfunc (T) runCommand() { _ = exec.CommandContext(nil, \"sh\") }\n", "check.go:(T).runCommand uses exec.CommandContext"),
		one("check.go", execFile+"func startCommand(cmd *exec.Cmd) error { return cmd.Start() }\n", "check.go:startCommand uses exec.Cmd", "check.go:startCommand uses .Start"),
		one("x.go", execFile+"func planted() { (&exec.Cmd{Path: \"/usr/bin/git\"}).Run() }\n", "x.go:planted uses .Run", "x.go:planted uses exec.Cmd"),
		one("x.go", "package main\nimport x \"os/exec\"\nfunc planted() { _ = x.Command }\n", "x.go:planted uses x.Command"),
		one("x.go", "package main\nimport \"os\"\nfunc planted() { _ = os.StartProcess }\n", "x.go:planted uses os.StartProcess"),
		one("x.go", sysFile+"func planted() { syscall.StartProcess(\"/bin/sh\", nil, nil) }\n", "x.go:planted uses syscall.StartProcess"),
		one("x.go", sysFile+"func planted() { syscall.ForkExec(\"/bin/sh\", nil, nil) }\n", "x.go:planted uses syscall.ForkExec"),
		one("+gitx.go", "func planted() { syscall.ForkExec(\"/bin/sh\", nil, nil) }\n"),
		// Account and sync keep their own process, by name, without a receiver.
		one("sync.go", execFile+"type T struct{}\nfunc (T) sshHostName() { _ = exec.Command(\"ssh\") }\n", "sync.go:(T).sshHostName uses exec.Command"),
		one("account.go", execFile+"func openBrowser() { exec.Command(\"open\").Start() }\ntype T struct{}\nfunc (T) openBrowser() { _ = exec.Command }\n", "account.go:(T).openBrowser uses exec.Command"),
		// Imports and directives.
		one("dot.go", "package main\nimport . \"os/exec\"\nfunc planted() {}\n", "dot.go dot-imports os/exec"),
		one("cgo.go", "package main\nimport \"C\"\nfunc planted() {}\n", "cgo.go imports C"),
		one("x.go", "package main\nimport \"golang.org/x/sys/unix\"\n", "x.go imports golang.org/x/sys/unix"),
		one("x.go", "package main\nimport \"golang.org/x/sys/execabs\"\n", "x.go imports golang.org/x/sys/execabs"),
		one("x.go", "package main\nimport \"math/bits\"\n"),
		one("cloud/x.go", "package cloud\nimport \"gopkg.in/yaml.v3\"\n"),
		one("x.go", "package main\nimport _ \"unsafe\"\n//go:linkname planted os.startProcess\nfunc planted()\n", "x.go has //go:linkname"),
		// The runner's internals.
		one("x.go", "package main\nfunc planted() { gitRun(\"\", nil, nil, nil, \"\") }\n", "x.go:planted uses gitRun"),
		one("x.go", "package main\nfunc planted() { gitExec(\"\", \"\", nil, nil, nil, nil, \"\", false) }\n", "x.go:planted uses gitExec"),
		one("x.go", "package main\nfunc planted() { gitCommand(nil, \"\", \"\", nil, nil, 0) }\n", "x.go:planted uses gitCommand"),
		one("x.go", "package main\nfunc planted() { startGitBatch(\"\") }\n", "x.go:planted uses startGitBatch"),
		one("x.go", "package main\nfunc planted() { startGitBatchUntil(\"\", time.Time{}) }\n", "x.go:planted uses startGitBatchUntil"),
		one("+repo.go", "func planted() { startGitBatch(\"\"); startGitBatchUntil(\"\", time.Time{}) }\n"),
		one("x.go", "package main\nfunc planted(gitRun func()) { gitRun() }\n"),
		one("learn.go", "package main\nfunc worktree() { gitWorktree(\"\", \"add\") }\nfunc planted() { gitWorktree(\"\", \"remove\") }\n", "learn.go:planted uses gitWorktree"),
		one("+learn.go", "func planted() { runGit(\"x\"); runCommand(\"\", \"\", 0, nil) }\n"),
		// The fill reaches git only through listTree and its own reader, also through helpers.
		one("+fill_links.go", "func planted(f *fill) { insideRoot(f.dir, \"x\") }\n", "fill_links.go:planted uses insideRoot"),
		{map[string]string{"helper.go": "package main\nfunc helper() { runGit(\"x\") }\n", "+fill_write.go": "func planted() { helper() }\n"}, "fill_write.go:planted uses helper"},
		{map[string]string{"helper.go": "package main\nfunc h1() string { return h2() }\nfunc h2() string { s, _ := git(\".\", \"x\"); return s }\n",
			"+fill_write.go": "func planted() { h1() }\n"}, "fill_write.go:planted uses h1"},
		{map[string]string{"helper.go": "package main\nvar lister = runGit\n", "+fill_write.go": "func planted() { lister(\"x\") }\n"}, "fill_write.go:planted uses lister"},
		{map[string]string{"helper.go": "package main\ntype h struct{}\nfunc (h) run() { runGit(\"x\") }\n", "+fill_write.go": "func planted() { var x h; x.run() }\n"}, "fill_write.go:planted uses h"},
		{map[string]string{"helper.go": "package main\ntype tr = objTree\n", "+fill_write.go": "func planted() { _ = &tr{} }\n"}, "fill_write.go:planted uses tr"},
		{map[string]string{"helper.go": "package main\ntype emb struct{ *objTree }\n", "+fill_write.go": "func planted() { var e emb; e.Read(\"x\") }\n"}, "fill_write.go:planted uses emb"},
		one("+fill_limits.go", "var planted = runGit\n", "fill_limits.go:(package level) uses runGit"),
		one("cancel_more.go", "package main\nfunc planted() { runGit(\"x\") }\n", "cancel_more.go:planted uses runGit"),
		one("+fill_links.go", "func planted(git func(string)) { git(\"x\") }\n"),
		one("+fill_links.go", "func planted() { git := func(string) {}; git(\"x\") }\n"),
		one("+fill_links.go", "type T struct{ git string }\nfunc planted(r T) string { return r.git + T{git: \"\"}.git }\n"),
		// objTree only as *T in a field, parameter or result, or in the fill's own write.
		one("+fill_write.go", "func planted() { _ = new(objTree) }\n", "fill_write.go:planted uses objTree"),
		one("+fill_write.go", "func planted() { var t objTree; _ = t }\n", "fill_write.go:planted uses objTree"),
		one("+fill_write.go", "func planted() { _ = []*objTree{{}} }\n", "fill_write.go:planted uses objTree"),
		one("+fill_write.go", "func planted(f *fill) { f.tree = &objTree{} }\n", "fill_write.go:planted uses objTree"),
		one("+fill_write.go", "type planted = objTree\n", "fill_write.go:(package level) uses objTree"),
		one("+fill_write.go", "func planted(t objTree) {}\n", "fill_write.go:planted uses objTree"),
		one("+fill_write.go", "func (t *objTree) planted() {}\n", "fill_write.go:(*objTree).planted uses objTree"),
		one("+fill_write.go", "func planted(t *objTree) *objTree { return t }\ntype plantedT struct{ t *objTree }\n"),
		one("+fill.go", "func (f *fill) write() { f.tree = &objTree{} }\n"),
		one("+fill.go", "func write(f *fill) { f.tree = &objTree{} }\n", "fill.go:write uses objTree"),
		one("+fill.go", "func (f *other) write() { f.tree = &objTree{} }\n", "fill.go:(*other).write uses objTree"),
		// listTree: one runner call, which runs once.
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
		one("fill_clean.go", execFile+"func planted(cmd *exec.Cmd) {}\n", "fill_clean.go:planted uses exec.Cmd"),
		// Raw system calls: a listed SYS_ name, or a listed macOS number in a _darwin.go const.
		one("x.go", sysFile+"func planted() { syscall.Syscall(59, 0, 0, 0) }\n", raw("x.go", "Syscall")),
		one("x.go", sysFile+"func planted() { f := syscall.Syscall; f(59, 0, 0, 0) }\n", raw("x.go", "Syscall")),
		one("x.go", sysFile+"func planted(n uintptr) { syscall.Syscall(n, 0, 0, 0) }\n", raw("x.go", "Syscall")),
		one("x.go", sysFile+"func planted() { syscall.Syscall(uintptr(syscall.SYS_FCNTL), 0, 0, 0) }\n", raw("x.go", "Syscall")),
		one("x.go", sysFile+"func planted() { _ = syscall.SYS_EXECVE }\n", sysNameMsg("x.go:planted", "SYS_EXECVE")),
		one("x_darwin.go", sysFile+"const sysX = 59\nfunc planted() { syscall.Syscall(sysX, 0, 0, 0) }\n", raw("x_darwin.go", "Syscall")),
		one("x_darwin.go", sysFile+"const sysX = 500 + 24\nfunc planted() { syscall.Syscall(sysX, 0, 0, 0) }\n", raw("x_darwin.go", "Syscall")),
		one("x_darwin.go", sysFile+"const sysX = 524\nfunc planted() {\n\tconst sysX = 59\n\tsyscall.Syscall(sysX, 0, 0, 0)\n}\n", raw("x_darwin.go", "Syscall")),
		one("x_linux.go", sysFile+"const sysX = 524\nfunc planted() { syscall.Syscall(sysX, 0, 0, 0) }\n", raw("x_linux.go", "Syscall")),
		one("x_darwin_foo.go", sysFile+"const sysX = 524\nfunc planted() { syscall.Syscall(sysX, 0, 0, 0) }\n", raw("x_darwin_foo.go", "Syscall")),
		one("x_darwin_arm64.go", sysFile+"const sysX = 524\nfunc planted() { syscall.RawSyscall6(sysX, 0, 0, 0, 0, 0, 0) }\n"),
		{map[string]string{"a_darwin.go": "package main\nconst sysY = 463\n", "b_darwin.go": sysFile + "func planted() { syscall.Syscall(sysY, 0, 0, 0) }\n"}, ""},
		one("+gitx.go", "func planted() { syscall.Syscall(59, 0, 0, 0) }\n", raw("gitx.go", "Syscall")),
		// Assembly and object files.
		one("x.s", "", "x.s is assembly or an object file"),
		one("x.S", "", "x.S is assembly or an object file"),
		one("x.syso", "", "x.syso is assembly or an object file"),
	}
	// Every helper that reaches git or a command is off limits to the fill.
	for _, name := range []string{"git", "runGit", "runCommand", "startCommand", "endCommand", "openBrowser", "sshHostName", "commitTree", "indexTree",
		"gitConfigGet", "gitRepoOf", "gitRepoConfig", "gitRoot", "gitBinary", "gitVersionCheck", "findGit", "insideRoot", "repoFile", "inGitDir",
		"hasHead", "resolveCommit", "repoRoot", "openRepo", "stagedIndexErr", "gitUser", "gitHooksDir", "fixCommitAfter", "originURL", "gitRun"} {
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
