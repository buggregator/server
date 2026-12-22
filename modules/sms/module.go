package sms

import (
	"net/http"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
)

type Module struct {
	module.BaseModule
	store event.Store // set in RegisterRoutes, read by the MCP tool
}

func New() *Module { return &Module{} }

func (m *Module) Name() string { return "SMS" }
func (m *Module) Type() string { return "sms" }

// RegisterRoutes keeps the store for the MCP tool; SMS has no routes.
func (m *Module) RegisterRoutes(_ *http.ServeMux, store event.Store) { m.store = store }

func (m *Module) HTTPHandler() module.HTTPIngestionHandler {
	return &handler{}
}

func (m *Module) PreviewMapper() event.PreviewMapper {
	return &previewMapper{}
}
