package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/schema"
)

// Tables are the tables NockState uses. Add them to the app's
// database/schema.go so its migrations create them; the panel never runs
// DDL itself.
var Tables = []*schema.TableDef{
	schema.Table("admin_saved_views",
		schema.Col("id").Text().PrimaryKey(),
		schema.Col("panel").Text().NotNull(),
		schema.Col("resource").Text().NotNull(),
		schema.Col("subject").Text().NotNull(),
		schema.Col("name").Text().NotNull(),
		schema.Col("query").Text().NotNull().Default("''"),
		schema.Col("columns").Text().NotNull().Default("'[]'"),
		schema.Col("shared").Bool().NotNull().Default("false"),
		schema.Col("created_at").Timestamptz().NotNull(),
	).Index("panel", "resource", "subject"),
	schema.Table("admin_column_prefs",
		schema.Col("panel").Text().NotNull(),
		schema.Col("resource").Text().NotNull(),
		schema.Col("subject").Text().NotNull(),
		schema.Col("columns").Text().NotNull(),
	).Unique("panel", "resource", "subject"),
	schema.Table("admin_runs",
		schema.Col("id").Text().PrimaryKey(),
		schema.Col("panel").Text().NotNull(),
		schema.Col("resource").Text().NotNull().Default("''"),
		schema.Col("action").Text().NotNull(),
		schema.Col("subject").Text().NotNull().Default("''"),
		schema.Col("state").Text().NotNull(),
		schema.Col("done").BigInt().NotNull().Default("0"),
		schema.Col("total").BigInt().NotNull().Default("0"),
		schema.Col("note").Text().NotNull().Default("''"),
		schema.Col("result").Text().NotNull().Default("''"),
		schema.Col("error").Text().NotNull().Default("''"),
		schema.Col("created_at").Timestamptz().NotNull(),
		schema.Col("updated_at").Timestamptz().NotNull(),
	).Index("panel", "state"),
	schema.Table("admin_uploads",
		schema.Col("key").Text().PrimaryKey(),
		schema.Col("panel").Text().NotNull(),
		schema.Col("resource").Text().NotNull(),
		schema.Col("field").Text().NotNull(),
		schema.Col("subject").Text().NotNull(),
		schema.Col("content_type").Text().NotNull().Default("''"),
		schema.Col("size").BigInt().NotNull().Default("0"),
		schema.Col("committed").Bool().NotNull().Default("false"),
		schema.Col("swept").Bool().NotNull().Default("false"),
		schema.Col("created_at").Timestamptz().NotNull(),
	).Index("committed", "created_at"),
}

var (
	svTable    = nock.T("admin_saved_views")
	svID       = nock.NewCol[string]("admin_saved_views", "id")
	svPanel    = nock.NewCol[string]("admin_saved_views", "panel")
	svResource = nock.NewCol[string]("admin_saved_views", "resource")
	svSubject  = nock.NewCol[string]("admin_saved_views", "subject")
	svName     = nock.NewCol[string]("admin_saved_views", "name")
	svQuery    = nock.NewCol[string]("admin_saved_views", "query")
	svColumns  = nock.NewCol[string]("admin_saved_views", "columns")
	svShared   = nock.NewCol[bool]("admin_saved_views", "shared")
	svCreated  = nock.NewCol[time.Time]("admin_saved_views", "created_at")

	cpTable    = nock.T("admin_column_prefs")
	cpPanel    = nock.NewCol[string]("admin_column_prefs", "panel")
	cpResource = nock.NewCol[string]("admin_column_prefs", "resource")
	cpSubject  = nock.NewCol[string]("admin_column_prefs", "subject")
	cpColumns  = nock.NewCol[string]("admin_column_prefs", "columns")

	runTable    = nock.T("admin_runs")
	runID       = nock.NewCol[string]("admin_runs", "id")
	runPanel    = nock.NewCol[string]("admin_runs", "panel")
	runResource = nock.NewCol[string]("admin_runs", "resource")
	runAction   = nock.NewCol[string]("admin_runs", "action")
	runSubject  = nock.NewCol[string]("admin_runs", "subject")
	runState    = nock.NewCol[string]("admin_runs", "state")
	runDone     = nock.NewCol[int64]("admin_runs", "done")
	runTotal    = nock.NewCol[int64]("admin_runs", "total")
	runNote     = nock.NewCol[string]("admin_runs", "note")
	runResult   = nock.NewCol[string]("admin_runs", "result")
	runError    = nock.NewCol[string]("admin_runs", "error")
	runCreated  = nock.NewCol[time.Time]("admin_runs", "created_at")
	runUpdated  = nock.NewCol[time.Time]("admin_runs", "updated_at")

	upTable     = nock.T("admin_uploads")
	upKey       = nock.NewCol[string]("admin_uploads", "key")
	upPanel     = nock.NewCol[string]("admin_uploads", "panel")
	upResource  = nock.NewCol[string]("admin_uploads", "resource")
	upField     = nock.NewCol[string]("admin_uploads", "field")
	upSubject   = nock.NewCol[string]("admin_uploads", "subject")
	upType      = nock.NewCol[string]("admin_uploads", "content_type")
	upSize      = nock.NewCol[int64]("admin_uploads", "size")
	upCommitted = nock.NewCol[bool]("admin_uploads", "committed")
	upSwept     = nock.NewCol[bool]("admin_uploads", "swept")
	upCreated   = nock.NewCol[time.Time]("admin_uploads", "created_at")
)

type svRow struct {
	ID        string    `db:"id"`
	Panel     string    `db:"panel"`
	Resource  string    `db:"resource"`
	Subject   string    `db:"subject"`
	Name      string    `db:"name"`
	Query     string    `db:"query"`
	Columns   string    `db:"columns"`
	Shared    bool      `db:"shared"`
	CreatedAt time.Time `db:"created_at"`
}

type runRow struct {
	ID        string    `db:"id"`
	Panel     string    `db:"panel"`
	Resource  string    `db:"resource"`
	Action    string    `db:"action"`
	Subject   string    `db:"subject"`
	State     string    `db:"state"`
	Done      int64     `db:"done"`
	Total     int64     `db:"total"`
	Note      string    `db:"note"`
	Result    string    `db:"result"`
	Error     string    `db:"error"`
	CreatedAt time.Time `db:"created_at"`
	UpdatedAt time.Time `db:"updated_at"`
}

func (r runRow) record() RunRecord {
	return RunRecord{
		ID: r.ID, Panel: r.Panel, Resource: r.Resource, Action: r.Action, Subject: r.Subject,
		State: RunState(r.State), RunProgress: RunProgress{Done: int(r.Done), Total: int(r.Total), Note: r.Note},
		Result: r.Result, Error: r.Error, CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(),
	}
}

type upRow struct {
	Key         string    `db:"key"`
	Panel       string    `db:"panel"`
	Resource    string    `db:"resource"`
	Field       string    `db:"field"`
	Subject     string    `db:"subject"`
	ContentType string    `db:"content_type"`
	Size        int64     `db:"size"`
	Committed   bool      `db:"committed"`
	Swept       bool      `db:"swept"`
	CreatedAt   time.Time `db:"created_at"`
}

func (r upRow) record() UploadRecord {
	return UploadRecord{
		Key: r.Key, Panel: r.Panel, Resource: r.Resource, Field: r.Field, Subject: r.Subject,
		ContentType: r.ContentType, Size: r.Size, Committed: r.Committed, CreatedAt: r.CreatedAt.UTC(),
	}
}

// NockState returns a StateStore over the tables of Tables in db. Inside a
// panel write it joins the write's transaction.
func NockState(db nock.DB) StateStore { return &nockState{db: db} }

type nockState struct{ db nock.DB }

func (s *nockState) ex(ctx context.Context) nock.Executor {
	if ex := Exec(ctx); ex != nil {
		return ex
	}
	return s.db
}

func notFound(err error) error {
	if errors.Is(err, nock.ErrNotFound) {
		return ErrNotFound
	}
	return err
}

func (s *nockState) SavedViews(ctx context.Context, panel, resource, subject string) ([]SavedView, error) {
	rows, err := nock.All[svRow](ctx, s.ex(ctx), nock.Select().From(svTable).Where(
		svPanel.Eq(panel), svResource.Eq(resource), nock.Or(svSubject.Eq(subject), svShared.Eq(true))))
	if err != nil {
		return nil, err
	}
	out := make([]SavedView, 0, len(rows))
	for _, r := range rows {
		v := SavedView{ID: r.ID, Panel: r.Panel, Resource: r.Resource, Subject: r.Subject, Name: r.Name,
			Query: r.Query, Shared: r.Shared, CreatedAt: r.CreatedAt.UTC()}
		if err := json.Unmarshal([]byte(r.Columns), &v.Columns); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	sortViews(out)
	return out, nil
}

func (s *nockState) SaveView(ctx context.Context, v SavedView) error {
	if v.ID == "" {
		return errNoID
	}
	if v.CreatedAt.IsZero() {
		v.CreatedAt = now()
	}
	cols, err := json.Marshal(append([]string{}, v.Columns...))
	if err != nil {
		return err
	}
	_, err = nock.Exec(ctx, s.ex(ctx), nock.Insert(svTable).Values(
		svID.Set(v.ID), svPanel.Set(v.Panel), svResource.Set(v.Resource), svSubject.Set(v.Subject),
		svName.Set(v.Name), svQuery.Set(v.Query), svColumns.Set(string(cols)), svShared.Set(v.Shared),
		svCreated.Set(v.CreatedAt.UTC()),
	).OnConflict(svID).DoUpdate(
		svPanel.SetExpr(nock.Excluded(svPanel)), svResource.SetExpr(nock.Excluded(svResource)),
		svSubject.SetExpr(nock.Excluded(svSubject)), svName.SetExpr(nock.Excluded(svName)),
		svQuery.SetExpr(nock.Excluded(svQuery)), svColumns.SetExpr(nock.Excluded(svColumns)),
		svShared.SetExpr(nock.Excluded(svShared)),
	))
	return err
}

func (s *nockState) DeleteView(ctx context.Context, id string) error {
	res, err := nock.Exec(ctx, s.ex(ctx), nock.Delete(svTable).Where(svID.Eq(id)))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *nockState) Columns(ctx context.Context, panel, resource, subject string) ([]string, error) {
	raw, err := nock.Scalar[string](ctx, s.ex(ctx), nock.Select(cpColumns).From(cpTable).Where(
		cpPanel.Eq(panel), cpResource.Eq(resource), cpSubject.Eq(subject)))
	if errors.Is(err, nock.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cols []string
	return cols, json.Unmarshal([]byte(raw), &cols)
}

func (s *nockState) SetColumns(ctx context.Context, panel, resource, subject string, cols []string) error {
	b, err := json.Marshal(append([]string{}, cols...))
	if err != nil {
		return err
	}
	_, err = nock.Exec(ctx, s.ex(ctx), nock.Insert(cpTable).Values(
		cpPanel.Set(panel), cpResource.Set(resource), cpSubject.Set(subject), cpColumns.Set(string(b)),
	).OnConflict(cpPanel, cpResource, cpSubject).DoUpdate(cpColumns.SetExpr(nock.Excluded(cpColumns))))
	return err
}

func (s *nockState) BeginRun(ctx context.Context, r RunRecord) (RunRecord, bool, error) {
	if err := checkRun(r); err != nil {
		return RunRecord{}, false, err
	}
	if r.State == "" {
		r.State = RunQueued
	}
	t := now()
	r.CreatedAt, r.UpdatedAt = t, t
	res, err := nock.Exec(ctx, s.ex(ctx), nock.Insert(runTable).Values(
		runID.Set(r.ID), runPanel.Set(r.Panel), runResource.Set(r.Resource), runAction.Set(r.Action),
		runSubject.Set(r.Subject), runState.Set(string(r.State)), runDone.Set(int64(r.Done)),
		runTotal.Set(int64(r.Total)), runNote.Set(r.Note), runResult.Set(r.Result), runError.Set(r.Error),
		runCreated.Set(t), runUpdated.Set(t),
	).OnConflict(runID).DoNothing())
	if err != nil {
		return RunRecord{}, false, err
	}
	if n, err := res.RowsAffected(); err == nil && n == 1 {
		return r, true, nil
	}
	got, err := s.Run(ctx, r.ID)
	return got, false, err
}

func (s *nockState) UpdateRun(ctx context.Context, id string, u RunUpdate) error {
	as := []nock.Assignment{runUpdated.Set(now())}
	if u.State != "" {
		as = append(as, runState.Set(string(u.State)))
	}
	if u.Progress != nil {
		as = append(as, runDone.Set(int64(u.Progress.Done)), runTotal.Set(int64(u.Progress.Total)), runNote.Set(u.Progress.Note))
	}
	if u.Result != "" {
		as = append(as, runResult.Set(u.Result))
	}
	if u.Error != "" {
		as = append(as, runError.Set(u.Error))
	}
	res, err := nock.Exec(ctx, s.ex(ctx), nock.Update(runTable).Set(as...).Where(runID.Eq(id)))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *nockState) Run(ctx context.Context, id string) (RunRecord, error) {
	r, err := nock.One[runRow](ctx, s.ex(ctx), nock.Select().From(runTable).Where(runID.Eq(id)))
	if err != nil {
		return RunRecord{}, notFound(err)
	}
	return r.record(), nil
}

func (s *nockState) Uploads() UploadLedger { return nockUploads{s} }

type nockUploads struct{ s *nockState }

func (l nockUploads) Begin(ctx context.Context, u UploadRecord) error {
	if u.Key == "" {
		return errNoUploadKey
	}
	if u.CreatedAt.IsZero() {
		u.CreatedAt = now()
	}
	res, err := nock.Exec(ctx, l.s.ex(ctx), nock.Insert(upTable).Values(
		upKey.Set(u.Key), upPanel.Set(u.Panel), upResource.Set(u.Resource), upField.Set(u.Field),
		upSubject.Set(u.Subject), upType.Set(u.ContentType), upSize.Set(u.Size), upCommitted.Set(false),
		upCreated.Set(u.CreatedAt.UTC()),
	).OnConflict(upKey).DoNothing())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return errUploadExists
	}
	return nil
}

func (l nockUploads) Get(ctx context.Context, key string) (UploadRecord, error) {
	r, err := nock.One[upRow](ctx, l.s.ex(ctx), nock.Select().From(upTable).Where(upKey.Eq(key), upSwept.Eq(false)))
	if err != nil {
		return UploadRecord{}, notFound(err)
	}
	return r.record(), nil
}

func (l nockUploads) Commit(ctx context.Context, key string) error {
	return l.update(ctx, nock.Update(upTable).Set(upCommitted.Set(true)).Where(upKey.Eq(key), upSwept.Eq(false)))
}

func (l nockUploads) Release(ctx context.Context, key string) error {
	return l.update(ctx, nock.Update(upTable).Set(upCommitted.Set(false), upSwept.Set(true)).Where(upKey.Eq(key)))
}

func (l nockUploads) Forget(ctx context.Context, key string) error {
	res, err := nock.Exec(ctx, l.s.ex(ctx), nock.Delete(upTable).Where(upKey.Eq(key), upSwept.Eq(true)))
	return affected(res, err)
}

func (l nockUploads) update(ctx context.Context, q nock.Query) error {
	res, err := nock.Exec(ctx, l.s.ex(ctx), q)
	return affected(res, err)
}

func affected(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// Sweep claims each candidate with a conditional update, so a save that
// committed it first keeps it. It compares times in Go rather than SQL:
// SQLite stores them as text, and a text comparison is not a time
// comparison across layouts.
func (l nockUploads) Sweep(ctx context.Context, before time.Time) ([]UploadRecord, error) {
	ex := l.s.ex(ctx)
	rows, err := nock.All[upRow](ctx, ex, nock.Select().From(upTable).Where(upCommitted.Eq(false)).OrderBy(nock.Asc(upKey)))
	if err != nil {
		return nil, err
	}
	var out []UploadRecord
	for _, r := range rows {
		switch {
		case r.Swept:
		case r.CreatedAt.Before(before):
			err := l.update(ctx, nock.Update(upTable).Set(upSwept.Set(true)).Where(upKey.Eq(r.Key), upCommitted.Eq(false), upSwept.Eq(false)))
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return out, err
			}
		default:
			continue
		}
		out = append(out, r.record())
	}
	return out, nil
}
