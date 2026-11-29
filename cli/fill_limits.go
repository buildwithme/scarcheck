package main

// The fill's limits: counts, depth, sizes, free space, the temp path and the deadline.

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"math/bits"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// The fill's caps; the variables are test seams, so tests stay small.
var (
	fillMaxCount       = 200000   // files, links, submodules and distinct folders
	fillMaxFile  int64 = 50 << 20 // a bigger file is skipped, never read
	fillMaxBytes int64 = 1 << 30  // all files after skips, each entry counted
	fillDeadline       = 60 * time.Second
)

const (
	fillMaxDepth = 64        // parts of one path
	fillMaxLink  = 1023      // bytes of a link blob; a bigger one is skipped, never read
	fillMaxPath  = 1023      // bytes of <tmp>/wt/<path>: macOS PATH_MAX counts the NUL
	fillBlock    = 4096      // what the smallest file takes on disk
	fillSpare    = 512 << 20 // free space a fill leaves the disk
)

// fillStepSeam is a test seam: called first in every fillStep, to pause between disk calls.
var fillStepSeam func(f *fill)

// fillLookSeam is a test seam: called for each entry checkLimits looks at.
var fillLookSeam func(e fillEntry)

// fillSpace is a test seam over freeSpace.
var fillSpace = freeSpace

// fillKernelPath is a test seam over kernelPath.
var fillKernelPath = kernelPath

// fillRepoAt is a test seam over repoAt, so a test can put a repository at /.
var fillRepoAt = repoAt

// checkLimits refuses a commit too big to fill before the temp folder exists, and skips big blobs.
func checkLimits(entries []fillEntry, skips *fillSkips) ([]fillEntry, error) {
	folders := map[string]bool{}
	var count, files, links int
	var total, blocks int64
	var kept []fillEntry
	for _, e := range entries {
		if fillLookSeam != nil {
			fillLookSeam(e)
		}
		if strings.Count(e.path, "/") >= fillMaxDepth {
			return nil, fillRefused("a path in this commit is too deep: " + visible(e.path))
		}
		// deepest folder first: once one is known, so are all above it
		for i := strings.LastIndexByte(e.path, '/'); i > 0 && !folders[e.path[:i]]; i = strings.LastIndexByte(e.path[:i], '/') {
			folders[e.path[:i]] = true
			count++
		}
		count++ // every entry counts, a repeated submodule path too
		if e.mode == "160000" {
			folders[e.path] = true // a submodule is a folder: files under it add no other
		}
		if count > fillMaxCount {
			return nil, fillRefused(fmt.Sprintf("more than %d files and folders", fillMaxCount))
		}
		switch {
		case e.mode == "160000":
		case e.mode == "120000" && e.size > fillMaxLink:
			skips.links = append(skips.links, e.path)
			continue
		case e.mode == "120000":
			links++
		case e.size > fillMaxFile:
			skips.big = append(skips.big, e.path)
			continue
		default:
			files++
			total += e.size
			blocks += (e.size + fillBlock - 1) / fillBlock * fillBlock
			if total > fillMaxBytes {
				return nil, fillRefused("more than 1 GB of files")
			}
		}
		kept = append(kept, e)
	}
	tmp, err := filepath.Abs(os.TempDir())
	if err != nil {
		return nil, fillMachine("the temp folder cannot be found: "+errnoText(err), "Set TMPDIR to an absolute path") // only a relative one needs the working folder
	}
	free, inodes, freeInodes, err := fillSpace(tmp)
	if err != nil {
		return nil, fillMachine("the free space of the temp folder's disk cannot be read: "+errnoText(err), "Set TMPDIR to a folder you can write to")
	}
	need := uint64(blocks) + fillBlock*uint64(len(folders)+links) + fillSpare
	if free < need {
		return nil, fillMachine(fmt.Sprintf("not enough free disk space: %d MB needed, %d MB free", (need+1<<20-1)>>20, free>>20),
			"Free disk space, or set TMPDIR to a folder on a disk with more room")
	}
	if inodes != 0 && freeInodes < uint64(files+len(folders)+links)+1000 {
		return nil, fillMachine("not enough free inodes", "Remove files from that disk, or set TMPDIR to a folder on another disk")
	}
	return kept, nil
}

// checkTemp judges the temp folder by the kernel's real path, which git compares ceilings against.
func checkTemp(f *fill, entries []fillEntry) error {
	d, err := os.OpenFile(f.tmp, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return fillMachine("the temp folder cannot be opened: "+errnoText(err), "Set TMPDIR to a folder you can write to")
	}
	defer d.Close()
	tmp, err := fillKernelPath(d)
	if err != nil || !filepath.IsAbs(tmp) {
		return fillMachine("the temp folder's real path cannot be read: "+errnoText(err), "Set TMPDIR to a folder you can write to")
	}
	// the path must still name the open folder: /proc's link text can be stale, and EvalSymlinks races
	reason := "it names another folder"
	opened, err := d.Stat()
	var named os.FileInfo
	if err == nil {
		named, err = os.Stat(tmp)
	}
	if err != nil {
		reason = errnoText(err)
	}
	if err != nil || !os.SameFile(opened, named) {
		return fillMachine("the temp folder's real path cannot be read: "+reason, "Set TMPDIR to a folder you can write to")
	}
	// a ":" splits GIT_CEILING_DIRECTORIES, and the parent of tmp is part of tmp
	if strings.Contains(tmp, ":") {
		return fillMachine("the temp folder's path holds a \":\": "+visible(tmp), "Set TMPDIR to a folder whose path has no \":\"")
	}
	// go build's own VCS search walks up from the fill past any ceiling and runs the git or hg of the repo it finds
	for d := filepath.Dir(tmp); ; d = filepath.Dir(d) {
		if mark := fillRepoAt(d); mark != "" {
			if d == filepath.Dir(d) { // every TMPDIR is under /, so no TMPDIR helps
				return fillMachine("the root folder is a repository: "+visible(filepath.Join(d, mark)), "Replays cannot run on this machine until that entry is gone")
			}
			return fillMachine("the temp folder is inside a repository: "+visible(filepath.Join(d, mark)), "Set TMPDIR to a folder outside any repository")
		}
		if d == filepath.Dir(d) {
			break
		}
	}
	for _, e := range entries {
		if len(tmp)+len("/wt/")+len(e.path) > fillMaxPath {
			return fillRefused("a path in this commit is too long: " + visible(e.path))
		}
	}
	f.tmp, f.dir = tmp, tmp+"/wt"
	f.until = time.Now().Add(fillDeadline)
	return nil
}

// repoAt names the entry that makes dir a repository, or is "": a .git or .hg entry, or HEAD beside objects and refs (a bare repo); a lookup that fails for another reason than a missing name counts too.
func repoAt(dir string) string {
	has := func(name string) bool {
		_, err := os.Lstat(filepath.Join(dir, name))
		return !errors.Is(err, fs.ErrNotExist)
	}
	for _, mark := range []string{".git", ".hg"} {
		if has(mark) {
			return mark
		}
	}
	if has("HEAD") && has("objects") && has("refs") {
		return "HEAD"
	}
	return ""
}

// fillStep runs before every disk call of the fill and the probe: a cancel and the deadline stop it there.
func fillStep(f *fill) error {
	if fillStepSeam != nil {
		fillStepSeam(f)
	}
	stopIfCancelled(f) // before the deadline, so a fill both cancelled and late never returns past the handler
	if !f.until.IsZero() && !time.Now().Before(f.until) {
		return fillTimeErr()
	}
	return nil
}

// stopIfCancelled never returns once a signal came: the writer stops, done removes tmp, and only the signal handler ends scar.
func stopIfCancelled(f *fill) {
	if !cancelled() {
		return
	}
	writerStopped()
	if f.done != nil {
		f.done()
	}
	select {}
}

// cancelSignals are the signals that cancel scar and also reach git: a terminal sends its Ctrl-C, Ctrl-\ and hangup to scar's whole process group.
var cancelSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT}

// watchSignals relays the cancelSignals that come during a fill, but not one ignored at start, which main's handler leaves alone too.
func watchSignals() chan os.Signal {
	ch := make(chan os.Signal, 1)
	for _, s := range cancelSignals {
		if !signal.Ignored(s) {
			signal.Notify(ch, s)
		}
	}
	return ch
}

// stopIfSignalled is stopIfCancelled for a fill that failed when git died of a cancelling signal, or while one is on its way to the handler: git can die before the handler sets the flag.
func stopIfSignalled(f *fill, err error, sigs chan os.Signal) {
	var ee *exec.ExitError
	if len(sigs) > 0 || errors.As(err, &ee) && diedOfCancel(ee.ProcessState) {
		awaitHandler()
	}
	stopIfCancelled(f)
}

// awaitHandler gives the signal handler up to 1 s to set the cancelled flag.
func awaitHandler() {
	for end := time.Now().Add(time.Second); !cancelled() && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
}

// mulSat is a*b, or the largest uint64 where that overflows, as Bavail*Bsize can on an odd file system.
func mulSat(a, b uint64) uint64 {
	if hi, lo := bits.Mul64(a, b); hi == 0 {
		return lo
	}
	return math.MaxUint64
}
