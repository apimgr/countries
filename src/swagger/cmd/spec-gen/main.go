// Command spec-gen writes the generated OpenAPI JSON snapshot.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/apimgr/countries/src/swagger"
)

func main() {
	output := flag.String("output", "openapi.json", "output path for the OpenAPI JSON document")
	flag.Parse()

	specification, err := swagger.SupersetSpec("generated")
	if err != nil {
		fail("generate OpenAPI specification", err)
	}
	encoded, err := json.MarshalIndent(specification, "", "  ")
	if err != nil {
		fail("encode OpenAPI specification", err)
	}
	encoded = append(encoded, '\n')
	if err := os.MkdirAll(filepath.Dir(*output), 0o755); err != nil {
		fail("create output directory", err)
	}
	if err := os.WriteFile(*output, encoded, 0o644); err != nil {
		fail("write OpenAPI specification", err)
	}
}

func fail(action string, err error) {
	fmt.Fprintf(os.Stderr, "%s: %v\n", action, err)
	os.Exit(1)
}
