package version

import (
	"strings"

	"github.com/pgarchihub/pgarchimigrator"
)

// Product is the product's id in every document it writes.
const Product = "pgarchimigrator"

// Info is the answer to "which version is this?" for programs.
type Info struct {
	Product string `json:"product"`
	Version string `json:"version"`
	// Build is "dev" unless a release built the program.
	Build string `json:"build"`
}

// Current describes the running program.
func Current() Info { return Info{Product: Product, Version: Number(), Build: Version} }

// Number returns the version without a leading "v". A program built
// outside a release has the version of its source.
func Number() string {
	if Version == "dev" {
		return pgarchimigrator.ProductVersion()
	}
	return strings.TrimPrefix(Version, "v")
}
