package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// The three ways the schema of a value is written in the document of these
// tests, which decide which validator of the library reads it.
const (
	// It refers to schemas of the document: the validator of the library.
	byTheFirst = "/first"
	// It refers to none: the validator of JSON Schema 2020-12.
	byTheSecond = "/second"
	// It refers to them and has a keyword the first does not know: the
	// validator of JSON Schema 2020-12, through the references.
	byTheSecondWithReferences = "/second-with-references"
)

// writtenThreeWays returns a document with one body and one parameter
// under three operations. What they take is the same, and so is what is
// wrong with a value that any of them refuses.
func writtenThreeWays(t *testing.T) *openapi3.T {
	t.Helper()
	const (
		name      = `{type: string, minLength: 2, maxLength: 5}`
		owner     = `{type: object, required: [id], additionalProperties: false, properties: {id: {type: string, minLength: 2}}}`
		label     = `{type: string, minLength: 2, pattern: "^[a-z]+$"}`
		labels    = `{type: array, maxItems: 1, uniqueItems: true, items: ` + label + `}`
		nameRef   = `{$ref: "#/components/schemas/Name"}`
		ownerRef  = `{$ref: "#/components/schemas/Owner"}`
		labelsRef = `{type: array, maxItems: 1, uniqueItems: true, items: {$ref: "#/components/schemas/Label"}}`
	)
	operation := func(name, owner, labels, mark string) string {
		return `
    post:
      parameters:
        - name: label
          in: query
          schema: ` + labels + `
      requestBody:
        content:
          application/json:
            schema:
              type: object
              required: [name, kind]
              additionalProperties: false
              properties:
                name: ` + name + `
                kind: {type: string, enum: [a, b]}
                mark: ` + mark + `
                tags: {type: array, minItems: 1, maxItems: 2, uniqueItems: true, items: {type: string, minLength: 1}}
                amount: {type: integer, minimum: 0}
                both: {allOf: [{type: string, minLength: 2}, {type: string, maxLength: 3}]}
                shape: {allOf: [{type: object, required: [a]}, {type: object, required: [b]}]}
                either: {anyOf: [{type: string, maxLength: 1}, {type: integer}]}
                one: {oneOf: [{type: string, maxLength: 1}, {type: integer}]}
                closed: {anyOf: [{type: object, additionalProperties: false, properties: {a: {type: integer}}}, {type: integer}]}
                owner: ` + owner + `
                nested:
                  type: object
                  required: [inner]
                  additionalProperties: false
                  properties:
                    inner: {type: string, maxLength: 3}
      responses:
        "204": {description: Nothing was wrong with it.}
`
	}
	document, err := openapi3.NewLoader().LoadFromData([]byte(`
openapi: 3.1.0
info: {title: One body written three ways, version: "1"}
paths:
  ` + byTheFirst + `:` + operation(nameRef, ownerRef, labelsRef, `{type: string}`) + `
  ` + byTheSecond + `:` + operation(name, owner, labels, `{type: string}`) + `
  ` + byTheSecondWithReferences + `:` + operation(nameRef, ownerRef, labels, `{const: x}`) + `
components:
  schemas:
    Name: ` + name + `
    Owner: ` + owner + `
    Label: ` + label + `
`))
	if err != nil {
		t.Fatal(err)
	}
	if err := document.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return document
}

// routeOf returns the operation of a path of the document as the server
// hands it to the validation.
func routeOf(document *openapi3.T, path string) *routers.Route {
	item := document.Paths.Find(path)
	return &routers.Route{Spec: document, Path: path, PathItem: item, Method: http.MethodPost, Operation: item.Post}
}

// sending returns the request that sends a body, or a query when what is
// sent begins with a question mark.
func sending(t *testing.T, path, sent string) *http.Request {
	t.Helper()
	if strings.HasPrefix(sent, "?") {
		return httptest.NewRequestWithContext(t.Context(), http.MethodPost, path+sent, nil)
	}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(sent))
	request.Header.Set("Content-Type", "application/json")
	return request
}

// The library reads a schema with one of two validators and tells a fault
// differently with each. The server tells it one way: the same value under
// the three operations is rejected with the same entries, each with its
// place and its reason.
func TestAFaultIsToldTheSameWayWhicheverValidatorReadsItsSchema(t *testing.T) {
	document := writtenThreeWays(t)
	paths := []string{byTheFirst, byTheSecond, byTheSecondWithReferences}

	// What the test stands on: the three are not read by the same
	// validator. Only a fault of the second carries one of JSON Schema.
	for _, c := range []struct {
		path, sent string
		second     bool
	}{
		{byTheFirst, `{"name":"a","kind":"a"}`, false},
		{byTheSecond, `{"name":"a","kind":"a"}`, true},
		{byTheSecondWithReferences, `{"name":"a","kind":"a"}`, true},
		{byTheFirst, `?label=A`, false},
		{byTheSecond, `?label=A`, true},
	} {
		err := openapi3filter.ValidateRequest(t.Context(), &openapi3filter.RequestValidationInput{
			Request: sending(t, c.path, c.sent), Route: routeOf(document, c.path),
			Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc, MultiError: true},
		})
		var ofTheSecond *jsonschema.ValidationError
		if err == nil {
			t.Fatalf("%s %s: nothing is wrong with it", c.path, c.sent)
		}
		if errors.As(err, &ofTheSecond) != c.second {
			t.Fatalf("%s %s: read by the second validator = %t, want %t: the library chooses its validator another way, and this test no longer compares the two",
				c.path, c.sent, !c.second, c.second)
		}
	}

	const rest = `"name":"ab","kind":"a"`
	cases := []struct {
		name string
		sent string
		// want is nil when nothing is wrong with what is sent.
		want []rejection
	}{
		{"nothing wrong", `{` + rest + `,"mark":"x","tags":["x","y"],"amount":0,"both":"ab","shape":{"a":1,"b":2},` +
			`"either":7,"one":"a","closed":{"a":1},"owner":{"id":"ab"},"nested":{"inner":"abc"}}`, nil},
		{"nothing wrong with the query", `?label=ab`, nil},

		// A property the object lacks is told with its place, one by one.
		{"one property missing", `{"kind":"a"}`, []rejection{{inBody, "/name", ReasonRequired}}},
		{"every property missing", `{}`, []rejection{{inBody, "/kind", ReasonRequired}, {inBody, "/name", ReasonRequired}}},
		{"a property missing two levels down", `{` + rest + `,"nested":{}}`, []rejection{{inBody, "/nested/inner", ReasonRequired}}},
		{"a property missing in what is referred to", `{` + rest + `,"owner":{}}`, []rejection{{inBody, "/owner/id", ReasonRequired}}},

		// And so is a property the schema does not have.
		{"a property the schema does not have", `{` + rest + `,"colour":"red"}`, []rejection{{inBody, "/colour", ReasonUnknown}}},
		{"two of them", `{` + rest + `,"colour":"red","size":1}`, []rejection{{inBody, "/colour", ReasonUnknown}, {inBody, "/size", ReasonUnknown}}},
		// Names that a pointer escapes, and names that a message would
		// have to quote and separate: they are read from a list.
		{"names with marks in them", `{` + rest + `,"a/b~c":1,"it's, 'x' and y":2}`,
			[]rejection{{inBody, "/a~1b~0c", ReasonUnknown}, {inBody, "/it's, 'x' and y", ReasonUnknown}}},
		{"one two levels down", `{` + rest + `,"nested":{"inner":"abc","other":1}}`, []rejection{{inBody, "/nested/other", ReasonUnknown}}},
		{"one in what is referred to", `{` + rest + `,"owner":{"id":"ab","x":1}}`, []rejection{{inBody, "/owner/x", ReasonUnknown}}},

		// One keyword of one value.
		{"too short", `{"name":"a","kind":"a"}`, []rejection{{inBody, "/name", ReasonTooShort}}},
		{"too long", `{"name":"abcdef","kind":"a"}`, []rejection{{inBody, "/name", ReasonTooLong}}},
		{"another type", `{"name":7,"kind":"a"}`, []rejection{{inBody, "/name", ReasonInvalid}}},
		{"a null", `{"name":null,"kind":"a"}`, []rejection{{inBody, "/name", ReasonInvalid}}},
		{"outside the enumeration", `{"name":"ab","kind":"c"}`, []rejection{{inBody, "/kind", ReasonInvalid}}},
		{"below the minimum", `{` + rest + `,"amount":-1}`, []rejection{{inBody, "/amount", ReasonInvalid}}},
		{"too few items", `{` + rest + `,"tags":[]}`, []rejection{{inBody, "/tags", ReasonTooShort}}},
		{"too many items", `{` + rest + `,"tags":["x","y","z"]}`, []rejection{{inBody, "/tags", ReasonTooMany}}},
		{"an item twice", `{` + rest + `,"tags":["x","x"]}`, []rejection{{inBody, "/tags", ReasonDuplicate}}},
		{"an item too short", `{` + rest + `,"tags":["x",""]}`, []rejection{{inBody, "/tags/1", ReasonTooShort}}},
		{"not an object", `[]`, []rejection{{inBody, "", ReasonInvalid}}},
		{"not JSON", `{` + rest, []rejection{{inBody, "", ReasonInvalid}}},

		// Several faults at once, of one value and of several.
		{"two keywords of one value", `{` + rest + `,"tags":["x","x","y"]}`,
			[]rejection{{inBody, "/tags", ReasonDuplicate}, {inBody, "/tags", ReasonTooMany}}},
		{"two faults two levels down", `{` + rest + `,"nested":{"inner":"abcd","other":1}}`,
			[]rejection{{inBody, "/nested/inner", ReasonTooLong}, {inBody, "/nested/other", ReasonUnknown}}},
		{"two faults in what is referred to", `{` + rest + `,"owner":{"id":"a","x":1}}`,
			[]rejection{{inBody, "/owner/id", ReasonTooShort}, {inBody, "/owner/x", ReasonUnknown}}},
		{"a property missing and another unknown in what is referred to", `{` + rest + `,"owner":{"x":1}}`,
			[]rejection{{inBody, "/owner/id", ReasonRequired}, {inBody, "/owner/x", ReasonUnknown}}},
		{"everything at once", `{"name":"a","colour":"red","owner":{"x":1},"shape":{},"tags":["",""],"nested":{"other":1}}`,
			[]rejection{
				{inBody, "/colour", ReasonUnknown}, {inBody, "/kind", ReasonRequired}, {inBody, "/name", ReasonTooShort},
				{inBody, "/nested/inner", ReasonRequired}, {inBody, "/nested/other", ReasonUnknown},
				{inBody, "/owner/id", ReasonRequired}, {inBody, "/owner/x", ReasonUnknown}, {inBody, "/shape", ReasonInvalid},
				{inBody, "/tags", ReasonDuplicate}, {inBody, "/tags/0", ReasonTooShort}, {inBody, "/tags/1", ReasonTooShort},
			}},

		// A value that has to match several schemas, or one of several, is
		// one fault of that value: which of them it fails is not told.
		{"one schema of all", `{` + rest + `,"both":"a"}`, []rejection{{inBody, "/both", ReasonInvalid}}},
		{"no schema of all", `{` + rest + `,"both":7}`, []rejection{{inBody, "/both", ReasonInvalid}}},
		{"properties missing in schemas of all", `{` + rest + `,"shape":{}}`, []rejection{{inBody, "/shape", ReasonInvalid}}},
		{"none of any", `{` + rest + `,"either":"abc"}`, []rejection{{inBody, "/either", ReasonInvalid}}},
		{"none of one", `{` + rest + `,"one":"abc"}`, []rejection{{inBody, "/one", ReasonInvalid}}},
		{"a property unknown to a schema of any", `{` + rest + `,"closed":{"x":1}}`, []rejection{{inBody, "/closed", ReasonInvalid}}},

		// A parameter is told by its name, once per reason.
		{"a parameter with one fault", `?label=ab&label=cd`, []rejection{{inQuery, "label", ReasonTooMany}}},
		{"a parameter with two faults of one item", `?label=A`, []rejection{{inQuery, "label", ReasonInvalid}, {inQuery, "label", ReasonTooShort}}},
		{"a parameter with faults of the list and of its items", `?label=a&label=a`,
			[]rejection{{inQuery, "label", ReasonDuplicate}, {inQuery, "label", ReasonTooMany}, {inQuery, "label", ReasonTooShort}}},
	}
	for _, c := range cases {
		for _, path := range paths {
			reached := false
			guarded := validate(routeOf(document, path), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reached = true
				w.WriteHeader(http.StatusNoContent)
			}))
			answered := httptest.NewRecorder()
			guarded.ServeHTTP(answered, sending(t, path, c.sent))
			if c.want == nil {
				if !reached || answered.Code != http.StatusNoContent {
					t.Errorf("%s, %s: %d %s, want it let through", c.name, path, answered.Code, answered.Body)
				}
				continue
			}
			var told problem
			if err := json.Unmarshal(answered.Body.Bytes(), &told); err != nil {
				t.Errorf("%s, %s: the answer is not an error of the contract: %s", c.name, path, answered.Body)
				continue
			}
			if reached || answered.Code != http.StatusBadRequest || told.Code != CodeInvalidRequest || !slices.Equal(told.Errors, c.want) {
				t.Errorf("%s, %s: %d %s %v, want %d %s %v", c.name, path,
					answered.Code, told.Code, told.Errors, http.StatusBadRequest, CodeInvalidRequest, c.want)
			}
		}
	}
}

// A body is one JSON value and nothing after it. The library that
// validates reads the first value of a body and stops there, and so does
// an operation that decodes what it was let through: what followed the
// value would be accepted and ignored. Whichever validator reads the
// schema, the operation gets the whole body it was sent, once.
func TestABodyIsOneValueWithNothingAfterIt(t *testing.T) {
	document := writtenThreeWays(t)
	const value = `{"name":"ab","kind":"a"}`
	whole := []rejection{{inBody, "", ReasonInvalid}}
	cases := []struct {
		name string
		sent string
		// want is nil when nothing is wrong with what is sent.
		want []rejection
	}{
		{"the value", value, nil},
		{"space around the value", " \t\r\n" + value + "\n \t\r", nil},

		{"text after the value", value + ` trailing`, whole},
		{"a second value", value + value, whole},
		{"a second value on another line", value + "\n" + value, whole},
		{"a value of another kind after it", value + ` null`, whole},
		{"a bracket too many", value + `}`, whole},
		{"a byte that is no space after it", value + "\x00", whole},
		// What is wrong with the value is told as before, and first.
		{"a value that is wrong, and text after it", `{"kind":"a"} trailing`, []rejection{{inBody, "/name", ReasonRequired}}},
	}
	for _, c := range cases {
		for _, path := range []string{byTheFirst, byTheSecond, byTheSecondWithReferences} {
			var read []byte
			guarded := validate(routeOf(document, path), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				read, _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusNoContent)
			}))
			answered := httptest.NewRecorder()
			guarded.ServeHTTP(answered, sending(t, path, c.sent))
			if c.want == nil {
				if answered.Code != http.StatusNoContent || string(read) != c.sent {
					t.Errorf("%s, %s: %d %s, and the operation read %q; want it let through whole", c.name, path, answered.Code, answered.Body, read)
				}
				continue
			}
			var told problem
			if err := json.Unmarshal(answered.Body.Bytes(), &told); err != nil {
				t.Errorf("%s, %s: the answer is not an error of the contract: %d %s", c.name, path, answered.Code, answered.Body)
				continue
			}
			if read != nil || answered.Code != http.StatusBadRequest || told.Code != CodeInvalidRequest || !slices.Equal(told.Errors, c.want) {
				t.Errorf("%s, %s: %d %s %v, want %d %s %v", c.name, path,
					answered.Code, told.Code, told.Errors, http.StatusBadRequest, CodeInvalidRequest, c.want)
			}
			if strings.Contains(answered.Body.String(), "trailing") {
				t.Errorf("%s, %s: the answer repeats what was sent: %s", c.name, path, answered.Body)
			}
		}
	}
}
