package main

// Checks 1, 2 and the unit part of 6 of docs/specs/hands-off-p1d-repo-files.md: the file layer's reads, writes and allowance log.

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// layerRepo is a repo with a minimal .git, docs/a.md and an empty .scarcheck/state, under a folder of its own.
func layerRepo(t *testing.T) (string, *repoDir) {
	t.Helper()
	root := layerRoot(t)
	d, _ := (&Repo{Root: root}).files()
	return root, d
}

// layerRoot is layerRepo's folder, with no layer opened on it yet.
func layerRoot(t *testing.T) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "repo")
	for _, d := range []string{".git/objects", ".git/refs", ".git/hooks", ".scarcheck/state"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	putFile(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/main\n")
	putFile(t, filepath.Join(root, ".git", "config"), "[core]\n")
	putFile(t, filepath.Join(root, "docs", "a.md"), "docs\n")
	return root
}

func symlink(t *testing.T, target, p string) {
	t.Helper()
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

func mkfifo(t *testing.T, p string) {
	t.Helper()
	if err := syscall.Mkfifo(p, 0o644); err != nil {
		t.Fatal(err)
	}
}

// manyNames puts the empty files e-<from> to e-<to - 1> in dir.
func manyNames(t *testing.T, dir string, from, to int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := from; i < to; i++ {
		if err := os.WriteFile(filepath.Join(dir, "e-"+strconv.Itoa(i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// wantRefused fails unless err is a fileRefused with reason.
func wantRefused(t *testing.T, what string, err error, reason string) {
	t.Helper()
	var fr *fileRefused
	if !errors.As(err, &fr) || fr.Reason != reason {
		t.Errorf("%s: %v (%T), want refused: %s", what, err, err, reason)
	}
}

// quick runs f and fails if it takes 200 ms or more; one still running after 2 s is left, and the test fails.
func quick(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		f()
		done <- time.Since(start)
	}()
	select {
	case d := <-done:
		if d >= 200*time.Millisecond {
			t.Errorf("%s took %v", what, d)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("%s is still waiting after 2 s", what)
	}
}

// releaseFIFO opens p for writing without waiting, so a reader stuck in its open goes on, then closes it.
func releaseFIFO(p string) {
	for i := 0; i < 20; i++ {
		if f, err := os.OpenFile(p, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			f.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// longDir is a folder name that lets linkTarget fill a target with few parts.
var longDir = strings.Repeat("n", 200)

// linkTarget is a path to name of exactly n bytes, in few parts: longDir/.. pairs, then ./ parts, one extra / when needed.
func linkTarget(name string, n int) string {
	k := n - len(name)
	pairs := k / (len(longDir) + 4)
	k -= pairs * (len(longDir) + 4)
	return strings.Repeat(longDir+"/../", pairs) + strings.Repeat("./", k/2) + strings.Repeat("/", k%2) + name
}

func TestRepoFileReader(t *testing.T) {
	root, d := layerRepo(t)
	in := func(p string) string { return filepath.Join(root, p) }
	putFile(t, in("ok.txt"), "ok\n")
	putFile(t, in("config"), "the top's config\n") // what a lexical .. would read
	putFile(t, filepath.Join(filepath.Dir(root), "outside.txt"), "outside\n")
	mkfifo(t, in("fifo"))
	putFile(t, in("big"), "")
	if err := os.Truncate(in("big"), 8<<30); err != nil {
		t.Fatal(err)
	}
	symlink(t, "/dev/zero", in("zero"))
	symlink(t, strings.Repeat("../", 40)+"dev/zero", in("zero-rel"))
	symlink(t, in("ok.txt"), in("abs"))
	symlink(t, "../outside.txt", in("out"))
	symlink(t, "../"+filepath.Base(root)+"/ok.txt", in("back"))
	symlink(t, "ok.txt", in("lnk-ok"))
	symlink(t, "docs", in("ldocs"))
	symlink(t, "../docs", in(".scarcheck/lessons"))
	symlink(t, ".git/config", in("g"))
	symlink(t, ".git/hooks", in("lnk"))
	symlink(t, "lnk/../config", in("CLAUDE.md"))
	putFile(t, in("sub/.GIT/x/f"), "not git\n")
	symlink(t, "sub/.GIT/x/f", in("s"))
	symlink(t, "x/../ok.txt", in("dd"))
	os.Mkdir(in(longDir), 0o755)
	symlink(t, linkTarget("ok.txt", readlinkSize-1), in("long"))
	symlink(t, linkTarget("ok.txt", readlinkSize-2), in("long-ok"))
	symlink(t, ".scarcheck/config.toml", in("hl"))
	putFile(t, in(".scarcheck/config.toml"), "version = 1\n")
	for i := 0; i < 41; i++ {
		target := "c" + strconv.Itoa(i+1)
		if i == 40 {
			target = "ok.txt"
		}
		symlink(t, target, in("c"+strconv.Itoa(i)))
	}
	// 9 links of 501 names each: under the link and part limits, over 4096 steps.
	dots := strings.Repeat("./", 500)
	for i := 1; i <= 9; i++ {
		target := dots + "st" + strconv.Itoa(i+1)
		if i == 9 {
			target = dots + "ok.txt"
		}
		symlink(t, target, in("st"+strconv.Itoa(i)))
	}
	// 3 links whose targets each start with the next link: over 1500 names held at once.
	more := strings.Repeat("./", 509)
	symlink(t, "p2/"+more, in("p1"))
	symlink(t, "p3/"+more, in("p2"))
	symlink(t, more[2:]+"ok.txt", in("p3"))
	if err := os.Link(in("ok.txt"), in("hard")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ready("x"); err != nil {
		t.Fatal(err) // the repo check and the top's open run once, before the timed calls
	}
	const mb = 1 << 20
	for _, c := range []struct {
		what, rel string
		rule      linkRule
		reason    string
	}{
		{"a FIFO", "fifo", inRepoLinks, reasonNotRegular},
		{"a link to /dev/zero", "zero", inRepoLinks, reasonAbsLink},
		{"a relative link to /dev/zero", "zero-rel", inRepoLinks, reasonLeaves},
		{"an absolute link into the repo", "abs", inRepoLinks, reasonAbsLink},
		{"a link out of the repo", "out", inRepoLinks, reasonLeaves},
		{"a .. above the top that comes back", "back", inRepoLinks, reasonLeaves},
		{"an 8 GB sparse file", "big", inRepoLinks, reasonOver(mb)},
		{"noLinks, a link at the last part", "lnk-ok", noLinks, reasonLink},
		{"noLinks, a link at a folder part", "ldocs/a.md", noLinks, reasonLink},
		{"noLinks, a link under .scarcheck", ".scarcheck/lessons/a.md", noLinks, reasonHSLink},
		{"a link into .git", "g", inRepoLinks, reasonGit},
		{"lnk/../config with lnk -> .git/hooks", "CLAUDE.md", inRepoLinks, reasonGit},
		{"a real sub/.GIT/x by a link", "s", inRepoLinks, reasonGit},
		{"a link through x/.. with x missing", "dd", inRepoLinks, reasonBadLink},
		{"a link whose target fills the buffer", "long", inRepoLinks, reasonBadLink},
		{"41 links", "c0", inRepoLinks, reasonTooMany},
		{"over 4096 steps", "st1", inRepoLinks, reasonTooMany},
		{"1025 parts", strings.Repeat("a/", 1024) + "a", noLinks, reasonTooMany},
		{"over 1024 parts through links", "p1", inRepoLinks, reasonTooMany},
		{"inRepoLinks into .scarcheck", "hl", inRepoLinks, reasonHS},
		{"inRepoLinks at .scarcheck itself", ".scarcheck/config.toml", inRepoLinks, reasonHS},
		{"a part like .git in rel", ".git/config", noLinks, reasonGit},
		{"a .. in rel", "docs/../ok.txt", noLinks, reasonOpen(syscall.EINVAL)},
		{"a NUL in rel", "ok\x00.txt", noLinks, reasonOpen(syscall.EINVAL)},
		{"an empty part in rel", "docs//a.md", noLinks, reasonOpen(syscall.EINVAL)},
		{"a leading / in rel", "/docs/a.md", noLinks, reasonOpen(syscall.EINVAL)},
		{"a . in rel", "docs/./a.md", noLinks, reasonOpen(syscall.EINVAL)},
	} {
		quick(t, c.what, func() {
			_, err := d.readIn(c.rel, mb, c.rule)
			wantRefused(t, c.what, err, c.reason)
		})
	}
	for _, c := range []struct {
		what, rel string
		rule      linkRule
	}{
		{"a normal file", "ok.txt", noLinks},
		{"an in-repo relative link", "lnk-ok", inRepoLinks},
		{"a hard-linked file", "hard", noLinks},
		{"40 links", "c1", inRepoLinks},
		{"a target one byte under the buffer", "long-ok", inRepoLinks},
		{"a check read through a link", "lnk-ok", checkRead},
	} {
		if b, err := d.readIn(c.rel, mb, c.rule); err != nil || string(b) != "ok\n" {
			t.Errorf("%s: %q, %v", c.what, b, err)
		}
	}
	if _, err := d.readIn("docs", mb, inRepoLinks); !errors.Is(err, syscall.EISDIR) {
		t.Errorf("a folder: %v, want EISDIR", err)
	}
	if _, err := d.readIn("nope", mb, inRepoLinks); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing file: %v, want fs.ErrNotExist", err)
	}
	_, noLimit := d.readIn("ok.txt", -1, noLinks)
	wantRefused(t, "a read with no limit", noLimit, reasonOpen(syscall.EINVAL))
	// A check skips .scarcheck without a count: missing, not refused, also by a link from the top or below.
	symlink(t, "../.scarcheck/config.toml", in("docs/hl"))
	for _, rel := range []string{".scarcheck/config.toml", "hl", "docs/hl"} {
		if _, err := d.readIn(rel, mb, checkRead); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("checkRead %s: %v, want fs.ErrNotExist", rel, err)
		}
	}

	// The open file is checked, not the name: a FIFO, a 2 MB file or another file swapped in after the fstatat is refused.
	for _, c := range []struct {
		what   string
		swap   func(p string)
		reason string
	}{
		{"a FIFO", func(p string) { os.Remove(p); syscall.Mkfifo(p, 0o644) }, reasonNotRegular},
		{"a 2 MB file", func(p string) { os.WriteFile(p+".new", make([]byte, 2*mb), 0o644); os.Rename(p+".new", p) }, reasonOver(mb)},
		{"another small file", func(p string) { os.WriteFile(p+".new", []byte("other\n"), 0o644); os.Rename(p+".new", p) }, reasonSwapped},
	} {
		p := in("swap.txt")
		os.Remove(p)
		putFile(t, p, "small\n")
		repoFileSeam = func(string) { c.swap(p) }
		quick(t, "swapped to "+c.what, func() {
			_, err := d.readIn("swap.txt", mb, inRepoLinks)
			wantRefused(t, "swapped to "+c.what, err, c.reason)
		})
		repoFileSeam = nil
		releaseFIFO(p)
	}

	// A folder is checked once open: another folder or a FIFO swapped in after its fstatat is refused.
	putFile(t, in("other/a.md"), "other\n")
	for _, c := range []struct {
		what   string
		swap   func()
		reason string
	}{
		{"another folder", func() { os.Rename(in("docs"), in("docs-old")); os.Rename(in("other"), in("docs")) }, reasonSwapped},
		{"a FIFO", func() { os.Rename(in("docs"), in("docs-old")); syscall.Mkfifo(in("docs"), 0o644) }, reasonOpen(syscall.ENOTDIR)},
	} {
		repoEnterSeam = func(name string) {
			if name == "docs" {
				c.swap()
			}
		}
		quick(t, "docs swapped for "+c.what, func() {
			_, err := d.readIn("docs/a.md", mb, noLinks)
			wantRefused(t, "docs swapped for "+c.what, err, c.reason)
		})
		repoEnterSeam = nil
		os.RemoveAll(in("docs"))
		os.Rename(in("docs-old"), in("docs"))
	}

	// A FIFO is never opened: a writer waiting for a reader is still waiting after the read.
	mkfifo(t, in("fifo2"))
	writer := make(chan *os.File, 1)
	go func() {
		f, _ := os.OpenFile(in("fifo2"), os.O_WRONLY, 0)
		writer <- f
	}()
	time.Sleep(100 * time.Millisecond)
	_, err := d.readIn("fifo2", mb, inRepoLinks)
	wantRefused(t, "a FIFO with a writer", err, reasonNotRegular)
	select {
	case f := <-writer:
		f.Close()
		t.Error("readIn opened the FIFO: its writer's open returned")
	case <-time.After(200 * time.Millisecond):
		r, _ := os.OpenFile(in("fifo2"), os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if f := <-writer; f != nil {
			f.Close()
		}
		r.Close()
	}

	// Positive controls: without the layer the FIFO waits and /dev/zero has no end. The FIFO is read
	// by a child, killed at its deadline, so a read that never ends cannot hang the suite.
	e2eWaits(t, time.Second, "cat of the FIFO", "cat", in("fifo"))
	f, err := os.Open(in("zero"))
	if err != nil {
		t.Fatal(err)
	}
	n, _ := io.Copy(io.Discard, io.LimitReader(f, 10*mb))
	f.Close()
	if n != 10*mb {
		t.Errorf("the /dev/zero link gave %d bytes", n)
	}
	if b, err := os.ReadFile(in("CLAUDE.md")); err != nil || string(b) != "[core]\n" {
		t.Errorf("the OS reads CLAUDE.md as .git/config: %q, %v", b, err)
	}
}

// A disk that folds ſ into s (APFS that ignores letter case) finds .ſcarcheck as .scarcheck: judged by identity, it is refused.
func TestRepoFileScarcheckByIdentity(t *testing.T) {
	root, d := layerRepo(t)
	in := func(p string) string { return filepath.Join(root, p) }
	putFile(t, in(".scarcheck/config.toml"), "version = 1\n")
	symlink(t, ".ſcarcheck/config.toml", in("CLAUDE.md"))
	if _, err := os.Stat(in(".ſcarcheck")); err != nil {
		t.Skip("this disk does not fold ſ into s, so .ſcarcheck is another folder here")
	}
	_, err := d.readIn("CLAUDE.md", 1<<20, inRepoLinks)
	wantRefused(t, "CLAUDE.md -> .ſcarcheck/config.toml", err, reasonHS)
	err = d.writeIn("CLAUDE.md", []byte("x"), 0o644, inRepoLinks)
	wantRefused(t, "a write to CLAUDE.md -> .ſcarcheck/config.toml", err, reasonHS)
	if b, _ := os.ReadFile(in(".scarcheck/config.toml")); string(b) != "version = 1\n" {
		t.Errorf("config.toml: %q", b)
	}
}

// Folders are judged by identity, whatever their name: a walk that enters the git folder or .scarcheck by another name is refused.
func TestRepoFileFoldersByIdentity(t *testing.T) {
	root, d := layerRepo(t)
	putFile(t, filepath.Join(root, "ok.txt"), "ok\n")
	t0, err := d.ready("x")
	if err != nil {
		t.Fatal(err)
	}
	var st syscall.Stat_t
	if err := syscall.Lstat(filepath.Join(root, "docs"), &st); err != nil {
		t.Fatal(err)
	}
	docs := idOf(&st)
	if err := syscall.Lstat(filepath.Join(root, "ok.txt"), &st); err != nil {
		t.Fatal(err)
	}
	ok := idOf(&st)
	as := func(f func(t *repoTop)) *repoDir {
		t2 := *t0
		f(&t2)
		return &repoDir{root: root, t: &t2}
	}
	_, err = as(func(t *repoTop) { t.git = docs }).readIn("docs/a.md", 1<<20, noLinks)
	wantRefused(t, "docs as the git folder", err, reasonGit)
	_, err = as(func(t *repoTop) { t.common = docs }).readIn("docs/a.md", 1<<20, noLinks)
	wantRefused(t, "docs as the common folder", err, reasonGit)
	_, err = as(func(t *repoTop) { t.dotGit = ok }).readIn("ok.txt", 1<<20, noLinks)
	wantRefused(t, "ok.txt as the top's .git file", err, reasonGit)
	_, err = as(func(t *repoTop) { t.hs, t.hasHS = docs, true }).readIn("docs/a.md", 1<<20, inRepoLinks)
	wantRefused(t, "docs as .scarcheck", err, reasonHS)
	if _, err := as(func(t *repoTop) { t.hs, t.hasHS = docs, true }).readIn("docs/a.md", 1<<20, noLinks); err != nil {
		t.Errorf("noLinks reads in .scarcheck: %v", err)
	}
	// The same folders as the last name, not entered: a stat or a key of the folder itself.
	_, err = as(func(t *repoTop) { t.git = docs }).statIn("docs", noLinks)
	wantRefused(t, "statIn of docs as the git folder", err, reasonGit)
	_, err = as(func(t *repoTop) { t.common = docs }).resolveIn("docs", inRepoLinks)
	wantRefused(t, "resolveIn of docs as the common folder", err, reasonGit)
	symlink(t, ".scarcheck", filepath.Join(root, "x"))
	_, err = d.statIn("x", inRepoLinks)
	wantRefused(t, "statIn of x -> .scarcheck", err, reasonHS)
	_, err = d.resolveIn("x", inRepoLinks)
	wantRefused(t, "resolveIn of x -> .scarcheck", err, reasonHS)
	if fi, err := d.statIn("docs", noLinks); err != nil || !fi.IsDir() {
		t.Errorf("positive control: statIn of docs: %v, %v", fi, err)
	}
}

// A name an at-call gets whole holds no / or NUL: openat would follow a link in its middle.
func TestRepoFileAtNames(t *testing.T) {
	root, d := layerRepo(t)
	symlink(t, "docs", filepath.Join(root, "l"))
	t0, err := d.ready("x")
	if err != nil {
		t.Fatal(err)
	}
	var st syscall.Stat_t
	for _, name := range []string{"l/a.md", "docs/a.md", "docs\x00", ""} {
		if err := statAt(t0.fd, name, &st); err != syscall.EINVAL {
			t.Errorf("statAt %q: %v, want EINVAL", name, err)
		}
		if fd, err := openAt(t0.fd, name, syscall.O_RDONLY, 0); err != syscall.EINVAL {
			if err == nil {
				syscall.Close(fd)
			}
			t.Errorf("openAt %q: %v, want EINVAL", name, err)
		}
	}
	// Each call that would change something through l: read a link, make a folder, rename, unlink.
	symlink(t, "a.md", filepath.Join(root, "docs", "lnk"))
	putFile(t, filepath.Join(root, "x"), "x\n")
	buf := make([]byte, readlinkSize)
	for _, name := range []string{"l/lnk", "docs\x00", ""} {
		if _, err := readlinkAt(t0.fd, name, buf); err != syscall.EINVAL {
			t.Errorf("readlinkAt %q: %v, want EINVAL", name, err)
		}
	}
	for _, name := range []string{"l/new", "docs\x00", ""} {
		if err := mkdirAt(t0.fd, name, 0o755); err != syscall.EINVAL {
			t.Errorf("mkdirAt %q: %v, want EINVAL", name, err)
		}
	}
	for _, c := range [][2]string{{"l/a.md", "moved"}, {"x", "l/y"}, {"", "moved"}, {"x", ""}} {
		if err := renameAt(t0.fd, c[0], c[1]); err != syscall.EINVAL {
			t.Errorf("renameAt %q %q: %v, want EINVAL", c[0], c[1], err)
		}
	}
	for _, name := range []string{"l/a.md", "docs\x00", ""} {
		if err := unlinkAt(t0.fd, name); err != syscall.EINVAL {
			t.Errorf("unlinkAt %q: %v, want EINVAL", name, err)
		}
	}
	if !fileExists(filepath.Join(root, "docs", "a.md")) || !fileExists(filepath.Join(root, "x")) || fileExists(filepath.Join(root, "docs", "new")) || fileExists(filepath.Join(root, "docs", "y")) {
		t.Error("an at-call with a / changed a file through l")
	}
	if err := os.WriteFile(filepath.Join(root, "l", "b.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err) // positive control: a path call follows l
	}
}

func TestRepoFileEINTR(t *testing.T) {
	n := 0
	err := eintr(func() error {
		if n++; n < 3 {
			return syscall.EINTR
		}
		return nil
	})
	if err != nil || n != 3 {
		t.Errorf("eintr: %v after %d calls, want nil after 3", err, n)
	}
}

func TestRepoFileWriter(t *testing.T) {
	root, d := layerRepo(t)
	in := func(p string) string { return filepath.Join(root, p) }
	read := func(p string) string { b, _ := os.ReadFile(in(p)); return string(b) }
	docs := func(what string) {
		t.Helper()
		if ents, _ := os.ReadDir(in("docs")); len(ents) != 1 || read("docs/a.md") != "docs\n" {
			t.Errorf("%s: docs/ changed: %v %q", what, ents, read("docs/a.md"))
		}
	}
	// control: a path write through link lands in target (relative to the repo's folder), which it then removes.
	control := func(link, target string) {
		t.Helper()
		os.WriteFile(in(link), []byte("control\n"), 0o644)
		if b, _ := os.ReadFile(filepath.Join(root, target)); string(b) != "control\n" {
			t.Errorf("positive control: a path write to %s does not land in %s", link, target)
		}
		os.Remove(filepath.Join(root, target))
	}

	// noLinks: a link at the last part or at a folder part is refused, and its target keeps its bytes.
	os.RemoveAll(in(".scarcheck/state"))
	symlink(t, "../docs", in(".scarcheck/state"))
	err := d.writeIn(".scarcheck/state/s.json", []byte("x"), 0o600, noLinks)
	wantRefused(t, "state -> ../docs", err, reasonHSLink)
	err = d.appendIn(".scarcheck/state/events.jsonl", []byte("x\n"))
	wantRefused(t, "an append under state -> ../docs", err, reasonHSLink)
	docs("state -> ../docs")
	control(".scarcheck/state/s.json", "docs/s.json")
	os.Remove(in(".scarcheck/state"))
	os.MkdirAll(in(".scarcheck/state"), 0o700)
	symlink(t, "../../docs", in(".scarcheck/state/sessions"))
	err = d.writeIn(".scarcheck/state/sessions/s.json", []byte("x"), 0o600, noLinks)
	wantRefused(t, "state/sessions -> ../../docs", err, reasonHSLink)
	docs("state/sessions -> ../../docs")
	control(".scarcheck/state/sessions/s.json", "docs/s.json")
	symlink(t, "../../docs/a.md", in(".scarcheck/state/x.json"))
	err = d.writeIn(".scarcheck/state/x.json", []byte("x"), 0o600, noLinks)
	wantRefused(t, "state/x.json -> ../../docs/a.md", err, reasonHSLink)
	docs("state/x.json -> ../../docs/a.md")

	// inRepoLinks: the file the link leads to gets the bytes, and the link stays.
	putFile(t, in("AGENTS.md"), "old\n")
	symlink(t, "AGENTS.md", in("CLAUDE.md"))
	if err := d.writeIn("CLAUDE.md", []byte("new\n"), 0o644, inRepoLinks); err != nil {
		t.Fatal(err)
	}
	if l, _ := os.Readlink(in("CLAUDE.md")); l != "AGENTS.md" || read("AGENTS.md") != "new\n" {
		t.Errorf("CLAUDE.md -> AGENTS.md: link %q, AGENTS.md %q", l, read("AGENTS.md"))
	}
	os.Remove(in("AGENTS.md"))
	if err := d.writeIn("CLAUDE.md", []byte("made\n"), 0o644, inRepoLinks); err != nil || read("AGENTS.md") != "made\n" {
		t.Errorf("a dangling CLAUDE.md -> AGENTS.md: %v, AGENTS.md %q", err, read("AGENTS.md"))
	}
	os.MkdirAll(in("x"), 0o755)
	for _, c := range []struct{ name, target, reason string }{
		{"g1", ".git/config", reasonGit},
		{"g2", "x/.git", reasonGit},
		{"g3", ".scarcheck/config.toml", reasonHS},
		{"g4", "../outside.txt", reasonLeaves},
	} {
		symlink(t, c.target, in(c.name))
		err := d.writeIn(c.name, []byte("x"), 0o644, inRepoLinks)
		wantRefused(t, c.name+" -> "+c.target, err, c.reason)
	}
	if read(".git/config") != "[core]\n" || fileExists(in("x/.git")) || fileExists(in(".scarcheck/config.toml")) || fileExists(filepath.Join(filepath.Dir(root), "outside.txt")) {
		t.Error("a refused write changed its target")
	}
	control("g2", "x/.git")
	control("g3", ".scarcheck/config.toml")
	control("g4", "../outside.txt")
	// A FIFO at the name: nothing is written, nothing waits.
	mkfifo(t, in("fifo"))
	quick(t, "a write over a FIFO", func() {
		wantRefused(t, "a write over a FIFO", d.writeIn("fifo", []byte("x"), 0o644, inRepoLinks), reasonNotRegular)
	})
	if err := d.writeIn("docs", []byte("x"), 0o644, noLinks); !errors.Is(err, syscall.EISDIR) {
		t.Errorf("a write over a folder: %v, want EISDIR", err)
	}

	// Modes: a new file gets mode &^ umask, an existing one keeps its own, a hook gets exactly its mode.
	if err := d.writeIn("new/deep/f", []byte("x"), 0o666, noLinks); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(in("new/deep/f")); fi.Mode().Perm() != 0o666&^umask {
		t.Errorf("a new file is %v, want %v", fi.Mode().Perm(), 0o666&^umask)
	}
	os.Chmod(in("new/deep/f"), 0o640)
	d.writeIn("new/deep/f", []byte("y"), 0o644, noLinks)
	if fi, _ := os.Stat(in("new/deep/f")); fi.Mode().Perm() != 0o640 || read("new/deep/f") != "y" {
		t.Errorf("an existing file is %v with %q, want 0640 with y", fi.Mode().Perm(), read("new/deep/f"))
	}
	h := hooksDir{dir: in(".git/hooks"), parts: []string{".git", "hooks"}}
	if err := d.writeHookIn(h, "pre-commit", "", []byte("#!/bin/sh\n"), 0o777); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(in(".git/hooks/pre-commit")); fi.Mode().Perm() != 0o777 {
		t.Errorf("a hook is %v, want 0777", fi.Mode().Perm())
	}
	if err := d.writeHookIn(h, "pre-commit", "pre-commit.local", []byte("ours\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if read(".git/hooks/pre-commit.local") != "#!/bin/sh\n" || read(".git/hooks/pre-commit") != "ours\n" {
		t.Errorf("keep: pre-commit.local %q, pre-commit %q", read(".git/hooks/pre-commit.local"), read(".git/hooks/pre-commit"))
	}
	if err := d.writeHookIn(h, "pre-commit", "pre-commit.local", []byte("again\n"), 0o755); !errors.Is(err, fs.ErrExist) || read(".git/hooks/pre-commit.local") != "#!/bin/sh\n" {
		t.Errorf("keep over a kept hook: %v, pre-commit.local %q", err, read(".git/hooks/pre-commit.local"))
	}
	symlink(t, "../../docs/a.md", in(".git/hooks/pre-push"))
	wantRefused(t, "a hook that is a link", d.writeHookIn(h, "pre-push", "", []byte("x"), 0o755), reasonLink)
	docs("a hook that is a link")
	ents, _ := os.ReadDir(in(".git/hooks"))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".hs-tmp-") {
			t.Errorf("a temp file is left: %s", e.Name())
		}
	}

	// Positive control: a path write through each link lands in its target.
	os.WriteFile(in("g1"), []byte("[core]\n\tbare = false\n"), 0o644)
	if read(".git/config") != "[core]\n\tbare = false\n" {
		t.Error("the fixture's g1 does not lead to .git/config")
	}
	os.WriteFile(in(".scarcheck/state/x.json"), []byte("docs\n"), 0o644)
	if read("docs/a.md") != "docs\n" {
		t.Error("the fixture's state/x.json does not lead to docs/a.md")
	}
}

// The walk opens each folder once: a folder swapped for a link after it was opened, or the repo folder swapped between calls, changes nothing.
func TestRepoFileWriterSwaps(t *testing.T) {
	root, d := layerRepo(t)
	in := func(p string) string { return filepath.Join(root, p) }
	for _, c := range []struct {
		what  string
		write func() error
	}{
		{"writeIn noLinks", func() error { return d.writeIn("dir/pre-commit", []byte("x"), 0o755, noLinks) }},
		{"writeIn inRepoLinks", func() error { return d.writeIn("dir/pre-commit", []byte("x"), 0o755, inRepoLinks) }},
		{"writeHookIn", func() error {
			return d.writeHookIn(hooksDir{dir: in("dir"), parts: []string{"dir"}}, "pre-commit", "", []byte("x"), 0o755)
		}},
	} {
		os.RemoveAll(in("dir"))
		os.RemoveAll(in("dir-old"))
		os.Remove(in(".git/hooks/pre-commit"))
		os.MkdirAll(in("dir"), 0o755)
		repoDirSeam = func(p string) {
			if p == "dir" {
				os.Rename(in("dir"), in("dir-old"))
				os.Symlink(".git/hooks", in("dir"))
			}
		}
		err := c.write()
		repoDirSeam = nil
		if err != nil || !fileExists(in("dir-old/pre-commit")) || fileExists(in(".git/hooks/pre-commit")) {
			t.Errorf("%s with dir swapped for a link to .git/hooks: %v, in the opened folder %v, in .git/hooks %v",
				c.what, err, fileExists(in("dir-old/pre-commit")), fileExists(in(".git/hooks/pre-commit")))
		}
	}
	if err := os.WriteFile(in("dir/pre-commit"), []byte("x"), 0o755); err != nil || !fileExists(in(".git/hooks/pre-commit")) {
		t.Errorf("positive control: a path write through dir did not reach .git/hooks: %v", err)
	}

	if err := d.writeIn("a.txt", []byte("a"), 0o644, noLinks); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(filepath.Dir(root), "other")
	os.MkdirAll(other, 0o755)
	if err := os.Rename(root, root+"-old"); err != nil {
		t.Fatal(err)
	}
	symlink(t, other, root)
	if err := d.writeIn("b.txt", []byte("b"), 0o644, noLinks); err != nil || !fileExists(filepath.Join(root+"-old", "b.txt")) || fileExists(filepath.Join(other, "b.txt")) {
		t.Errorf("after the repo folder was swapped: %v, in the opened folder %v, in the other %v",
			err, fileExists(filepath.Join(root+"-old", "b.txt")), fileExists(filepath.Join(other, "b.txt")))
	}
}

func TestRepoFileAppends(t *testing.T) {
	root, d := layerRepo(t)
	in := func(p string) string { return filepath.Join(root, p) }
	os.RemoveAll(in(".scarcheck/state"))
	if err := d.appendIn(".scarcheck/state/sessions/s.files.jsonl", []byte("a\n")); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{".scarcheck/state": 0o700, ".scarcheck/state/sessions": 0o700, ".scarcheck/state/sessions/s.files.jsonl": 0o600, ".scarcheck/state/.gitignore": 0o600} {
		if fi, err := os.Lstat(in(p)); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v, want %v", p, err, want)
		}
	}
	if b, _ := os.ReadFile(in(".scarcheck/state/.gitignore")); string(b) != stateIgnoreText {
		t.Errorf("state/.gitignore: %q", b)
	}
	d.appendIn(".scarcheck/state/sessions/s.files.jsonl", []byte("b\n"))
	if b, _ := os.ReadFile(in(".scarcheck/state/sessions/s.files.jsonl")); string(b) != "a\nb\n" {
		t.Errorf("two appends: %q", b)
	}

	// A link planted at the name between the fstatat and the create: the create fails, is tried again, and the link is refused.
	tries := 0
	repoFileSeam = func(string) {
		tries++
		os.Symlink("../../docs/a.md", in(".scarcheck/state/events.jsonl"))
	}
	err := d.appendIn(".scarcheck/state/events.jsonl", []byte("x\n"))
	repoFileSeam = nil
	wantRefused(t, "a link planted before the create", err, reasonHSLink)
	if b, _ := os.ReadFile(in("docs/a.md")); string(b) != "docs\n" || tries != 1 {
		t.Errorf("docs/a.md is %q after %d creates", b, tries)
	}
	os.Remove(in(".scarcheck/state/events.jsonl"))

	// A hard-linked state file is refused: an append writes through every name.
	if err := os.Link(in("docs/a.md"), in(".scarcheck/state/trusted.jsonl")); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, "a hard-linked state file", d.appendIn(".scarcheck/state/trusted.jsonl", []byte("x\n")), reasonHardLink)
	err = d.withLog(".scarcheck/state/trusted.jsonl", func(io.Reader, func([]byte) error) error { t.Error("fn ran"); return nil })
	wantRefused(t, "a hard-linked allowance log", err, reasonHardLink)
	if b, _ := os.ReadFile(in("docs/a.md")); string(b) != "docs\n" {
		t.Errorf("docs/a.md is %q", b)
	}
	mkfifo(t, in(".scarcheck/state/hooks.jsonl"))
	quick(t, "an append to a FIFO", func() {
		wantRefused(t, "an append to a FIFO", d.appendIn(".scarcheck/state/hooks.jsonl", []byte("x\n")), reasonNotRegular)
	})
	wantRefused(t, "an append outside state", d.appendIn("docs/a.md", []byte("x\n")), reasonOpen(syscall.EINVAL))

	// Positive controls: a path append through the hard link and the link lands in docs/a.md.
	f, _ := os.OpenFile(in(".scarcheck/state/trusted.jsonl"), os.O_WRONLY|os.O_APPEND, 0)
	f.Write([]byte("more\n"))
	f.Close()
	if b, _ := os.ReadFile(in("docs/a.md")); string(b) != "docs\nmore\n" {
		t.Errorf("positive control: docs/a.md is %q", b)
	}
}

// Check 6, the unit part: the lock never waits, and fn reads the file that was locked, never one opened again by path.
func TestRepoFileAllowanceLog(t *testing.T) {
	root, d := layerRepo(t)
	log := filepath.Join(root, ".scarcheck", "state", "allowances.jsonl")
	putFile(t, log, "old\n")
	os.Chmod(log, 0o600)
	var got string
	err := d.withLog(".scarcheck/state/allowances.jsonl", func(records io.Reader, add func([]byte) error) error {
		putFile(t, log+".new", "new\n")
		if err := os.Rename(log+".new", log); err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(records)
		got = string(b)
		if c, ok := records.(io.Closer); ok {
			c.Close()
		}
		return add([]byte("added\n"))
	})
	if err != nil || got != "old\n" {
		t.Errorf("records after the path changed: %q, %v; want the locked file's old", got, err)
	}

	// Another open file holds the lock: withLog gives up within about 1 s, and fn never runs.
	holder, err := os.OpenFile(log, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		done <- d.withLog(".scarcheck/state/allowances.jsonl", func(io.Reader, func([]byte) error) error {
			t.Error("fn ran without the lock")
			return nil
		})
	}()
	select {
	case err := <-done:
		if el := time.Since(start); err == nil || !errors.Is(err, syscall.EWOULDBLOCK) || el < 900*time.Millisecond || el > 2*time.Second {
			t.Errorf("withLog on a locked log: %v after %v, want EWOULDBLOCK after about 1 s", err, el)
		}
	case <-time.After(3 * time.Second):
		t.Error("withLog on a locked log is still waiting after 3 s")
		syscall.Flock(int(holder.Fd()), syscall.LOCK_UN)
		<-done
	}

	// Positive control: a plain LOCK_EX waits.
	other, _ := os.OpenFile(log, os.O_RDWR, 0)
	defer other.Close()
	locked := make(chan struct{})
	go func() { syscall.Flock(int(other.Fd()), syscall.LOCK_EX); close(locked) }()
	select {
	case <-locked:
		t.Error("positive control: a plain LOCK_EX did not wait")
	case <-time.After(300 * time.Millisecond):
	}
	syscall.Flock(int(holder.Fd()), syscall.LOCK_UN)
	<-locked

	// The lock comes free after the file at the path was replaced: fn reads the file withLog opened and locked.
	got = ""
	done = make(chan error, 1)
	go func() {
		done <- d.withLog(".scarcheck/state/allowances.jsonl", func(records io.Reader, _ func([]byte) error) error {
			b, _ := io.ReadAll(records)
			got = string(b)
			return nil
		})
	}()
	time.Sleep(200 * time.Millisecond)
	os.WriteFile(log+".new", []byte("newer\n"), 0o600)
	os.Rename(log+".new", log)
	syscall.Flock(int(other.Fd()), syscall.LOCK_UN)
	if err := <-done; err != nil || got != "new\n" {
		t.Errorf("records once the lock came free: %q, %v; want the opened file's new", got, err)
	}
}

// No file the layer opens reaches a process started later: every open has O_CLOEXEC.
func TestRepoFileCloseOnExec(t *testing.T) {
	root, d := layerRepo(t)
	log := filepath.Join(root, ".scarcheck", "state", "allowances.jsonl")
	putFile(t, log, "")
	os.Chmod(log, 0o600)
	var want syscall.Stat_t
	if err := syscall.Stat(log, &want); err != nil {
		t.Fatal(err)
	}
	found := false
	d.withLog(".scarcheck/state/allowances.jsonl", func(io.Reader, func([]byte) error) error {
		for fd := 3; fd < 4096; fd++ {
			var st syscall.Stat_t
			if syscall.Fstat(fd, &st) != nil || st.Dev != want.Dev || st.Ino != want.Ino {
				continue
			}
			found = true
			flags, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
			if e != 0 || flags&syscall.FD_CLOEXEC == 0 {
				t.Errorf("the log's fd %d has no FD_CLOEXEC (%v)", fd, e)
			}
		}
		return nil
	})
	if !found {
		t.Fatal("the log's fd was not found")
	}
}

func TestRepoFileCalls(t *testing.T) {
	root, d := layerRepo(t)
	in := func(p string) string { return filepath.Join(root, p) }
	putFile(t, in("cfg/claude/settings.json"), "{}\n")
	symlink(t, "cfg/claude", in(".claude"))
	putFile(t, in(".scarcheck/lessons/L-2.md"), "two\n")
	putFile(t, in(".scarcheck/lessons/L-1.md"), "one\n")
	symlink(t, "../../docs/a.md", in(".scarcheck/lessons/L-3.md"))

	// statIn tells missing and refused apart; a folder is a folder.
	if fi, err := d.statIn(".claude/settings.json", inRepoLinks); err != nil || fi.Name() != "settings.json" || !fi.Mode().IsRegular() || fi.Size() != 3 {
		t.Errorf("statIn through .claude: %v, %v", fi, err)
	}
	if _, err := d.statIn(".claude/nope.json", inRepoLinks); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("statIn of a missing file: %v", err)
	}
	_, err := d.statIn(".claude/settings.json", noLinks)
	wantRefused(t, "statIn noLinks through .claude", err, reasonLink)
	if fi, err := d.statIn("docs", noLinks); err != nil || !fi.IsDir() {
		t.Errorf("statIn of a folder: %v, %v", fi, err)
	}

	// listIn: entries by name, each as fstatat shows it, a link itself; a FIFO in place of the folder is refused.
	ents, err := d.listIn(".scarcheck/lessons", noLinks)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if err != nil || strings.Join(names, " ") != "L-1.md L-2.md L-3.md" || ents[2].Type()&fs.ModeSymlink == 0 || !ents[0].Type().IsRegular() {
		t.Errorf("listIn: %v, %v", names, err)
	}
	if _, err := d.listIn("nope", noLinks); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("listIn of a missing folder: %v", err)
	}
	mkfifo(t, in("fifo"))
	quick(t, "listIn of a FIFO", func() {
		_, err := d.listIn("fifo", noLinks)
		wantRefused(t, "listIn of a FIFO", err, reasonOpen(syscall.ENOTDIR))
	})

	// resolveIn: the path the links lead to, missing folders kept as text.
	symlink(t, "AGENTS.md", in("CLAUDE.md"))
	for rel, want := range map[string]string{"CLAUDE.md": "AGENTS.md", ".claude/settings.json": "cfg/claude/settings.json", "new/dir/f": "new/dir/f"} {
		if got, err := d.resolveIn(rel, inRepoLinks); err != nil || got != want {
			t.Errorf("resolveIn %s: %q, %v; want %s", rel, got, err, want)
		}
	}

	// openIn stops at the size at the open, so lines appended later are not read; a file over its limit is refused.
	state := in(".scarcheck/state/events.jsonl")
	putFile(t, state, "1\n")
	r, err := d.openIn(".scarcheck/state/events.jsonl", 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(state, os.O_WRONLY|os.O_APPEND, 0)
	f.Write([]byte("2\n"))
	f.Close()
	if b, _ := io.ReadAll(r); string(b) != "1\n" {
		t.Errorf("openIn read %q, want only the line there at the open", b)
	}
	r.Close()
	_, err = d.openIn(".scarcheck/state/events.jsonl", 3)
	wantRefused(t, "openIn over its limit", err, reasonOver(3))

	// removeIn: the file the links lead to under inRepoLinks, a link itself under noLinks, never a folder.
	if err := d.removeIn(".claude/settings.json", inRepoLinks); err != nil || fileExists(in("cfg/claude/settings.json")) {
		t.Errorf("removeIn through .claude: %v", err)
	}
	if err := d.removeIn(".scarcheck/lessons/L-3.md", noLinks); err != nil || isLink(in(".scarcheck/lessons/L-3.md")) || !fileExists(in("docs/a.md")) {
		t.Errorf("removeIn of a link under noLinks: %v", err)
	}
	if err := d.removeIn("docs", noLinks); !errors.Is(err, syscall.EISDIR) || !fileExists(in("docs")) {
		t.Errorf("removeIn of a folder: %v", err)
	}

	// renameIn renames inside one folder, never through a link; mkdirIn makes the folders.
	if err := d.renameIn(".scarcheck/lessons", "L-1.md", "L-9.md"); err != nil || !fileExists(in(".scarcheck/lessons/L-9.md")) {
		t.Errorf("renameIn: %v", err)
	}
	wantRefused(t, "renameIn through a link", d.renameIn(".claude", "a", "b"), reasonLink)
	if err := d.mkdirIn(".scarcheck/state/hook-backups", 0o700); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(in(".scarcheck/state/hook-backups")); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Errorf("mkdirIn: %v, %v", fi, err)
	}
	wantRefused(t, "mkdirIn through a link", d.mkdirIn(".claude/x", 0o755), reasonLink)
}

// After a memory stop no call changes a file, wherever it would write.
func TestRepoFileMemoryStop(t *testing.T) {
	root, d := layerRepo(t)
	in := func(p string) string { return filepath.Join(root, p) }
	putFile(t, in("f"), "x")
	putFile(t, in(".scarcheck/state/events.jsonl"), "")
	os.Chmod(in(".scarcheck/state/events.jsonl"), 0o600)
	h := hooksDir{dir: in(".git/hooks"), parts: []string{".git", "hooks"}}
	gitMemoryErr(nil)
	t.Cleanup(func() { takeMemoryHit() })
	for name, call := range map[string]func() error{
		"writeIn":  func() error { return d.writeIn("g", []byte("x"), 0o644, noLinks) },
		"appendIn": func() error { return d.appendIn(".scarcheck/state/events.jsonl", []byte("x\n")) },
		"withLog": func() error {
			return d.withLog(".scarcheck/state/a.jsonl", func(io.Reader, func([]byte) error) error { return nil })
		},
		"removeIn":     func() error { return d.removeIn("f", noLinks) },
		"renameIn":     func() error { return d.renameIn("docs", "a.md", "b.md") },
		"mkdirIn":      func() error { return d.mkdirIn("m", 0o755) },
		"writeHookIn":  func() error { return d.writeHookIn(h, "pre-commit", "", []byte("x"), 0o755) },
		"removeHookIn": func() error { return d.removeHookIn(h, "pre-commit") },
		"renameHookIn": func() error { return d.renameHookIn(h, "a", "b") },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "more than 1 GB") {
			t.Errorf("%s after a memory stop: %v", name, err)
		}
	}
	if fileExists(in("g")) || !fileExists(in("f")) || fileExists(in("m")) || fileExists(in(".git/hooks/pre-commit")) || !fileExists(in("docs/a.md")) || fileExists(in(".scarcheck/state/a.jsonl")) {
		t.Error("a file changed after a memory stop")
	}
	if b, _ := os.ReadFile(in(".scarcheck/state/events.jsonl")); len(b) != 0 {
		t.Errorf("events.jsonl: %q", b)
	}
}

// The hooks walk: the folder as git gives it, entering .git on that path only, a link on it refused, and status following an in-repo link.
func TestRepoFileHooksWalk(t *testing.T) {
	tr := newTestRepo(t)
	root, _ := filepath.EvalSymlinks(tr.root)
	in := func(p string) string { return filepath.Join(root, p) }
	r := &Repo{Root: tr.root}
	d, _ := r.files()
	h, err := hooksDirOf(r)
	if err != nil || h.common || h.global || strings.Join(h.parts, "/") != ".git/hooks" {
		t.Fatalf("hooksDirOf: %+v, %v", h, err)
	}
	putFile(t, in("scripts/pc"), "scar check --staged\n")
	os.Remove(in(".git/hooks/pre-commit"))
	symlink(t, "../../scripts/pc", in(".git/hooks/pre-commit"))
	if b, err := d.readHookIn(h, "pre-commit", 1<<20, inRepoLinks); err != nil || string(b) != "scar check --staged\n" {
		t.Errorf("status through ../../scripts/pc: %q, %v", b, err)
	}
	if p, err := d.resolveHookIn(h, "pre-commit"); err != nil || p != "scripts/pc" {
		t.Errorf("resolveHookIn through ../../scripts/pc: %q, %v", p, err)
	}
	_, err = d.readHookIn(h, "pre-commit", 1<<20, noLinks)
	wantRefused(t, "install's read of a linked pre-commit", err, reasonLink)
	os.Remove(in(".git/hooks/pre-commit"))
	if err := d.writeHookIn(h, "pre-commit", "", []byte("ours\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if b, err := d.readHookIn(h, "pre-commit", 1<<20, noLinks); err != nil || string(b) != "ours\n" {
		t.Errorf("readHookIn: %q, %v", b, err)
	}
	if err := d.renameHookIn(h, "pre-commit", "pre-commit.x"); err != nil || !fileExists(in(".git/hooks/pre-commit.x")) {
		t.Errorf("renameHookIn: %v", err)
	}
	if err := d.removeHookIn(h, "pre-commit.x"); err != nil || fileExists(in(".git/hooks/pre-commit.x")) {
		t.Errorf("removeHookIn: %v", err)
	}

	// core.hooksPath that does not exist yet is made; one whose folder is a link is refused.
	tr.git("config", "core.hooksPath", ".githooks")
	h, err = hooksDirOf(r)
	if err != nil || strings.Join(h.parts, "/") != ".githooks" {
		t.Fatalf("hooksDirOf with .githooks: %+v, %v", h, err)
	}
	if err := d.writeHookIn(h, "pre-commit", "", []byte("ours\n"), 0o755); err != nil || !fileExists(in(".githooks/pre-commit")) {
		t.Errorf("a .githooks that did not exist: %v", err)
	}
	os.RemoveAll(in(".githooks"))
	os.MkdirAll(in("scripts/hooks"), 0o755)
	symlink(t, "scripts/hooks", in(".githooks"))
	h, err = hooksDirOf(r)
	if err != nil {
		t.Fatal(err)
	}
	wantRefused(t, "a .githooks link", d.writeHookIn(h, "pre-commit", "", []byte("x"), 0o755), reasonLink)
	if fileExists(in("scripts/hooks/pre-commit")) {
		t.Error("a hook was written through the .githooks link")
	}
}

// A linked worktree: .git is a gitfile, refused by name and by identity, and its hooks live in the common folder outside the top.
func TestRepoFileLinkedWorktree(t *testing.T) {
	tr := newTestRepo(t)
	wt := filepath.Join(filepath.Dir(tr.root), "wt")
	tr.git("worktree", "add", "-q", wt)
	wt, _ = filepath.EvalSymlinks(wt)
	in := func(p string) string { return filepath.Join(wt, p) }
	gitfile, _ := os.ReadFile(in(".git"))
	r := &Repo{Root: wt}
	d, _ := r.files()
	symlink(t, ".git", in("CLAUDE.md"))
	wantRefused(t, "CLAUDE.md -> .git, a gitfile", d.writeIn("CLAUDE.md", []byte("x"), 0o644, inRepoLinks), reasonGit)
	if err := os.Link(in(".git"), in("gitfile")); err != nil {
		t.Fatal(err)
	}
	_, err := d.readIn("gitfile", 1<<20, noLinks)
	wantRefused(t, "the gitfile by another name", err, reasonGit)
	if b, _ := os.ReadFile(in(".git")); string(b) != string(gitfile) {
		t.Errorf(".git changed: %q", b)
	}
	h, err := hooksDirOf(r)
	if err != nil || !h.common || strings.Join(h.parts, "/") != "hooks" {
		t.Fatalf("hooksDirOf in a linked worktree: %+v, %v", h, err)
	}
	main, _ := filepath.EvalSymlinks(tr.root)
	putFile(t, filepath.Join(main, "pc"), "scar check --staged\n")
	symlink(t, "../../pc", filepath.Join(main, ".git", "hooks", "pre-commit"))
	_, err = d.readHookIn(h, "pre-commit", 1<<20, inRepoLinks)
	wantRefused(t, "a link at pre-commit outside the top", err, reasonLink)
	_, err = d.resolveHookIn(h, "pre-commit")
	wantRefused(t, "resolveHookIn of a link outside the top", err, reasonLink)
}

func TestRepoFileStatOutside(t *testing.T) {
	base, _ := filepath.EvalSymlinks(t.TempDir())
	in := func(p string) string { return filepath.Join(base, p) }
	putFile(t, in("a/.scarcheck/config.toml"), "version = 1\n")
	symlink(t, "a", in("l"))
	symlink(t, "a/.scarcheck", in(".scarcheck"))
	if fi, err := statOutside(in("a/.scarcheck")); err != nil || !fi.IsDir() || fi.Name() != ".scarcheck" {
		t.Errorf("statOutside of a folder: %v, %v", fi, err)
	}
	if _, err := statOutside(in("b/.scarcheck")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("statOutside of a missing folder: %v", err)
	}
	_, err := statOutside(in("l/.scarcheck"))
	wantRefused(t, "statOutside through a link", err, reasonLink)
	_, err = statOutside(in(".scarcheck"))
	wantRefused(t, "statOutside of a .scarcheck link", err, reasonHSLink)
	_, err = statOutside("a/.scarcheck")
	wantRefused(t, "statOutside of a relative path", err, reasonOpen(syscall.EINVAL))
	if fi, err := os.Stat(in("l/.scarcheck")); err != nil || !fi.IsDir() {
		t.Errorf("positive control: os.Stat follows l: %v", err)
	}
}

func TestRepoFileRefusalErr(t *testing.T) {
	for _, c := range []struct {
		code, name string
		err        error
		want       HSError
	}{
		{"SC041", "", &fileRefused{".claude/settings.json", reasonNotRegular}, HSError{Code: "SC041", Message: ".claude/settings.json cannot be read, so it was not changed: is not a regular file"}},
		{"SC020", "", isFolder(".scarcheck/lessons/L-1.md"), HSError{Code: "SC020", Message: ".scarcheck/lessons/L-1.md cannot be read: is a folder"}},
		{"SC030", "", notExist(".scarcheck/config.toml"), HSError{Code: "SC030", Message: ".scarcheck/config.toml cannot be read: no such file or directory"}},
		{"SC020", "", errors.New("x"), HSError{Code: "SC020", Message: "a file in this repo cannot be read: x"}},
		{"SC041", "CLAUDE.md", &fileRefused{"CLAUDE.md", reasonLeaves}, HSError{Code: "SC020", Message: "CLAUDE.md links outside this repo, so it was not changed"}},
		{"SC041", "", &fileRefused{".claude/settings.json", reasonGit}, HSError{Code: "SC020", Message: ".claude/settings.json links into the repo's git folder, so it was not changed"}},
		{"SC020", "", &fileRefused{"CLAUDE.md", reasonHS}, HSError{Code: "SC020", Message: "CLAUDE.md links into .scarcheck, so it was not changed"}},
		{"SC020", "", refuseRepo("x"), HSError{Code: "SC002", Message: "Scarcheck does not read this repo: x"}},
		// The OS failing a change is a write error, with a fix for a write, whoever asks.
		{"SC020", "", &fs.PathError{Op: "write", Path: "CLAUDE.md", Err: syscall.ENOSPC}, HSError{Code: "SC020", Exit: 1, Message: "CLAUDE.md cannot be written: " + syscall.ENOSPC.Error(), Fix: []string{writeFix}}},
		{"SC020", "", &fs.PathError{Op: "create", Path: ".husky/pre-commit", Err: syscall.EROFS}, HSError{Code: "SC020", Exit: 1, Message: ".husky/pre-commit cannot be written: " + syscall.EROFS.Error(), Fix: []string{writeFix}}},
		{"SC041", "", &fs.PathError{Op: "rename", Path: ".claude/settings.json", Err: syscall.EACCES}, HSError{Code: "SC041", Exit: 1, Message: ".claude/settings.json cannot be written: " + syscall.EACCES.Error(), Fix: []string{writeFix}}},
		{"SC020", "", &fs.PathError{Op: "mkdir", Path: "nd/CLAUDE.md", Err: syscall.EACCES}, HSError{Code: "SC020", Exit: 1, Message: "nd/CLAUDE.md cannot be written: " + syscall.EACCES.Error(), Fix: []string{writeFix}}},
		{"SC020", "x.md", &fs.PathError{Op: "remove", Path: "x.md", Err: syscall.EPERM}, HSError{Code: "SC020", Exit: 1, Message: "x.md cannot be written: " + syscall.EPERM.Error(), Fix: []string{writeFix}}},
		{"SC030", "", &os.LinkError{Op: "rename", Old: "creds.tmp", New: "creds", Err: syscall.EDQUOT}, HSError{Code: "SC030", Exit: 2, Message: "creds cannot be written: " + syscall.EDQUOT.Error(), Fix: []string{writeFix}}},
	} {
		got := refusalErr(c.code, c.name, c.err)
		if got.Code != c.want.Code || got.Message != c.want.Message {
			t.Errorf("refusalErr(%s, %q, %v): %s %q, want %s %q", c.code, c.name, c.err, got.Code, got.Message, c.want.Code, c.want.Message)
		}
		if c.want.Fix != nil && (got.Exit != c.want.Exit || strings.Join(got.Fix, "\n") != strings.Join(c.want.Fix, "\n")) {
			t.Errorf("refusalErr(%s, %q, %v): exit %d, fix %q; want %d, %q", c.code, c.name, c.err, got.Exit, got.Fix, c.want.Exit, c.want.Fix)
		}
	}
}

const writeFix = "Free some space on its disk, or make its folder writable for you, then run this again"

// wantChanged fails unless err is the repo check's SC002 for a top or .git that changed after it.
func wantChanged(t *testing.T, what string, err error) {
	t.Helper()
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "SC002" || !strings.Contains(herr.Message, "changed after Scarcheck checked it") {
		t.Errorf("%s: %v, want SC002 changed after Scarcheck checked it", what, err)
	}
}

// swapTop moves root's .git into a new folder at root's path, as an agent can between the repo check and the top's open.
func swapTop(t *testing.T, root string) {
	t.Helper()
	if err := os.Rename(root, root+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root+".old", ".git"), filepath.Join(root, ".git")); err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(root, "docs", "a.md"), "planted\n")
}

// The top is the folder the repo check saw and its .git the entry the check judged; files opens it at once.
func TestRepoFileTopChecked(t *testing.T) {
	// The top swapped for a new folder holding the same .git, after the check and before the open.
	root := layerRoot(t)
	if _, err := gitRepoOf(root); err != nil {
		t.Fatal(err)
	}
	swapTop(t, root)
	d, _ := (&Repo{Root: root}).files()
	_, err := d.readIn("docs/a.md", 1<<20, noLinks)
	wantChanged(t, "a read after the top was swapped", err)
	wantChanged(t, "a write after the top was swapped", d.writeIn("new.txt", []byte("x"), 0o644, noLinks))
	if fileExists(filepath.Join(root, "new.txt")) || fileExists(filepath.Join(root+".old", "new.txt")) {
		t.Error("a write landed after the top was swapped")
	}

	// .git swapped for another folder after the check.
	root = layerRoot(t)
	if _, err := gitRepoOf(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, ".git"), filepath.Join(root, ".git-old")); err != nil {
		t.Fatal(err)
	}
	os.Mkdir(filepath.Join(root, ".git"), 0o755)
	d, _ = (&Repo{Root: root}).files()
	_, err = d.readIn("docs/a.md", 1<<20, noLinks)
	wantChanged(t, "a read after .git was swapped", err)

	// files opened the top before the swap: later calls stay in the folder the check saw.
	root = layerRoot(t)
	d, _ = (&Repo{Root: root}).files()
	swapTop(t, root)
	if b, err := d.readIn("docs/a.md", 1<<20, noLinks); err != nil || string(b) != "docs\n" {
		t.Errorf("a read after files() and a swap: %q, %v; want the checked top's docs", b, err)
	}
}

// .scarcheck made after the top opened (by scar init) is judged by identity too.
func TestRepoFileScarcheckMadeLater(t *testing.T) {
	root := layerRoot(t)
	in := func(p string) string { return filepath.Join(root, p) }
	os.RemoveAll(in(".scarcheck"))
	d, _ := (&Repo{Root: root}).files()
	if tp, err := d.ready("x"); err != nil || tp.hasHS {
		t.Fatalf("the top opened with .scarcheck there (%v) or failed: %v", tp != nil && tp.hasHS, err)
	}
	putFile(t, in(".scarcheck/config.toml"), "version = 1\n")
	symlink(t, ".scarcheck/config.toml", in("CLAUDE.md"))
	_, err := d.readIn("CLAUDE.md", 1<<20, inRepoLinks)
	wantRefused(t, "a read through CLAUDE.md -> a .scarcheck made later", err, reasonHS)
	wantRefused(t, "a write through it", d.writeIn("CLAUDE.md", []byte("x"), 0o644, inRepoLinks), reasonHS)
	if b, _ := os.ReadFile(in(".scarcheck/config.toml")); string(b) != "version = 1\n" {
		t.Errorf("config.toml: %q", b)
	}
}

// Names below a missing folder are judged before a write makes them or a key names them.
func TestRepoFileUnseenNames(t *testing.T) {
	root, d := layerRepo(t)
	in := func(p string) string { return filepath.Join(root, p) }
	os.RemoveAll(in(".scarcheck"))
	long := strings.Repeat("n", maxName+1)
	for _, c := range []struct{ target, reason, made string }{
		{"nd/.git/x", reasonGit, "nd"},
		{"nd/" + long + "/x", reasonOpen(syscall.ENAMETOOLONG), "nd"},
		{".scarcheck/x", reasonHS, ".scarcheck"},
	} {
		os.Remove(in("CLAUDE.md"))
		symlink(t, c.target, in("CLAUDE.md"))
		_, err := d.resolveIn("CLAUDE.md", inRepoLinks)
		wantRefused(t, "resolveIn of CLAUDE.md -> "+c.target, err, c.reason)
		wantRefused(t, "writeIn of CLAUDE.md -> "+c.target, d.writeIn("CLAUDE.md", []byte("x"), 0o644, inRepoLinks), c.reason)
		if _, err := os.Lstat(in(c.made)); err == nil {
			t.Errorf("a refused write through CLAUDE.md -> %s made %s", c.target, c.made)
			os.RemoveAll(in(c.made))
		}
	}
	// A trailing / names a folder: refused before anything is made.
	os.Remove(in("CLAUDE.md"))
	symlink(t, "nd/x/", in("CLAUDE.md"))
	if _, err := d.resolveIn("CLAUDE.md", inRepoLinks); !errors.Is(err, syscall.EISDIR) {
		t.Errorf("resolveIn of CLAUDE.md -> nd/x/: %v, want EISDIR", err)
	}
	if err := d.writeIn("CLAUDE.md", []byte("x"), 0o644, inRepoLinks); !errors.Is(err, syscall.EISDIR) || fileExists(in("nd")) {
		t.Errorf("writeIn of CLAUDE.md -> nd/x/: %v, nd made %v", err, fileExists(in("nd")))
	}
	// Empty and . parts are skipped, as the walk skips them: the key is the file the write makes.
	os.Remove(in("CLAUDE.md"))
	symlink(t, "nd//./x", in("CLAUDE.md"))
	if key, err := d.resolveIn("CLAUDE.md", inRepoLinks); err != nil || key != "nd/x" {
		t.Errorf("resolveIn of CLAUDE.md -> nd//./x: %q, %v; want nd/x", key, err)
	}
	if err := d.writeIn("CLAUDE.md", []byte("x"), 0o644, inRepoLinks); err != nil || !isLink(in("CLAUDE.md")) {
		t.Errorf("writeIn of CLAUDE.md -> nd//./x: %v", err)
	}
	if b, _ := os.ReadFile(in("nd/x")); string(b) != "x" {
		t.Errorf("nd/x: %q", b)
	}
	// noLinks makes .scarcheck: scar init and the state writers do.
	if err := d.appendIn(".scarcheck/state/events.jsonl", []byte("x\n")); err != nil {
		t.Errorf("an append that makes .scarcheck: %v", err)
	}
	// Positive control: the disk refuses the long name too.
	if err := os.Mkdir(in(long), 0o755); !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Errorf("positive control: mkdir of a %d-byte name: %v, want ENAMETOOLONG", len(long), err)
	}
}

// A failed write leaves no temp file, and the OS failing a change reads as a write error.
func TestRepoFileWriteFailures(t *testing.T) {
	root, d := layerRepo(t)
	in := func(p string) string { return filepath.Join(root, p) }
	repoFileSeam = func(string) { os.MkdirAll(in("docs/t.md/sub"), 0o755) }
	err := d.writeIn("docs/t.md", []byte("x"), 0o644, noLinks)
	repoFileSeam = nil
	if err == nil {
		t.Error("a write over a folder made before the rename: no error")
	}
	ents, _ := os.ReadDir(in("docs"))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".hs-tmp-") {
			t.Errorf("a temp file is left: %s", e.Name())
		}
	}

	if os.Getuid() == 0 {
		t.Skip("root writes in a read-only folder")
	}
	os.MkdirAll(in("ro"), 0o755)
	putFile(t, in(".scarcheck/state/.gitignore"), stateIgnoreText)
	os.Chmod(in("ro"), 0o555)
	os.Chmod(in(".scarcheck/state"), 0o500)
	t.Cleanup(func() { os.Chmod(in("ro"), 0o755); os.Chmod(in(".scarcheck/state"), 0o700) })
	for rel, write := range map[string]func() error{
		"ro/nd/f": func() error { return d.writeIn("ro/nd/f", []byte("x"), 0o644, noLinks) },
		"ro/f":    func() error { return d.writeIn("ro/f", []byte("x"), 0o644, noLinks) },
		".scarcheck/state/e.jsonl": func() error {
			return d.appendIn(".scarcheck/state/e.jsonl", []byte("x\n"))
		},
	} {
		herr := refusalErr("SC020", "", write())
		if herr.Message != rel+" cannot be written: "+syscall.EACCES.Error() || strings.Join(herr.Fix, "") != writeFix {
			t.Errorf("a write of %s in a read-only folder: %q %q", rel, herr.Message, herr.Fix)
		}
	}
}

// openIn and withLog stop at 64 MB, whatever limit a caller passes.
func TestRepoFileStreamLimits(t *testing.T) {
	root, d := layerRepo(t)
	const rel = ".scarcheck/state/allowances.jsonl"
	log := filepath.Join(root, rel)
	putFile(t, log, "")
	os.Chmod(log, 0o600)
	if err := os.Truncate(log, maxStream+1); err != nil {
		t.Fatal(err)
	}
	err := d.withLog(rel, func(io.Reader, func([]byte) error) error { t.Error("fn ran on a log over 64 MB"); return nil })
	wantRefused(t, "withLog of a log over 64 MB", err, reasonOver(maxStream))
	for _, max := range []int64{-1, 2 * maxStream} {
		_, err := d.openIn(rel, max)
		wantRefused(t, "openIn over 64 MB with limit "+strconv.FormatInt(max, 10), err, reasonOver(maxStream))
	}
	// Positive control: at 64 MB both open.
	os.Truncate(log, maxStream)
	ran := false
	if err := d.withLog(rel, func(io.Reader, func([]byte) error) error { ran = true; return nil }); err != nil || !ran {
		t.Errorf("withLog of a 64 MB log: %v, fn ran %v", err, ran)
	}
	if r, err := d.openIn(rel, -1); err != nil {
		t.Errorf("openIn of a 64 MB file: %v", err)
	} else {
		r.Close()
	}
}

// fdOf is the number of the open file the process holds for p, or -1.
func fdOf(p string) int {
	var want syscall.Stat_t
	if syscall.Stat(p, &want) != nil {
		return -1
	}
	for fd := 3; fd < 4096; fd++ {
		var st syscall.Stat_t
		if syscall.Fstat(fd, &st) == nil && st.Dev == want.Dev && st.Ino == want.Ino {
			return fd
		}
	}
	return -1
}

// withLog's records and add fail once it returns, even when another file took the log's number.
func TestRepoFileLogAfterReturn(t *testing.T) {
	root, d := layerRepo(t)
	const rel = ".scarcheck/state/allowances.jsonl"
	log := filepath.Join(root, rel)
	putFile(t, log, "old\n")
	os.Chmod(log, 0o600)
	var add func([]byte) error
	var records io.Reader
	n := -1
	if err := d.withLog(rel, func(r io.Reader, a func([]byte) error) error {
		records, add, n = r, a, fdOf(log)
		return nil
	}); err != nil || n < 0 {
		t.Fatalf("withLog: %v, the log's number %d", err, n)
	}
	other := filepath.Join(root, "docs", "other.txt")
	putFile(t, other, "other\n")
	var taken *os.File
	for i := 0; i < 64 && taken == nil; i++ {
		f, err := os.OpenFile(other, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if int(f.Fd()) == n {
			taken = f
		}
	}
	if taken == nil {
		t.Fatalf("no open took the log's number %d again", n)
	}
	if err := add([]byte("late\n")); err == nil {
		t.Error("add after withLog returned: no error")
	}
	if k, err := records.Read(make([]byte, 16)); err == nil || k > 0 {
		t.Errorf("a read of the records after withLog returned: %d bytes, %v", k, err)
	}
	if b, _ := os.ReadFile(other); string(b) != "other\n" {
		t.Errorf("the file that took the log's number: %q", b)
	}
	if b, _ := os.ReadFile(log); string(b) != "old\n" {
		t.Errorf("the log: %q", b)
	}
}

// A hooks folder of the person's own takes plain names only, and its changes wait for writeMu.
func TestRepoFileOwnHooksFolder(t *testing.T) {
	_, d := layerRepo(t)
	base, _ := filepath.EvalSymlinks(t.TempDir())
	hooks := filepath.Join(base, "hooks")
	putFile(t, filepath.Join(hooks, "a"), "a\n")
	putFile(t, filepath.Join(base, "pre-commit"), "theirs\n") // what a .. in a name would reach
	h := hooksDir{dir: hooks, global: true}
	for _, name := range []string{"../pre-commit", "..", ".", "", "a/b"} {
		_, err := d.readHookIn(h, name, 1<<20, noLinks)
		wantRefused(t, "readHookIn "+name, err, reasonOpen(syscall.EINVAL))
		_, err = d.resolveHookIn(h, name)
		wantRefused(t, "resolveHookIn "+name, err, reasonOpen(syscall.EINVAL))
		wantRefused(t, "writeHookIn "+name, d.writeHookIn(h, name, "", []byte("x"), 0o755), reasonOpen(syscall.EINVAL))
		wantRefused(t, "removeHookIn "+name, d.removeHookIn(h, name), reasonOpen(syscall.EINVAL))
		wantRefused(t, "renameHookIn from "+name, d.renameHookIn(h, name, "z"), reasonOpen(syscall.EINVAL))
		wantRefused(t, "renameHookIn to "+name, d.renameHookIn(h, "a", name), reasonOpen(syscall.EINVAL))
	}
	wantRefused(t, "writeHookIn keeping as ../kept", d.writeHookIn(h, "a", "../kept", []byte("x"), 0o755), reasonOpen(syscall.EINVAL))
	if b, _ := os.ReadFile(filepath.Join(base, "pre-commit")); string(b) != "theirs\n" || fileExists(filepath.Join(base, "kept")) || !fileExists(filepath.Join(hooks, "a")) {
		t.Errorf("a refused name changed a file: pre-commit %q", b)
	}
	for what, call := range map[string]func() error{
		"removeHookIn": func() error { return d.removeHookIn(h, "a") },
		"renameHookIn": func() error { return d.renameHookIn(h, "b", "c") },
	} {
		putFile(t, filepath.Join(hooks, "a"), "a\n")
		putFile(t, filepath.Join(hooks, "b"), "b\n")
		writeMu.Lock()
		done := make(chan error, 1)
		go func() { done <- call() }()
		select {
		case err := <-done:
			t.Errorf("%s in the person's own folder ran while writeMu was held", what)
			done <- err
		case <-time.After(200 * time.Millisecond):
		}
		writeMu.Unlock()
		if err := <-done; err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
}

// Under noLinks no .. can come back to a folder, so a walk holds only the folder it is in.
func TestRepoFileWalkHoldsFewFolders(t *testing.T) {
	root, d := layerRepo(t)
	deep := strings.Repeat("d/", 100) + "f"
	putFile(t, filepath.Join(root, deep), "deep\n")
	if _, err := d.ready("x"); err != nil {
		t.Fatal(err)
	}
	openFds := func() int {
		n := 0
		for fd := 0; fd < 4096; fd++ {
			var st syscall.Stat_t
			if syscall.Fstat(fd, &st) == nil {
				n++
			}
		}
		return n
	}
	held := func(rule linkRule) int {
		counts := map[int]int{}
		repoDirSeam = func(p string) { counts[strings.Count(p, "/")+1] = openFds() }
		b, err := d.readIn(deep, 1<<20, rule)
		repoDirSeam = nil
		if err != nil || string(b) != "deep\n" {
			t.Fatalf("readIn of a file 100 folders down: %q, %v", b, err)
		}
		return counts[100] - counts[1]
	}
	if n := held(noLinks); n > 1 {
		t.Errorf("noLinks holds %d more files open 100 folders down than 1 down", n)
	}
	if n := held(inRepoLinks); n < 99 {
		t.Errorf("positive control: inRepoLinks holds %d more files open 100 folders down, want 99 for the .. a link may bring", n)
	}
}

// writeHome never loosens a file: an existing one keeps its mode, tightened to mode; a new one gets
// mode &^ umask. A folder of scar's own is tightened to 0700; the home folder itself is the person's.
func TestRepoFileHomeModes(t *testing.T) {
	home, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("SCAR_TEST_HOME", home)
	os.Chmod(home, 0o755)
	mode := func(k homeKind, rel string) os.FileMode {
		p, _ := homePath(k, rel)
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode().Perm()
	}
	settings, _ := homePath(homeAgent, ".claude/settings.json")
	putFile(t, settings, "{}\n")
	os.Chmod(settings, 0o600)
	if err := writeHome(homeAgent, ".claude/settings.json", []byte("{\"a\":1}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if m := mode(homeAgent, ".claude/settings.json"); m != 0o600 {
		t.Errorf("a 0600 settings file after writeHome 0644: %v, want 0600", m)
	}
	creds, _ := homePath(homeConfig, "credentials")
	putFile(t, creds, "old\n")
	os.Chmod(creds, 0o644)
	if err := writeHome(homeConfig, "credentials", []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if m := mode(homeConfig, "credentials"); m != 0o600 {
		t.Errorf("a 0644 credentials file after writeHome 0600: %v, want 0600", m)
	}
	saved := umask
	umask = 0o077
	os.Remove(settings)
	err := writeHome(homeAgent, ".claude/settings.json", []byte("{}\n"), 0o644)
	umask = saved
	if err != nil {
		t.Fatal(err)
	}
	if m := mode(homeAgent, ".claude/settings.json"); m != 0o600 {
		t.Errorf("a new settings file under umask 077: %v, want 0600", m)
	}

	cache, _ := homePath(homeCache, "")
	os.MkdirAll(cache, 0o755)
	os.Chmod(cache, 0o755)
	if err := writeHome(homeCache, "crash.txt", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if m := mode(homeCache, ""); m != 0o700 {
		t.Errorf("the cache folder after a crash report: %v, want 0700", m)
	}
	if m := mode(homeAgent, ""); m != 0o755 {
		t.Errorf("the home folder after an agent settings write: %v, want 0755 as it was", m)
	}
}

// A panic in withLog's open frees writeMu, so a crash report written after it does not wait forever.
func TestRepoFileLogPanicFreesWriteMu(t *testing.T) {
	_, d := layerRepo(t)
	repoFileSeam = func(string) { panic("in openLog") }
	func() {
		defer func() { recover() }()
		d.withLog(".scarcheck/state/new.jsonl", func(io.Reader, func([]byte) error) error { return nil })
	}()
	repoFileSeam = nil
	if !writeMu.TryLock() {
		t.Error("writeMu is still held after a panic in withLog's open")
	}
	writeMu.Unlock()
}

// wantLinkNamed: err refuses the link at rel for reason.
func wantLinkNamed(t *testing.T, what string, err error, rel, reason string) {
	t.Helper()
	var fr *fileRefused
	if !errors.As(err, &fr) || fr.Rel != rel || fr.Reason != reason {
		t.Errorf("%s: %v, want %s %s", what, err, rel, reason)
	}
}

// A link refused under noLinks or on the hooks path is named itself, not the file asked for, and
// refusalErr says which part it is; under inRepoLinks the file asked for is named.
func TestRepoFileNamesTheLink(t *testing.T) {
	root, d := layerRepo(t)
	in := func(p string) string { return filepath.Join(root, p) }
	os.RemoveAll(in(".scarcheck/state"))
	symlink(t, "../docs", in(".scarcheck/state"))
	err := d.writeIn(".scarcheck/state/sessions/s.json", []byte("x"), 0o600, noLinks)
	wantLinkNamed(t, "a write under state -> ../docs", err, ".scarcheck/state", reasonHSLink)
	_, err = d.readIn(".scarcheck/state/trusted.jsonl", 1<<20, noLinks)
	wantLinkNamed(t, "a read under state -> ../docs", err, ".scarcheck/state", reasonHSLink)
	if got, want := refusalErr("SC020", ".scarcheck/state/trusted.jsonl", err).Message, ".scarcheck/state/trusted.jsonl cannot be read: .scarcheck/state "+reasonHSLink; got != want {
		t.Errorf("refusalErr with the file named:\n got %q\nwant %q", got, want)
	}
	if got, want := refusalErr("SC020", "", err).Message, ".scarcheck/state cannot be read: "+reasonHSLink; got != want {
		t.Errorf("refusalErr:\n got %q\nwant %q", got, want)
	}
	os.Rename(in(".scarcheck"), in("shared"))
	symlink(t, "shared", in(".scarcheck"))
	_, err = d.readIn(".scarcheck/config.toml", 256<<10, noLinks)
	wantLinkNamed(t, "a read under a linked .scarcheck", err, ".scarcheck", reasonHSLink)
	symlink(t, "docs", in("ldocs"))
	_, err = d.readIn("ldocs/a.md", 1<<20, noLinks)
	wantLinkNamed(t, "noLinks, a link at a folder part", err, "ldocs", reasonLink)
	symlink(t, "..", in("up"))
	_, err = d.readIn("up/x/a.md", 1<<20, inRepoLinks)
	wantLinkNamed(t, "inRepoLinks names the file asked for", err, "up/x/a.md", reasonLeaves)

	// The hooks walk names a folder of the hooks path that is a link, on install's walk and on status's.
	os.MkdirAll(in("scripts/hooks"), 0o755)
	symlink(t, "scripts", in("lnk"))
	h := hooksDir{dir: in("lnk/hooks"), parts: []string{"lnk", "hooks"}}
	wantLinkNamed(t, "writeHookIn through lnk", d.writeHookIn(h, "pre-commit", "", []byte("x"), 0o755), "lnk", reasonLink)
	_, err = d.readHookIn(h, "pre-commit", 1<<20, inRepoLinks)
	wantLinkNamed(t, "status through lnk", err, "lnk", reasonLink)
	if fileExists(in("scripts/hooks/pre-commit")) {
		t.Error("a hook was written through lnk")
	}
	// Positive control: by path, each link leads where the walk refused to go.
	if b, _ := os.ReadFile(in(".scarcheck/state/a.md")); string(b) != "docs\n" {
		t.Error("positive control: .scarcheck/state does not lead to docs")
	}
	if b, _ := os.ReadFile(in("ldocs/a.md")); string(b) != "docs\n" {
		t.Error("positive control: ldocs does not lead to docs")
	}
}

// A .. in the hooks folder's parts goes back to a folder the walk still holds, on install's walk
// and on status's: core.hooksPath=a/b/.. is the folder a, and .git/hooks/../hooks is .git/hooks.
func TestRepoFileHooksDotDot(t *testing.T) {
	root, d := layerRepo(t)
	in := func(p string) string { return filepath.Join(root, p) }
	os.MkdirAll(in("a/b"), 0o755)
	for _, c := range []struct {
		parts []string
		want  string
	}{
		{[]string{"a", "b", ".."}, "a/pre-commit"},
		{[]string{".git", "hooks", "..", "hooks"}, ".git/hooks/pre-commit"},
	} {
		h := hooksDir{dir: in(strings.Join(c.parts, "/")), parts: c.parts}
		if err := d.writeHookIn(h, "pre-commit", "", []byte("ours\n"), 0o755); err != nil {
			t.Errorf("writeHookIn in %v: %v", c.parts, err)
		}
		if b, _ := os.ReadFile(in(c.want)); string(b) != "ours\n" {
			t.Errorf("writeHookIn in %v: %s holds %q", c.parts, c.want, b)
		}
		for _, rule := range []linkRule{noLinks, inRepoLinks} {
			if b, err := d.readHookIn(h, "pre-commit", 1<<20, rule); err != nil || string(b) != "ours\n" {
				t.Errorf("readHookIn in %v (%v): %q, %v", c.parts, rule, b, err)
			}
		}
		if err := d.removeHookIn(h, "pre-commit"); err != nil || fileExists(in(c.want)) {
			t.Errorf("removeHookIn in %v: %v", c.parts, err)
		}
	}
	// Going above the base stays refused.
	h := hooksDir{dir: in("a/../.."), parts: []string{"a", "..", ".."}}
	wantRefused(t, "a .. above the top", d.writeHookIn(h, "pre-commit", "", []byte("x"), 0o755), reasonLeaves)
}

// files() gives the top's open error, so its callers' error branches run; the layer comes back too.
func TestRepoFileFilesError(t *testing.T) {
	base, _ := filepath.EvalSymlinks(t.TempDir())
	d, err := (&Repo{Root: base}).files()
	if err == nil || d == nil {
		t.Errorf("files() of a folder that is no repo: %v, %v; want the layer and an error", d, err)
	}
	if _, rerr := d.readIn("x", 1, noLinks); rerr == nil {
		t.Error("a read in a folder that is no repo worked")
	}
	if _, err := (&Repo{Root: layerRoot(t)}).files(); err != nil {
		t.Errorf("positive control: files() of a repo: %v", err)
	}
}

// A home file the OS will not open is refused as a repo file is: "cannot be opened: <errno text>".
func TestRepoFileHomeOpenRefused(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root opens a mode-000 file")
	}
	home := t.TempDir()
	t.Setenv("SCAR_TEST_HOME", home)
	p, _ := homePath(homeConfig, "credentials")
	putFile(t, p, "{}\n")
	os.Chmod(p, 0)
	_, err := readHome(homeConfig, "credentials", 1<<10)
	wantRefused(t, "readHome of a mode-000 file", err, reasonOpen(syscall.EACCES))
	_, err = openHome(homeConfig, "credentials")
	wantRefused(t, "openHome of a mode-000 file", err, reasonOpen(syscall.EACCES))
	if got := refusalErr("SC030", "credentials", err).Message; got != "credentials cannot be read: "+reasonOpen(syscall.EACCES) {
		t.Errorf("refusalErr: %q", got)
	}
	if _, err := readHome(homeConfig, "missing", 1<<10); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("readHome of a missing file: %v, want not exist", err)
	}
}

// Home writes the person did not ask for, the allowance key and a crash report, are not counted in
// what a cancel says was written; a file the person asked for is.
func TestRepoFileHomeWritesCounted(t *testing.T) {
	t.Setenv("SCAR_TEST_HOME", t.TempDir())
	count := func() int { writeMu.Lock(); defer writeMu.Unlock(); return wrote }
	n := count()
	if len(allowKey()) != 32 {
		t.Fatal("no allow key")
	}
	if c := count(); c != n {
		t.Errorf("making the allowance key counted %d files", c-n)
	}
	crash("test", "x", nil)
	if p, _ := homePath(homeCache, ""); func() bool { e, _ := os.ReadDir(p); return len(e) == 0 }() {
		t.Error("positive control: no crash report was written")
	}
	if c := count(); c != n {
		t.Errorf("a crash report counted %d files", c-n)
	}
	if err := writeHome(homeConfig, "asked.json", []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c := count(); c != n+1 {
		t.Errorf("writing a config file counted %d files, want 1", c-n)
	}
}

// Check 7 of docs/specs/hands-off-p1e-budgets.md, its listing part: listIn, readNames, lessonCount
// and listHome read a folder of maxNames entries whole, and refuse one with more after reading at
// most one chunk of names past maxNames.
func TestListCapNames(t *testing.T) {
	root, d := layerRepo(t)
	dir := filepath.Join(root, ".scarcheck", "lessons")
	putFile(t, filepath.Join(dir, "L-1.md"), "")
	manyNames(t, dir, 1, maxNames)
	t.Setenv("SCAR_TEST_HOME", t.TempDir())
	sessions, _ := homePath(homeConfig, "sessions")
	if err := os.MkdirAll(filepath.Dir(sessions), 0o755); err != nil {
		t.Fatal(err)
	}
	symlink(t, dir, sessions) // listHome follows it, so it lists the same folder
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	read := 0
	repoNamesSeam = func(n int) { read += n }
	t.Cleanup(func() { repoNamesSeam = nil })
	lists := []struct {
		name  string
		whole int  // what it gives for maxNames entries
		raw   bool // its error is errManyNames itself, which its callers turn into the reason
		list  func() (int, error)
	}{
		{"listIn", maxNames, false, func() (int, error) { e, err := d.listIn(".scarcheck/lessons", noLinks); return len(e), err }},
		{"readNames", maxNames, true, func() (int, error) { n, err := readNames(fd); return len(n), err }},
		{"lessonCount", 1, false, func() (int, error) { return lessonCount(pathHome{home: root}) }},
		{"listHome", maxNames, false, func() (int, error) { e, err := listHome(homeConfig, "sessions"); return len(e), err }},
	}
	// Positive control: maxNames entries are read and listed whole.
	for _, l := range lists {
		read = 0
		if n, err := l.list(); err != nil || n != l.whole || read != maxNames {
			t.Errorf("%s of %d entries: gave %d, want %d; read %d names; %v", l.name, maxNames, n, l.whole, read, err)
		}
	}
	for _, total := range []int{maxNames + 1, maxNames + 4*nameChunk} {
		manyNames(t, dir, maxNames, total)
		for _, l := range lists {
			read = 0
			what := l.name + " of " + strconv.Itoa(total) + " entries"
			_, err := l.list()
			if l.raw && !errors.Is(err, errManyNames) {
				t.Errorf("%s: %v, want %v", what, err, errManyNames)
			} else if !l.raw {
				wantRefused(t, what, err, reasonManyNames)
			}
			if read > maxNames+nameChunk {
				t.Errorf("%s read %d names, want at most %d", what, read, maxNames+nameChunk)
			}
		}
	}
}

// Check 7: scar check stops with SC020 when .scarcheck/lessons holds more than maxNames entries.
func TestListCapCheck(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	dir := filepath.Join(tr.root, ".scarcheck", "lessons")
	there, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	manyNames(t, dir, 0, maxNames-len(there))
	// Positive control: at maxNames entries scar check reads the folder.
	if code, so, se := hsRun(tr.root, "check"); code != 0 || strings.Contains(so+se, reasonManyNames) {
		t.Errorf("scar check with %d entries in .scarcheck/lessons: exit %d, want 0:\n%s%s", maxNames, code, so, se)
	}
	manyNames(t, dir, maxNames-len(there), maxNames+1-len(there))
	want := ".scarcheck/lessons cannot be read: " + reasonManyNames
	if code, so, se := hsRun(tr.root, "check"); code != 1 || !strings.Contains(se, "SC020") || !strings.Contains(se, want) {
		t.Errorf("scar check with %d entries in .scarcheck/lessons: exit %d, want 1 with SC020 %q:\n%s%s", maxNames+1, code, want, so, se)
	}
}

// Check 7: the workspace scan skips a folder of more than maxNames entries as it skips one it
// cannot read, so a repo in it is not found; at maxNames it looks in.
func TestListCapScan(t *testing.T) {
	f := newFixture(t)
	ws := filepath.Join(wsTemp(t), "ws")
	f.repo(filepath.Join(ws, "a"), setUp(nil))
	big := filepath.Join(ws, "big")
	f.repo(filepath.Join(big, "r"), setUp(nil))
	manyNames(t, big, 1, maxNames) // and r
	scan := func() string {
		found, stopped, err := scanRepos(ws, false)
		var got []string
		for _, s := range found {
			got = append(got, strings.TrimPrefix(s.tree, ws+"/"))
		}
		if stopped || err != nil {
			t.Errorf("the scan stopped %v, %v", stopped, err)
		}
		return strings.Join(got, " ")
	}
	if got := scan(); got != "a big/r" {
		t.Errorf("the scan with %d entries in big found %q, want a big/r", maxNames, got)
	}
	manyNames(t, big, maxNames, maxNames+1)
	if got := scan(); got != "a" {
		t.Errorf("the scan with %d entries in big found %q, want a", maxNames+1, got)
	}
}
