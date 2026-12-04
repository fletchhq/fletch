package admin

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/auth/rbac"
)

// subjectKey identifies whose view a cached value belongs to. Metrics and
// badges may be scoped by tenant through the subject's ID or Attrs, so two
// subjects share an entry only when ID, Attrs, and roles all match.
func subjectKey(s rbac.Subject) string {
	var b strings.Builder
	b.WriteString(strconv.Quote(s.ID))
	roles := slices.Clone(s.Roles)
	slices.Sort(roles)
	for _, r := range roles {
		b.WriteString(",r")
		b.WriteString(strconv.Quote(r))
	}
	keys := make([]string, 0, len(s.Attrs))
	for k := range s.Attrs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		b.WriteString(",a")
		b.WriteString(strconv.Quote(k))
		b.WriteByte('=')
		b.WriteString(strconv.Quote(fmt.Sprintf("%T:%#v", s.Attrs[k], s.Attrs[k])))
	}
	return b.String()
}
