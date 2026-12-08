package smtp

import (
	"encoding/json"
	"errors"
	"net/http"
)

// registerRuleAPI adds the SMTP mock rule CRUD (#531), shaped like /api/mocks.
func registerRuleAPI(mux *http.ServeMux, rules *ruleStore, protect func(http.Handler) http.Handler) {
	route := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, protect(h)) }

	route("GET /api/smtp/rules", func(w http.ResponseWriter, r *http.Request) {
		ruleJSON(w, http.StatusOK, map[string]any{"data": rules.list()})
	})

	route("POST /api/smtp/rules", func(w http.ResponseWriter, r *http.Request) {
		in, ok := readSMTPRule(w, r)
		if !ok {
			return
		}
		rule, err := rules.create(in, "api")
		if err != nil {
			ruleError(w, err)
			return
		}
		ruleJSON(w, http.StatusCreated, rule)
	})

	route("POST /api/smtp/rules/order", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			IDs []string `json:"ids"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			ruleJSON(w, http.StatusBadRequest, map[string]any{"message": "invalid JSON body", "code": 400})
			return
		}
		if err := rules.reorder(in.IDs); err != nil {
			ruleError(w, err)
			return
		}
		ruleJSON(w, http.StatusOK, map[string]any{"data": rules.list()})
	})

	route("GET /api/smtp/rules/{id}", func(w http.ResponseWriter, r *http.Request) {
		rule, err := rules.get(r.PathValue("id"))
		if err != nil {
			ruleError(w, err)
			return
		}
		ruleJSON(w, http.StatusOK, rule)
	})

	route("PUT /api/smtp/rules/{id}", func(w http.ResponseWriter, r *http.Request) {
		in, ok := readSMTPRule(w, r)
		if !ok {
			return
		}
		rule, err := rules.update(r.PathValue("id"), in)
		if err != nil {
			ruleError(w, err)
			return
		}
		ruleJSON(w, http.StatusOK, rule)
	})

	route("DELETE /api/smtp/rules/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := rules.delete(r.PathValue("id")); err != nil {
			ruleError(w, err)
			return
		}
		ruleJSON(w, http.StatusOK, map[string]any{"status": true})
	})
}

// readSMTPRule decodes a rule; "enabled" defaults to true when absent.
func readSMTPRule(w http.ResponseWriter, r *http.Request) (Rule, bool) {
	var in struct {
		Rule
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		ruleJSON(w, http.StatusBadRequest, map[string]any{"message": "invalid JSON body", "code": 400})
		return Rule{}, false
	}
	in.Rule.Enabled = in.Enabled == nil || *in.Enabled
	return in.Rule, true
}

func ruleJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func ruleError(w http.ResponseWriter, err error) {
	var verr RuleError
	switch {
	case errors.As(err, &verr):
		ruleJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": err.Error(), "code": 422, "errors": verr})
	case errors.Is(err, errRuleNotFound):
		ruleJSON(w, http.StatusNotFound, map[string]any{"message": err.Error(), "code": 404})
	case errors.Is(err, errRuleReadOnly):
		ruleJSON(w, http.StatusConflict, map[string]any{"message": err.Error(), "code": 409})
	default:
		ruleJSON(w, http.StatusInternalServerError, map[string]any{"message": err.Error(), "code": 500})
	}
}
