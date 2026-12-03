// Package home is the starter module: a landing page that lists notes.
package home

import (
	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/nock"
)

var _ fletch.Module = (*Module)(nil)

// Module is the home slice of the app.
type Module struct {
	svc *Service
}

// New returns the module. It reads notes through db.
func New(db nock.DB, appName string) *Module {
	return &Module{svc: NewService(db, appName)}
}

// Name implements fletch.Module.
func (m *Module) Name() string { return "home" }

// Service is the part of the module other modules may use.
func (m *Module) Service() *Service { return m.svc }

// Register implements fletch.Module.
func (m *Module) Register(a *fletch.App) error {
	m.routes(a)
	m.jobs(a)
	return nil
}
