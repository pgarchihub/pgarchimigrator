package pgarchimigrator

import (
	"encoding/json"
	"os"
	"regexp"
	"testing"
)

func TestProductVersion_IsTheOneOfTheFrontend(t *testing.T) {
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(ProductVersion()) {
		t.Fatalf("%q is not a version", ProductVersion())
	}
	data, err := os.ReadFile("web/package.json")
	if err != nil {
		t.Fatal(err)
	}
	var web struct{ Version string }
	if err := json.Unmarshal(data, &web); err != nil {
		t.Fatal(err)
	}
	if web.Version != ProductVersion() {
		t.Errorf("web/package.json says %s, archi-product.json %s", web.Version, ProductVersion())
	}
}
