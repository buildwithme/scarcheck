package main

// The fill's links and the probe for repo-shaped folders, after every file and folder exists.

import (
	"errors"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
)

// repoMarkers beside a HEAD file make a folder a repo to some git; config and hooks too, since a command can add objects/ and refs/ beside them later.
var repoMarkers = []string{"objects", "refs", "commondir", "config", "hooks"}

// fillLinks makes the commit's links last, so no write of the fill goes through a link, then runs the probe and removes the links that fail once all exist.
func fillLinks(f *fill, entries []fillEntry) error {
	type link struct{ path, target string }
	var made []link
	for _, e := range entries {
		if e.mode != "120000" {
			continue
		}
		b, err := f.blob(e.path)
		if err != nil {
			return err
		}
		ok, err := linkStaysIn(f, e.path, string(b))
		if err != nil {
			return err
		}
		if !ok {
			f.skips.links = append(f.skips.links, e.path)
			continue
		}
		if err := fillStep(f); err != nil {
			return err
		}
		if err := f.wt.Symlink(string(b), e.path); err != nil {
			return writeErr(err, e.path)
		}
		made = append(made, link{e.path, string(b)})
	}
	// the probe first, so no link is judged through a HEAD it then removes
	if err := probeRepos(f); err != nil {
		return err
	}
	// every verdict before any removal, so removing one link never changes another's
	var bad []string
	for _, l := range made {
		fi, err := probeEntry(f, l.path)
		if err != nil {
			return err
		}
		if fi == nil {
			continue // the probe removed it; asked of the disk, since the probe lists a removed head as HEAD
		}
		// walked again now that every link exists, whatever order their names made them in
		ok, err := linkStaysIn(f, l.path, l.target)
		if err != nil {
			return err
		}
		if !ok {
			bad = append(bad, l.path)
			continue
		}
		if err := fillStep(f); err != nil {
			return err
		}
		_, err = f.wt.Stat(l.path)
		// a missing target with a .. part could lead out once the command makes the folder it climbs from
		if err != nil && (!errors.Is(err, fs.ErrNotExist) || slices.Contains(strings.Split(l.target, "/"), "..")) {
			bad = append(bad, l.path)
		}
	}
	for _, p := range bad {
		if err := removeFromFill(f, p); err != nil {
			return err
		}
		f.skips.links = append(f.skips.links, p)
	}
	return nil
}

// linkStaysIn walks target by its text from the link's folder: it must stay inside wt, each part before the last that exists must be a real folder, no part may name .git or .hg, and the last no missing HEAD or commondir, which a write through the link would make.
func linkStaysIn(f *fill, link, target string) (bool, error) {
	if target == "" || target[0] == '/' || strings.IndexByte(target, 0) >= 0 {
		return false, nil
	}
	at := strings.Split(link, "/")
	at = at[:len(at)-1]
	parts := strings.Split(target, "/")
	goneAt := -1 // the depth of a missing part: nothing below it exists to check until a .. climbs above it
	for i, part := range parts {
		if likeGit(part) || foldName(part) == ".hg" {
			return false, nil
		}
		switch part {
		case "", ".":
			continue
		case "..":
			if len(at) == 0 {
				return false, nil
			}
			if at = at[:len(at)-1]; len(at) < goneAt {
				goneAt = -1
			}
			continue
		}
		at = append(at, part)
		if goneAt >= 0 || i == len(parts)-1 {
			continue
		}
		if err := fillStep(f); err != nil {
			return false, err
		}
		fi, err := f.wt.Lstat(strings.Join(at, "/"))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			goneAt = len(at)
		case err != nil || !fi.IsDir():
			return false, nil
		}
	}
	if last := foldName(parts[len(parts)-1]); last != "head" && last != "commondir" {
		return true, nil
	}
	if goneAt >= 0 {
		return false, nil
	}
	if err := fillStep(f); err != nil {
		return false, err
	}
	_, err := f.wt.Lstat(strings.Join(at, "/"))
	return err == nil, nil
}

// probeRepos asks the disk itself, through the root, for repo markers in wt and every folder the fill made.
func probeRepos(f *fill) error {
	for _, dir := range append([]string{""}, slices.Sorted(maps.Keys(f.made))...) {
		dotGit := path.Join(dir, ".git")
		fi, err := probeEntry(f, dotGit)
		if err != nil {
			return err
		}
		if fi != nil {
			return fillRefused("it holds a file named like .git: " + visible(dotGit))
		}
		head := path.Join(dir, "HEAD")
		if fi, err = probeEntry(f, head); err != nil {
			return err
		}
		// a folder named HEAD is no repo marker to git
		if fi == nil || !fi.Mode().IsRegular() && fi.Mode()&fs.ModeSymlink == 0 {
			continue
		}
		for _, m := range repoMarkers {
			mi, err := probeEntry(f, path.Join(dir, m))
			if err != nil {
				return err
			}
			if mi != nil {
				if err := removeFromFill(f, head); err != nil {
					return err
				}
				f.skips.heads = append(f.skips.heads, head)
				break
			}
		}
	}
	return nil
}

// probeEntry is what the disk holds at p, or nil: the disk's own letter-case and Unicode rules decide what p names.
func probeEntry(f *fill, p string) (fs.FileInfo, error) {
	if err := fillStep(f); err != nil {
		return nil, err
	}
	fi, err := f.wt.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fillMachine("checking "+visible(p)+" failed: "+errnoText(err), "Set TMPDIR to a folder you can write to")
	}
	return fi, nil
}

// removeFromFill removes a refused link or HEAD; failing to is an error, or the command would meet what was refused.
func removeFromFill(f *fill, p string) error {
	if err := fillStep(f); err != nil {
		return err
	}
	if err := f.wt.Remove(p); err != nil {
		return fillMachine("removing "+visible(p)+" failed: "+errnoText(err), "Set TMPDIR to a folder you can write to")
	}
	return nil
}
