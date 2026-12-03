package quiver_test

import (
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/quiver/quivertest"
)

func TestMemoryDriverContract(t *testing.T) {
	quivertest.RunDriverSuite(t, func(*testing.T, func() time.Time) quiver.Driver { return quiver.NewMemoryDriver() },
		quivertest.WithTx(func(_ *testing.T, d quiver.Driver) (any, func() error, func() error) {
			tx := d.(*quiver.MemoryDriver).Begin()
			return tx, tx.Commit, tx.Rollback
		}))
}
