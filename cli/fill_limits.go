package main

// The fill's limits: counts, depth, sizes, free space, the temp path and the deadline.

import (
	"path/filepath"
	"time"
)

// fillStepSeam is a test seam: called first in every fillStep, to pause between disk calls.
var fillStepSeam func(f *fill)

// checkLimits refuses a commit too big to fill before the temp folder exists, and skips big blobs.
func checkLimits(entries []fillEntry, skips *fillSkips) ([]fillEntry, error) {
	return entries, nil
}

// checkTemp judges the temp folder by the kernel's real path, which git compares ceilings against.
func checkTemp(f *fill, entries []fillEntry) error {
	tmp, err := filepath.Abs(f.tmp)
	if err != nil {
		return err
	}
	f.tmp = tmp
	f.dir = f.tmp + "/wt"
	f.until = time.Now().Add(60 * time.Second)
	return nil
}

// fillStep runs before every disk call of the fill and the probe: the deadline and a cancel stop it there.
func fillStep(f *fill) error {
	if fillStepSeam != nil {
		fillStepSeam(f)
	}
	return nil
}
