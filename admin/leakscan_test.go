package admin_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
)

// spyT records LeakScan's failures instead of failing the test.
type spyT struct {
	testing.TB
	errs []string
}

func (s *spyT) Errorf(format string, args ...any) { s.errs = append(s.errs, fmt.Sprintf(format, args...)) }
func (s *spyT) Helper()                           {}

func TestLeakScanPassesAScopedPanelAndCatchesALeak(t *testing.T) {
	w := newWorldWith(t, func(o *orderRepo, s *store) []admin.Registrable {
		var refunds []string
		return []admin.Registrable{orderResource(o, &refunds, admin.GlobalSearch(5)), widgetResource(s)}
	})
	southBuyer := "buyer1@example.com"
	rep := admintest.LeakScan(t, w.c, "/admin", []string{"vera", "pia"}, []string{"9,876,543.", "s3cr3t-sentinel"},
		admintest.Probe("/admin/orders/export.csv"))
	if rep.Pages < 20 || rep.LiveViews < 5 || rep.Searches < 4 || rep.Exports < 2 || rep.Probes != 2 {
		t.Errorf("the scan reached too little: %+v", rep)
	}

	spy := &spyT{TB: t}
	admintest.LeakScan(spy, w.c, "/admin", []string{"pia"}, []string{southBuyer}, admintest.Probe("/admin/orders/ord_101"))
	if len(spy.errs) != 0 {
		t.Errorf("pia, scoped to north, reached a south order: %v", spy.errs)
	}

	spy = &spyT{TB: t}
	admintest.LeakScan(spy, w.c, "/admin", []string{"ada"}, []string{"9,876,543."})
	if len(spy.errs) == 0 || !strings.Contains(strings.Join(spy.errs, "\n"), `ada sees "9,876,543."`) {
		t.Errorf("LeakScan missed margins shown to a subject with order:see-margin: %v", spy.errs)
	}
}
