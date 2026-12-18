// Package pgarchimigrator holds what describes the product as a whole.
package pgarchimigrator

import (
	_ "embed"
	"encoding/json"
)

// Manifest is archi-product.json: who this product is and what it can do.
// Its productVersion is the only version number written by hand. It holds
// no secrets; the server shows it without sign-in.
//
//go:embed archi-product.json
var Manifest []byte

// ProductVersion returns the version in the manifest, without a leading "v".
func ProductVersion() string {
	var m struct {
		Metadata struct{ ProductVersion string }
	}
	if err := json.Unmarshal(Manifest, &m); err != nil {
		panic("archi-product.json is not valid: " + err.Error()) // built in, so never at run time
	}
	return m.Metadata.ProductVersion
}
