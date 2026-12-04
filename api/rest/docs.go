package rest

import (
	"bytes"
	"context"
	"encoding"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/netip"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/iqhive/runtime.link/api"
	"github.com/iqhive/runtime.link/api/internal/has"
	http_api "github.com/iqhive/runtime.link/api/internal/http"
	"github.com/iqhive/runtime.link/api/internal/oas"
	"github.com/iqhive/runtime.link/api/internal/rtags"
	"github.com/iqhive/runtime.link/api/xray"
	"github.com/iqhive/runtime.link/pii/email"
	"github.com/iqhive/runtime.link/xyz"
	"github.com/iqhive/runtime.link/xyz/enum"
)

func formatExampleCategory(name string) string {
	name = strings.TrimPrefix(name, "examples_")
	runes := []rune(name)
	var result strings.Builder
	for i, r := range runes {
		if r == '_' {
			result.WriteRune(' ')
			continue
		}
		if r >= 'A' && r <= 'Z' && i > 0 && runes[i-1] != '_' {
			prev := runes[i-1]
			if prev >= 'a' && prev <= 'z' {
				result.WriteRune(' ')
			} else if prev >= 'A' && prev <= 'Z' && i+1 < len(runes) && runes[i+1] >= 'a' && runes[i+1] <= 'z' {
				result.WriteRune(' ')
			}
		}
		result.WriteRune(r)
	}
	return result.String()
}

// handleDocs writes the page of the documentation. ctx is the one the Auth
// returned for the request, as the examples may be listed by who is asking.
func handleDocs(ctx context.Context, w http.ResponseWriter, _ func(error) error, impl any) {
	if documented, ok := impl.(api.WithExamples); ok {
		examples, err := documented.Examples(ctx)
		if err == nil {
			w.Write([]byte("<!DOCTYPE html>"))
			w.Write(docs_head)
			w.Write([]byte("<body>"))
			w.Write([]byte("<nav>"))
			fmt.Fprintf(w, "<h2><a href=''>API Reference</a></h2>")
			w.Write([]byte("<h3>Examples</h3>"))

			w.Write([]byte("<div class=\"examples-list\">"))
			categories := slices.Sorted(func(yield func(string) bool) {
				for k := range examples {
					if !yield(k) {
						return
					}
				}
			})
			for _, category := range categories {
				categoryExamples := examples[category]
				fmt.Fprintf(w, "<details class=\"example-category\">")
				fmt.Fprintf(w, "<summary class=\"category-header\">%s</summary>", html.EscapeString(formatExampleCategory(category)))
				fmt.Fprintf(w, "<div class=\"category-examples\">")
				for _, exampleName := range categoryExamples {
					title := formatExampleCategory(exampleName)
					fmt.Fprintf(w, "<a href=\"./examples/%v\" class=\"example-link\">%s</a>", html.EscapeString(exampleName), html.EscapeString(title))
				}
				fmt.Fprintf(w, "</div></details>")
			}
			w.Write([]byte("</div></nav>"))
		}
	} else {
		w.Write([]byte("<!DOCTYPE html>"))
		w.Write(docs_head)
		w.Write([]byte("<body>"))
	}
	w.Write([]byte("<main id='swagger-ui'>"))
	w.Write(docs_body)
	w.Write([]byte("</main></body></html>"))
}

// Register the HTTP sampler so [api.Documentation.Test] can attach the sampled
// request/response of each downstream call to the recorded trace. This lives
// here (rather than in package api) because the HTTP reconstruction depends on
// the rest link-layer; registering it avoids an import cycle.
func init() {
	api.RegisterSampler(sample)
}

func sample(fn api.Function, args, rets []reflect.Value) (url string, req, resp []byte, err error) {
	var spec specification
	if err := spec.loadOperation(fn); err != nil {
		return "", nil, nil, xray.New(err)
	}
	// Parameter indices produced by the parser are relative to the arguments
	// with any leading context.Context removed (see [api.Function.NumIn]): the
	// real client path strips it in [api.Function.Make] before calling
	// clientWrite. xray-recorded calls, however, retain the full argument list
	// (context at index 0), so drop it here to mirror the client path — without
	// it clientWrite reads the context as the first body parameter, serializing
	// it as {"Context":{"Context":...}}.
	if len(args) > 0 && args[0].IsValid() && args[0].Type() == reflect.TypeOf([0]context.Context{}).Elem() {
		args = args[1:]
	}
	// there will only be one.
	for path, resource := range spec.Resources {
		for method, operation := range resource.Operations {
			var body bytes.Buffer
			path, _, err := operation.clientWrite(make(http.Header), path, args, &body, true)
			if err != nil {
				return "", nil, nil, xray.New(err)
			}
			var resp bytes.Buffer

			enc := json.NewEncoder(&resp)
			enc.SetIndent("", "\t")

			var rules = rtags.ResultRulesOf(string(fn.Tags.Get("rest")))
			if rules != nil {
				var mapping = make(map[string]json.RawMessage)
				for i, result := range rets {
					// The result rules may name fewer values than the call
					// actually returns (e.g. when sampling a downstream call
					// whose arity differs from the tag); only map those named.
					if i >= len(rules) {
						break
					}
					msg, _ := json.MarshalIndent(result.Interface(), "", "\t")
					mapping[rules[i]] = json.RawMessage(msg)
				}
				enc.Encode(mapping)
			} else if len(rets) == 1 {
				enc.Encode(rets[0].Interface())
			}

			return string(method) + " " + path, body.Bytes(), resp.Bytes(), nil
		}
	}
	return
}

// oasDocumentOf returns a [oas.Document] for a [Structure].
// errorDocumenter may be implemented by an [api.Auth] to transform an error
// into the representation actually returned to clients on the wire (for
// example a wrapped error envelope). When present, error responses are
// documented using its result so the generated schema and example reflect what
// the client really receives rather than the bare error type.
//
// DocumentError must be a pure function with no side effects (no logging,
// reporting or I/O): it is called during documentation generation against
// zero-valued error instances, not real request errors.
type errorDocumenter interface {
	DocumentError(err error) error
}

func oasDocumentOf(ctx context.Context, auth api.Auth[*http.Request], req *http.Request, structure api.Structure) (oas.Document, error) {
	var spec oas.Document
	spec.OpenAPI = "3.2.0"
	if structure.Name != "" {
		spec.Information.Title = oas.Readable(structure.Name) + " API"
	}
	if structure.Docs != "" {
		spec.Information.Description = oas.Markdown("This API " + structure.Docs)
	}
	// If the host's auth can document errors as their wire representation, use
	// it so error responses reflect what clients actually receive.
	var doc errorDocumenter
	if d, ok := auth.(errorDocumenter); ok {
		doc = d
	}
	visible := func(fn api.Function) bool {
		if auth == nil {
			return true
		}
		_, err := auth.Authenticate(ctx, req, fn)
		return err == nil
	}
	for _, fn := range structure.Functions {
		if !visible(fn) {
			continue
		}
		if err := addFunctionTo(&spec, fn, "default", doc); err != nil {
			return spec, xray.New(err)
		}
	}
	// In one order every time: the first of two types that would go by one
	// name gets it, and which that is must not change between requests.
	for _, name := range slices.Sorted(maps.Keys(structure.Namespace)) {
		ns := structure.Namespace[name]
		if ns.Tags.Get("swagger") == "-" || ns.Tags.Get("docs") == "-" || ns.Tags.Get("openapi") == "-" {
			continue
		}
		if err := addNamespaceTo(&spec, name, ns, doc, visible); err != nil {
			return spec, xray.New(err)
		}
	}
	return spec, nil
}

// addNamespaceTo adds a namespace to a [oas.Document].
func addNamespaceTo(spec *oas.Document, name string, ns api.Structure, doc errorDocumenter, visible func(api.Function) bool) error {
	for _, fn := range ns.Functions {
		if !visible(fn) {
			continue
		}
		if err := addFunctionTo(spec, fn, name, doc); err != nil {
			return xray.New(err)
		}
	}
	for _, nested := range slices.Sorted(maps.Keys(ns.Namespace)) {
		ns := ns.Namespace[nested]
		if ns.Tags.Get("swagger") == "-" || ns.Tags.Get("docs") == "-" || ns.Tags.Get("openapi") == "-" {
			continue
		}
		if err := addNamespaceTo(spec, name, ns, doc, visible); err != nil {
			return xray.New(err)
		}
	}
	return nil
}

func addFunctionTo(spec *oas.Document, fn api.Function, namespace string, doc errorDocumenter) error {
	path := fn.Tags.Get("rest")
	if path == "" {
		path = fn.Tags.Get("http")
	}
	if path == "" || path == "-" {
		return nil
	}
	if fn.Tags.Get("swagger") == "-" || fn.Tags.Get("docs") == "-" || fn.Tags.Get("openapi") == "-" {
		return nil
	}
	method, path, ok := strings.Cut(path, " ")
	if !ok {
		return fmt.Errorf("invalid tag: %q", path)
	}
	method, mime, ok := strings.Cut(method, "(")
	contentType := oas.ContentType("application/json")
	if ok {
		contentType = oas.ContentType(strings.TrimSuffix(mime, ")"))
	}
	operation, err := operationFor(spec, fn, method, contentType, path, doc)
	if err != nil {
		return xray.New(err)
	}
	operation.Tags = append(operation.Tags, namespace)
	path, _, _ = strings.Cut(path, " ")
	path, _, _ = strings.Cut(path, "?")
	path = rtags.CleanupPattern(expandPathFormats(path))
	var item = spec.Paths[path]
	switch method {
	case "GET":
		item.Get = &operation
	case "PUT":
		item.Put = &operation
	case "POST":
		item.Post = &operation
	case "DELETE":
		item.Delete = &operation
	case "OPTIONS":
		item.Options = &operation
	case "HEAD":
		item.Head = &operation
	case "PATCH":
		item.Patch = &operation
	case "TRACE":
		item.Trace = &operation
	case "QUERY":
		item.Query = &operation
	default:
		// Any method can be served, and one function with a method of its
		// own is no reason to have no documentation for all the others.
		if item.AdditionalOperations == nil {
			item.AdditionalOperations = make(map[string]*oas.Operation)
		}
		item.AdditionalOperations[method] = &operation
	}
	if spec.Paths == nil {
		spec.Paths = make(map[string]oas.PathItem)
	}
	spec.Paths[path] = item
	return nil
}

// operationOf returns a [oas.Operation] for a [Function], whose rest tag declares
// the given method and content type.
func operationFor(spec *oas.Document, fn api.Function, method string, contentType oas.ContentType, path string, doc errorDocumenter) (oas.Operation, error) {
	var operation oas.Operation
	operation.ID = oas.OperationID(fn.Name)
	operation.Summary = oas.Readable(fn.Name)
	operation.Description = oas.Readable(fn.Name + " " + fn.Docs)
	var (
		params = newParser(fn)
		args   []reflect.Type
	)
	for i := range fn.NumIn() {
		arg := fn.In(i)
		args = append(args, arg)
	}
	path, _, _ = strings.Cut(path, " ")
	path, query, ok := strings.Cut(path, "?")
	path = expandPathFormats(path)
	if err := params.parsePath(path, args); err != nil {
		return operation, xray.New(err)
	}
	path = strings.ReplaceAll(path, "=%v", "")
	if ok {
		query = "?" + query
		if err := params.parseQuery(query, args); err != nil {
			return operation, xray.New(err)
		}
	}
	params.omitCarriedBodies(method)
	argumentRules := argumentRulesFor(fn, params)
	resultRules := resultRulesFor(fn)
	var argumentRule int
	if err := params.parseBody(argumentRules); err != nil {
		return operation, xray.New(err)
	}
	var bodyArg int = -1
	var bodyMapping = make(map[oas.PropertyName]*oas.Schema)
	var bodyElements []*oas.Schema
	for i, arg := range params.list {
		if arg.Location < 0 {
			continue
		}
		var param oas.Parameter
		param.Name = oas.Readable(arg.Name)
		switch {
		case arg.Location == parameterInBody:
			param.Schema = schemaFor(spec, arg.Type)
		default:
			param.Schema = parameterSchemaFor(spec, arg.Type, arg.Location&parameterInPath != 0)
		}
		switch arg.Location {
		case parameterInPath:
			param.In = oas.ParameterLocations.Path
			param.Style = oas.ParameterStyles.Simple
			param.Required = true
		case parameterInQuery:
			param.In = oas.ParameterLocations.Query
			param.Style = oas.ParameterStyles.Form
		case parameterInBody:
			if len(argumentRules) > 0 {
				if len(argumentRules) <= argumentRule {
					return operation, fmt.Errorf("not enough argument rules for %q", fn.Name)
				}
				bodyMapping[oas.PropertyName(argumentRules[argumentRule])] = param.Schema
				argumentRule++
			} else {
				bodyArg = i
				bodyElements = append(bodyElements, param.Schema)
			}
			continue
		}
		operation.Parameters = append(operation.Parameters, &param)
	}
	var bodySchema *oas.Schema
	switch {
	case len(bodyElements) > 1:
		contentType = "application/json"
		bodySchema = &oas.Schema{
			Type:        oas.TypeSet{oas.Types.Array},
			PrefixItems: bodyElements,
		}
	case len(bodyMapping) == 0 && bodyArg != -1:
		btype := fn.In(bodyArg)
		switch btype {
		case reflect.TypeFor[fs.File](), reflect.TypeFor[io.Reader](), reflect.TypeFor[io.ReadCloser](), reflect.TypeFor[io.WriterTo](), reflect.TypeFor[io.LimitedReader]():
			mime := fn.Tags.Get("mime")
			if mime == "" {
				mime = "application/octet-stream"
			}
			content_types := map[oas.ContentType]oas.MediaType{}
			for mime := range strings.SplitSeq(mime, ",") {
				content_types[oas.ContentType(mime)] = oas.MediaType{}
			}
			operation.RequestBody = &oas.RequestBody{
				Content: content_types,
			}
		default:
			bodySchema = schemaFor(spec, btype)
		}
	case len(bodyMapping) > 0:
		bodySchema = &oas.Schema{
			Type:       oas.TypeSet{oas.Types.Object},
			Properties: bodyMapping,
		}
	}
	if bodySchema != nil {
		var body oas.RequestBody
		body.Content = make(map[oas.ContentType]oas.MediaType)
		// JSON is always taken, whatever the declared type the Go client
		// sends, and was documented before the declared type was.
		for _, ctype := range []oas.ContentType{"application/json", contentType} {
			body.Content[ctype] = oas.MediaType{
				Schema: bodySchema,
			}
		}
		operation.RequestBody = &body
	}
	var respSchema *oas.Schema
	if fn.NumOut() == 1 && len(resultRules) == 0 {
		respSchema = schemaFor(spec, fn.Type.Out(0))
	} else if fn.NumOut() > 0 || len(resultRules) > 0 {
		results := make(map[oas.PropertyName]*oas.Schema)
		for i := range fn.NumOut() {
			results[oas.PropertyName(resultRules[i])] = schemaFor(spec, fn.Type.Out(i))
		}
		respSchema = &oas.Schema{
			Type:       oas.TypeSet{oas.Types.Object},
			Properties: results,
		}
	}
	if respSchema != nil {
		operation.Responses = make(map[oas.ResponseKey]*oas.Response)
		var response oas.Response
		response.Content = make(map[oas.ContentType]oas.MediaType)
		// Responses are negotiated, with JSON always among the choices, and
		// the declared type too when it is one a result can only be sent as.
		responseTypes := []oas.ContentType{"application/json"}
		if _, encoded := contentTypes[string(contentType)]; !encoded {
			responseTypes = append(responseTypes, contentType)
		}
		for _, ctype := range responseTypes {
			response.Content[ctype] = oas.MediaType{
				Schema: respSchema,
			}
		}
		operation.Responses[oas.ResponseKeys.Default] = &response
	}
	if err := addErrorResponses(spec, fn, &operation, doc); err != nil {
		return operation, xray.New(err)
	}
	return operation, nil
}

// addErrorResponses documents the error values a function may return, grouped
// by HTTP status code. It draws on the error types registered against the
// function's root [api.Structure] via [api.Register] (available as
// fn.Root.Instances[error]) and, where present, the richer per-case
// [api.Scenario] metadata (only emitted by [api.Error]-based types, which
// expose Reflection). A raw error type such as a bare xyz.Switch has no
// scenarios, so its cases are surfaced through its schema (ValuesJSON) under
// its declared status instead.
func addErrorResponses(spec *oas.Document, fn api.Function, operation *oas.Operation, doc errorDocumenter) error {
	errType := reflect.TypeFor[error]()

	// Prefer the error interface the function actually declares as its last
	// return value (e.g. ErrorForLogin), so each endpoint documents only the
	// errors registered against that interface. Endpoints that return the bare
	// [error] interface fall back to the API-wide set registered at the root.
	scopeType := errType
	if raw := fn.Type; raw.NumOut() > 0 {
		if last := raw.Out(raw.NumOut() - 1); last.Implements(errType) {
			scopeType = last
		}
	}
	errorTypes := fn.Root.Instances[scopeType]
	if len(errorTypes) == 0 && scopeType != errType {
		scopeType = errType
		errorTypes = fn.Root.Instances[errType]
	}
	if len(errorTypes) == 0 {
		return nil
	}
	var applicationJSON = oas.ContentType("application/json")

	// statusText collects the human-readable scenario descriptions that share
	// a status code so the response description can list them. Only scenarios
	// scoped to this endpoint's error interface are included.
	statusText := make(map[int][]string)
	for _, scenario := range fn.Root.Scenarios {
		if scenario.Instance != nil && scenario.Instance != scopeType {
			continue
		}
		code, err := strconv.Atoi(scenario.Tags.Get("http"))
		if err != nil || code == 0 {
			continue
		}
		if scenario.Text != "" {
			statusText[code] = append(statusText[code], scenario.Text)
		}
	}

	// Collect the documented errors grouped by HTTP status. Several errors can
	// share a status (e.g. multiple 400s); rather than letting the last one win,
	// each status gets a single response whose schema is the union (oneOf) of the
	// distinct error schemas and whose examples list every error's payload. When
	// a host documents errors via an [errorDocumenter] they typically all
	// transform to the same wire envelope type, so the schemas dedupe to one and
	// only the examples differ — exactly what a reader wants to see.
	type errorResponse struct {
		schemas      []*oas.Schema
		seenSchema   map[reflect.Type]bool
		exampleNames []string
		examples     []json.RawMessage
		retryAfter   bool
	}
	byStatus := make(map[int]*errorResponse)
	var statusOrder []int

	for _, rtype := range errorTypes {
		nitfc := reflect.New(rtype).Interface()

		// By default the bare error type's own schema is documented. When the
		// host provides an [errorDocumenter], transform a zero-valued
		// instance into the wire representation actually returned to clients
		// (e.g. a wrapped envelope) and document that schema and status, using
		// the marshaled result as the example.
		schemaType := rtype
		var wire any
		var example json.RawMessage
		if doc != nil {
			if e, ok := reflect.Zero(rtype).Interface().(error); ok {
				if w := doc.DocumentError(e); w != nil {
					wire = w
					schemaType = reflect.TypeOf(w)
					if raw, err := json.Marshal(w); err == nil {
						example = raw
					}
				}
			}
		}

		// Determine the status code, preferring the wire representation, then
		// the bare error type; defaulting to 500 as the host does for an
		// un-annotated error.
		status := http.StatusInternalServerError
		if statuser, ok := wire.(interface{ StatusHTTP() int }); ok && statuser.StatusHTTP() != 0 {
			status = statuser.StatusHTTP()
		} else if statuser, ok := nitfc.(interface{ StatusHTTP() int }); ok && statuser.StatusHTTP() != 0 {
			status = statuser.StatusHTTP()
		}

		// Use the first enumerated value as the example error payload so the
		// generated docs show a concrete error rather than an empty schema.
		if example == nil {
			if values, ok := nitfc.(interface {
				ValuesJSON() []json.RawMessage
			}); ok {
				if vs := values.ValuesJSON(); len(vs) > 0 {
					example = vs[0]
				}
			}
		}

		er, ok := byStatus[status]
		if !ok {
			er = &errorResponse{seenSchema: make(map[reflect.Type]bool)}
			byStatus[status] = er
			statusOrder = append(statusOrder, status)
		}
		if !er.seenSchema[schemaType] {
			er.seenSchema[schemaType] = true
			er.schemas = append(er.schemas, schemaFor(spec, schemaType))
		}
		if implementsRetryAfter(nitfc) || implementsRetryAfter(wire) {
			er.retryAfter = true
		}
		if example != nil {
			// Name the example by the error's semantic slug when available (its
			// Error string), falling back to the Go type name, so Swagger's
			// example selector lists each error distinctly.
			name := rtype.Name()
			if e, ok := reflect.Zero(rtype).Interface().(error); ok && e.Error() != "" {
				name = e.Error()
			}
			er.exampleNames = append(er.exampleNames, name)
			er.examples = append(er.examples, example)
		}
	}

	if operation.Responses == nil {
		operation.Responses = make(map[oas.ResponseKey]*oas.Response)
	}
	for _, status := range statusOrder {
		er := byStatus[status]
		key := xyz.Raw[oas.ResponseKey](strconv.Itoa(status))
		response, ok := operation.Responses[key]
		if !ok || response == nil {
			response = &oas.Response{
				Content: make(map[oas.ContentType]oas.MediaType),
			}
			operation.Responses[key] = response
		}
		media := response.Content[applicationJSON]

		// A single distinct schema is documented directly; multiple distinct
		// schemas are combined with oneOf.
		switch len(er.schemas) {
		case 0:
			// nothing to document
		case 1:
			media.Schema = er.schemas[0]
		default:
			media.Schema = &oas.Schema{OneOf: er.schemas}
		}

		// A single example is emitted as the media type's example; multiple
		// examples are listed under examples (keyed by error name) so Swagger
		// renders a selector.
		switch len(er.examples) {
		case 0:
			// nothing to document
		case 1:
			media.Example = er.examples[0]
		default:
			if media.Examples == nil {
				media.Examples = make(map[string]*oas.Example)
			}
			for i, raw := range er.examples {
				media.Examples[er.exampleNames[i]] = &oas.Example{Value: raw}
			}
		}

		response.Content[applicationJSON] = media
		if er.retryAfter {
			if response.Headers == nil {
				response.Headers = make(map[string]*oas.Header)
			}
			response.Headers["Retry-After"] = &oas.Header{
				Description: oas.Readable("How long to wait before making a follow-up request, as delay-seconds or an HTTP-date."),
				Schema: &oas.Schema{
					Type: oas.TypeSet{oas.Types.String},
				},
			}
		}
		if texts := statusText[status]; len(texts) > 0 {
			response.Description = oas.Readable(strings.Join(texts, " "))
		} else if response.Description == "" {
			response.Description = oas.Readable(http.StatusText(status))
		}
	}
	return nil
}

func implementsRetryAfter(v any) bool {
	if v == nil {
		return false
	}
	_, ok := v.(http_api.WithRetryAfter)
	return ok
}

func (b schemaBuilder) addFieldsToSchema(schema *oas.Schema, reg oas.Registry, rtype reflect.Type) {
	var processed = make(map[oas.PropertyName]bool)
	var anonymous []reflect.Type
	for i := range rtype.NumField() {
		field := rtype.Field(i)
		if field.PkgPath != "" {
			continue
		}
		if field.Anonymous && field.Type.Kind() == reflect.Struct {
			anonymous = append(anonymous, field.Type)
			continue
		}
		var name oas.PropertyName
		if field.Tag != "" {
			tag, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if tag == "-" {
				continue
			}
			name = oas.PropertyName(tag)
		}
		if name == "" {
			name = oas.PropertyName(field.Name)
		}
		description := api.DocumentationOf(field)
		if field.Type == reflect.TypeOf(has.Documentation{}) {
			schema.Description = oas.Readable(api.DocumentationOf(rtype.Field(0)))
			continue
		}
		var property = b.schemaFor(reg, field.Type)
		if property.Ref != "" {
			// A bare $ref cannot carry sibling keywords in consumers that
			// follow the classic "$ref replaces the object" rule (e.g.
			// Swagger UI), so the field's title/description would be lost.
			// Wrap the reference in an allOf, which is the portable idiom
			// for annotating a referenced schema.
			property = &oas.Schema{AllOf: []*oas.Schema{{Ref: property.Ref}}}
		}
		property.Title = oas.Readable(field.Name)
		if description != "" {
			if description[0] == '(' {
				property.Description = oas.Readable(description[1 : len(description)-1])
			} else {
				property.Description = oas.Readable(description)
			}
		}
		schema.Properties[name] = property
		if !strings.Contains(string(field.Tag), ",omitempty") && !strings.Contains(string(field.Tag), ",omitzero") && field.Type.Kind() != reflect.Bool && field.Type.Kind() != reflect.Pointer {
			schema.Required = append(schema.Required, name)
		}
		if constString, ok := field.Tag.Lookup("const"); ok && field.Type.Kind() == reflect.String {
			property.Const = json.RawMessage(strconv.Quote(constString))
		}
		processed[name] = true
	}
	for _, embedded := range anonymous {
		if _, ok := processed[oas.PropertyName(embedded.Name())]; !ok {
			b.addFieldsToSchema(schema, reg, embedded)
		}
	}
}

func formatFor(rtype reflect.Type) *oas.Format {
	switch reflect.Zero(rtype).Interface().(type) {
	case time.Time:
		return &oas.Formats.DateTime
	case email.Address:
		return &oas.Formats.Email
	case int32:
		return &oas.Formats.Int32
	case int64:
		return &oas.Formats.Int64
	case float32:
		return &oas.Formats.Float
	case float64:
		return &oas.Formats.Double
	default:
		namespace, name := namespaceName(rtype)
		if namespace == "." {
			format := xyz.Raw[oas.Format](name)
			return &format
		}
		format := xyz.Raw[oas.Format](namespace + "." + name)
		return &format
	}
}

func cleanup(name string) string {
	parent, child, ok := strings.Cut(name, "[")
	if ok {
		child = strings.TrimSuffix(child, "]")
		renew := ""
		for split := range strings.SplitSeq(child, ",") {
			if renew != "" {
				renew += ", "
			}
			renew += cleanup(split)
		}
		child = renew
	}
	if strings.Contains(parent, "/") {
		parent = path.Base(parent)
	}
	parent, _, _ = strings.Cut(parent, "·")
	if ok {
		return parent + "[" + child + "]"
	}
	return parent
}

func namespaceName(rtype reflect.Type) (string, string) {
	namespace, name := path.Base(rtype.PkgPath()), rtype.Name()
	return namespace, cleanup(name)
}

// boundOf calls a Min or Max method, if a type's method by that name is one: it
// may as easily be a method that takes arguments, or returns something else.
func boundOf(rtype reflect.Type, name string) (reflect.Value, bool) {
	method, ok := rtype.MethodByName(name)
	if !ok || !method.Func.IsValid() || method.Type.NumIn() != 1 || method.Type.NumOut() != 1 || !method.Type.Out(0).ConvertibleTo(rtype) {
		return reflect.Value{}, false
	}
	return method.Func.Call([]reflect.Value{reflect.Zero(rtype)})[0].Convert(rtype), true
}

// schemaFor returns a [Schema] for a Go value as JSON holds it.
func schemaFor(reg oas.Registry, val any) *oas.Schema {
	return schemaBuilder{building: make(map[reflect.Type]bool)}.schemaFor(reg, val)
}

// parameterSchemaFor returns a [Schema] for a Go value in a path or a query,
// where a []byte is not the string of base64 that JSON makes of it: in a path
// it is the text of the segment, and in a query a value to each byte.
func parameterSchemaFor(reg oas.Registry, val any, isPath bool) *oas.Schema {
	return schemaBuilder{building: make(map[reflect.Type]bool), isParameter: true, isPath: isPath}.schemaFor(reg, val)
}

// schemaBuilder tracks the types whose schema is being built. A named struct is
// reached again by reference, but no other kind of type is a component, and a
// type such as map[string]T that contains itself would otherwise be walked until
// the stack runs out, which ends the process however it was reached.
type schemaBuilder struct {
	building map[reflect.Type]bool

	// isParameter is set for a value of a path or a query, and not of JSON.
	isParameter bool

	// isPath is set for a parameter that is read from the path.
	isPath bool
}

// isBase64InJSON reports whether encoding/json writes a value of the type as a
// string of base64, which it does for a slice of bytes that have no form of
// their own, unless the slice writes itself. It is the same slices that a path
// carries as the bytes of their text.
func isBase64InJSON(rtype reflect.Type) bool {
	if rtype.Kind() != reflect.Slice || rtype.Elem().Kind() != reflect.Uint8 {
		return false
	}
	return !hasTextForm(rtype) && !hasTextForm(rtype.Elem()) && !hasTextForm(reflect.PointerTo(rtype.Elem()))
}

// recursiveSchema is what stands in for a type inside its own schema: what kind
// of value it is, without saying again what that value holds.
func recursiveSchema(rtype reflect.Type) *oas.Schema {
	schema := &oas.Schema{Title: oas.Readable(rtype.Name())}
	switch rtype.Kind() {
	case reflect.Map, reflect.Struct:
		schema.Type = []oas.Type{oas.Types.Object}
	case reflect.Slice, reflect.Array, reflect.Func:
		schema.Type = []oas.Type{oas.Types.Array}
	}
	return schema
}

func (b schemaBuilder) schemaFor(reg oas.Registry, val any) *oas.Schema {
	if val == nil {
		return nil
	}
	rtype, isType := val.(reflect.Type)
	if !isType {
		rtype = reflect.TypeOf(val)
	}
	_, name := namespaceName(rtype)
	if b.building[rtype] {
		if reg != nil {
			if existing := reg.Lookup(rtype); existing != nil {
				return existing
			}
		}
		return recursiveSchema(rtype)
	}
	b.building[rtype] = true
	defer delete(b.building, rtype)
	nitfc := reflect.New(rtype).Interface()
	if jtype, ok := nitfc.(interface {
		TypeJSON() reflect.Type
	}); ok {
		return b.schemaFor(reg, jtype.TypeJSON())
	}
	if utype, ok := nitfc.(interface {
		TypesJSON() []reflect.Type
	}); ok {
		var oneof []*oas.Schema
		for _, t := range utype.TypesJSON() {
			oneof = append(oneof, b.schemaFor(reg, t))
		}
		return &oas.Schema{
			OneOf: oneof,
		}
	}
	if reg != nil {
		if existing := reg.Lookup(rtype); existing != nil {
			existing.Format = formatFor(rtype)
			return existing
		}
	}
	var useRef bool
	schema := new(oas.Schema)
	if rtype.PkgPath() != "" {
		schema.Title = oas.Readable(rtype.Name())
		// Only register a reusable component (and emit a $ref to it) for
		// structural types. Primitives, enums and other named scalar types
		// are inlined so that sibling keywords carried alongside the schema
		// at the use site (e.g. a field's title/description) are not
		// discarded by consumers such as Swagger UI, which ignore keywords
		// that sit next to a $ref.
		if rtype.Kind() == reflect.Struct && rtype != reflect.TypeOf(time.Time{}) {
			useRef = true
		}
	}
	if doc, ok := nitfc.(interface{ Docs() string }); ok {
		schema.Description = oas.Readable(doc.Docs())
	}
	if reg == nil {
		reg = schema
		useRef = false
	}
	if useRef && schema != reg {
		reg.Register(rtype, name, schema)
	}
	schema.Format = formatFor(rtype)
	if exemplar, ok := nitfc.(interface {
		Example()
	}); ok {
		exemplar.Example()
		example, err := json.Marshal(nitfc)
		if err == nil {
			schema.Example = json.RawMessage(example)
		}
	}
	if jtype, ok := nitfc.(interface {
		ValuesJSON() []json.RawMessage
	}); ok {
		schema.Enum = jtype.ValuesJSON()
	} else if enum.Is(reflect.Zero(rtype).Interface()) {
		// github.com/iqhive/runtime.link/xyz/enum types are plain named string or integer
		// types with no ValuesJSON method; their values live in the enum
		// registry.
		if rtype.Kind() == reflect.String {
			schema.Type = []oas.Type{oas.Types.String}
		} else {
			schema.Type = []oas.Type{oas.Types.Integer}
		}
		schema.Enum = enum.ValuesJSON(reflect.Zero(rtype).Interface())
	} else if rtype.Implements(reflect.TypeFor[encoding.TextMarshaler]()) && !rtype.Implements(reflect.TypeFor[json.Marshaler]()) {
		if rtype == reflect.TypeOf(netip.Addr{}) {
			schema.AnyOf = []*oas.Schema{
				{
					Type:   []oas.Type{oas.Types.String},
					Format: &oas.Formats.IPv4,
				},
				{
					Type:   []oas.Type{oas.Types.String},
					Format: &oas.Formats.IPv6,
				},
			}
		} else {
			schema.Type = []oas.Type{oas.Types.String}
		}
	} else {
		switch rtype.Kind() {
		case reflect.Bool:
			schema.Type = []oas.Type{oas.Types.Bool}
		case reflect.Int8:
			schema.Type = []oas.Type{oas.Types.Integer}
			schema.Minimum = has.New(-128.0)
			schema.Maximum = has.New(127.0)
		case reflect.Int16:
			schema.Type = []oas.Type{oas.Types.Integer}
			schema.Minimum = has.New(-32768.0)
			schema.Maximum = has.New(32767.0)
		case reflect.Int32:
			schema.Type = []oas.Type{oas.Types.Integer}
			schema.Format = &oas.Formats.Int32
		case reflect.Int64:
			schema.Type = []oas.Type{oas.Types.Integer}
			schema.Format = &oas.Formats.Int64
		case reflect.Int:
			schema.Type = []oas.Type{oas.Types.Integer}
		case reflect.Uint8:
			schema.Type = []oas.Type{oas.Types.Integer}
			schema.Minimum = has.New(0.0)
			schema.Maximum = has.New(255.0)
		case reflect.Uint16:
			schema.Type = []oas.Type{oas.Types.Integer}
			schema.Minimum = has.New(0.0)
			schema.Maximum = has.New(65535.0)
		case reflect.Uint32:
			schema.Type = []oas.Type{oas.Types.Integer}
			schema.Minimum = has.New(0.0)
			schema.Maximum = has.New(4294967295.0)
		case reflect.Uint64:
			schema.Type = []oas.Type{oas.Types.Integer}
			schema.Minimum = has.New(0.0)
			schema.Maximum = has.New(18446744073709551615.0)
		case reflect.Uint, reflect.Uintptr:
			schema.Type = []oas.Type{oas.Types.Integer}
			schema.Minimum = has.New(0.0)
		case reflect.Float32:
			schema.Type = []oas.Type{oas.Types.Number}
			schema.Format = &oas.Formats.Float
		case reflect.Float64:
			schema.Type = []oas.Type{oas.Types.Number}
			schema.Format = &oas.Formats.Double
		case reflect.String:
			if rtype == reflect.TypeOf(email.Address("")) {
				schema.Format = &oas.Formats.Email
			}
			schema.Type = []oas.Type{oas.Types.String}
		case reflect.Map:
			schema.Type = []oas.Type{oas.Types.Object}
			schema.PropertyNames = b.schemaFor(reg, rtype.Key())
			schema.AdditionalProperties = b.schemaFor(reg, rtype.Elem())
		case reflect.Pointer:
			return b.schemaFor(reg, rtype.Elem())
		case reflect.Slice, reflect.Array:
			if b.isPath && isBase64InJSON(rtype) {
				schema.Type = []oas.Type{oas.Types.String}
				break
			}
			if !b.isParameter && isBase64InJSON(rtype) {
				schema.Type = []oas.Type{oas.Types.String}
				schema.ContentEncoding = "base64"
				break
			}
			schema.Type = []oas.Type{oas.Types.Array}
			schema.Items = b.schemaFor(reg, rtype.Elem())
			if rtype.Kind() == reflect.Array {
				schema.MaxItems = rtype.Len()
			}
		case reflect.Chan:
			return b.schemaFor(reg, rtype.Elem())
		case reflect.Func:
			if isSeq, isSeq2 := isIteratorType(rtype); isSeq || isSeq2 {
				schema.Type = []oas.Type{oas.Types.Array}
				if isSeq2 {
					yieldType := rtype.In(0)
					valueType := yieldType.In(1)
					pairSchema := &oas.Schema{
						Type:                 []oas.Type{oas.Types.Object},
						AdditionalProperties: b.schemaFor(reg, valueType),
					}
					schema.Items = pairSchema
				} else {
					yieldType := rtype.In(0)
					elementType := yieldType.In(0)
					schema.Items = b.schemaFor(reg, elementType)
				}
				return schema
			}
		case reflect.Struct:
			if rtype == reflect.TypeOf(time.Time{}) {
				schema.Type = []oas.Type{oas.Types.String}
				schema.Format = &oas.Formats.DateTime
			} else {
				schema.Type = []oas.Type{oas.Types.Object}
				schema.Properties = make(map[oas.PropertyName]*oas.Schema)
				b.addFieldsToSchema(schema, reg, rtype)
			}
		}
		if val, ok := boundOf(rtype, "Min"); ok {
			switch rtype.Kind() {
			case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Int:
				schema.Minimum = has.New(float64(val.Int()))
			case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uint:
				schema.Minimum = has.New(float64(val.Uint()))
			case reflect.Float32, reflect.Float64:
				schema.Minimum = has.New(val.Float())
			}
		}
		if val, ok := boundOf(rtype, "Max"); ok {
			switch rtype.Kind() {
			case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Int:
				schema.Maximum = has.New(float64(val.Int()))
			case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uint:
				schema.Maximum = has.New(float64(val.Uint()))
			case reflect.Float32, reflect.Float64:
				schema.Maximum = has.New(val.Float())
			}
		}
	}
	if useRef {
		if existing := reg.Lookup(rtype); existing != nil {
			existing.Format = formatFor(rtype)
			return existing
		}
	}
	return schema
}
