package router

// Typed routes need a Bind method; these inputs use the reflective binder.

func (in *denyInput) Bind(c *Ctx) error     { return BindStruct(c, in) }
func (in *listInput) Bind(c *Ctx) error     { return BindStruct(c, in) }
func (in *createInput) Bind(c *Ctx) error   { return BindStruct(c, in) }
func (in *unauthorized) Bind(c *Ctx) error  { return BindStruct(c, in) }
func (in *needsLogin) Bind(c *Ctx) error    { return BindStruct(c, in) }
func (in *trailingInput) Bind(c *Ctx) error { return BindStruct(c, in) }

type publicIn struct{ Public }

func (in *publicIn) Bind(c *Ctx) error { return BindStruct(c, in) }

type idIn struct {
	Public
	ID string `path:"id"`
}

func (in *idIn) Bind(c *Ctx) error { return BindStruct(c, in) }

type in struct {
	Public
	ID int `path:"id"`
}

func (i *in) Bind(c *Ctx) error { return BindStruct(c, i) }

type out struct{ Name string }

type unknownPath struct {
	Public
	X string `path:"x"`
}

func (in *unknownPath) Bind(c *Ctx) error { return BindStruct(c, in) }

type badKind struct {
	Public
	M map[string]string `query:"m"`
}

func (in *badKind) Bind(c *Ctx) error { return BindStruct(c, in) }
