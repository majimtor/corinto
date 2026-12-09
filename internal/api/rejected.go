package api

import (
	"errors"
	"regexp"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// The library that reads the contract checks a value with one of two
// validators, by what its schema is written with: its own, when the schema
// refers to another schema of the contract and uses no keyword of JSON
// Schema 2020-12 that its own does not know, and one of JSON Schema 2020-12
// otherwise. They do not tell a fault the same way. The first tells each
// fault apart, and a property an object lacks or should not have with its
// place. The second tells several faults as one that holds them, and those
// properties in the fault of their object. What is read here makes the two
// come out the same: one entry per value, with its place and its reason.

// keywords says why a value is rejected when it fails a keyword of its
// schema in the contract. A keyword that is not here is "invalid". A
// property the schema does not have fails `properties` with the first
// validator and `additionalProperties` with the second.
var keywords = map[string]Reason{
	"required":             ReasonRequired,
	"properties":           ReasonUnknown,
	"additionalProperties": ReasonUnknown,
	"minLength":            ReasonTooShort,
	"minItems":             ReasonTooShort,
	"maxLength":            ReasonTooLong,
	"maxItems":             ReasonTooMany,
	"uniqueItems":          ReasonDuplicate,
}

// unsupported is how the first validator names a property the schema does
// not have. The name is nowhere else in its error. If the wording changes
// the entry still says "unknown", of the object instead of the property,
// and a test notices.
var unsupported = regexp.MustCompile(`^property "(.*)" is unsupported$`)

// rejections turns what the validation of the contract found in a request
// into the entries of the error. Only the place and the keyword of each
// fault are read: the messages of the library repeat the value that was
// sent, and nothing the client sent goes back out or into a log.
func rejections(err error) []rejection {
	var found []rejection
	for _, fault := range flatten(err) {
		var request *openapi3filter.RequestError
		if !errors.As(fault, &request) {
			continue
		}
		switch {
		case request.Parameter != nil && request.Parameter.In == openapi3.ParameterInQuery:
			for _, reason := range reasonsOf(request.Err) {
				found = append(found, rejection{In: inQuery, Field: request.Parameter.Name, Code: reason.code})
			}
		case request.RequestBody != nil:
			for _, reason := range reasonsOf(request.Err) {
				found = append(found, rejection{In: inBody, Field: reason.pointer, Code: reason.code})
			}
		}
	}
	if len(found) == 0 {
		// Something the contract refuses and this cannot place: the whole
		// request is what is wrong.
		return []rejection{{In: inBody, Field: "", Code: ReasonInvalid}}
	}
	return found
}

// reason is why a value failed, and where it is inside what was validated.
type reason struct {
	pointer string
	code    Reason
}

// reasonsOf reads the faults of one parameter or of the body.
func reasonsOf(err error) []reason {
	var found []reason
	for _, fault := range flatten(err) {
		var schema *openapi3.SchemaError
		switch {
		case errors.Is(fault, openapi3filter.ErrInvalidRequired):
			found = append(found, reason{code: ReasonRequired})
		case errors.As(fault, &schema):
			found = append(found, schemaReasons(schema)...)
		default:
			// It could not be read as what the contract says it is.
			found = append(found, reason{code: ReasonInvalid})
		}
	}
	return found
}

// schemaReasons reads a fault of a schema: one reason, or one per property
// when the fault is of an object and about its properties, or the reasons
// of the faults it holds.
func schemaReasons(fault *openapi3.SchemaError) []reason {
	if held := heldIn(fault); len(held) > 0 {
		var found []reason
		for _, inner := range held {
			found = append(found, schemaReasons(inner)...)
		}
		return found
	}
	place := pointer(fault.JSONPointer())
	code, known := keywords[fault.SchemaField]
	if !known {
		code = ReasonInvalid
	}
	properties := propertiesOf(fault)
	if len(properties) == 0 {
		return []reason{{pointer: place, code: code}}
	}
	found := make([]reason, len(properties))
	for i, property := range properties {
		found[i] = reason{pointer: place + pointer([]string{property}), code: code}
	}
	return found
}

// heldIn returns the faults that a fault of the second validator holds
// when it says nothing of its own: it is of a schema as a whole, which has
// no keyword, or of a reference to one. A fault of any other keyword that
// holds faults, such as `allOf` or `anyOf`, is one fault of its value, as
// the first validator tells it.
func heldIn(fault *openapi3.SchemaError) []*openapi3.SchemaError {
	if fault.SchemaField != "" && fault.SchemaField != "$ref" {
		return nil
	}
	//nolint:errorlint // only the list the second validator wraps is opened: the first wraps lists of other types
	list, isList := errors.Unwrap(fault.Origin).(openapi3.MultiError)
	if !isList {
		return nil
	}
	held := make([]*openapi3.SchemaError, 0, len(list))
	for _, inner := range list {
		var schema *openapi3.SchemaError
		if errors.As(inner, &schema) {
			held = append(held, schema)
		}
	}
	return held
}

// propertiesOf returns the properties a fault is about when it is told of
// their object: the one the schema does not have, with the first
// validator, and with the second the ones the object lacks or the ones the
// schema does not have. The second gives them as a list; its message
// quotes them, and no message is read where a list is given.
func propertiesOf(fault *openapi3.SchemaError) []string {
	var told *jsonschema.ValidationError
	switch fault.SchemaField {
	case "properties":
		if property := unsupported.FindStringSubmatch(fault.Reason); property != nil {
			return property[1:]
		}
	case "required":
		if errors.As(fault, &told) {
			if lacks, isRequired := told.ErrorKind.(*kind.Required); isRequired {
				return lacks.Missing
			}
		}
	case "additionalProperties":
		if errors.As(fault, &told) {
			if has, isAdditional := told.ErrorKind.(*kind.AdditionalProperties); isAdditional {
				return has.Properties
			}
		}
	}
	return nil
}

// pointer writes a path as a JSON Pointer (RFC 6901).
func pointer(path []string) string {
	var written strings.Builder
	for _, part := range path {
		written.WriteByte('/')
		written.WriteString(strings.NewReplacer("~", "~0", "/", "~1").Replace(part))
	}
	return written.String()
}

// flatten returns the faults inside an error of the library, which nests
// lists of them.
func flatten(err error) []error {
	//nolint:errorlint // only a list itself is opened: an error that wraps a list keeps its place
	list, isList := err.(openapi3.MultiError)
	if !isList {
		if err == nil {
			return nil
		}
		return []error{err}
	}
	var faults []error
	for _, inner := range list {
		faults = append(faults, flatten(inner)...)
	}
	return faults
}
