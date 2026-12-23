package appauth

import (
	"regexp"
	"slices"
	"testing"
)

func TestRegionsAreDistinctLowercaseNames(t *testing.T) {
	name := regexp.MustCompile(`^[a-z]+(-[a-z]+)*$`)
	for i, r := range Regions {
		if !name.MatchString(r) || slices.Index(Regions, r) != i || !KnownRegion(r) {
			t.Fatalf("region %q", r)
		}
	}
	for _, r := range []string{"", "US-EAST", "us_east", "mars"} {
		if KnownRegion(r) {
			t.Fatalf("%q is no region", r)
		}
	}
}
