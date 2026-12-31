package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/telemetry"
)

// muster #744: GET /v1/openapi.json describes every route of the running build,
// in the shapes the handlers really send.

type openAPIDoc struct {
	Paths      map[string]map[string]openAPIOperation `json:"paths"`
	Components struct {
		Schemas map[string]map[string]any `json:"schemas"`
	} `json:"components"`
}

type openAPIOperation struct {
	Parameters []struct {
		Name        string         `json:"name"`
		In          string         `json:"in"`
		Description string         `json:"description"`
		Schema      map[string]any `json:"schema"`
	} `json:"parameters"`
	RequestBody struct {
		Content map[string]struct {
			Schema map[string]any `json:"schema"`
		} `json:"content"`
	} `json:"requestBody"`
	Responses map[string]struct {
		Content map[string]struct {
			Schema map[string]any `json:"schema"`
		} `json:"content"`
	} `json:"responses"`
}

func openAPIRig(t *testing.T, cfg Config) (*Service, *httptest.Server, *timedMux) {
	t.Helper()
	svc := New("test-machine")
	svc.metrics = telemetry.New()
	if err := svc.RegisterLocalDriver("stub", newLabelDriver()); err != nil {
		t.Fatal(err)
	}
	m := buildMux(svc, cfg)
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return svc, srv, m
}

func fetchOpenAPI(t *testing.T, srv *httptest.Server, token string) (openAPIDoc, []byte) {
	t.Helper()
	code, raw := labelCall(t, http.MethodGet, srv.URL+openAPIPath, token, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d %s", openAPIPath, code, raw)
	}
	var doc openAPIDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("the description is not JSON: %v", err)
	}
	return doc, raw
}

// muster #934: the three places `marker` is published are marked deprecated, each
// saying what to use instead, and nothing else is.
func TestOpenAPI_MarkerIsDeprecated(t *testing.T) {
	_, srv, _ := openAPIRig(t, Config{Token: testToken})
	_, raw := fetchOpenAPI(t, srv, testToken)
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	marked := map[string]string{}
	var walk func(v any, at string)
	walk = func(v any, at string) {
		switch x := v.(type) {
		case map[string]any:
			if x["deprecated"] == true {
				description, _ := x["description"].(string)
				marked[at] = description
			}
			for k, child := range x {
				walk(child, at+"/"+k)
			}
		case []any:
			for i, child := range x {
				walk(child, at+"/"+strconv.Itoa(i))
			}
		}
	}
	walk(doc, "")

	// SessionLean is the same session under `?detail=`.
	want := map[string]string{
		"/components/schemas/CreateSessionInput/properties/marker":  "`name`",
		"/components/schemas/Session/properties/marker":             "`name`",
		"/components/schemas/SessionLean/properties/marker":         "`name`",
		"/components/schemas/RuntimePolicyScope/properties/markers": "`agents`",
	}
	for at, instead := range want {
		if !strings.Contains(marked[at], instead) {
			t.Errorf("%s: marked deprecated with %q, want it to name %s", at, marked[at], instead)
		}
	}
	for at := range marked {
		if _, ok := want[at]; !ok {
			t.Errorf("%s is marked deprecated and is not one of the three", at)
		}
	}
}

// The route set of the description and the router's own, in both directions.
func TestOpenAPI_DescribesExactlyTheRegisteredRoutes(t *testing.T) {
	_, srv, m := openAPIRig(t, Config{Token: testToken})
	doc, _ := fetchOpenAPI(t, srv, testToken)

	registered := map[string]bool{}
	for _, pattern := range m.registered {
		method, path := openAPIRoutePath(pattern)
		registered[method+" "+path] = true
	}
	described := map[string]bool{}
	for path, ops := range doc.Paths {
		for method := range ops {
			described[method+" "+path] = true
		}
	}
	for route := range registered {
		if !described[route] {
			t.Errorf("registered and not described: %s (add its row to apiRoutes)", route)
		}
	}
	for route := range described {
		if !registered[route] {
			t.Errorf("described and not registered: %s", route)
		}
	}
	if len(registered) < 50 {
		t.Fatalf("only %d routes registered; the table was not read", len(registered))
	}
}

func TestOpenAPI_PathParametersMatchThePattern(t *testing.T) {
	_, srv, _ := openAPIRig(t, Config{Token: testToken})
	doc, _ := fetchOpenAPI(t, srv, testToken)
	for path, ops := range doc.Paths {
		var want []string
		for _, m := range wildcard.FindAllStringSubmatch(path, -1) {
			want = append(want, m[1])
		}
		for method, op := range ops {
			var got []string
			for _, p := range op.Parameters {
				if p.In == "path" {
					got = append(got, p.Name)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s %s declares path parameters %v, want %v", method, path, got, want)
			}
		}
	}
}

type unreviewedShape struct{ A string }

func (unreviewedShape) MarshalJSON() ([]byte, error) { return []byte(`[]`), nil }

// A type that writes its own JSON may write anything, so the description refuses
// to guess: it needs a reviewed entry.
func TestOpenAPI_EveryCustomMarshalerIsReviewed(t *testing.T) {
	if _, err := buildOpenAPI(apiRoutes()); err != nil {
		t.Fatalf("the description does not build: %v", err)
	}
	_, err := buildOpenAPI([]apiRoute{{pattern: "GET /v1/x", answers: okJSON[[]unreviewedShape]()}})
	if err == nil || !strings.Contains(err.Error(), "reviewedShapes") {
		t.Fatalf("a type with its own MarshalJSON was described without a review: err = %v", err)
	}
}

// The mistake this route exists for: reading a plural answer as a bare list.
func TestOpenAPI_ListsAreEnvelopes(t *testing.T) {
	_, srv, _ := openAPIRig(t, Config{Token: testToken})
	doc, _ := fetchOpenAPI(t, srv, testToken)
	for _, path := range []string{"/v1/sessions", "/v1/sessions/closed", "/v1/machines", "/v1/runtimes"} {
		schema := doc.Paths[path]["get"].Responses["200"].Content["application/json"].Schema
		if err := matches(doc, schema, []any{}, "$"); err == nil {
			t.Errorf("%s: a bare list passes its schema", path)
		}
		shapes := []any{any(schema)}
		if anyOf, ok := schema["anyOf"].([]any); ok {
			shapes = anyOf
		}
		for _, shape := range shapes {
			ref, _ := shape.(map[string]any)["$ref"].(string)
			component := doc.Components.Schemas[strings.TrimPrefix(ref, "#/components/schemas/")]
			if component["type"] != "object" {
				t.Errorf("%s answers %v, want an object", path, component["type"])
			}
			required := fmt.Sprint(component["required"])
			for _, key := range []string{"items", "sources", "complete"} {
				if !strings.Contains(required, key) {
					t.Errorf("%s does not require %q: %s", path, key, required)
				}
			}
		}
	}
}

// Live answers, checked against the schema the description gives for the route:
// no key it does not describe, none it requires left out, and every type right.
func TestOpenAPI_LiveAnswersMatchTheirSchema(t *testing.T) {
	svc, srv, _ := openAPIRig(t, Config{Profiling: true, Principals: []Principal{{Name: "all", Token: testToken,
		Grants: []Grant{GrantRead, GrantCreate, GrantSend, GrantLabel, GrantClose, GrantDebug}}}})
	doc, _ := fetchOpenAPI(t, srv, testToken)
	svc.SetDeliveryModulesStatus(DeliveryModulesStatus{Enabled: []string{"relay-a"},
		Skipped: []SkippedDeliveryModule{{Name: "relay-a", Reason: "no executable installed"}}})

	check := func(method, pattern, url string, body any, header map[string]string, status int) []byte {
		t.Helper()
		code, raw := labelCall(t, method, srv.URL+url, testToken, body, header)
		if code != status {
			t.Fatalf("%s %s = %d %s, want %d", method, url, code, raw, status)
		}
		responses := doc.Paths[pattern][strings.ToLower(method)].Responses
		answer, ok := responses[fmt.Sprint(code)]
		if !ok {
			answer = responses["default"]
		}
		schema := answer.Content["application/json"].Schema
		if schema == nil {
			t.Fatalf("%s %s: no schema for status %d", method, pattern, code)
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatalf("%s %s: %v", method, url, err)
		}
		if err := matches(doc, schema, value, "$"); err != nil {
			t.Errorf("%s %s: %v\n%s", method, url, err, raw)
		}
		return raw
	}

	const sessions = "/v1/machines/{machine}/sessions"
	created := check(http.MethodPost, sessions, "/v1/machines/test-machine/sessions",
		map[string]any{"cwd": "/work", "labels": map[string]string{"job": "a"}},
		map[string]string{"Idempotency-Key": "openapi-1"}, http.StatusCreated)
	var sess struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(created, &sess); err != nil {
		t.Fatal(err)
	}
	one := "/v1/machines/test-machine/sessions/" + sess.ID

	get := func(pattern, url string) {
		t.Helper()
		check(http.MethodGet, pattern, url, nil, nil, http.StatusOK)
	}
	get("/v1/health", "/v1/health")
	get("/v1/whoami", "/v1/whoami")
	get("/v1/machines", "/v1/machines")
	get("/v1/runtimes", "/v1/runtimes")
	get("/v1/sessions", "/v1/sessions?scope=local")
	get("/v1/sessions", "/v1/sessions?scope=local&detail=summary")
	get("/v1/sessions", "/v1/sessions?scope=local&detail=list")
	get("/v1/sessions/watch", "/v1/sessions/watch?since=0&wait=0")
	get("/v1/metrics", "/v1/metrics")
	get(sessions+"/{id}", one)
	get(sessions+"/{id}/holds", one+"/holds")
	get("/v1/machines/{machine}/input-audit", "/v1/machines/test-machine/input-audit?session="+sess.ID)
	get("/v1/debug/pprof/", "/v1/debug/pprof/")
	check(http.MethodPost, "/v1/posture/dry-run", "/v1/posture/dry-run",
		map[string]any{"posture": map[string]any{}}, nil, http.StatusOK)
	check(http.MethodPost, sessions+"/{id}/labels", one+"/labels",
		map[string]any{"labels": map[string]any{"job": nil}}, nil, http.StatusOK)
	// The labelDriver sends nothing: an enveloped refusal.
	check(http.MethodPost, sessions+"/{id}/input", one+"/input",
		map[string]any{"text": "hello"}, nil, http.StatusNotImplemented)
	check(http.MethodDelete, sessions+"/{id}", one, nil, nil, http.StatusAccepted)
	get("/v1/sessions/closed", "/v1/sessions/closed?scope=local")
}

// The description of a relaunch is the typed request; the handler decodes its own
// struct, which keeps the pacing values raw. Their field names must stay the same.
func TestOpenAPI_RelaunchRequestMatchesItsDecoder(t *testing.T) {
	names := func(v any) []string {
		var out []string
		for _, f := range jsonFields(reflect.TypeOf(v)) {
			out = append(out, f.name)
		}
		slices.Sort(out)
		return out
	}
	described, decoded := names(fleet.RelaunchRequest{}), names(relaunchStartBody{})
	if !slices.Equal(described, decoded) {
		t.Errorf("RelaunchRequest has %v, the handler decodes %v", described, decoded)
	}
}

func TestOpenAPI_ListDetailValues(t *testing.T) {
	_, srv, _ := openAPIRig(t, Config{Token: testToken})
	doc, _ := fetchOpenAPI(t, srv, testToken)
	var got []any
	for _, p := range doc.Paths["/v1/sessions"]["get"].Parameters {
		if p.Name == "detail" {
			got, _ = p.Schema["enum"].([]any)
		}
	}
	if fmt.Sprint(got) != "[full summary list]" {
		t.Fatalf("detail enum = %v", got)
	}
	for _, v := range got {
		if _, err := ParseListDetail(v.(string)); err != nil {
			t.Errorf("the description offers detail=%v, which the service refuses", v)
		}
	}
}

// Two differently configured machines serve the same bytes.
func TestOpenAPI_NothingMachineSpecific(t *testing.T) {
	a := New("zebra-machine")
	a.SetMaxInputBytes(1234567)
	b := New("other-machine")
	if err := b.RegisterLocalDriver("stub", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	srvA := httptest.NewServer(NewMux(a, Config{Token: testToken}))
	defer srvA.Close()
	srvB := httptest.NewServer(NewMux(b, Config{Token: testToken, AllowPeerRelay: true, Profiling: true, RefuseRecord: true}))
	defer srvB.Close()
	_, rawA := fetchOpenAPI(t, srvA, testToken)
	_, rawB := fetchOpenAPI(t, srvB, testToken)
	if string(rawA) != string(rawB) {
		t.Error("two machines serve two descriptions")
	}
	for _, word := range []string{"zebra-machine", "other-machine", "1234567"} {
		if strings.Contains(string(rawA), word) {
			t.Errorf("the description carries %q", word)
		}
	}
}

func TestOpenAPI_NeedsATokenAndNoGrant(t *testing.T) {
	_, srv, _ := openAPIRig(t, Config{Principals: []Principal{{Name: "bare", Token: "tok-bare"}}})
	if code, raw := labelCall(t, http.MethodGet, srv.URL+openAPIPath, "wrong", nil, nil); code != http.StatusUnauthorized {
		t.Errorf("without a credential = %d %s, want 401", code, raw)
	}
	if code, raw := labelCall(t, http.MethodGet, srv.URL+openAPIPath, "tok-bare", nil, nil); code != http.StatusOK {
		t.Errorf("a principal with no grants = %d %.200s, want 200", code, raw)
	}
}

// matches is a validator for the subset of JSON Schema the description uses, and
// stricter in one point: an object with named properties may carry no other key.
func matches(doc openAPIDoc, schema map[string]any, value any, at string) error {
	if ref, ok := schema["$ref"].(string); ok {
		component, found := doc.Components.Schemas[strings.TrimPrefix(ref, "#/components/schemas/")]
		if !found {
			return fmt.Errorf("%s: %s refers to nothing", at, ref)
		}
		return matches(doc, component, value, at)
	}
	if anyOf, ok := schema["anyOf"].([]any); ok {
		var errs []string
		for _, one := range anyOf {
			err := matches(doc, one.(map[string]any), value, at)
			if err == nil {
				return nil
			}
			errs = append(errs, err.Error())
		}
		return fmt.Errorf("%s matches none of its shapes: %s", at, strings.Join(errs, " | "))
	}
	var types []string
	switch typ := schema["type"].(type) {
	case string:
		types = []string{typ}
	case []any:
		for _, one := range typ {
			types = append(types, one.(string))
		}
	default:
		return nil // says nothing
	}
	got := map[string]string{"bool": "boolean", "float64": "number", "string": "string",
		"[]interface {}": "array", "map[string]interface {}": "object", "<nil>": "null"}[fmt.Sprintf("%T", value)]
	if n, ok := value.(float64); ok && slices.Contains(types, "integer") && n == float64(int64(n)) {
		got = "integer"
	}
	if !slices.Contains(types, got) {
		return fmt.Errorf("%s is %s, described as %v", at, got, types)
	}
	if enum, ok := schema["enum"].([]any); ok && !slices.Contains(enum, value) {
		return fmt.Errorf("%s = %v is not one of %v", at, value, enum)
	}
	switch v := value.(type) {
	case []any:
		items, _ := schema["items"].(map[string]any)
		for i, one := range v {
			if err := matches(doc, items, one, fmt.Sprintf("%s[%d]", at, i)); err != nil {
				return err
			}
		}
	case map[string]any:
		props, named := schema["properties"].(map[string]any)
		required, _ := schema["required"].([]any)
		for _, key := range required {
			if _, ok := v[key.(string)]; !ok {
				return fmt.Errorf("%s lacks %q", at, key)
			}
		}
		others, _ := schema["additionalProperties"].(map[string]any)
		for key, child := range v {
			sub, known := props[key].(map[string]any)
			switch {
			case known:
			case others != nil:
				sub = others
			case named:
				return fmt.Errorf("%s has %q, which is not described", at, key)
			default:
				continue
			}
			if err := matches(doc, sub, child, at+"."+key); err != nil {
				return err
			}
		}
	}
	return nil
}

func TestOpenAPI_TurnsDeclaresRest(t *testing.T) {
	_, srv, _ := openAPIRig(t, Config{Token: testToken})
	doc, _ := fetchOpenAPI(t, srv, testToken)
	op, ok := doc.Paths["/v1/machines/{machine}/sessions/{id}/turns"]["get"]
	if !ok {
		t.Fatal("turns GET is not described")
	}
	var rest *string
	for i := range op.Parameters {
		if op.Parameters[i].Name == "rest" && op.Parameters[i].In == "query" {
			d := op.Parameters[i].Description
			rest = &d
		}
	}
	if rest == nil {
		t.Fatal("turns GET does not declare the rest query parameter")
	}
	if !strings.Contains(*rest, "since") || !strings.Contains(*rest, "limit") {
		t.Errorf("rest description = %q, want it to say not with since or limit", *rest)
	}
}
