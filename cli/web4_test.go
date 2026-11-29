package main

import (
	"encoding/json"
	"os"
	"testing"
)

// scar init names the repo as docs/testdata/repo-slugs.json says: "" means the folder name.
func TestRepoSlugFixture(t *testing.T) {
	raw, err := os.ReadFile("../docs/testdata/repo-slugs.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Remotes []struct{ Remote, Slug string }
	}
	if err := json.Unmarshal(raw, &f); err != nil || len(f.Remotes) == 0 {
		t.Fatalf("fixture: %v", err)
	}
	for _, c := range f.Remotes {
		if got := hostedSlug(c.Remote); got != c.Slug {
			t.Errorf("hostedSlug(%q) = %q, want %q", c.Remote, got, c.Slug)
		}
	}
}
