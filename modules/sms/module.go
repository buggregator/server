package sms

import (
	"net/http"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/waitapi"
)

type Module struct {
	module.BaseModule
	store  event.Store    // set in RegisterRoutes, used by the protected API and the MCP tool
	waiter waitapi.Waiter // the event service, for the wait endpoint
}

var _ module.EventServiceAware = (*Module)(nil)

func New() *Module { return &Module{} }

func (m *Module) Name() string { return "SMS" }
func (m *Module) Type() string { return "sms" }

// RegisterRoutes keeps the store; the routes themselves go behind the API
// auth in RegisterProtectedRoutes.
func (m *Module) RegisterRoutes(_ *http.ServeMux, store event.Store) { m.store = store }

// SetEventService: the wait endpoint waits on the app's event service.
func (m *Module) SetEventService(es module.EventStorer) {
	m.waiter, _ = es.(waitapi.Waiter)
}

func (m *Module) HTTPHandler() module.HTTPIngestionHandler {
	return &handler{}
}

func (m *Module) PreviewMapper() event.PreviewMapper {
	return &previewMapper{}
}
