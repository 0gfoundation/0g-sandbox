package appauth

import "slices"

// Regions are the places a provider can name. The name is the provider's own claim.
var Regions = []string{
	"us-east", "us-central", "us-west", "canada", "south-america",
	"eu-west", "eu-central", "eu-north", "middle-east", "africa",
	"india", "asia-east", "asia-southeast", "australia",
}

func KnownRegion(name string) bool { return slices.Contains(Regions, name) }
