package mqtt

import (
	"fmt"
	"net/http"
	"net/http/httptest"
)

func measureGet(m *Module, path string) error {
	mux := http.NewServeMux()
	m.RegisterProtectedRoutes(mux, func(h http.Handler) http.Handler { return h })
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	if w.Code != 200 {
		return fmt.Errorf("%s: %d %s", path, w.Code, w.Body)
	}
	return nil
}
