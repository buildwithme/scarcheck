package main

// Replays without a checkout (docs/specs/hands-off-p1c-no-checkout.md): no code the repo chose runs, and the command's git finds no repo.

import (
	"errors"
	"os"
	"os/signal"
	"syscall"
	"time"
)

type fillEntry struct {
	mode string // 100644, 100755, 120000, 160000 (and whatever ls-tree prints; listTree refuses others)
	typ  string // blob, commit, tree
	obj  string // object id
	size int64  // -1 for a submodule ("-")
	path string // slash path from the commit's root
}

type fillSkips struct {
	big   []string // files over 50 MB
	links []string // links refused, link blobs over 1023 bytes included
	heads []string // HEAD files of repo-shaped folders, removed by the probe
	hg    []string // entries under a .hg folder
}

type fill struct {
	repo  string          // the repo the commit comes from
	rev   string          // the commit
	tmp   string          // <tmp>; makeTemp sets the made path, checkTemp replaces it with the kernel's real path
	dir   string          // <tmp>/wt: the files, and where the command runs
	lock  *os.File        // <tmp>/lock, held with flock until done; passed to the command through ExtraFiles
	until time.Time       // the fill's 60 s deadline; checkTemp sets it
	wt    *os.Root        // open on dir while the fill writes; writeFill opens it, fillTree closes it
	made  map[string]bool // folder paths (slash, relative to wt; wt itself not included) the fill made
	tree  *objTree        // the batch reader for this fill's blobs, ending at until
	skips fillSkips
	done  func() // removes tmp; safe to call more than once and from any goroutine; makeTemp sets it
}

// fillBlobSeam is a test seam: called before each blob read.
var fillBlobSeam func(path string)

// fillTree checks every entry before it makes anything; once the temp folder exists, every error or panic removes it.
func fillTree(repo, rev string) (_ *fill, err error) {
	f := &fill{repo: repo, rev: rev, made: map[string]bool{}}
	sigs := watchSignals()
	defer func() {
		if err != nil {
			stopIfSignalled(f, err, sigs) // after a cancel, main must not print a failed call and exit before the handler's 130
		}
		signal.Stop(sigs)
	}()
	sweepFills()
	entries, err := listTree(repo, rev)
	if err != nil {
		return nil, err
	}
	if entries, err = checkNames(entries, &f.skips); err != nil {
		return nil, err
	}
	if entries, err = checkLimits(entries, &f.skips); err != nil {
		return nil, err
	}
	if err := makeTemp(f); err != nil {
		return nil, err
	}
	filled := false
	defer func() {
		if !filled {
			f.done() // main recovers a panic, so a deferred done is what removes tmp then
		}
	}()
	if err := f.write(entries); err != nil {
		return nil, err
	}
	filled = true
	return f, nil
}

// write runs the steps that need the temp folder; the root on wt and the batch reader end with it.
func (f *fill) write(entries []fillEntry) error {
	if err := checkTemp(f, entries); err != nil {
		return err
	}
	blobs := map[string]string{}
	for _, e := range entries {
		if e.mode != "160000" {
			blobs[e.path] = e.obj
		}
	}
	f.tree = &objTree{root: f.repo, blobs: blobs, until: f.until}
	defer f.tree.Close()
	defer func() {
		if f.wt != nil {
			f.wt.Close()
			f.wt = nil
		}
	}()
	setWriting(true)
	defer setWriting(false)
	// a cancel or the deadline that came before the first write stops the fill here
	if err := fillStep(f); err != nil {
		return err
	}
	if err := writeFill(f, entries); err != nil {
		return err
	}
	if err := fillLinks(f, entries); err != nil {
		return err
	}
	return probeRepos(f)
}

// blob reads one entry's bytes through the fill's batch reader.
func (f *fill) blob(path string) ([]byte, error) {
	if fillBlobSeam != nil {
		fillBlobSeam(path)
	}
	b, err := f.tree.Read(path)
	if err == nil {
		return b, nil
	}
	stopIfCancelled(f) // a read the cancel cut short fails; only the handler may end hs then
	switch {
	case errors.Is(err, errObjectMissing):
		return nil, fillMissing(visible(path))
	case !f.until.IsZero() && !time.Now().Before(f.until):
		return nil, fillTimeErr() // the reader ends at until with the runner's HS002, which blames the repo
	}
	return nil, err
}

// fillRefused is HS002: the commit holds what a replay must not write. reason's paths are escaped.
func fillRefused(reason string) *HSError {
	return &HSError{Code: "HS002", Exit: 3, Message: "Hindsight does not replay this commit: " + reason,
		Why: "A replay writes the commit's files into a temp folder, and refuses what could act as a\ngit repo there or reach outside that folder.",
		Fix: []string{"Use a grep or file-absent check for this lesson: they read the commit without writing its files"}}
}

// fillMissing is HS012: a file of the commit is not in this clone. Never git fetch, which would contact the repo's own remote.
func fillMissing(path string) *HSError {
	return &HSError{Code: "HS012", Exit: 2, Message: "A file of this commit is not in this clone: " + path,
		Why: "A replay reads every file of the commit from this clone, and this one is missing\n(a partial or damaged clone).",
		Fix: []string{"Re-clone the repo from a source you trust"}}
}

// fillMachine is HS015: this machine cannot hold the fill (space, inodes, temp path, time, a write error).
func fillMachine(reason, fix string) *HSError {
	return &HSError{Code: "HS015", Exit: 1, Message: "The replay could not fill its files: " + reason,
		Why: "A replay writes the commit's files into a temp folder on this machine.",
		Fix: []string{fix}}
}

// fillTimeErr is HS015 for the fill's 60 s deadline, which fillStep and blob both meet.
func fillTimeErr() *HSError {
	return fillMachine("filling the files took longer than 60 s", "Use a smaller commit, or set TMPDIR to a folder on a faster disk")
}

// errnoText is the OS error number's text only: a PathError or LinkError's text holds raw paths and link targets.
func errnoText(err error) string {
	var n syscall.Errno
	if errors.As(err, &n) {
		return n.Error()
	}
	return "an error"
}
