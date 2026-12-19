package notify

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// packageDoc returns doc.go's contents.
func packageDoc(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("doc.go")
	if err != nil {
		t.Fatalf("read doc.go: %v", err)
	}
	return string(b)
}

// documentedVariables is the §9.2 template contract published in doc.go.
var documentedVariables = []string{
	"Event", "ResourceID", "ResourceKind", "ResourceName",
	"PreviousState", "NewState", "At", "IncidentID",
	"ResultClass", "Class", "Diagnostic", "Cause", "Probe",
}

// TestTemplateDataExposesOnlyDocumentedVariables pins the exposed field set: a
// template must not be able to read anything else.
func TestTemplateDataExposesOnlyDocumentedVariables(t *testing.T) {
	typ := reflect.TypeOf(TemplateData{})
	got := make([]string, 0, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		got = append(got, typ.Field(i).Name)
	}
	if !reflect.DeepEqual(got, documentedVariables) {
		t.Errorf("TemplateData fields = %v, want %v (update doc.go and this list together)", got, documentedVariables)
	}
}

// TestDocumentedVariablesAreInDoc asserts the package documentation names every
// variable, so the contract cannot drift from the implementation.
func TestDocumentedVariablesAreInDoc(t *testing.T) {
	doc := packageDoc(t)
	for _, name := range documentedVariables {
		if !strings.Contains(doc, "."+name) {
			t.Errorf("doc.go does not document .%s", name)
		}
	}
	for _, key := range []string{"event", "incident_id", "resource", "previous_state", "new_state", "at", "result_class", "class", "diagnostic", "cause", "probe"} {
		if !strings.Contains(doc, key) {
			t.Errorf("doc.go does not document canonical key %q", key)
		}
	}
}

// TestRenderTemplateRejectsUnknownField covers the "no other state" rule.
func TestRenderTemplateRejectsUnknownField(t *testing.T) {
	if _, err := renderTemplate("test", "{{.Token}}", TemplateData{}); err == nil {
		t.Fatal("rendering an undocumented field should fail")
	}
}

// TestRenderTemplateParseErrorIsFixed covers §9: text/template's parser quotes
// the template text it could not parse, and that text is configuration data that
// may carry a credential (a webhook URL's path or query). The delivery error
// therefore keeps only the template name.
func TestRenderTemplateParseErrorIsFixed(t *testing.T) {
	const secret = "sekrit-token"
	// An unknown function is a parse error, not an execution error.
	if _, err := renderTemplate("url", "https://example.test/{{"+secret+"}}", TemplateData{}); err == nil {
		t.Fatal("the template was expected to fail to parse")
	}
	_, err := renderTemplate("url", "https://example.test/{{"+secret+"}}", TemplateData{})
	mustErr(t, err)
	if got, want := err.Error(), "notify: parse url template"; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
	for _, frag := range []string{secret, "sekrit", "template:", "function", "unexpected", "not defined", "example.test"} {
		if strings.Contains(err.Error(), frag) {
			t.Errorf("parse error %q contains %q", err.Error(), frag)
		}
	}
}

// TestRenderTemplateExecutionErrorIsFixed covers the execution side: the reason
// is fixed even though an unknown field name alone is not a credential, so the
// error text can never grow into a data channel again.
func TestRenderTemplateExecutionErrorIsFixed(t *testing.T) {
	const field = "SekritToken"
	_, err := renderTemplate("body", "{{."+field+"}}", TemplateData{})
	mustErr(t, err)
	if got, want := err.Error(), "notify: render body template"; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
	for _, frag := range []string{field, "executing", "can't evaluate", "template:"} {
		if strings.Contains(err.Error(), frag) {
			t.Errorf("execution error %q contains %q", err.Error(), frag)
		}
	}
}

// TestRenderTemplateErrorKeepsHeaderName: a header template's diagnostic names
// the header, which is not a secret, so the operator can locate the failure.
func TestRenderTemplateErrorKeepsHeaderName(t *testing.T) {
	_, err := renderTemplate("header X-Event", "{{sekrit-token}}", TemplateData{})
	mustErr(t, err)
	if got, want := err.Error(), "notify: parse header X-Event template"; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
}

// TestRenderTemplateValues checks the documented fields render.
func TestRenderTemplateValues(t *testing.T) {
	data := TemplateData{
		Event: "opened", ResourceID: "web", ResourceKind: "monitor",
		ResourceName: "Web", PreviousState: "UP", NewState: "DOWN",
		At:         time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC),
		IncidentID: 7, ResultClass: "unreachable", Class: "target_unreachable",
		Diagnostic: "connection refused", Probe: "edge-1",
	}
	got, err := renderTemplate("test", "{{.Event}}|{{.ResourceID}}|{{.IncidentID}}|{{.Class}}|{{.Probe}}", data)
	if err != nil {
		t.Fatalf("renderTemplate: %v", err)
	}
	if got != "opened|web|7|target_unreachable|edge-1" {
		t.Errorf("rendered = %q", got)
	}
}

// TestDiagnosticIsBounded covers the 500-byte diagnostic bound in the canonical
// payload (§9.2).
func TestDiagnosticIsBounded(t *testing.T) {
	data := testData("monitor", "web", "UP", "DOWN")
	data.Diagnostic = strings.Repeat("d", 5000)
	payload, err := encodePayload(data)
	if err != nil {
		t.Fatalf("encodePayload: %v", err)
	}
	ev, err := decodePayload(payload)
	if err != nil {
		t.Fatalf("decodePayload: %v", err)
	}
	if len(ev.Diagnostic) != maxDiagnostic {
		t.Errorf("diagnostic length = %d, want %d", len(ev.Diagnostic), maxDiagnostic)
	}
}

// TestBoundKeepsValidUTF8 covers rune-safe truncation.
func TestBoundKeepsValidUTF8(t *testing.T) {
	// "é" is two bytes; cutting at 3 bytes must drop the partial rune.
	if got := bound("aéa", 3); got != "aé" {
		t.Errorf("bound(\"aéa\", 3) = %q, want %q", got, "aé")
	}
}

// TestClassOf covers the incident class derivation (§9.1).
func TestClassOf(t *testing.T) {
	cases := map[string]string{
		"":                 "target_unreachable",
		"ok":               "target_unreachable",
		"unreachable":      "target_unreachable",
		"timeout":          "target_unreachable",
		"assertion_failed": "target_unreachable",
		"internal_error":   "target_unreachable",
		"config_error":     "config_error",
	}
	for in, want := range cases {
		if got := classOf(model.ResultClass(in)); got != want {
			t.Errorf("classOf(%q) = %q, want %q", in, got, want)
		}
	}
}
