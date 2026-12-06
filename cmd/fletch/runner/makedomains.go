package runner

// domainsModule finishes fletch make module domains: it mounts the module
// and lists its admin resource in the panel bootstrap/admin.go serves.
func (m *maker) domainsModule() error {
	var mounted bool
	m.edit("bootstrap/app.go", func() bool {
		var err error
		mounted, err = mountInBootstrap("domains")
		return err == nil
	})
	if !mounted {
		mod, _ := modulePath()
		m.hint("mount it in bootstrap/app.go: import %s/modules/domains and add domains.New(db) to app.Mount(...)", mod)
	}
	file, err := m.ensureModuleAdmin("domains")
	if err != nil {
		return err
	}
	if !m.edit(file, func() bool { return addToAdminResources(file, "domainsResource", "DomainsResource()", true) }) {
		m.hint("add domainsResource := DomainsResource() to AdminResources in %s", file)
	}
	if err := m.ensureAdminBootstrap("domains", m.panel); err != nil {
		return err
	}
	m.hint("fletch db generate create_domains, then fletch db migrate")
	m.hint("set DOMAINS_TARGET, DOMAINS_IPV4, DOMAINS_IPV6, DOMAINS_ZONE, and DOMAINS_ASK_TOKEN (see modules/domains/module.go)")
	m.hint(`keep the module in a variable (dm := domains.New(db)) and serve tenant pages behind its resolver: app.Router().Host("*", dm.Resolver().Middleware())`)
	return nil
}
