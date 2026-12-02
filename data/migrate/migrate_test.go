package migrate_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/data/migrate"
)

type recorder struct {
	path string
	cmds []migrate.Command
	fail error
}

func (rec *recorder) runner(have ...string) migrate.Runner {
	return migrate.Runner{
		LookPath: func(tool string) (string, error) {
			for _, h := range have {
				if h == tool {
					return "/bin/" + tool, nil
				}
			}
			return "", errors.New("not found")
		},
		Exec: func(_ context.Context, path string, c migrate.Command) error {
			rec.path = path
			rec.cmds = append(rec.cmds, c)
			return rec.fail
		},
	}
}

func TestAtlasAndBobCommands(t *testing.T) {
	rec := &recorder{}
	r := rec.runner("atlas", "bobgen-sqlite", "bobgen-psql")
	ctx := context.Background()
	o := migrate.Options{Dir: "/proj", Env: []string{"A=1"}}
	for _, err := range []error{
		r.AtlasDiff(ctx, "add_users", "local", o),
		r.AtlasApply(ctx, "prod", o),
		r.BobGenSQLite(ctx, "bobgen.yaml", o),
		r.BobGenPostgres(ctx, "", o),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	want := [][]string{
		{"migrate", "diff", "add_users", "--env", "local"},
		{"migrate", "apply", "--env", "prod"},
		{"-c", "bobgen.yaml"},
		{},
	}
	tools := []string{"atlas", "atlas", "bobgen-sqlite", "bobgen-psql"}
	for i, c := range rec.cmds {
		if c.Tool != tools[i] || !reflect.DeepEqual(append([]string{}, c.Args...), want[i]) || c.Dir != "/proj" {
			t.Errorf("cmd %d = %+v", i, c)
		}
	}
	if rec.path != "/bin/bobgen-psql" {
		t.Errorf("path = %q", rec.path)
	}
}

func TestMissingToolIsActionable(t *testing.T) {
	rec := &recorder{}
	err := rec.runner().AtlasApply(context.Background(), "local", migrate.Options{})
	if !errors.Is(err, migrate.ErrToolMissing) || !strings.Contains(err.Error(), "atlasgo.io") {
		t.Fatalf("err = %v", err)
	}
	err = rec.runner().BobGenSQLite(context.Background(), "", migrate.Options{})
	if !errors.Is(err, migrate.ErrToolMissing) || !strings.Contains(err.Error(), "go install github.com/stephenafamo/bob/gen/bobgen-sqlite") {
		t.Fatalf("err = %v", err)
	}
	if len(rec.cmds) != 0 {
		t.Fatal("ran a missing tool")
	}
}

func TestToolFailureIsWrapped(t *testing.T) {
	boom := errors.New("exit 1")
	rec := &recorder{fail: boom}
	err := rec.runner("atlas").AtlasApply(context.Background(), "local", migrate.Options{})
	if !errors.Is(err, boom) || !strings.Contains(err.Error(), "atlas migrate apply") {
		t.Fatalf("err = %v", err)
	}
	if err := rec.runner("atlas").AtlasDiff(context.Background(), "", "x", migrate.Options{}); err == nil {
		t.Fatal("empty name accepted")
	}
}
