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

// fillLink is a link the fill made: its path, its target, and the path the target names once walked by its text.
type fillLink struct{ path, target, to string }

// fillLinks makes the commit's links last, so no write of the fill goes through a link, then runs the probe and removes the links that fail once all exist.
func fillLinks(f *fill, entries []fillEntry) error {
	var made []fillLink
	for _, e := range entries {
		if e.mode != "120000" {
			continue
		}
		b, err := f.blob(e.path)
		if err != nil {
			return err
		}
		_, ok, err := walkLink(f, e.path, string(b))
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
		made = append(made, fillLink{path: e.path, target: string(b)})
	}
	// the probe first, so no link is judged through a HEAD it then removes
	if err := probeRepos(f); err != nil {
		return err
	}
	var kept, bad []fillLink
	for _, l := range made {
		fi, err := probeEntry(f, l.path)
		if err != nil {
			return err
		}
		if fi == nil {
			continue // the probe removed it; asked of the disk, since the probe lists a removed head as HEAD
		}
		// walked again now that every link exists, whatever order their names made them in
		to, ok, err := walkLink(f, l.path, l.target)
		if err != nil {
			return err
		}
		l.to = to
		if ok {
			kept = append(kept, l)
		} else {
			bad = append(bad, l)
		}
	}
	// each round judges every kept link before removing any, until a round removes none: a removal can leave a link pointing at nothing (the walk meets only real folders, which no removal touches)
	for {
		var next []fillLink
		for _, l := range kept {
			ok, err := linkReaches(f, l)
			if err != nil {
				return err
			}
			if ok {
				next = append(next, l)
			} else {
				bad = append(bad, l)
			}
		}
		if len(bad) == 0 {
			return nil
		}
		for _, l := range bad {
			if err := removeFromFill(f, l.path); err != nil {
				return err
			}
			f.skips.links = append(f.skips.links, l.path)
		}
		kept, bad = next, nil
	}
}

// walkLink walks target by its text from the link's folder and gives the path it names: it must stay inside wt, no part may name .git or .hg, and each part before the last that exists must be a real folder.
func walkLink(f *fill, link, target string) (string, bool, error) {
	if target == "" || target[0] == '/' || strings.IndexByte(target, 0) >= 0 {
		return "", false, nil
	}
	at := strings.Split(link, "/")
	at = at[:len(at)-1]
	parts := strings.Split(target, "/")
	goneAt := -1 // the depth of a missing part: nothing below it exists to check until a .. climbs above it
	for i, part := range parts {
		if likeGit(part) || likeName(part, ".hg") {
			return "", false, nil
		}
		switch part {
		case "", ".":
			continue
		case "..":
			if len(at) == 0 {
				return "", false, nil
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
			return "", false, err
		}
		fi, err := f.wt.Lstat(strings.Join(at, "/"))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			goneAt = len(at)
		case err != nil || !fi.IsDir():
			return "", false, nil
		}
	}
	return strings.Join(at, "/"), true, nil
}

// linkReaches judges what a made link reaches: a HEAD or repo marker it names must exist, or a write through it would make one, and Root.Stat, which follows links, may fail only for a missing target.
func linkReaches(f *fill, l fillLink) (bool, error) {
	if markerName(path.Base(l.to)) {
		if err := fillStep(f); err != nil {
			return false, err
		}
		if _, err := f.wt.Lstat(l.to); err != nil {
			return false, nil
		}
	}
	if err := fillStep(f); err != nil {
		return false, err
	}
	_, err := f.wt.Stat(l.path)
	// a missing target with a .. part could lead out once the command makes the folder it climbs from
	return err == nil || errors.Is(err, fs.ErrNotExist) && !slices.Contains(strings.Split(l.target, "/"), ".."), nil
}

// markerName is HEAD or a repo marker as a disk could take the name: HFS+ ignorables dropped, letters folded as Unicode does, so objectſ is objects.
func markerName(part string) bool {
	p := foldName(part)
	return strings.EqualFold(p, "HEAD") || slices.ContainsFunc(repoMarkers, func(m string) bool { return strings.EqualFold(p, m) })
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
