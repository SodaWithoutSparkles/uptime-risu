package notify

import (
	"errors"
	"strings"
	"text/template"
)

// renderTemplate evaluates one documented notification template (§9.2). The
// only value in scope is TemplateData, so a template cannot reach secrets or
// arbitrary process state; an unknown field is an execution error, and a
// rendering error is a delivery failure, never a silent empty value.
//
// The returned error is fixed text naming the template only. text/template's
// parser quotes the template it could not parse and its executor quotes the
// failing action, and both are configuration data: a webhook URL's path or query
// may carry a credential. The name is safe — url, body, or header plus a header
// name — and it is all an operator needs to locate the failure (§9).
func renderTemplate(name, text string, data TemplateData) (string, error) {
	tmpl, err := template.New(name).Option("missingkey=error").Parse(text)
	if err != nil {
		return "", errors.New("notify: parse " + name + " template")
	}
	var b strings.Builder
	if err := tmpl.Execute(&b, data); err != nil {
		return "", errors.New("notify: render " + name + " template")
	}
	return b.String(), nil
}
