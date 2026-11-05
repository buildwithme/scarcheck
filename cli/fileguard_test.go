package main

// The file scan: outside the file layer (repofile*.go), the home folder lookup (home.go and its
// test build twin) and the functions named below, no code opens, reads or writes a file. It
// type-checks every non-test .go file of cli and cli/cloud and fails on an import, a member of a
// package that touches files, a type that holds an open file or folder, or a use of a layer or
// named function that guardCalls does not list.

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// guardImports are the packages code outside the layer may import.
var guardImports = []string{"bufio", "bytes", "context", "crypto/hmac", "crypto/rand", "crypto/sha256", "encoding/binary", "encoding/hex",
	"encoding/json", "errors", "fmt", "io", "io/fs", "maps", "math", "math/bits", "net", "net/url", "os", "os/exec", "os/signal", "path",
	"path/filepath", "regexp", "runtime", "runtime/debug", "slices", "sort", "strconv", "strings", "sync", "sync/atomic", "syscall", "time",
	"unicode", "unicode/utf8", "gopkg.in/yaml.v3", "github.com/BurntSushi/toml", "github.com/buildwithme/hindsight/cli/cloud"}

// guardFileImports are imports one file alone may make: the cloud client's HTTP, its members guarded below.
var guardFileImports = map[string][]string{"cloud/cloud.go": {"net/http"}}

// guardMembers are the members of the packages that touch files which other code may use: none of
// them opens, reads, writes, lists or resolves a path. A package here with no list allows nothing.
var guardMembers = map[string][]string{
	"os": {"Args", "ErrNotExist", "Exit", "FileMode", "Getenv", "Getwd", "Interrupt", "LookupEnv",
		"Process", "ProcessState", "Signal", "Stderr", "Stdin", "Stdout"},
	"syscall": {"EINVAL", "EISDIR", "ELOOP", "ENOTDIR", "SIGABRT", "SIGBUS", "SIGFPE", "SIGHUP", "SIGILL",
		"SIGKILL", "SIGPIPE", "SIGQUIT", "SIGSEGV", "SIGSYS", "SIGTERM", "SIGTRAP", "Signal", "Stat_t", "Umask", "WaitStatus"},
	"io/ioutil":     nil,
	"io/fs":         {"DirEntry", "ErrExist", "ErrNotExist", "FileInfo", "ModeSymlink", "PathError"},
	"net":           {"ParseIP"},
	"path/filepath": {"Abs", "Base", "Dir", "FromSlash", "IsAbs", "Join", "Rel", "Separator", "ToSlash"},
	"net/http":      {"Client", "ErrUseLastResponse", "NewRequest", "Request"},
}

// guardArgs are members other code may use only as the called function, with a first argument
// that is a constant the check accepts, or a range variable over a literal list of such constants:
// no home folder from the environment, no Unix socket.
var guardArgs = map[string]func(string) bool{
	"os.Getenv":    envName,
	"os.LookupEnv": envName,
	"net.Dial":     func(network string) bool { return network == "tcp" },
}

func envName(name string) bool { return name != "HOME" && !strings.HasPrefix(name, "XDG_") }

// guardBanned are members of other packages that read files by name.
var guardBanned = map[string][]string{"github.com/BurntSushi/toml": {"DecodeFile", "DecodeFS"},
	"text/template": {"ParseFiles", "ParseGlob", "ParseFS"}, "html/template": {"ParseFiles", "ParseGlob", "ParseFS"}}

// guardExempt: the file layer and the home folder lookup. Nothing in them is scanned.
func guardExempt(file string) bool {
	return strings.HasPrefix(file, "repofile") || file == "home.go" || file == "home_hstest.go"
}

// guardWhole: files named whole: piece 1c's fill, cleanup and lock code, the memory guard, and the
// parent walk and terminal group of the trust question (docs/specs/workspace.md section 10).
func guardWhole(file string) bool {
	return strings.HasPrefix(file, "fill") || file == "cancel.go" || strings.HasPrefix(file, "memwatch_") || strings.HasPrefix(file, "procparent_")
}

// guardNamed are the functions that touch files outside the layer, by file and function
// ("T.m" for a method). Nothing in them is scanned.
var guardNamed = map[string][]string{
	// piece 1b's layout checks
	"gitrepo.go": {"findRepo", "findRepoFrom", "holdsAll", "ceilingDirs", "checkDotGit", "mainGitDir", "plainEntry", "listDir",
		"walkNoLinks", "headFile", "linkedWorktree", "submoduleParent", "within", "underModules", "readSmallFile", "readPathFile",
		"isLink", "sameFile", "ownedByYou"},
	// the runner's checks of git's binary, its config and the index
	"gitx.go": {"checkIndexFile", "configOutside", "defaultGitCandidates", "gitPathCheck", "gitRepo.usable", "ownerCheck"},
	"repo.go": {"resolveLink", "realPath"},
	// runCommand hands the fill's lock (an *os.File) to the command it starts.
	"check.go": {"runCommand"},
	// isTTY stats stdio. askTrust asks the trust question on /dev/tty.
	"ui.go": {"isTTY", "UI.askTrust"},
	// hooksFolder is piece 1b's hooks folder check. runningBinary resolves the hs binary's path.
	"hooks.go": {"allowKey", "lockedFile", "hooksFolder", "runningBinary"},
}

// guardCalls are the functions of the exempt files and named functions other code may use, by file.
var guardCalls = map[string][]string{
	"repofile.go": {"Repo.files", "repoDir.readIn", "repoDir.openIn", "repoDir.statIn", "repoDir.listIn", "repoDir.resolveIn",
		"repoDir.writeIn", "repoDir.appendIn", "repoDir.withLog", "repoDir.removeIn", "repoDir.mkdirIn", "repoDir.readHookIn",
		"repoDir.resolveHookIn", "repoDir.writeHookIn", "repoDir.removeHookIn", "repoDir.renameHookIn", "hooksDirOf", "refusalErr",
		"reasonOpen", "reasonOver", "homePath", "readHome", "writeHome", "removeHome", "statHome", "openOutside", "appendOutside",
		"statOutside", "systemLink", "Repo.homeFiles", "rootFiles", "repoDir.createIn", "findHome", "scanRepos", "lessonCount",
		"appendHome", "listHome", "Repo.checkBorrowed", "Repo.topID", "repoDir.readCheck", "repoDir.appendLog", "repoDir.openLogs"},
	"home.go":              {"homeDir"},
	"gitrepo.go":           {"findRepo", "isLink", "sameFile", "within"},
	"repo.go":              {"resolveLink", "realPath"},
	"hooks.go":             {"allowKey", "lockedFile", "hooksFolder", "runningBinary"},
	"check.go":             {"runCommand"},
	"ui.go":                {"isTTY", "UI.askTrust"},
	"gitx.go":              {"checkIndexFile", "configOutside", "defaultGitCandidates", "gitPathCheck", "gitRepo.usable"},
	"memwatch_darwin.go":   {"procMemory"},
	"memwatch_linux.go":    {"procMemory"},
	"memwatch_other.go":    {"procMemory"},
	"procparent_darwin.go": {"agentParent", "tcgetpgrp"},
	"procparent_linux.go":  {"agentParent", "tcgetpgrp"},
	"procparent_other.go":  {"agentParent", "tcgetpgrp"},
	"cancel.go":            {"cancelAll", "cancelled", "endCommand", "killGroups", "startCommand", "stdioBroken"},
	"fill.go":              {"errnoText", "fillMachine", "fillMissing", "fillRefused", "fillTree"},
	"fill_clean.go":        {"commandLock"},
	"fill_limits.go":       {"awaitHandler", "stopIfSignalled", "watchSignals"},
	"fill_sys_darwin.go":   {"deathSignal"},
	"fill_sys_linux.go":    {"deathSignal"},
	"fill_sys_other.go":    {"deathSignal"},
	"fill_write.go":        {"foldName", "likeGit", "likeName", "treeListErr"},
}

// guardUsed are the guarded members the last scan saw in use.
var guardUsed map[string]bool

type scanPkg struct {
	dir   string // "" for cli, "cloud" for cli/cloud
	files map[string]*ast.File
	info  *types.Info
}

var guardShared struct {
	once sync.Once
	fset *token.FileSet
	imp  types.Importer
	bad  []types.Type // *os.File, *os.Root, fs.FS, fs.File
	err  error
}

// guardSetup makes one source importer for every scan: it type-checks the standard library once.
func guardSetup() error {
	g := &guardShared
	g.once.Do(func() {
		g.fset = token.NewFileSet()
		g.imp = importer.ForCompiler(g.fset, "source", nil)
		osPkg, err := g.imp.Import("os")
		if err != nil {
			g.err = err
			return
		}
		fsPkg, err := g.imp.Import("io/fs")
		if err != nil {
			g.err = err
			return
		}
		g.bad = []types.Type{types.NewPointer(osPkg.Scope().Lookup("File").Type()), types.NewPointer(osPkg.Scope().Lookup("Root").Type()),
			fsPkg.Scope().Lookup("FS").Type(), fsPkg.Scope().Lookup("File").Type()}
	})
	return g.err
}

// fileScan scans the tree with over replacing files by name ("check.go", "cloud/cloud.go") and
// named as the named functions, and returns what it refuses.
func fileScan(over map[string]string, named map[string][]string) ([]string, error) {
	if err := guardSetup(); err != nil {
		return nil, err
	}
	g := &guardShared
	top, err := filepath.Abs(".")
	if err != nil {
		return nil, err
	}
	var bad []string
	add := func(format string, a ...any) { bad = append(bad, fmt.Sprintf(format, a...)) }
	ctx := build.Default
	guardUsed = map[string]bool{}
	for _, dir := range []string{"", "cloud"} {
		abs := filepath.Join(top, dir)
		ents, err := os.ReadDir(abs)
		if err != nil {
			return nil, err
		}
		p := &scanPkg{dir: dir, files: map[string]*ast.File{}}
		var list []*ast.File
		for _, e := range ents {
			name := e.Name()
			rel := filepath.ToSlash(filepath.Join(dir, name))
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			if ok, err := ctx.MatchFile(abs, name); err != nil {
				return nil, err
			} else if !ok {
				if dir != "" || !guardExempt(name) && !guardWhole(name) {
					add("%s is built only elsewhere, so the scan cannot check it: name it in fileguard_test.go or build it here", rel)
				}
				continue
			}
			var src any
			if s, ok := over[rel]; ok {
				src = s
			}
			f, err := parser.ParseFile(g.fset, filepath.Join(abs, name), src, parser.SkipObjectResolution)
			if err != nil {
				return nil, err
			}
			p.files[rel] = f
			list = append(list, f)
		}
		for rel, s := range over {
			if _, ok := p.files[rel]; !ok && filepath.ToSlash(filepath.Dir(rel)) == filepath.ToSlash(filepath.Clean(dir)) {
				f, err := parser.ParseFile(g.fset, filepath.Join(top, rel), s, parser.SkipObjectResolution)
				if err != nil {
					return nil, err
				}
				p.files[rel] = f
				list = append(list, f)
			}
		}
		p.info = &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
		conf := types.Config{Importer: g.imp, Error: func(err error) { add("type error: %v", err) }}
		conf.Check(list[0].Name.Name, g.fset, list, p.info)
		bad = append(bad, scanPackage(p, named)...)
	}
	// An allowed member nothing uses is dropped from the list, so the list stays what the code needs.
	for pkg, members := range guardMembers {
		for _, m := range members {
			if !guardUsed[pkg+"."+m] {
				add("guardMembers allows %s.%s, which no code uses: drop it", pkg, m)
			}
		}
	}
	slices.Sort(bad)
	return slices.Compact(bad), nil
}

// guardRegion is a part of a file the scan skips (a named function) or reports in (any function).
type guardRegion struct {
	pos, end token.Pos
	name     string
}

func funcKey(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return d.Name.Name
	}
	t := d.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	if ix, ok := t.(*ast.IndexExpr); ok {
		t = ix.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + d.Name.Name
	}
	return d.Name.Name
}

func scanPackage(p *scanPkg, named map[string][]string) []string {
	g := &guardShared
	var bad []string
	add := func(format string, a ...any) { bad = append(bad, fmt.Sprintf(format, a...)) }
	fileOf := func(pos token.Pos) string {
		return filepath.ToSlash(filepath.Join(p.dir, filepath.Base(g.fset.Position(pos).Filename)))
	}
	// What the scan skips, and the functions other code may only use through guardCalls.
	var skip, funcs []guardRegion
	inner := map[types.Object]string{} // a function of an exempt file or a named function: "file:key"
	for rel, f := range p.files {
		base := filepath.Base(rel)
		whole := p.dir == "" && (guardExempt(base) || guardWhole(base))
		if whole {
			skip = append(skip, guardRegion{f.Pos(), f.End(), rel})
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			key := funcKey(fd)
			funcs = append(funcs, guardRegion{fd.Pos(), fd.End(), rel + ":" + key})
			isNamed := p.dir == "" && slices.Contains(named[base], key)
			if isNamed {
				skip = append(skip, guardRegion{fd.Pos(), fd.End(), rel + ":" + key})
				if sig, ok := p.info.Defs[fd.Name].Type().(*types.Signature); ok {
					for i := range sig.Results().Len() {
						if what := guardBadType(sig.Results().At(i).Type(), true); what != "" {
							add("%s:%s is named and returns %s", rel, key, what)
						}
					}
				}
			}
			if whole || isNamed {
				if obj := p.info.Defs[fd.Name]; obj != nil {
					inner[obj] = base + ":" + key
				}
			}
		}
	}
	// A list entry for a file built here names a function that is there, so no entry outlives its function.
	if p.dir == "" {
		declared := map[string]bool{}
		for _, r := range funcs {
			declared[r.name] = true
		}
		for _, lists := range []map[string][]string{named, guardCalls} {
			for file, keys := range lists {
				if p.files[file] == nil {
					if _, err := os.Stat(file); err != nil {
						add("fileguard_test.go lists %s, which is not there", file)
					}
					continue
				}
				for _, k := range keys {
					if !declared[file+":"+k] {
						add("fileguard_test.go lists %s:%s, which is not there", file, k)
					}
				}
			}
		}
	}
	in := func(rs []guardRegion, pos token.Pos) string {
		for _, r := range rs {
			if r.pos <= pos && pos < r.end {
				return r.name
			}
		}
		return ""
	}
	where := func(pos token.Pos) string {
		if fn := in(funcs, pos); fn != "" {
			return fn
		}
		return fileOf(pos) + ":(package level)"
	}
	// Imports.
	for rel, f := range p.files {
		if in(skip, f.Pos()) != "" {
			continue
		}
		for _, s := range f.Imports {
			path := strings.Trim(s.Path.Value, `"`)
			if !slices.Contains(guardImports, path) && !slices.Contains(guardFileImports[rel], path) {
				add("%s imports %s, which the file scan does not allow outside the file layer", rel, path)
			}
		}
	}
	// Range variables over a literal list of constant strings, and the strings.
	ranged := map[types.Object][]string{}
	for _, f := range p.files {
		ast.Inspect(f, func(n ast.Node) bool {
			rs, ok := n.(*ast.RangeStmt)
			if !ok {
				return true
			}
			lit, ok := rs.X.(*ast.CompositeLit)
			id, isID := rs.Value.(*ast.Ident)
			if !ok || !isID || rs.Tok != token.DEFINE {
				return true
			}
			var vals []string
			for _, e := range lit.Elts {
				tv := p.info.Types[e]
				if tv.Value == nil || tv.Value.Kind() != constant.String {
					return true
				}
				vals = append(vals, constant.StringVal(tv.Value))
			}
			ranged[p.info.Defs[id]] = vals
			return true
		})
	}
	// Calls whose first argument guardArgs checks.
	argOK := map[*ast.Ident]bool{}
	for _, f := range p.files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || in(skip, call.Pos()) != "" {
				return true
			}
			fun := ast.Unparen(call.Fun)
			id, ok := fun.(*ast.Ident)
			if s, isSel := fun.(*ast.SelectorExpr); isSel {
				id, ok = s.Sel, true
			}
			if !ok {
				return true
			}
			name := guardName(p.info.Uses[id])
			check, ok := guardArgs[name]
			if !ok {
				return true
			}
			if len(call.Args) > 0 {
				var vals []string
				arg := ast.Unparen(call.Args[0])
				if tv := p.info.Types[arg]; tv.Value != nil && tv.Value.Kind() == constant.String {
					vals = []string{constant.StringVal(tv.Value)}
				} else if a, ok := arg.(*ast.Ident); ok {
					vals = ranged[p.info.Uses[a]]
				}
				if vals != nil {
					argOK[id] = true
					for _, v := range vals {
						if !check(v) {
							argOK[id] = false
							add("%s calls %s(%q)", where(call.Pos()), name, v)
						}
					}
					return true
				}
			}
			add("%s calls %s without a constant first argument", where(call.Pos()), name)
			return true
		})
	}
	// Uses of members and of the layer's functions.
	for id, obj := range p.info.Uses {
		if in(skip, id.Pos()) != "" {
			continue
		}
		if key, ok := inner[obj]; ok {
			file, fn, _ := strings.Cut(key, ":")
			if !slices.Contains(guardCalls[file], fn) {
				add("%s uses %s, which guardCalls in fileguard_test.go does not list", where(id.Pos()), key)
			}
			continue
		}
		if obj.Pkg() == nil || obj.Parent() != obj.Pkg().Scope() {
			continue // a method, a field, a local or a builtin
		}
		path := obj.Pkg().Path()
		if slices.Contains(guardBanned[path], obj.Name()) {
			add("%s uses %s, which reads files by name", where(id.Pos()), guardName(obj))
			continue
		}
		allowed, guarded := guardMembers[path]
		if !guarded {
			continue
		}
		guardUsed[guardName(obj)] = true
		if _, checked := guardArgs[guardName(obj)]; checked {
			if !argOK[id] {
				add("%s uses %s other than in a call with a constant first argument", where(id.Pos()), guardName(obj))
			}
			continue
		}
		if !slices.Contains(allowed, obj.Name()) {
			add("%s uses %s, which the file scan does not allow outside the file layer", where(id.Pos()), guardName(obj))
		}
	}
	// Values and types that hold an open file or folder.
	for e, tv := range p.info.Types {
		if in(skip, e.Pos()) != "" || guardStdio(p.info, e) {
			continue
		}
		if what := guardBadType(tv.Type, false); what != "" {
			add("%s has an expression of type %s", where(e.Pos()), what)
		}
	}
	return bad
}

// guardName is "os.ReadFile" for a package-level object, "" for anything else.
func guardName(obj types.Object) string {
	if obj == nil || obj.Pkg() == nil || obj.Parent() != obj.Pkg().Scope() {
		return ""
	}
	return obj.Pkg().Path() + "." + obj.Name()
}

// guardStdio: e is os.Stdin, os.Stdout or os.Stderr.
func guardStdio(info *types.Info, e ast.Expr) bool {
	e = ast.Unparen(e)
	if s, ok := e.(*ast.SelectorExpr); ok {
		e = s.Sel
	}
	id, ok := e.(*ast.Ident)
	if !ok {
		return false
	}
	n := guardName(info.Uses[id])
	return n == "os.Stdin" || n == "os.Stdout" || n == "os.Stderr"
}

// guardBadType names t when it is one of the types that hold an open file or folder, or, for a
// named function's result, a function.
func guardBadType(t types.Type, result bool) string {
	if t == nil {
		return ""
	}
	for _, b := range guardShared.bad {
		if types.Identical(t, b) {
			return b.String()
		}
	}
	if _, ok := t.Underlying().(*types.Signature); ok && result {
		return "a function"
	}
	return ""
}

func TestFileScanTree(t *testing.T) {
	bad, err := fileScan(nil, guardNamed)
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) > 0 {
		t.Errorf("the file scan refuses these. Read and write repo files through the file layer (repofile.go) and home files through its home functions; ask the lead before naming a function here.\n%s", strings.Join(bad, "\n"))
	}
}

// guardPlant puts imports after the package line of the file at name and code at its end.
func guardPlant(t *testing.T, name, imports, code string) string {
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	i := strings.Index(src, "package main\n")
	if i < 0 {
		t.Fatalf("%s has no package line", name)
	}
	i += len("package main\n")
	return src[:i] + imports + src[i:] + "\n" + code + "\n"
}

func TestFileScanPlanted(t *testing.T) {
	namedPlanted := map[string][]string{}
	for f, keys := range guardNamed {
		namedPlanted[f] = keys
	}
	namedPlanted["check.go"] = append(slices.Clone(guardNamed["check.go"]), "planted")
	namedStale := maps.Clone(guardNamed)
	namedStale["check.go"] = append(slices.Clone(guardNamed["check.go"]), "gone")
	namedStale["gone.go"] = []string{"gone"}
	hooks, err := os.ReadFile("hooks.go")
	if err != nil {
		t.Fatal(err)
	}
	inAllowKey := strings.Replace(string(hooks), "func allowKey() []byte {\n", "func allowKey() []byte {\n\tos.WriteFile(\"x\", nil, 0o600)\n", 1)
	if inAllowKey == string(hooks) {
		t.Fatal("hooks.go has no allowKey to plant in")
	}
	rows := []struct {
		file, imports, code, want string
		named                     map[string][]string
	}{
		{"check.go", "", `func planted() { os.ReadFile("x") }`, "check.go:planted uses os.ReadFile", nil},
		{"check.go", "import o \"os\"\n", `func planted() { o.ReadFile("x") }`, "check.go:planted uses os.ReadFile", nil},
		{"check.go", "", `func planted() { rf := os.ReadFile; rf("x") }`, "check.go:planted uses os.ReadFile", nil},
		{"check.go", "", `func planted() { os.OpenInRoot("x", "y") }`, "check.go:planted uses os.OpenInRoot", nil},
		{"check.go", "", `func planted(r *os.Root) { r.ReadFile("x") }`, "check.go:planted has an expression of type *os.Root", nil},
		{"check.go", "import \"io/fs\"\n", `func planted() { fs.ReadFile(os.DirFS("x"), "y") }`, "check.go:planted uses io/fs.ReadFile", nil},
		{"check.go", "import \"io/ioutil\"\n", `func planted() { ioutil.ReadFile("x") }`, "check.go:planted uses io/ioutil.ReadFile", nil},
		{"check.go", "", `func planted() { syscall.Open("x", 0, 0) }`, "check.go:planted uses syscall.Open", nil},
		{"check.go", "import \"net\"\n", `func planted() { net.Listen("unix", "x") }`, "check.go:planted uses net.Listen", nil},
		{"check.go", "import \"net\"\n", `func planted() { net.Dial("unix", "x") }`, `check.go:planted calls net.Dial("unix")`, nil},
		{"check.go", "import _ \"archive/zip\"\n", "", "check.go imports archive/zip", nil},
		{"check.go", "", `var planted any = (&fill{}).wt`, "check.go:(package level) has an expression of type *os.Root", nil},
		{"check.go", "", `func planted() func(string) ([]byte, error) { return os.ReadFile }`, "check.go:planted is named and returns a function", namedPlanted},
		{"check.go", "", `func planted() string { return os.Getenv("XDG_CONFIG_HOME") }`, `check.go:planted calls os.Getenv("XDG_CONFIG_HOME")`, nil},
		{"check.go", "", `func planted() { for _, k := range []string{"CI", "HOME"} { os.Getenv(k) } }`, `check.go:planted calls os.Getenv("HOME")`, nil},
		{"check.go", "", `func planted(k string) { os.Getenv(k) }`, "check.go:planted calls os.Getenv without a constant first argument", nil},
		{"check.go", "", `func planted() { os.UserHomeDir() }`, "check.go:planted uses os.UserHomeDir", nil},
		{"check.go", "", `func planted() { readSmallFile("x") }`, "check.go:planted uses gitrepo.go:readSmallFile, which guardCalls", nil},
		{"hooks.go", "", `func planted() { os.WriteFile("x", nil, 0o600) }`, "hooks.go:planted uses os.WriteFile", nil},
		{"check.go", "", "", "fileguard_test.go lists check.go:gone, which is not there", namedStale},
		{"check.go", "", "", "fileguard_test.go lists gone.go, which is not there", namedStale},
	}
	for _, r := range rows {
		t.Run(r.want, func(t *testing.T) {
			named := r.named
			if named == nil {
				named = guardNamed
			}
			bad, err := fileScan(map[string]string{r.file: guardPlant(t, r.file, r.imports, r.code)}, named)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(bad, func(b string) bool { return strings.Contains(b, r.want) }) {
				t.Errorf("the scan of %s with %q planted does not say %q; it says:\n%s", r.file, r.imports+r.code, r.want, strings.Join(bad, "\n"))
			}
		})
	}
	// Positive control: the same write inside allowKey, a named function, passes.
	if bad, err := fileScan(map[string]string{"hooks.go": inAllowKey}, guardNamed); err != nil || len(bad) > 0 {
		t.Errorf("os.WriteFile inside allowKey: %v\n%s", err, strings.Join(bad, "\n"))
	}
}
