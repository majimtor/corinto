package contract_test

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/majimtor/corinto/contract"
)

// The document has to load from the files the binary embeds, with nothing
// read from anywhere else, and be valid OpenAPI 3.1.
func TestTheDocumentIsValidOpenAPI31(t *testing.T) {
	document, err := contract.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(document.OpenAPI, "3.1.") {
		t.Errorf("openapi = %q, want a 3.1 version", document.OpenAPI)
	}
}

// The schema of a webhook event is a file of its own, which a reader may
// take without the document: it says which JSON Schema it is written in,
// it is valid in it, and it is named after the type and the version of its
// event. Every one the binary embeds is checked, and the one a source
// reports with is among them.
func TestTheSchemaOfEachEventIsValidJSONSchemaOnItsOwn(t *testing.T) {
	const dialect = "https://json-schema.org/draft/2020-12/schema"
	files, err := fs.Glob(contract.Files, "schemas/webhooks/*")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, file := range files {
		found = found || file == contract.ConversionReported
		written, err := contract.Schema(file)
		if err != nil {
			t.Fatal(err)
		}
		var said struct {
			Schema string `json:"$schema"`
			Title  string `json:"title"`
			Const  struct {
				Type struct {
					Const string `json:"const"`
				} `json:"type"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(written, &said); err != nil {
			t.Fatalf("%s is not JSON: %v", file, err)
		}
		if said.Schema != dialect {
			t.Errorf("%s says it is written in %q, want %s", file, said.Schema, dialect)
		}
		event := strings.TrimSuffix(strings.TrimPrefix(file, "schemas/webhooks/"), ".json")
		if said.Title != event || said.Const.Type.Const != event {
			t.Errorf("%s is titled %q and takes the type %q, want both to be %q", file, said.Title, said.Const.Type.Const, event)
		}
		document, err := jsonschema.UnmarshalJSON(bytes.NewReader(written))
		if err != nil {
			t.Fatal(err)
		}
		compiler := jsonschema.NewCompiler()
		if err := compiler.AddResource(file, document); err != nil {
			t.Fatal(err)
		}
		if _, err := compiler.Compile(file); err != nil {
			t.Errorf("%s is not a valid schema: %v", file, err)
		}
	}
	if !found {
		t.Errorf("the binary embeds %v, and %s is not among them", files, contract.ConversionReported)
	}
	if _, err := contract.Schema("schemas/webhooks/nothing.v1.json"); err == nil {
		t.Error("a schema that does not exist was read")
	}
}
