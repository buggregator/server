package httpdumps

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// Known services (#14241): where each one publishes its own OpenAPI spec and
// the operations most integrations call. Nothing of the spec is kept here: an
// import downloads it, so the mocks follow the service's current API.

// MockService is one entry of the list.
type MockService struct {
	ID          string `json:"id"`
	Name        string `json:"name"` // also the default group: openapi:<name>
	Description string `json:"description"`
	URL         string `json:"url"` // the spec, published by the service itself
	// Operations are imported when the caller names none.
	Operations []string `json:"operations"`
}

var mockServices = []MockService{
	{ID: "stripe", Name: "Stripe", Description: "Payments, customers, checkout, subscriptions",
		URL: "https://raw.githubusercontent.com/stripe/openapi/master/latest/openapi.spec3.json",
		Operations: []string{
			"POST /v1/customers", "GET /v1/customers/{customer}",
			"POST /v1/payment_intents", "GET /v1/payment_intents/{intent}",
			"POST /v1/payment_intents/{intent}/confirm", "POST /v1/payment_intents/{intent}/cancel",
			"POST /v1/checkout/sessions", "GET /v1/checkout/sessions/{session}",
			"POST /v1/refunds",
			"POST /v1/subscriptions", "GET /v1/subscriptions/{subscription_exposed_id}",
		}},
	{ID: "openai", Name: "OpenAI", Description: "Chat completions, responses, embeddings, images",
		URL: "https://raw.githubusercontent.com/openai/openai-openapi/main/openapi.json",
		Operations: []string{
			"POST /chat/completions", "POST /responses", "POST /embeddings",
			"GET /models", "POST /images/generations", "POST /moderations",
		}},
	{ID: "paypal", Name: "PayPal Orders", Description: "Create, read, authorize and capture orders",
		URL: "https://raw.githubusercontent.com/paypal/paypal-rest-api-specifications/main/openapi/checkout_orders_v2.json",
		Operations: []string{
			"POST /v2/checkout/orders", "GET /v2/checkout/orders/{id}",
			"POST /v2/checkout/orders/{id}/authorize", "POST /v2/checkout/orders/{id}/capture",
		}},
	{ID: "paypal-payments", Name: "PayPal Payments", Description: "Authorizations, captures and refunds",
		URL: "https://raw.githubusercontent.com/paypal/paypal-rest-api-specifications/main/openapi/payments_payment_v2.json",
		Operations: []string{
			"GET /v2/payments/authorizations/{authorization_id}", "POST /v2/payments/authorizations/{authorization_id}/capture",
			"GET /v2/payments/captures/{capture_id}", "POST /v2/payments/captures/{capture_id}/refund",
			"GET /v2/payments/refunds/{refund_id}",
		}},
	{ID: "twilio", Name: "Twilio", Description: "SMS and calls",
		URL: "https://raw.githubusercontent.com/twilio/twilio-oai/main/spec/json/twilio_api_v2010.json",
		Operations: []string{
			"POST /2010-04-01/Accounts/{AccountSid}/Messages.json", "GET /2010-04-01/Accounts/{AccountSid}/Messages/{Sid}.json",
			"POST /2010-04-01/Accounts/{AccountSid}/Calls.json", "GET /2010-04-01/Accounts/{AccountSid}/Calls/{Sid}.json",
		}},
	{ID: "sendgrid", Name: "SendGrid", Description: "Send mail",
		URL:        "https://raw.githubusercontent.com/twilio/sendgrid-oai/main/spec/json/tsg_mail_v3.json",
		Operations: []string{"POST /v3/mail/send"}},
	{ID: "resend", Name: "Resend", Description: "Send mail, one or a batch",
		URL:        "https://raw.githubusercontent.com/resend/resend-openapi/main/resend.yaml",
		Operations: []string{"POST /emails", "GET /emails/{email_id}", "POST /emails/batch"}},
	{ID: "github", Name: "GitHub", Description: "Repositories, issues, pull requests",
		URL: "https://raw.githubusercontent.com/github/rest-api-description/main/descriptions/api.github.com/api.github.com.json",
		Operations: []string{
			"GET /user", "GET /repos/{owner}/{repo}",
			"GET /repos/{owner}/{repo}/issues", "POST /repos/{owner}/{repo}/issues",
			"GET /repos/{owner}/{repo}/issues/{issue_number}", "POST /repos/{owner}/{repo}/issues/{issue_number}/comments",
			"GET /repos/{owner}/{repo}/pulls", "POST /repos/{owner}/{repo}/pulls",
		}},
	{ID: "adyen", Name: "Adyen Checkout", Description: "Payment methods, sessions, payments",
		URL:        "https://raw.githubusercontent.com/Adyen/adyen-openapi/main/json/CheckoutService-v71.json",
		Operations: []string{"POST /paymentMethods", "POST /sessions", "POST /payments", "POST /payments/details"}},
	{ID: "discord", Name: "Discord", Description: "Channel messages, webhooks",
		URL: "https://raw.githubusercontent.com/discord/discord-api-spec/main/specs/openapi.json",
		Operations: []string{
			"GET /users/@me", "GET /channels/{channel_id}/messages", "POST /channels/{channel_id}/messages",
			"POST /webhooks/{webhook_id}/{webhook_token}",
		}},
}

func mockServiceByID(id string) (MockService, bool) {
	for _, s := range mockServices {
		if strings.EqualFold(s.ID, strings.TrimSpace(id)) {
			return s, true
		}
	}
	return MockService{}, false
}

func mockServiceIDs() []string {
	ids := make([]string, len(mockServices))
	for i, s := range mockServices {
		ids[i] = s.ID
	}
	return ids
}

// allOperations in OpenAPIImport.Operations imports the whole spec.
const allOperations = "*"

// OpenAPIOperation is one operation of a spec, to pick from before an import.
type OpenAPIOperation struct {
	Operation   string   `json:"operation"` // "POST /chat/completions": what operations of an import takes
	Method      string   `json:"method"`
	Path        string   `json:"path"` // path of the rule, with the base path: /v1/chat/completions
	Name        string   `json:"name"` // operationId
	Summary     string   `json:"summary"`
	Tags        []string `json:"tags"`
	Deprecated  bool     `json:"deprecated"`
	Recommended bool     `json:"recommended"` // one of the service's usual operations
}

// OpenAPIOperations is what a spec offers.
type OpenAPIOperations struct {
	Title      string             `json:"title"`
	Group      string             `json:"group"` // the group an import with the same fields replaces
	BasePath   string             `json:"base_path"`
	Operations []OpenAPIOperation `json:"operations"`
}

// listOpenAPI reads the spec as an import does and lists its operations;
// nothing is stored.
func listOpenAPI(ctx context.Context, rules *mockStore, in OpenAPIImport) (OpenAPIOperations, error) {
	in.Project, in.Operations = strings.TrimSpace(in.Project), nil
	spec, err := loadOpenAPI(ctx, rules, &in)
	if err != nil {
		return OpenAPIOperations{}, err
	}
	doc, err := parseOpenAPI(spec, in.BasePath)
	if err != nil {
		return OpenAPIOperations{}, openAPIError(err)
	}
	// in.Operations is now the service's recommended list. The spec is the
	// service's: an operation it dropped is no error here.
	recommended := map[string]bool{}
	for _, op := range in.Operations {
		if method, path, ok := cutOperation(op); ok {
			recommended[operationKey(method, path)] = true
		}
	}
	out := OpenAPIOperations{Title: doc.title, Group: strings.TrimSpace(in.Group), BasePath: doc.base, Operations: []OpenAPIOperation{}}
	if out.Group == "" {
		out.Group = defaultOpenAPIGroup(in.Project, doc.title)
	}
	g := &schemaGen{root: doc.root}
	for _, p := range doc.paths.keys {
		item, _ := g.resolve(doc.paths.get(p)).(*omap)
		for _, method := range openAPIMethods {
			op, _ := item.get(method).(*omap)
			if op == nil || strings.Contains(p, "?") {
				continue
			}
			o := OpenAPIOperation{Operation: strings.ToUpper(method) + " " + p, Method: strings.ToUpper(method), Path: doc.base + p,
				Tags: []string{}, Recommended: recommended[operationKey(method, p)]}
			o.Name, _ = op.get("operationId").(string)
			o.Summary, _ = op.get("summary").(string)
			o.Deprecated, _ = op.get("deprecated").(bool)
			tags, _ := op.get("tags").([]any)
			for _, t := range tags {
				if s, ok := t.(string); ok {
					o.Tags = append(o.Tags, s)
				}
			}
			out.Operations = append(out.Operations, o)
		}
	}
	return out, nil
}

// cutOperation splits "POST /v1/customers".
func cutOperation(s string) (method, path string, ok bool) {
	f := strings.Fields(s)
	if len(f) != 2 || !strings.HasPrefix(f[1], "/") {
		return "", "", false
	}
	return f[0], f[1], true
}

// operationKey identifies an operation whatever its path parameters are
// called: an agent writes /v1/customers/{id}, Stripe {customer}.
func operationKey(method, path string) string {
	segs := splitPath(path)
	for i, s := range segs {
		if prefix, _, suffix, ok := paramSegment(s); ok {
			segs[i] = prefix + "{}" + suffix
		}
	}
	return strings.ToUpper(method) + " /" + strings.Join(segs, "/")
}

// pick returns the keys of the operations to import, nil for all. A path may
// be the spec's or the rule's (with the base path). unknown are the
// operations the spec does not have.
func (d *openAPIDoc) pick(operations []string) (picked map[string]bool, unknown []string, err error) {
	if len(operations) == 0 || slices.Contains(operations, allOperations) {
		return nil, nil, nil
	}
	inSpec := map[string]bool{}
	g := &schemaGen{root: d.root}
	for _, p := range d.paths.keys {
		item, _ := g.resolve(d.paths.get(p)).(*omap)
		for _, method := range openAPIMethods {
			if op, _ := item.get(method).(*omap); op != nil {
				inSpec[operationKey(method, p)] = true
			}
		}
	}
	picked = map[string]bool{}
	for _, op := range operations {
		method, path, ok := cutOperation(op)
		if !ok {
			return nil, nil, ValidationError{"operations": fmt.Sprintf("%q is not METHOD /path, e.g. POST /v1/customers", op)}
		}
		key := operationKey(method, path)
		if rest, hasBase := strings.CutPrefix(path, d.base+"/"); !inSpec[key] && hasBase {
			key = operationKey(method, "/"+rest)
		}
		if !inSpec[key] {
			unknown = append(unknown, op)
			continue
		}
		picked[key] = true
	}
	return picked, unknown, nil
}

// unknownOperations refuses an import: a typo never imports less than asked.
func unknownOperations(ops []string) error {
	msg := "not in the spec: " + strings.Join(ops[:min(len(ops), 5)], ", ")
	if len(ops) > 5 {
		msg += fmt.Sprintf(" and %d more", len(ops)-5)
	}
	return ValidationError{"operations": msg}
}
