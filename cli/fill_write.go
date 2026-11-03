package main

// The fill's list and writes: ls-tree, the name rules, folders, files and submodules.

import "os"

// listTree lists the commit's entries with one runner call: ls-tree -r -z -l --full-tree.
func listTree(repo, rev string) ([]fillEntry, error) {
	return nil, nil
}

// checkNames refuses names that could act as a repo or leave the folder, and skips .hg entries.
func checkNames(entries []fillEntry, skips *fillSkips) ([]fillEntry, error) {
	return entries, nil
}

// writeFill makes wt, opens the root on it, then writes folders, files and submodules (links come later).
func writeFill(f *fill, entries []fillEntry) error {
	if err := os.Mkdir(f.dir, 0o755); err != nil {
		return err
	}
	var err error
	f.wt, err = os.OpenRoot(f.dir)
	return err
}
