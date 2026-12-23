package httpdumps

import (
	"encoding/json"
	"errors"
	"net/http"
)

// registerProxyRuleAPI adds the proxy rule CRUD behind the API auth.
func registerProxyRuleAPI(mux *http.ServeMux, rules *proxyRuleStore, protect func(http.Handler) http.Handler) {
	route := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, protect(h)) }

	route("GET /api/proxy/rules", func(w http.ResponseWriter, r *http.Request) {
		mockJSON(w, http.StatusOK, map[string]any{"data": rules.list()})
	})
	route("POST /api/proxy/rules", func(w http.ResponseWriter, r *http.Request) {
		in, ok := readProxyRule(w, r)
		if !ok {
			return
		}
		rule, err := rules.create(in, "api")
		if err != nil {
			proxyRuleFail(w, err)
			return
		}
		mockJSON(w, http.StatusCreated, rule)
	})
	route("POST /api/proxy/rules/order", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			IDs []string `json:"ids"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			mockJSON(w, http.StatusBadRequest, map[string]any{"message": "invalid JSON body", "code": 400})
			return
		}
		if err := rules.reorder(in.IDs); err != nil {
			proxyRuleFail(w, err)
			return
		}
		mockJSON(w, http.StatusOK, map[string]any{"data": rules.list()})
	})
	route("GET /api/proxy/rules/{id}", func(w http.ResponseWriter, r *http.Request) {
		rule, err := rules.get(r.PathValue("id"))
		if err != nil {
			proxyRuleFail(w, err)
			return
		}
		mockJSON(w, http.StatusOK, rule)
	})
	route("PUT /api/proxy/rules/{id}", func(w http.ResponseWriter, r *http.Request) {
		in, ok := readProxyRule(w, r)
		if !ok {
			return
		}
		rule, err := rules.update(r.PathValue("id"), in)
		if err != nil {
			proxyRuleFail(w, err)
			return
		}
		mockJSON(w, http.StatusOK, rule)
	})
	route("DELETE /api/proxy/rules/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := rules.delete(r.PathValue("id")); err != nil {
			proxyRuleFail(w, err)
			return
		}
		mockJSON(w, http.StatusOK, map[string]any{"status": true})
	})
}

// readProxyRule decodes a rule from the body. "enabled" defaults to true,
// "probability" to 100.
func readProxyRule(w http.ResponseWriter, r *http.Request) (ProxyRule, bool) {
	rule := ProxyRule{Enabled: true, Probability: 100}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2*MaxMockBody)).Decode(&rule); err != nil {
		mockJSON(w, http.StatusBadRequest, map[string]any{"message": "invalid JSON body", "code": 400})
		return ProxyRule{}, false
	}
	return rule, true
}

func proxyRuleFail(w http.ResponseWriter, err error) {
	var verr ProxyRuleError
	code := http.StatusInternalServerError
	switch {
	case errors.As(err, &verr):
		mockJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": err.Error(), "code": 422, "errors": verr})
		return
	case errors.Is(err, errProxyRuleNotFound):
		code = http.StatusNotFound
	case errors.Is(err, errProxyRuleReadOnly):
		code = http.StatusConflict
	}
	mockJSON(w, code, map[string]any{"message": err.Error(), "code": code})
}
